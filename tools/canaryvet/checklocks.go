// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"regexp"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/ctrlflow"
	"golang.org/x/tools/go/cfg"
)

// CheckLocksAnalyzer verifies explicit field and method lock ownership using
// control-flow-graph (CFG) forward must-hold dataflow:
//
//   - Struct fields annotated with `// +checklocks:<mu>` require `<mu>` to be
//     held on every feasible CFG path reaching a read or write of the field
//     (exclusive Lock for writes/address-taking, Lock or RLock for reads when
//     <mu> is a sync.RWMutex).
//   - Methods annotated with `// +checklocks:<mu>` require callers to hold an
//     exclusive Lock on the receiver's `<mu>`, and grant that precondition
//     inside the method body.
//   - Methods annotated with `// +checklocksread:<mu>` require callers to hold
//     Lock or RLock on the receiver's `<mu>`.
var CheckLocksAnalyzer = &analysis.Analyzer{
	Name:      "checklocks",
	Doc:       "verify CFG-based mutex and RWMutex ownership on struct fields and methods annotated with 'guarded by' or '+checklocks:'",
	Requires:  []*analysis.Analyzer{ctrlflow.Analyzer},
	FactTypes: []analysis.Fact{(*methodLockFact)(nil)},
	Run:       runCheckLocks,
}

type lockMode uint8

const (
	lockNone lockMode = iota
	lockRead
	lockWrite
)

type methodLockFact struct {
	MuName string
	Mode   lockMode
}

func (*methodLockFact) AFact() {}
func (f *methodLockFact) String() string {
	if f.Mode == lockRead {
		return "checklocksread:" + f.MuName
	}
	return "checklocks:" + f.MuName
}

type lockCatalog struct {
	fields  map[*types.Var]string
	methods map[*types.Func]methodLockFact
}

var (
	guardedByRE      = regexp.MustCompile(`\+checklocks:([A-Za-z_][A-Za-z0-9_]*)`)
	checklocksReadRE = regexp.MustCompile(`\+checklocksread:([A-Za-z_][A-Za-z0-9_]*)`)
)

func runCheckLocks(pass *analysis.Pass) (any, error) {
	if relPkg, inMod := relModulePath(pass.Pkg.Path()); inMod && strings.HasPrefix(relPkg, "pkg/futu/internal/pb/") {
		return nil, nil
	}
	cat := &lockCatalog{
		fields:  map[*types.Var]string{},
		methods: map[*types.Func]methodLockFact{},
	}
	collectStructFieldGuards(pass, cat)
	collectMethodGuards(pass, cat)

	cfgs := pass.ResultOf[ctrlflow.Analyzer].(*ctrlflow.CFGs)
	for _, file := range pass.Files {
		if _, ok := isNonTestProdFile(pass, file); !ok {
			continue
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			entry := lockState{}
			if fnObj, ok := pass.TypesInfo.Defs[fd.Name].(*types.Func); ok {
				if mf, ok := cat.lookupMethod(pass, fnObj.Origin()); ok && fd.Recv != nil && len(fd.Recv.List) > 0 && len(fd.Recv.List[0].Names) > 0 {
					if recvObj := pass.TypesInfo.Defs[fd.Recv.List[0].Names[0]]; recvObj != nil {
						entry[lockKey{root: recvObj, muName: mf.MuName}] = mf.Mode
					}
				}
			}
			verifyCFGBody(pass, cat, cfgs.FuncDecl(fd), fd.Body, entry)
			verifyNestedFuncLits(pass, cat, cfgs, fd.Body)
		}
	}
	return nil, nil
}

func (c *lockCatalog) lookupMethod(pass *analysis.Pass, fn *types.Func) (methodLockFact, bool) {
	if mf, ok := c.methods[fn]; ok {
		return mf, true
	}
	var mf methodLockFact
	if pass.ImportObjectFact(fn, &mf) {
		return mf, true
	}
	return methodLockFact{}, false
}

func collectStructFieldGuards(pass *analysis.Pass, cat *lockCatalog) {
	for _, file := range pass.Files {
		ast.Inspect(file, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			stAst, ok := ts.Type.(*ast.StructType)
			if !ok || stAst.Fields == nil {
				return true
			}
			stType, ok := pass.TypesInfo.TypeOf(stAst).(*types.Struct)
			if !ok {
				return true
			}
			mutexes := structMutexFields(stType)
			for _, field := range stAst.Fields.List {
				muName := parseGuardComment(field.Doc, field.Comment)
				if muName == "" {
					continue
				}
				if !mutexes[muName] {
					pass.Reportf(field.Pos(), "guarded-by annotation names %q, which is not a sync.Mutex or sync.RWMutex field on %s", muName, ts.Name.Name)
					continue
				}
				for _, id := range field.Names {
					if v, ok := pass.TypesInfo.Defs[id].(*types.Var); ok && v != nil {
						cat.fields[v.Origin()] = muName
					}
				}
			}
			return true
		})
	}
}

func collectMethodGuards(pass *analysis.Pass, cat *lockCatalog) {
	for _, file := range pass.Files {
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || fd.Doc == nil || len(fd.Recv.List) == 0 {
				continue
			}
			muName, mode := parseMethodGuardComment(fd.Doc)
			if muName == "" {
				continue
			}
			fnObj, ok := pass.TypesInfo.Defs[fd.Name].(*types.Func)
			if !ok || fnObj == nil {
				continue
			}
			st := underlyingStruct(pass.TypesInfo.TypeOf(fd.Recv.List[0].Type))
			if st == nil || !structMutexFields(st)[muName] {
				pass.Reportf(fd.Pos(), "+checklocks annotation names %q, which is not a sync.Mutex or sync.RWMutex field on receiver", muName)
				continue
			}
			mf := methodLockFact{MuName: muName, Mode: mode}
			cat.methods[fnObj.Origin()] = mf
			if fnObj.Exported() {
				pass.ExportObjectFact(fnObj.Origin(), &mf)
			}
		}
	}
}

func parseGuardComment(groups ...*ast.CommentGroup) string {
	for _, cg := range groups {
		if cg == nil {
			continue
		}
		for _, c := range cg.List {
			if m := guardedByRE.FindStringSubmatch(c.Text); m != nil {
				return m[1]
			}
		}
	}
	return ""
}

func parseMethodGuardComment(cg *ast.CommentGroup) (string, lockMode) {
	if cg == nil {
		return "", lockNone
	}
	for _, c := range cg.List {
		if m := checklocksReadRE.FindStringSubmatch(c.Text); m != nil {
			return m[1], lockRead
		}
		if m := guardedByRE.FindStringSubmatch(c.Text); m != nil {
			return m[1], lockWrite
		}
	}
	return "", lockNone
}

func underlyingStruct(t types.Type) *types.Struct {
	if t == nil {
		return nil
	}
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	st, _ := t.Underlying().(*types.Struct)
	return st
}

func structMutexFields(st *types.Struct) map[string]bool {
	out := map[string]bool{}
	for f := range st.Fields() {
		if isSyncMutexType(f.Type()) {
			out[f.Name()] = true
		}
	}
	return out
}

func isSyncMutexType(t types.Type) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	n, ok := t.(*types.Named)
	if !ok || n.Obj().Pkg() == nil || n.Obj().Pkg().Path() != "sync" {
		return false
	}
	name := n.Obj().Name()
	return name == "Mutex" || name == "RWMutex"
}

// lockKey identifies a specific mutex instance via its base object and optional
// intermediate struct-field path, e.g. (f, "", "mu") for f.mu or
// (s, "runtime", "mu") for s.runtime.mu.
type lockKey struct {
	root   types.Object
	prefix string
	muName string
}

type lockState map[lockKey]lockMode

func intersectStates(a, b lockState) lockState {
	out := make(lockState, min(len(a), len(b)))
	for k, ma := range a {
		if mb := b[k]; mb > lockNone {
			out[k] = min(ma, mb)
		}
	}
	return out
}

func verifyNestedFuncLits(pass *analysis.Pass, cat *lockCatalog, cfgs *ctrlflow.CFGs, body *ast.BlockStmt) {
	deferredLits := map[*ast.FuncLit]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		if ds, ok := n.(*ast.DeferStmt); ok {
			if lit, ok := ds.Call.Fun.(*ast.FuncLit); ok {
				deferredLits[lit] = true
			}
		}
		return true
	})
	ast.Inspect(body, func(n ast.Node) bool {
		lit, ok := n.(*ast.FuncLit)
		if !ok {
			return true
		}
		if deferredLits[lit] {
			verifyNestedFuncLits(pass, cat, cfgs, lit.Body)
			return false
		}
		if g := cfgs.FuncLit(lit); g != nil {
			verifyCFGBody(pass, cat, g, lit.Body, lockState{})
		}
		verifyNestedFuncLits(pass, cat, cfgs, lit.Body)
		return false
	})
}

func verifyCFGBody(pass *analysis.Pass, cat *lockCatalog, g *cfg.CFG, body *ast.BlockStmt, entry lockState) {
	if g == nil || len(g.Blocks) == 0 {
		return
	}
	fresh := findFreshLocalAllocs(pass, body)
	writes := findWriteSelectors(body)
	deferredCalls := findDirectDeferredCalls(body)

	preds := make([][]int32, len(g.Blocks))
	for _, b := range g.Blocks {
		if !b.Live {
			continue
		}
		for _, succ := range b.Succs {
			if succ.Live {
				preds[succ.Index] = append(preds[succ.Index], b.Index)
			}
		}
	}

	in := make([]lockState, len(g.Blocks))
	out := make([]lockState, len(g.Blocks))
	visited := make([]bool, len(g.Blocks))

	in[0] = maps.Clone(entry)
	for changed := true; changed; {
		changed = false
		for _, b := range g.Blocks {
			if !b.Live {
				continue
			}
			var curIn lockState
			if b.Index == 0 {
				curIn = maps.Clone(entry)
			} else {
				first := true
				for _, pi := range preds[b.Index] {
					if !visited[pi] {
						continue
					}
					if first {
						curIn = maps.Clone(out[pi])
						first = false
					} else {
						curIn = intersectStates(curIn, out[pi])
					}
				}
				if first {
					continue // no predecessor visited yet
				}
			}
			in[b.Index] = curIn
			nextOut := stepBlock(pass, cat, b, maps.Clone(curIn), fresh, writes, deferredCalls, false)
			if !visited[b.Index] || !maps.Equal(out[b.Index], nextOut) {
				out[b.Index] = nextOut
				visited[b.Index] = true
				changed = true
			}
		}
	}

	for _, b := range g.Blocks {
		if !b.Live || !visited[b.Index] {
			continue
		}
		stepBlock(pass, cat, b, maps.Clone(in[b.Index]), fresh, writes, deferredCalls, true)
	}
}

func stepBlock(
	pass *analysis.Pass,
	cat *lockCatalog,
	b *cfg.Block,
	state lockState,
	fresh map[types.Object]bool,
	writes map[*ast.SelectorExpr]bool,
	deferredCalls map[*ast.CallExpr]bool,
	report bool,
) lockState {
	for _, node := range b.Nodes {
		walkCFGNode(pass, cat, node, state, fresh, writes, deferredCalls, report)
	}
	return state
}

func walkCFGNode(
	pass *analysis.Pass,
	cat *lockCatalog,
	root ast.Node,
	state lockState,
	fresh map[types.Object]bool,
	writes map[*ast.SelectorExpr]bool,
	deferredCalls map[*ast.CallExpr]bool,
	report bool,
) {
	if _, isDefer := root.(*ast.DeferStmt); isDefer {
		return
	}
	ast.Inspect(root, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit, *ast.DeferStmt:
			return false
		case *ast.SelectorExpr:
			if report {
				checkFieldSelector(pass, cat, x, state, fresh, writes[x])
			}
		case *ast.CallExpr:
			walkCFGNode(pass, cat, x.Fun, state, fresh, writes, deferredCalls, report)
			for _, arg := range x.Args {
				walkCFGNode(pass, cat, arg, state, fresh, writes, deferredCalls, report)
			}
			if report {
				checkGuardedMethodCall(pass, cat, x, state, fresh)
			}
			if !deferredCalls[x] {
				applyLockCall(pass, x, state)
			}
			return false
		}
		return true
	})
}

func checkFieldSelector(pass *analysis.Pass, cat *lockCatalog, sel *ast.SelectorExpr, state lockState, fresh map[types.Object]bool, isWrite bool) {
	v, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Var)
	if !ok || !v.IsField() {
		return
	}
	muName, ok := cat.fields[v.Origin()]
	if !ok {
		return
	}
	rootObj, prefix, ok := baseOwnerPath(pass, sel.X)
	if !ok || fresh[rootObj] {
		return
	}
	held := state[lockKey{root: rootObj, prefix: prefix, muName: muName}]
	if isWrite {
		if held < lockWrite {
			if held == lockRead {
				pass.Reportf(sel.Sel.Pos(), "mutating field %s (guarded by %s) requires exclusive Lock, but only RLock is held", sel.Sel.Name, muName)
			} else {
				pass.Reportf(sel.Sel.Pos(), "mutating field %s without holding %s.Lock()", sel.Sel.Name, muName)
			}
		}
		return
	}
	if held < lockRead {
		pass.Reportf(sel.Sel.Pos(), "reading field %s without holding %s", sel.Sel.Name, muName)
	}
}

func checkGuardedMethodCall(pass *analysis.Pass, cat *lockCatalog, call *ast.CallExpr, state lockState, fresh map[types.Object]bool) {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	if !ok {
		return
	}
	mf, ok := cat.lookupMethod(pass, fn.Origin())
	if !ok {
		return
	}
	rootObj, prefix, ok := baseOwnerPath(pass, sel.X)
	if !ok || fresh[rootObj] {
		return
	}
	held := state[lockKey{root: rootObj, prefix: prefix, muName: mf.MuName}]
	if held < mf.Mode {
		if mf.Mode == lockWrite && held == lockRead {
			pass.Reportf(call.Pos(), "calling %s (requires %s.Lock) while only RLock is held", fn.Name(), mf.MuName)
		} else {
			pass.Reportf(call.Pos(), "calling %s without holding %s", fn.Name(), mf.MuName)
		}
	}
}

func applyLockCall(pass *analysis.Pass, call *ast.CallExpr, state lockState) {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok {
		return
	}
	op := sel.Sel.Name
	switch op {
	case "Lock", "RLock", "Unlock", "RUnlock":
	default:
		return
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "sync" {
		return
	}
	muSel, ok := ast.Unparen(sel.X).(*ast.SelectorExpr)
	if !ok {
		return
	}
	muVar, ok := pass.TypesInfo.Uses[muSel.Sel].(*types.Var)
	if !ok || !muVar.IsField() {
		return
	}
	rootObj, prefix, ok := baseOwnerPath(pass, muSel.X)
	if !ok {
		return
	}
	key := lockKey{root: rootObj, prefix: prefix, muName: muVar.Origin().Name()}
	switch op {
	case "Lock":
		state[key] = lockWrite
	case "RLock":
		if state[key] < lockRead {
			state[key] = lockRead
		}
	case "Unlock", "RUnlock":
		delete(state, key)
	}
}

func baseOwnerPath(pass *analysis.Pass, expr ast.Expr) (types.Object, string, bool) {
	var parts []string
	cur := expr
	for {
		cur = ast.Unparen(cur)
		switch x := cur.(type) {
		case *ast.StarExpr:
			cur = x.X
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				cur = x.X
				continue
			}
			return nil, "", false
		case *ast.SelectorExpr:
			if v, ok := pass.TypesInfo.Uses[x.Sel].(*types.Var); ok && v.IsField() {
				parts = append(parts, v.Origin().Name())
				cur = x.X
				continue
			}
			return nil, "", false
		case *ast.Ident:
			obj := pass.TypesInfo.Uses[x]
			if obj == nil {
				return nil, "", false
			}
			for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
				parts[i], parts[j] = parts[j], parts[i]
			}
			return obj, strings.Join(parts, "."), true
		default:
			return nil, "", false
		}
	}
}

// findFreshLocalAllocs returns local variables initialised in this body to a
// newly allocated struct (&T{...} or new(T)) and never captured by a goroutine,
// so constructor setup before returning the new instance does not need to lock.
func findFreshLocalAllocs(pass *analysis.Pass, body *ast.BlockStmt) map[types.Object]bool {
	fresh := map[types.Object]bool{}
	reassigned := map[types.Object]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		if _, isLit := n.(*ast.FuncLit); isLit {
			return false
		}
		as, ok := n.(*ast.AssignStmt)
		if !ok {
			return true
		}
		for i, lhs := range as.Lhs {
			id, ok := lhs.(*ast.Ident)
			if !ok || i >= len(as.Rhs) {
				continue
			}
			var obj types.Object
			if as.Tok == token.DEFINE {
				obj = pass.TypesInfo.Defs[id]
			} else {
				obj = pass.TypesInfo.Uses[id]
				if obj != nil {
					reassigned[obj] = true
				}
			}
			if obj != nil && as.Tok == token.DEFINE && isAllocExpr(pass, as.Rhs[i]) {
				fresh[obj] = true
			}
		}
		return true
	})
	for obj := range reassigned {
		delete(fresh, obj)
	}
	ast.Inspect(body, func(n ast.Node) bool {
		if gs, ok := n.(*ast.GoStmt); ok {
			ast.Inspect(gs, func(m ast.Node) bool {
				if id, ok := m.(*ast.Ident); ok {
					delete(fresh, pass.TypesInfo.Uses[id])
				}
				return true
			})
			return false
		}
		return true
	})
	return fresh
}

func isAllocExpr(pass *analysis.Pass, expr ast.Expr) bool {
	switch x := ast.Unparen(expr).(type) {
	case *ast.UnaryExpr:
		if x.Op == token.AND {
			_, isComp := ast.Unparen(x.X).(*ast.CompositeLit)
			return isComp
		}
	case *ast.CallExpr:
		if id, ok := ast.Unparen(x.Fun).(*ast.Ident); ok {
			if b, ok := pass.TypesInfo.Uses[id].(*types.Builtin); ok && b.Name() == "new" {
				return true
			}
		}
	}
	return false
}

func findDirectDeferredCalls(body *ast.BlockStmt) map[*ast.CallExpr]bool {
	out := map[*ast.CallExpr]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.DeferStmt:
			out[x.Call] = true
			return false
		}
		return true
	})
	return out
}

func findWriteSelectors(body *ast.BlockStmt) map[*ast.SelectorExpr]bool {
	writes := map[*ast.SelectorExpr]bool{}
	markChain := func(e ast.Expr) {
		cur := ast.Unparen(e)
		for {
			switch x := cur.(type) {
			case *ast.SelectorExpr:
				writes[x] = true
				return
			case *ast.IndexExpr:
				cur = ast.Unparen(x.X)
			case *ast.StarExpr:
				cur = ast.Unparen(x.X)
			default:
				return
			}
		}
	}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.AssignStmt:
			for _, lhs := range x.Lhs {
				markChain(lhs)
			}
		case *ast.IncDecStmt:
			markChain(x.X)
		case *ast.UnaryExpr:
			if x.Op == token.AND {
				if sel, ok := ast.Unparen(x.X).(*ast.SelectorExpr); ok {
					writes[sel] = true
				}
			}
		case *ast.CallExpr:
			if id, ok := ast.Unparen(x.Fun).(*ast.Ident); ok && (id.Name == "delete" || id.Name == "clear") && len(x.Args) >= 1 {
				markChain(x.Args[0])
			}
		}
		return true
	})
	return writes
}
