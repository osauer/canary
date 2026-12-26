// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"maps"
	"regexp"
	"slices"
	"strings"

	"golang.org/x/tools/go/analysis"
	"golang.org/x/tools/go/analysis/passes/ctrlflow"
	"golang.org/x/tools/go/cfg"
)

// CheckLocksAnalyzer verifies mutex and RWMutex ownership using control-flow-graph
// (CFG) forward must-hold dataflow, combining three mechanisms so coding agents
// cannot skip lock verification simply by omitting comments:
//
//  1. Structural grouping (`mu struct { sync.Mutex; ... }`): sibling fields
//     inside an embedded-mutex inner struct automatically require holding `mu`.
//  2. Automatic write-set & `*Locked` inference (in daemon subpackages, plus any
//     struct opting in via `+checklocks:`): on a single-mutex struct, fields
//     mutated after fresh construction are automatically guarded by that mutex
//     (leaving setup-only immutable fields untouched), and `*Locked` helper
//     methods automatically require callers to hold the mutex.
//  3. Multi-mutex disambiguation: on a struct with 2+ mutexes in a daemon
//     subpackage, post-construction mutated fields must declare their owning
//     mutex via `// +checklocks:<mu>` (or `// +checklocks:ignore`).
var CheckLocksAnalyzer = &analysis.Analyzer{
	Name:      "checklocks",
	Doc:       "verify CFG-based mutex and RWMutex ownership via automatic write-set inference, structural lock grouping, and +checklocks directives",
	Requires:  []*analysis.Analyzer{ctrlflow.Analyzer},
	FactTypes: []analysis.Fact{(*methodLockFact)(nil), (*syncCallbackParamsFact)(nil)},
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

type syncCallbackParamsFact struct {
	Mask uint64
}

func (*syncCallbackParamsFact) AFact()         {}
func (*syncCallbackParamsFact) String() string { return "synccallbacks" }

type fieldGuard struct {
	muName   string
	embedded bool // true when guarded by enclosing embedded-mutex field (`x.mu.field`)
}

type structInfo struct {
	typeName   string
	stType     *types.Struct
	stAst      *ast.StructType
	mutexNames []string
	fields     map[*types.Var]token.Pos
	ignored    map[*types.Var]bool
	explicit   map[*types.Var]string
}

type lockCatalog struct {
	fields        map[*types.Var]fieldGuard
	methods       map[*types.Func]methodLockFact
	syncCallbacks map[*types.Func]uint64
}

var (
	checklocksWriteRE  = regexp.MustCompile(`\+checklocks:([A-Za-z_][A-Za-z0-9_]*)`)
	checklocksReadRE   = regexp.MustCompile(`\+checklocksread:([A-Za-z_][A-Za-z0-9_]*)`)
	checklocksIgnoreRE = regexp.MustCompile(`\+checklocks:ignore\b`)
)

func runCheckLocks(pass *analysis.Pass) (any, error) {
	relPkg, inMod := relModulePath(pass.Pkg.Path())
	if inMod && strings.HasPrefix(relPkg, "pkg/futu/internal/pb/") {
		return nil, nil
	}
	autoInferPkg := inMod && strings.HasPrefix(relPkg, "internal/daemon/")

	cat := &lockCatalog{
		fields:        map[*types.Var]fieldGuard{},
		methods:       map[*types.Func]methodLockFact{},
		syncCallbacks: map[*types.Func]uint64{},
	}
	computeSyncCallbackFacts(pass, cat)

	structs := collectStructsAndExplicitGuards(pass, relPkg, autoInferPkg, cat)
	if autoInferPkg && len(structs) > 0 {
		inferMutableFieldsAndLockedMethods(pass, relPkg, structs, cat)
	}
	collectExplicitMethodGuards(pass, cat)

	cfgs := pass.ResultOf[ctrlflow.Analyzer].(*ctrlflow.CFGs)
	for _, file := range pass.Files {
		if _, ok := isNonTestProdFile(pass, file); !ok {
			continue
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil || strings.HasSuffix(fd.Name.Name, "ForTest") {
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
			verifyCFGBody(pass, cat, cfgs, cfgs.FuncDecl(fd), fd.Body, entry)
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

func collectStructsAndExplicitGuards(
	pass *analysis.Pass,
	relPkg string,
	autoInferPkg bool,
	cat *lockCatalog,
) map[*types.TypeName]*structInfo {
	infos := map[*types.TypeName]*structInfo{}
	for _, file := range pass.Files {
		if _, ok := isNonTestProdFile(pass, file); !ok {
			continue
		}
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

			// 1. Check structural inner-struct lock grouping:
			//    `mu struct { sync.Mutex; rates map[string]float64 }`
			collectEmbeddedMutexSubstructs(stType, cat)

			mutexMap := structMutexFields(stType)
			var mutexNames []string
			for m := range mutexMap {
				mutexNames = append(mutexNames, m)
			}
			slices.Sort(mutexNames)

			tn, _ := pass.TypesInfo.Defs[ts.Name].(*types.TypeName)
			var info *structInfo
			if autoInferPkg && tn != nil && len(mutexNames) > 0 {
				info = &structInfo{
					typeName:   ts.Name.Name,
					stType:     stType,
					stAst:      stAst,
					mutexNames: mutexNames,
					fields:     map[*types.Var]token.Pos{},
					ignored:    map[*types.Var]bool{},
					explicit:   map[*types.Var]string{},
				}
				infos[tn] = info
			}

			for _, field := range stAst.Fields.List {
				ignored := hasIgnoreComment(field.Doc, field.Comment)
				muName := parseGuardComment(field.Doc, field.Comment)
				if muName == "ignore" {
					ignored = true
					muName = ""
				}
				if muName != "" && !mutexMap[muName] {
					pass.Reportf(field.Pos(), "+checklocks annotation names %q, which is not a sync.Mutex or sync.RWMutex field on %s", muName, ts.Name.Name)
					continue
				}
				for _, id := range field.Names {
					v, ok := pass.TypesInfo.Defs[id].(*types.Var)
					if !ok || v == nil {
						continue
					}
					orig := v.Origin()
					if info != nil {
						info.fields[orig] = id.Pos()
						if ignored {
							info.ignored[orig] = true
						}
					}
					if muName != "" && !ignored {
						cat.fields[orig] = fieldGuard{muName: muName}
						if info != nil {
							info.explicit[orig] = muName
						}
					}
				}
			}
			return true
		})
	}
	return infos
}

// collectEmbeddedMutexSubstructs registers sibling data fields of any anonymous
// struct field that embeds sync.Mutex or sync.RWMutex (`mu struct { sync.Mutex; data int }`).
func collectEmbeddedMutexSubstructs(outer *types.Struct, cat *lockCatalog) {
	for f := range outer.Fields() {
		sub, ok := types.Unalias(f.Type()).(*types.Struct)
		if !ok {
			continue
		}
		hasEmbeddedMu := false
		for sf := range sub.Fields() {
			if sf.Embedded() && isSyncMutexType(sf.Type()) {
				hasEmbeddedMu = true
				break
			}
		}
		if !hasEmbeddedMu {
			continue
		}
		for sf := range sub.Fields() {
			if sf.Embedded() || isConcurrencySafeFieldType(sf.Type()) {
				continue
			}
			cat.fields[sf.Origin()] = fieldGuard{muName: f.Origin().Name(), embedded: true}
		}
	}
}

func inferMutableFieldsAndLockedMethods(
	pass *analysis.Pass,
	relPkg string,
	structs map[*types.TypeName]*structInfo,
	cat *lockCatalog,
) {
	// Map each field *types.Var to its owning structInfo.
	fieldOwner := map[*types.Var]*structInfo{}
	for _, info := range structs {
		for f := range info.fields {
			if isConcurrencySafeFieldType(f.Type()) {
				continue
			}
			fieldOwner[f] = info
		}
	}

	atomicFields := map[*types.Var]bool{}
	mutatedPostInit := map[*types.Var]bool{}
	writeMutexSets := map[*types.Var][]map[string]bool{}

	// Scan all non-test files in the package for post-construction field writes
	// and sync/atomic operations.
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
			if isConstructorOrTestSeamFunc(fd.Name.Name) {
				continue
			}
			if isStartupWiringMethod(pass, fd, structs) {
				continue
			}
			scanMutationsInBody(pass, cfgs.FuncDecl(fd), fd, fd.Body, fieldOwner, atomicFields, mutatedPostInit, writeMutexSets)
		}
	}

	for f, info := range fieldOwner {
		if info.ignored[f] || atomicFields[f] || info.explicit[f] != "" {
			continue
		}
		if !mutatedPostInit[f] {
			continue // immutable setup/configuration field
		}
		if len(info.mutexNames) == 1 {
			cat.fields[f] = fieldGuard{muName: info.mutexNames[0]}
			continue
		}
		// Intersect the held mutex sets across every write site of f. If
		// strictly one mutex is held across all writes, it is the unambiguous
		// owner; if 0 or >=2 mutexes remain, require an explicit directive.
		sets := writeMutexSets[f]
		if len(sets) > 0 {
			common := maps.Clone(sets[0])
			for _, s := range sets[1:] {
				for k := range common {
					if !s[k] {
						delete(common, k)
					}
				}
			}
			if len(common) == 1 {
				for mu := range common {
					cat.fields[f] = fieldGuard{muName: mu}
				}
				continue
			}
		}
		pass.Reportf(
			info.fields[f],
			"field %s on multi-mutex struct %s (%s) is mutated without an unambiguous lock; declare its owning lock with // +checklocks:<mutex> (or // +checklocks:ignore)",
			f.Name(),
			info.typeName,
			strings.Join(info.mutexNames, ", "),
		)
	}

	// Infer preconditions on unexported methods (and *Locked methods) of
	// mutex-bearing structs that touch guarded state without acquiring that
	// mutex themselves, provided every guarded access in the method (and its
	// transitive same-receiver callees) belongs to one unambiguous mutex.
	calledMethods := findCalledPackageMethods(pass)
	type candMethod struct {
		fn       *types.Func
		fd       *ast.FuncDecl
		info     *structInfo
		isLocked bool
		directMu map[string]lockMode
		callees  []*types.Func
	}
	cands := map[*types.Func]*candMethod{}
	for _, file := range pass.Files {
		if _, ok := isNonTestProdFile(pass, file); !ok {
			continue
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || fd.Body == nil || len(fd.Recv.List) == 0 {
				continue
			}
			if fd.Doc != nil {
				if mu, _ := parseMethodGuardComment(fd.Doc); mu != "" {
					continue
				}
				if hasIgnoreComment(fd.Doc) {
					continue
				}
			}
			tn := receiverTypeName(pass.TypesInfo.TypeOf(fd.Recv.List[0].Type))
			if tn == nil {
				continue
			}
			info := structs[tn]
			if info == nil {
				continue
			}
			fnObj, ok := pass.TypesInfo.Defs[fd.Name].(*types.Func)
			if !ok || fnObj == nil {
				continue
			}
			orig := fnObj.Origin()
			isLockedName := strings.HasSuffix(fd.Name.Name, "Locked")
			if !isLockedName && (orig.Exported() || !calledMethods[orig]) {
				continue
			}
			var recvObj types.Object
			if len(fd.Recv.List[0].Names) > 0 {
				recvObj = pass.TypesInfo.Defs[fd.Recv.List[0].Names[0]]
			}
			directMu, callees := scanReceiverAccessAndCallsMulti(pass, fd, recvObj, cat)
			if isLockedName && len(directMu) == 0 && len(info.mutexNames) == 1 && !bodyTouchesOwnMutex(pass, fd, info.mutexNames[0]) {
				directMu[info.mutexNames[0]] = lockRead
			}
			cands[orig] = &candMethod{
				fn:       orig,
				fd:       fd,
				info:     info,
				isLocked: isLockedName,
				directMu: directMu,
				callees:  callees,
			}
		}
	}

	modes := map[*types.Func]map[string]lockMode{}
	for fn, cm := range cands {
		modes[fn] = maps.Clone(cm.directMu)
	}
	for changed := true; changed; {
		changed = false
		for fn, cm := range cands {
			cur := modes[fn]
			for _, callee := range cm.callees {
				if mf, ok := cat.methods[callee]; ok {
					if !bodyTouchesOwnMutex(pass, cm.fd, mf.MuName) && mf.Mode > cur[mf.MuName] {
						cur[mf.MuName] = mf.Mode
						changed = true
					}
					continue
				}
				for mu, cmode := range modes[callee] {
					if !bodyTouchesOwnMutex(pass, cm.fd, mu) && cmode > cur[mu] {
						cur[mu] = cmode
						changed = true
					}
				}
			}
		}
	}
	for fn, muModes := range modes {
		if len(muModes) != 1 {
			continue // 0 or >=2 distinct mutexes needed: require explicit +checklocks if ambiguous
		}
		for mu, mode := range muModes {
			if mode == lockNone {
				continue
			}
			mf := methodLockFact{MuName: mu, Mode: mode}
			cat.methods[fn] = mf
			if fn.Exported() {
				pass.ExportObjectFact(fn, &mf)
			}
		}
	}
	_ = relPkg
}

func findCalledPackageMethods(pass *analysis.Pass) map[*types.Func]bool {
	called := map[*types.Func]bool{}
	for _, file := range pass.Files {
		if _, ok := isNonTestProdFile(pass, file); !ok {
			continue
		}
		ast.Inspect(file, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func); ok && fn.Pkg() == pass.Pkg {
				called[fn.Origin()] = true
			}
			return true
		})
	}
	return called
}

func bodyTouchesOwnMutex(pass *analysis.Pass, fd *ast.FuncDecl, muName string) bool {
	if len(fd.Recv.List) == 0 || len(fd.Recv.List[0].Names) == 0 {
		return false
	}
	recvObj := pass.TypesInfo.Defs[fd.Recv.List[0].Names[0]]
	if recvObj == nil {
		return false
	}
	touched := false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.GoStmt, *ast.FuncLit:
			return false
		case *ast.CallExpr:
			sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr)
			if !ok {
				return true
			}
			switch sel.Sel.Name {
			case "Lock", "RLock", "Unlock", "RUnlock", "TryLock", "TryRLock":
			default:
				return true
			}
			muSel, ok := ast.Unparen(sel.X).(*ast.SelectorExpr)
			if !ok || muSel.Sel.Name != muName {
				return true
			}
			if id, ok := ast.Unparen(muSel.X).(*ast.Ident); ok && pass.TypesInfo.Uses[id] == recvObj {
				touched = true
				return false
			}
		}
		return true
	})
	return touched
}

func scanReceiverAccessAndCallsMulti(
	pass *analysis.Pass,
	fd *ast.FuncDecl,
	recvObj types.Object,
	cat *lockCatalog,
) (map[string]lockMode, []*types.Func) {
	out := map[string]lockMode{}
	if recvObj == nil || fd.Body == nil {
		return out, nil
	}
	writes := findWriteSelectors(fd.Body)
	var callees []*types.Func
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit, *ast.GoStmt:
			return false
		case *ast.SelectorExpr:
			id, ok := ast.Unparen(x.X).(*ast.Ident)
			if !ok || pass.TypesInfo.Uses[id] != recvObj {
				return true
			}
			if v, ok := pass.TypesInfo.Uses[x.Sel].(*types.Var); ok && v.IsField() {
				if guard, guarded := cat.fields[v.Origin()]; guarded && !bodyTouchesOwnMutex(pass, fd, guard.muName) {
					if writes[x] {
						out[guard.muName] = lockWrite
					} else if out[guard.muName] < lockRead {
						out[guard.muName] = lockRead
					}
				}
			}
		case *ast.CallExpr:
			sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr)
			if !ok {
				return true
			}
			id, ok := ast.Unparen(sel.X).(*ast.Ident)
			if !ok || pass.TypesInfo.Uses[id] != recvObj {
				return true
			}
			if fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func); ok && fn.Pkg() == pass.Pkg {
				callees = append(callees, fn.Origin())
			}
		}
		return true
	})
	return out, callees
}

func scanMutationsInBody(
	pass *analysis.Pass,
	g *cfg.CFG,
	fd *ast.FuncDecl,
	body *ast.BlockStmt,
	fieldOwner map[*types.Var]*structInfo,
	atomicFields map[*types.Var]bool,
	mutated map[*types.Var]bool,
	writeMutexSets map[*types.Var][]map[string]bool,
) {
	fresh := findFreshLocalAllocs(pass, body)
	writes := findWriteSelectors(body)

	atomicAddrSels := map[*ast.SelectorExpr]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) == 0 {
			return true
		}
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok {
			return true
		}
		fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
		if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "sync/atomic" {
			return true
		}
		if u, ok := ast.Unparen(call.Args[0]).(*ast.UnaryExpr); ok && u.Op == token.AND {
			if fsel, ok := ast.Unparen(u.X).(*ast.SelectorExpr); ok {
				atomicAddrSels[fsel] = true
				if v, ok := pass.TypesInfo.Uses[fsel.Sel].(*types.Var); ok && v.IsField() {
					atomicFields[v.Origin()] = true
				}
			}
		}
		return true
	})

	recordWrite := func(sel *ast.SelectorExpr, heldSet map[string]bool) {
		v, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Var)
		if !ok || !v.IsField() {
			return
		}
		orig := v.Origin()
		if fieldOwner[orig] == nil {
			return
		}
		rootObj, _, ok := baseOwnerPath(pass, sel.X)
		if ok && fresh[rootObj] {
			return
		}
		mutated[orig] = true
		writeMutexSets[orig] = append(writeMutexSets[orig], heldSet)
	}

	if g != nil && len(g.Blocks) > 0 {
		deferred := findDirectDeferredCalls(body)
		in := computeBlockEntryLocks(pass, g, lockState{}, deferred)
		for _, b := range g.Blocks {
			if !b.Live || in[b.Index] == nil {
				continue
			}
			st := maps.Clone(in[b.Index])
			for _, node := range b.Nodes {
				if _, isDefer := node.(*ast.DeferStmt); isDefer {
					continue
				}
				ast.Inspect(node, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.FuncLit, *ast.DeferStmt:
						return false
					case *ast.SelectorExpr:
						if writes[x] && !atomicAddrSels[x] {
							heldSet := heldMutexSetForSelector(pass, x, st, fieldOwner)
							if len(heldSet) == 0 && fd != nil && strings.HasSuffix(fd.Name.Name, "Locked") && fd.Doc != nil {
								if mu, _ := parseMethodGuardComment(fd.Doc); mu != "" {
									heldSet = map[string]bool{mu: true}
								}
							}
							recordWrite(x, heldSet)
						}
					case *ast.CallExpr:
						if !deferred[x] {
							applyLockCall(pass, x, st)
						}
					}
					return true
				})
			}
		}
	}

	// Track sync.Once.Do closures so fields written only inside sync.Once.Do are
	// recognized as Once-guarded rather than mutex-guarded.
	onceLits := map[*ast.FuncLit]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return true
		}
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Do" {
			return true
		}
		fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
		if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "sync" {
			return true
		}
		if lit, ok := ast.Unparen(call.Args[0]).(*ast.FuncLit); ok {
			onceLits[lit] = true
		}
		return true
	})

	ast.Inspect(body, func(n ast.Node) bool {
		if lit, ok := n.(*ast.FuncLit); ok {
			if onceLits[lit] {
				return false
			}
			scanMutationsInBody(pass, nil, nil, lit.Body, fieldOwner, atomicFields, mutated, writeMutexSets)
			return false
		}
		if g == nil {
			if sel, ok := n.(*ast.SelectorExpr); ok && writes[sel] && !atomicAddrSels[sel] {
				recordWrite(sel, nil)
			}
		}
		return true
	})
}

func heldMutexSetForSelector(
	pass *analysis.Pass,
	sel *ast.SelectorExpr,
	st lockState,
	fieldOwner map[*types.Var]*structInfo,
) map[string]bool {
	v, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Var)
	if !ok || !v.IsField() {
		return nil
	}
	info := fieldOwner[v.Origin()]
	if info == nil {
		return nil
	}
	rootObj, prefix, ok := baseOwnerPath(pass, sel.X)
	if !ok {
		return nil
	}
	out := map[string]bool{}
	for _, mu := range info.mutexNames {
		if st[lockKey{root: rootObj, prefix: prefix, muName: mu}] == lockWrite {
			out[mu] = true
		}
	}
	return out
}

func isStartupWiringMethod(pass *analysis.Pass, fd *ast.FuncDecl, structs map[*types.TypeName]*structInfo) bool {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return false
	}
	name := fd.Name.Name
	isWiring := strings.HasPrefix(name, "Set") ||
		strings.HasPrefix(name, "set") ||
		strings.HasPrefix(name, "Use") ||
		strings.HasPrefix(name, "use") ||
		strings.HasPrefix(name, "With") ||
		strings.HasPrefix(name, "with")
	if !isWiring {
		return false
	}
	tn := receiverTypeName(pass.TypesInfo.TypeOf(fd.Recv.List[0].Type))
	if tn == nil || structs[tn] == nil {
		return false
	}
	for _, mu := range structs[tn].mutexNames {
		if bodyTouchesOwnMutex(pass, fd, mu) {
			return false
		}
	}
	return true
}

func isConstructorOrTestSeamFunc(name string) bool {
	return strings.HasPrefix(name, "New") ||
		strings.HasPrefix(name, "new") ||
		strings.HasSuffix(name, "ForTest") ||
		name == "init"
}

func receiverTypeName(t types.Type) *types.TypeName {
	if t == nil {
		return nil
	}
	t = types.Unalias(t)
	if p, ok := t.(*types.Pointer); ok {
		t = types.Unalias(p.Elem())
	}
	if n, ok := t.(*types.Named); ok {
		return n.Origin().Obj()
	}
	return nil
}

func isConcurrencySafeFieldType(t types.Type) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if _, isChan := t.Underlying().(*types.Chan); isChan {
		return true
	}
	u := t
	if p, ok := u.(*types.Pointer); ok {
		u = types.Unalias(p.Elem())
	}
	if n, ok := u.(*types.Named); ok && n.Obj().Pkg() != nil {
		pkg := n.Obj().Pkg().Path()
		name := n.Obj().Name()
		if pkg == "sync/atomic" {
			return true
		}
		if pkg == "sync" && (name == "Mutex" || name == "RWMutex" || name == "WaitGroup" || name == "Once" || name == "Cond" || name == "Map" || name == "Pool") {
			return true
		}
	}
	// Sub-struct owning its own mutex or atomic guards itself.
	if st, ok := u.Underlying().(*types.Struct); ok {
		for f := range st.Fields() {
			if isSyncMutexType(f.Type()) {
				return true
			}
		}
	}
	return false
}

func collectExplicitMethodGuards(pass *analysis.Pass, cat *lockCatalog) {
	for _, file := range pass.Files {
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Recv == nil || fd.Doc == nil || len(fd.Recv.List) == 0 {
				continue
			}
			muName, mode := parseMethodGuardComment(fd.Doc)
			if muName == "" || muName == "ignore" {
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

func hasIgnoreComment(groups ...*ast.CommentGroup) bool {
	for _, cg := range groups {
		if cg == nil {
			continue
		}
		for _, c := range cg.List {
			if checklocksIgnoreRE.MatchString(c.Text) {
				return true
			}
		}
	}
	return false
}

func parseGuardComment(groups ...*ast.CommentGroup) string {
	for _, cg := range groups {
		if cg == nil {
			continue
		}
		for _, c := range cg.List {
			if m := checklocksWriteRE.FindStringSubmatch(c.Text); m != nil {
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
		if m := checklocksWriteRE.FindStringSubmatch(c.Text); m != nil {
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
		// Embedded-mutex inner struct `mu struct { sync.Mutex; ... }` is also a mutex field.
		if sub, ok := types.Unalias(f.Type()).(*types.Struct); ok {
			for sf := range sub.Fields() {
				if sf.Embedded() && isSyncMutexType(sf.Type()) {
					out[f.Name()] = true
					break
				}
			}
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

func verifyNestedFuncLits(
	pass *analysis.Pass,
	cat *lockCatalog,
	cfgs *ctrlflow.CFGs,
	body *ast.BlockStmt,
	outerEntry lockState,
	callSiteLocks map[*ast.FuncLit]lockState,
) {
	deferredLits := map[*ast.FuncLit]bool{}
	localSyncLits := findStrictlyLocalSyncClosures(pass, body)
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
			verifyNestedFuncLits(pass, cat, cfgs, lit.Body, lockState{}, nil)
			return false
		}
		litEntry := lockState{}
		if cs, ok := callSiteLocks[lit]; ok {
			litEntry = maps.Clone(cs)
		} else if localSyncLits[lit] {
			litEntry = maps.Clone(outerEntry)
		}
		if g := cfgs.FuncLit(lit); g != nil {
			verifyCFGBody(pass, cat, cfgs, g, lit.Body, litEntry)
		} else {
			verifyNestedFuncLits(pass, cat, cfgs, lit.Body, litEntry, nil)
		}
		return false
	})
}

// isSyncInlineCallbackArg reports whether passing a function literal as argIdx
// of call executes it synchronously before call returns (standard-library
// slices/maps higher-order helpers, or a function/method proven via fixed-point
// analysis to invoke that callback parameter inline without storing, returning,
// or spawning it).
func (c *lockCatalog) isSyncInlineCallbackArg(pass *analysis.Pass, call *ast.CallExpr, argIdx int) bool {
	fn := calleeOriginFunc(pass, call)
	if fn == nil || fn.Pkg() == nil {
		return false
	}
	pkgPath := fn.Pkg().Path()
	if pkgPath == "slices" || pkgPath == "maps" {
		return true
	}
	if argIdx < 0 || argIdx >= 64 {
		return false
	}
	bit := uint64(1) << uint(argIdx)
	if mask, ok := c.syncCallbacks[fn]; ok {
		return (mask & bit) != 0
	}
	var sf syncCallbackParamsFact
	if pass.ImportObjectFact(fn, &sf) {
		return (sf.Mask & bit) != 0
	}
	return false
}

func calleeOriginFunc(pass *analysis.Pass, call *ast.CallExpr) *types.Func {
	var fn *types.Func
	switch f := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		fn, _ = pass.TypesInfo.Uses[f].(*types.Func)
	case *ast.SelectorExpr:
		fn, _ = pass.TypesInfo.Uses[f.Sel].(*types.Func)
	case *ast.IndexExpr:
		if sel, ok := ast.Unparen(f.X).(*ast.SelectorExpr); ok {
			fn, _ = pass.TypesInfo.Uses[sel.Sel].(*types.Func)
		} else if id, ok := ast.Unparen(f.X).(*ast.Ident); ok {
			fn, _ = pass.TypesInfo.Uses[id].(*types.Func)
		}
	case *ast.IndexListExpr:
		if sel, ok := ast.Unparen(f.X).(*ast.SelectorExpr); ok {
			fn, _ = pass.TypesInfo.Uses[sel.Sel].(*types.Func)
		} else if id, ok := ast.Unparen(f.X).(*ast.Ident); ok {
			fn, _ = pass.TypesInfo.Uses[id].(*types.Func)
		}
	}
	if fn == nil {
		return nil
	}
	return fn.Origin()
}

func computeSyncCallbackFacts(pass *analysis.Pass, cat *lockCatalog) {
	type paramSlot struct {
		idx int
		obj types.Object
	}
	type funcCandidate struct {
		fn     *types.Func
		body   *ast.BlockStmt
		params []paramSlot
	}
	var cands []funcCandidate
	for _, file := range pass.Files {
		if _, ok := isNonTestProdFile(pass, file); !ok {
			continue
		}
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Type.Params == nil {
				continue
			}
			fnObj, _ := pass.TypesInfo.Defs[fd.Name].(*types.Func)
			if fnObj == nil {
				continue
			}
			var slots []paramSlot
			idx := 0
			for _, field := range fd.Type.Params.List {
				if len(field.Names) == 0 {
					idx++
					continue
				}
				for _, id := range field.Names {
					if idx < 64 {
						if obj := pass.TypesInfo.Defs[id]; obj != nil {
							if _, isSig := obj.Type().Underlying().(*types.Signature); isSig {
								slots = append(slots, paramSlot{idx: idx, obj: obj})
							}
						}
					}
					idx++
				}
			}
			if len(slots) > 0 {
				cands = append(cands, funcCandidate{fn: fnObj.Origin(), body: fd.Body, params: slots})
			}
		}
	}
	for changed := true; changed; {
		changed = false
		for _, cand := range cands {
			cur := cat.syncCallbacks[cand.fn]
			next := cur
			for _, slot := range cand.params {
				bit := uint64(1) << uint(slot.idx)
				if (next & bit) != 0 {
					continue
				}
				if paramCalledSynchronouslyOnly(pass, cat, cand.body, slot.obj) {
					next |= bit
				}
			}
			if next != cur {
				cat.syncCallbacks[cand.fn] = next
				changed = true
			}
		}
	}
	for fn, mask := range cat.syncCallbacks {
		if mask != 0 && fn.Exported() {
			pass.ExportObjectFact(fn, &syncCallbackParamsFact{Mask: mask})
		}
	}
}

func paramCalledSynchronouslyOnly(pass *analysis.Pass, cat *lockCatalog, body *ast.BlockStmt, paramObj types.Object) bool {
	called := false
	escaped := false
	allowed := map[*ast.Ident]bool{}

	var inspectSync func(node ast.Node)
	markEscapedIfReferenced := func(sub ast.Node) {
		ast.Inspect(sub, func(m ast.Node) bool {
			if id, ok := m.(*ast.Ident); ok && pass.TypesInfo.Uses[id] == paramObj {
				escaped = true
			}
			return !escaped
		})
	}
	isNilIdent := func(e ast.Expr) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		if !ok {
			return false
		}
		_, isNil := pass.TypesInfo.Uses[id].(*types.Nil)
		return isNil
	}

	inspectSync = func(root ast.Node) {
		if root == nil || escaped {
			return
		}
		ast.Inspect(root, func(n ast.Node) bool {
			if escaped || n == nil {
				return false
			}
			switch x := n.(type) {
			case *ast.GoStmt, *ast.DeferStmt, *ast.FuncLit:
				markEscapedIfReferenced(x)
				return false
			case *ast.BinaryExpr:
				if x.Op == token.EQL || x.Op == token.NEQ {
					if id, ok := ast.Unparen(x.X).(*ast.Ident); ok && pass.TypesInfo.Uses[id] == paramObj && isNilIdent(x.Y) {
						allowed[id] = true
						return false
					}
					if id, ok := ast.Unparen(x.Y).(*ast.Ident); ok && pass.TypesInfo.Uses[id] == paramObj && isNilIdent(x.X) {
						allowed[id] = true
						return false
					}
				}
			case *ast.CallExpr:
				if id, ok := ast.Unparen(x.Fun).(*ast.Ident); ok && pass.TypesInfo.Uses[id] == paramObj {
					allowed[id] = true
					called = true
				} else {
					inspectSync(x.Fun)
				}
				for k, arg := range x.Args {
					unp := ast.Unparen(arg)
					if id, ok := unp.(*ast.Ident); ok && pass.TypesInfo.Uses[id] == paramObj {
						if cat.isSyncInlineCallbackArg(pass, x, k) {
							allowed[id] = true
							called = true
						} else {
							escaped = true
						}
						continue
					}
					if lit, ok := unp.(*ast.FuncLit); ok {
						if cat.isSyncInlineCallbackArg(pass, x, k) {
							inspectSync(lit.Body)
						} else {
							markEscapedIfReferenced(lit)
						}
						continue
					}
					inspectSync(arg)
				}
				return false
			case *ast.Ident:
				if pass.TypesInfo.Uses[x] == paramObj && !allowed[x] {
					escaped = true
				}
			}
			return true
		})
	}

	inspectSync(body)
	return called && !escaped
}

func findStrictlyLocalSyncClosures(pass *analysis.Pass, body *ast.BlockStmt) map[*ast.FuncLit]bool {
	varToLit := map[types.Object]*ast.FuncLit{}
	escaped := map[types.Object]bool{}
	for _, stmt := range body.List {
		as, ok := stmt.(*ast.AssignStmt)
		if !ok || as.Tok != token.DEFINE || len(as.Lhs) != 1 || len(as.Rhs) != 1 {
			continue
		}
		id, ok1 := as.Lhs[0].(*ast.Ident)
		lit, ok2 := as.Rhs[0].(*ast.FuncLit)
		if ok1 && ok2 {
			if obj := pass.TypesInfo.Defs[id]; obj != nil {
				varToLit[obj] = lit
			}
		}
	}
	if len(varToLit) == 0 {
		return nil
	}
	allowedCalleeIdents := map[*ast.Ident]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.GoStmt, *ast.DeferStmt:
			ast.Inspect(x, func(m ast.Node) bool {
				if id, ok := m.(*ast.Ident); ok {
					escaped[pass.TypesInfo.Uses[id]] = true
				}
				return true
			})
			return false
		case *ast.CallExpr:
			if id, ok := ast.Unparen(x.Fun).(*ast.Ident); ok && varToLit[pass.TypesInfo.Uses[id]] != nil {
				allowedCalleeIdents[id] = true
			}
		case *ast.Ident:
			if obj := pass.TypesInfo.Uses[x]; varToLit[obj] != nil && !allowedCalleeIdents[x] {
				escaped[obj] = true
			}
		}
		return true
	})
	out := map[*ast.FuncLit]bool{}
	for obj, lit := range varToLit {
		if !escaped[obj] {
			out[lit] = true
		}
	}
	return out
}

func computeBlockEntryLocks(
	pass *analysis.Pass,
	g *cfg.CFG,
	entry lockState,
	deferredCalls map[*ast.CallExpr]bool,
) []lockState {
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
					continue
				}
			}
			in[b.Index] = curIn
			nextOut := maps.Clone(curIn)
			for _, node := range b.Nodes {
				if _, isDefer := node.(*ast.DeferStmt); isDefer {
					continue
				}
				ast.Inspect(node, func(n ast.Node) bool {
					switch x := n.(type) {
					case *ast.FuncLit, *ast.DeferStmt:
						return false
					case *ast.CallExpr:
						if !deferredCalls[x] {
							applyLockCall(pass, x, nextOut)
						}
					}
					return true
				})
			}
			if !visited[b.Index] || !maps.Equal(out[b.Index], nextOut) {
				out[b.Index] = nextOut
				visited[b.Index] = true
				changed = true
			}
		}
	}
	return in
}

func verifyCFGBody(
	pass *analysis.Pass,
	cat *lockCatalog,
	cfgs *ctrlflow.CFGs,
	g *cfg.CFG,
	body *ast.BlockStmt,
	entry lockState,
) {
	if g == nil || len(g.Blocks) == 0 {
		return
	}
	fresh := findFreshLocalAllocs(pass, body)
	writes := findWriteSelectors(body)
	deferredCalls := findDirectDeferredCalls(body)
	in := computeBlockEntryLocks(pass, g, entry, deferredCalls)
	callSiteLocks := map[*ast.FuncLit]lockState{}

	for _, b := range g.Blocks {
		if !b.Live || in[b.Index] == nil {
			continue
		}
		stepBlock(pass, cat, b, maps.Clone(in[b.Index]), fresh, writes, deferredCalls, callSiteLocks, true)
	}
	verifyNestedFuncLits(pass, cat, cfgs, body, entry, callSiteLocks)
}

func stepBlock(
	pass *analysis.Pass,
	cat *lockCatalog,
	b *cfg.Block,
	state lockState,
	fresh map[types.Object]bool,
	writes map[*ast.SelectorExpr]bool,
	deferredCalls map[*ast.CallExpr]bool,
	callSiteLocks map[*ast.FuncLit]lockState,
	report bool,
) lockState {
	for _, node := range b.Nodes {
		walkCFGNode(pass, cat, node, state, fresh, writes, deferredCalls, callSiteLocks, report)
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
	callSiteLocks map[*ast.FuncLit]lockState,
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
			walkCFGNode(pass, cat, x.Fun, state, fresh, writes, deferredCalls, callSiteLocks, report)
			for i, arg := range x.Args {
				if lit, ok := ast.Unparen(arg).(*ast.FuncLit); ok {
					if callSiteLocks != nil && !deferredCalls[x] && cat.isSyncInlineCallbackArg(pass, x, i) {
						callSiteLocks[lit] = maps.Clone(state)
					}
					continue
				}
				walkCFGNode(pass, cat, arg, state, fresh, writes, deferredCalls, callSiteLocks, report)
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
	guard, ok := cat.fields[v.Origin()]
	if !ok {
		return
	}
	targetExpr := sel.X
	if guard.embedded {
		// For `c.mu.rates`, sel.X is `c.mu`; strip `.mu` to reach owner `c`.
		innerSel, ok := ast.Unparen(sel.X).(*ast.SelectorExpr)
		if !ok {
			return
		}
		targetExpr = innerSel.X
	}
	rootObj, prefix, ok := baseOwnerPath(pass, targetExpr)
	if !ok || fresh[rootObj] {
		return
	}
	held := state[lockKey{root: rootObj, prefix: prefix, muName: guard.muName}]
	if isWrite {
		if held < lockWrite {
			if held == lockRead {
				pass.Reportf(sel.Sel.Pos(), "mutating field %s (guarded by %s) requires exclusive Lock, but only RLock is held", sel.Sel.Name, guard.muName)
			} else {
				pass.Reportf(sel.Sel.Pos(), "mutating field %s without holding %s.Lock()", sel.Sel.Name, guard.muName)
			}
		}
		return
	}
	if held < lockRead {
		pass.Reportf(sel.Sel.Pos(), "reading field %s without holding %s", sel.Sel.Name, guard.muName)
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
			if fn, ok := pass.TypesInfo.Uses[id].(*types.Func); ok && fn.Pkg() == pass.Pkg && strings.HasPrefix(fn.Name(), "New") {
				if sig, ok := fn.Type().(*types.Signature); ok && sig.Recv() == nil {
					return true
				}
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
