// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"go/ast"
	"go/constant"
	"go/token"
	"go/types"
	"path/filepath"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// DomainSafetyAnalyzer enforces three high-precision Canary runtime and domain
// safety rules:
//  1. Every database/sql Begin or BeginTx transaction must reference Rollback
//     in the enclosing function so error paths cannot leak an open SQLite write
//     transaction.
//  2. Production code never calls context.TODO(), and synchronous code inside a
//     function that already receives a context.Context parameter does not drop
//     that cancellation/deadline to create a fresh context.Background().
//  3. Floating-point arithmetic expressions (+, -, *, /) are never compared
//     directly with == or !=, avoiding IEEE-754 and arm64/amd64 FMA drift.
var DomainSafetyAnalyzer = &analysis.Analyzer{
	Name: "domainsafety",
	Doc:  "enforce SQLite transaction Rollback cleanup, context propagation discipline, and deterministic float comparisons",
	Run:  runDomainSafety,
}

// legacyDroppedContextFiles are existing daemon files that accept a context
// parameter while still calling context.Background() on an internal path;
// tools/daemonshape ([context]) ratchets their exact counts so they only shrink.
var legacyDroppedContextFiles = map[string]bool{
	"internal/daemon/account_authority.go":         true, // coalesced singleflight fetch uses serverCtx with Background fallback
	"internal/daemon/earnings/wsh.go":              true,
	"internal/daemon/flex_fetch.go":                true,
	"internal/daemon/flexstatements/check.go":      true,
	"internal/daemon/gamma_handler.go":             true,
	"internal/daemon/handlers_account.go":          true, // post-latch background Flex trigger
	"internal/daemon/mandatebook/closes.go":        true,
	"internal/daemon/marketevents/store.go":        true,
	"internal/daemon/order_staging.go":             true, // post-send-error durable OrderID record when ctx timed out
	"internal/daemon/regimecore/snapshot_cache.go": true,
	"internal/daemon/riskcapital/report.go":        true,
}

func runDomainSafety(pass *analysis.Pass) (any, error) {
	relPkg, inMod := relModulePath(pass.Pkg.Path())
	if !inMod || strings.HasPrefix(relPkg, "pkg/futu/internal/pb/") {
		return nil, nil
	}
	for _, file := range pass.Files {
		filename, ok := isNonTestProdFile(pass, file)
		if !ok {
			continue
		}
		relFile := relPkg + "/" + filepath.Base(filename)
		checkTodoContext(pass, file)
		checkFloatArithmeticEquality(pass, file)
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			checkSQLTxRollback(pass, fd.Body)
			checkDroppedContext(pass, relPkg, relFile, fd)
		}
	}
	return nil, nil
}

func checkTodoContext(pass *analysis.Pass, file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if isContextFuncCall(pass, call, "TODO") {
			pass.Reportf(call.Pos(), "context.TODO() in production code; propagate the caller's context.Context or bind to the owner's lifecycle context")
		}
		return true
	})
}

func checkDroppedContext(pass *analysis.Pass, relPkg, relFile string, fd *ast.FuncDecl) {
	// Enforce context propagation across daemon handlers/parts, broker seam, and adapters.
	if !hasPkgPrefix(relPkg, "internal/daemon") &&
		!hasPkgPrefix(relPkg, "internal/broker") &&
		!isAdapterPackage(relPkg) {
		return
	}
	if legacyDroppedContextFiles[relFile] {
		return
	}
	// Detached async cleanup/persist methods deliberately outlive a request's cancelled ctx.
	if hasDetachedContextIntent(fd.Name.Name) {
		return
	}
	ctxParams := namedContextParams(pass, fd.Type)
	if len(ctxParams) == 0 {
		return
	}
	walkSyncContextChecks(pass, fd.Body, ctxParams)
}

func hasDetachedContextIntent(name string) bool {
	lower := strings.ToLower(name)
	return strings.Contains(lower, "async") ||
		strings.Contains(lower, "detach") ||
		strings.Contains(lower, "background")
}

func namedContextParams(pass *analysis.Pass, ft *ast.FuncType) []types.Object {
	if ft == nil || ft.Params == nil {
		return nil
	}
	var out []types.Object
	for _, field := range ft.Params.List {
		if !isContextType(pass.TypesInfo.TypeOf(field.Type)) {
			continue
		}
		for _, id := range field.Names {
			if id.Name != "_" && id.Name != "" {
				if obj := pass.TypesInfo.Defs[id]; obj != nil {
					out = append(out, obj)
				}
			}
		}
	}
	return out
}

func walkSyncContextChecks(pass *analysis.Pass, root ast.Node, ctxParams []types.Object) {
	firstName := ctxParams[0].Name()
	ast.Inspect(root, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.GoStmt:
			// Detached background goroutines legitimately outlive a request context.
			return false
		case *ast.FuncLit:
			// If the closure defines its own context parameter, check with that;
			// skip closures stored/spawned asynchronously without one.
			if innerCtx := namedContextParams(pass, x.Type); len(innerCtx) > 0 {
				walkSyncContextChecks(pass, x.Body, innerCtx)
			}
			return false
		case *ast.IfStmt:
			// Allow defensive nil-context fallback: `if ctx == nil { ctx = context.Background() }`.
			if isNilContextGuard(pass, x.Cond, ctxParams) {
				if x.Else != nil {
					walkSyncContextChecks(pass, x.Else, ctxParams)
				}
				return false
			}
		case *ast.CallExpr:
			if isContextFuncCall(pass, x, "Background") {
				pass.Reportf(x.Pos(), "calls context.Background() while %s context.Context is already in scope; propagate %s instead of dropping cancellation", firstName, firstName)
			}
		}
		return true
	})
}

func isNilContextGuard(pass *analysis.Pass, cond ast.Expr, ctxParams []types.Object) bool {
	bin, ok := ast.Unparen(cond).(*ast.BinaryExpr)
	if !ok || bin.Op != token.EQL {
		return false
	}
	isParam := func(e ast.Expr) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		if !ok {
			return false
		}
		used := pass.TypesInfo.Uses[id]
		for _, p := range ctxParams {
			if used == p {
				return true
			}
		}
		return false
	}
	isNil := func(e ast.Expr) bool {
		id, ok := ast.Unparen(e).(*ast.Ident)
		if !ok {
			return false
		}
		_, ok = pass.TypesInfo.Uses[id].(*types.Nil)
		return ok
	}
	return (isParam(bin.X) && isNil(bin.Y)) || (isNil(bin.X) && isParam(bin.Y))
}

func isContextType(t types.Type) bool {
	if t == nil {
		return false
	}
	n, ok := types.Unalias(t).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "context" && n.Obj().Name() == "Context"
}

func isContextFuncCall(pass *analysis.Pass, call *ast.CallExpr, name string) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == "context"
}

func checkSQLTxRollback(pass *analysis.Pass, body *ast.BlockStmt) {
	txVars := map[types.Object]token.Pos{}
	rolledBack := map[types.Object]bool{}

	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			if len(x.Rhs) != 1 || len(x.Lhs) == 0 {
				return true
			}
			call, ok := ast.Unparen(x.Rhs[0]).(*ast.CallExpr)
			if !ok || !isSQLBeginCall(pass, call) {
				return true
			}
			id, ok := x.Lhs[0].(*ast.Ident)
			if !ok || id.Name == "_" {
				pass.Reportf(call.Pos(), "sql.DB transaction started without assigning *sql.Tx for Rollback cleanup")
				return true
			}
			var obj types.Object
			if x.Tok == token.DEFINE {
				obj = pass.TypesInfo.Defs[id]
			} else {
				obj = pass.TypesInfo.Uses[id]
			}
			if obj != nil {
				txVars[obj] = call.Pos()
			}
		case *ast.SelectorExpr:
			if x.Sel.Name != "Rollback" {
				return true
			}
			fn, ok := pass.TypesInfo.Uses[x.Sel].(*types.Func)
			if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "database/sql" {
				return true
			}
			if id, ok := ast.Unparen(x.X).(*ast.Ident); ok {
				if obj := pass.TypesInfo.Uses[id]; obj != nil {
					rolledBack[obj] = true
				}
			}
		}
		return true
	})

	for obj, pos := range txVars {
		if !rolledBack[obj] {
			pass.Reportf(pos, "SQL transaction %s has no %s.Rollback() cleanup path (add `defer %s.Rollback()` after checking BeginTx error)", obj.Name(), obj.Name(), obj.Name())
		}
	}
}

func isSQLBeginCall(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Begin" && sel.Sel.Name != "BeginTx") {
		return false
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "database/sql" {
		return false
	}
	sig := fn.Type().(*types.Signature)
	if sig.Results().Len() == 0 {
		return false
	}
	ptr, ok := types.Unalias(sig.Results().At(0).Type()).(*types.Pointer)
	if !ok {
		return false
	}
	n, ok := types.Unalias(ptr.Elem()).(*types.Named)
	return ok && n.Obj().Pkg() != nil && n.Obj().Pkg().Path() == "database/sql" && n.Obj().Name() == "Tx"
}

func checkFloatArithmeticEquality(pass *analysis.Pass, file *ast.File) {
	ast.Inspect(file, func(n ast.Node) bool {
		bin, ok := n.(*ast.BinaryExpr)
		if !ok || (bin.Op != token.EQL && bin.Op != token.NEQ) {
			return true
		}
		tv, ok := pass.TypesInfo.Types[bin.X]
		if !ok || !isFloatBasic(tv.Type) {
			return true
		}
		if isRuntimeFloatArithmetic(pass, bin.X) || isRuntimeFloatArithmetic(pass, bin.Y) {
			pass.Reportf(bin.OpPos, "exact %s comparison on floating-point arithmetic is non-deterministic across arm64/amd64 (FMA/IEEE-754); round to integer cents or compare against an epsilon", bin.Op)
		}
		return true
	})
}

func isFloatBasic(t types.Type) bool {
	if t == nil {
		return false
	}
	b, ok := t.Underlying().(*types.Basic)
	return ok && (b.Info()&types.IsFloat) != 0
}

func isRuntimeFloatArithmetic(pass *analysis.Pass, expr ast.Expr) bool {
	e := ast.Unparen(expr)
	if tv, ok := pass.TypesInfo.Types[e]; ok && tv.Value != nil && tv.Value.Kind() != constant.Unknown {
		return false // compile-time constant expression
	}
	bin, ok := e.(*ast.BinaryExpr)
	if !ok {
		return false
	}
	switch bin.Op {
	case token.ADD, token.SUB, token.MUL, token.QUO:
		return true
	}
	return false
}
