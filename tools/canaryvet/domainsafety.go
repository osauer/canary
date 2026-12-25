// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"strings"

	"golang.org/x/tools/go/analysis"
)

// DomainSafetyAnalyzer holds production code to the caller's context: it never
// calls context.TODO().
//
// With -domainsafety.transactions it also lists database/sql transactions that
// nothing rolls back. That is a reader's aid and off by default: a vet finding
// fails the build, and this one has too few real cases to show how often it is
// right.
var DomainSafetyAnalyzer = &analysis.Analyzer{
	Name: "domainsafety",
	Doc:  "refuse context.TODO in production code; optionally list SQL transactions without a rollback",
	Run:  runDomainSafety,
}

var listTransactions bool

func init() {
	DomainSafetyAnalyzer.Flags.BoolVar(&listTransactions, "transactions", false, "also list SQL transactions that nothing rolls back")
}

func runDomainSafety(pass *analysis.Pass) (any, error) {
	relPkg, inMod := relModulePath(pass.Pkg.Path())
	if !inMod || strings.HasPrefix(relPkg, "pkg/futu/internal/pb/") {
		return nil, nil
	}
	var finishers map[types.Object]map[int]bool
	if listTransactions {
		finishers = txFinishers(pass)
	}
	for _, file := range pass.Files {
		if _, ok := isNonTestProdFile(pass, file); !ok {
			continue
		}
		checkTodoContext(pass, file)
		if !listTransactions {
			continue
		}
		for _, decl := range file.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Body != nil {
				checkSQLTxRollback(pass, fd.Body, finishers)
			}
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

func isContextFuncCall(pass *analysis.Pass, call *ast.CallExpr, name string) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != name {
		return false
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == "context"
}

// txFinishers finds the package's own functions that roll back a transaction
// they are given, by the position of that parameter.
func txFinishers(pass *analysis.Pass) map[types.Object]map[int]bool {
	out := map[types.Object]map[int]bool{}
	for _, file := range pass.Files {
		for _, decl := range file.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			at, i := map[types.Object]int{}, 0
			for _, field := range fd.Type.Params.List {
				for _, name := range field.Names {
					at[pass.TypesInfo.Defs[name]] = i
					i++
				}
				if len(field.Names) == 0 {
					i++
				}
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				if sel, ok := n.(*ast.SelectorExpr); ok {
					if obj := rolledBackBy(pass, sel); obj != nil {
						if i, ok := at[obj]; ok {
							fn := pass.TypesInfo.Defs[fd.Name]
							if out[fn] == nil {
								out[fn] = map[int]bool{}
							}
							out[fn][i] = true
						}
					}
				}
				return true
			})
		}
	}
	return out
}

// rolledBackBy is the variable whose sql Rollback the selector names, or nil.
func rolledBackBy(pass *analysis.Pass, sel *ast.SelectorExpr) types.Object {
	if sel.Sel.Name != "Rollback" {
		return nil
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "database/sql" {
		return nil
	}
	return usedVar(pass, sel.X)
}

func usedVar(pass *analysis.Pass, e ast.Expr) types.Object {
	if id, ok := ast.Unparen(e).(*ast.Ident); ok {
		return pass.TypesInfo.Uses[id]
	}
	return nil
}

// checkSQLTxRollback lists the transactions a function starts and neither
// rolls back nor hands on. Returning one, storing it, or passing it to a
// function that rolls it back leaves the end to someone else.
func checkSQLTxRollback(pass *analysis.Pass, body *ast.BlockStmt, finishers map[types.Object]map[int]bool) {
	started := map[types.Object]token.Pos{}
	ended := map[types.Object]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.AssignStmt:
			for _, rhs := range x.Rhs {
				ended[usedVar(pass, rhs)] = true
			}
			if len(x.Rhs) != 1 {
				return true
			}
			call, ok := ast.Unparen(x.Rhs[0]).(*ast.CallExpr)
			if !ok || !isSQLBeginCall(pass, call) {
				return true
			}
			id, ok := x.Lhs[0].(*ast.Ident)
			if !ok {
				return true // stored in a field: its owner ends it
			}
			if id.Name == "_" {
				pass.Reportf(call.Pos(), "SQL transaction started and thrown away; nothing can end it")
				return true
			}
			if obj := pass.TypesInfo.ObjectOf(id); obj != nil {
				started[obj] = call.Pos()
			}
		case *ast.SelectorExpr:
			ended[rolledBackBy(pass, x)] = true
		case *ast.ReturnStmt:
			for _, r := range x.Results {
				ended[usedVar(pass, r)] = true
			}
		case *ast.CompositeLit:
			for _, e := range x.Elts {
				if kv, ok := e.(*ast.KeyValueExpr); ok {
					e = kv.Value
				}
				ended[usedVar(pass, e)] = true
			}
		case *ast.CallExpr:
			var callee types.Object
			switch f := ast.Unparen(x.Fun).(type) {
			case *ast.Ident:
				callee = pass.TypesInfo.Uses[f]
			case *ast.SelectorExpr:
				callee = pass.TypesInfo.Uses[f.Sel]
			}
			for i, arg := range x.Args {
				if finishers[callee][i] {
					ended[usedVar(pass, arg)] = true
				}
			}
		}
		return true
	})
	for obj, pos := range started {
		if !ended[obj] {
			pass.Reportf(pos, "SQL transaction %s is never rolled back; add `defer %s.Rollback()` after checking the error", obj.Name(), obj.Name())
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
