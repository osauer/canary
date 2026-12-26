// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"go/ast"
	"go/token"
	"go/types"
	"slices"
	"strings"

	"github.com/osauer/vetrules"
	"golang.org/x/tools/go/analysis"
)

var rpcSenderMethods = map[string]bool{
	"Call":           true,
	"call":           true,
	"callPrivate":    true,
	"callCashPolicy": true,
	"callTimed":      true,
}

// TypedRPCSendsAnalyzer enforces typed RPC client dispatch via rpc.Call and
// api.<Method> declarations outside the daemon, RPC transport and dial layers.
var TypedRPCSendsAnalyzer = &analysis.Analyzer{
	Name: "typedrpc",
	Doc:  "require rpc.Call with typed api declarations instead of raw method strings",
	Run:  runTypedRPCSends,
}

func runTypedRPCSends(pass *analysis.Pass) (any, error) {
	relPkg, ok := canaryConfig.Rel(pass.Pkg.Path())
	if !ok {
		return nil, nil
	}
	for _, skip := range []string{"internal/daemon", "internal/rpc", "internal/dial", "pkg/canarytest"} {
		if relPkg == skip || strings.HasPrefix(relPkg, skip+"/") {
			return nil, nil
		}
	}
	for _, file := range vetrules.ProdFiles(pass) {
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			isSender := funcTakesMethodString(fn)
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) < 3 {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !rpcSenderMethods[sel.Sel.Name] {
					return true
				}
				if fnObj, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func); ok && fnObj.Pkg() != nil && fnObj.Type().(*types.Signature).Recv() == nil {
					if targetPkg, inMod := canaryConfig.Rel(fnObj.Pkg().Path()); inMod && targetPkg == "internal/rpc" && fnObj.Name() == "Call" {
						return true
					}
				}
				switch arg := call.Args[1].(type) {
				case *ast.SelectorExpr:
					if x, ok := arg.X.(*ast.Ident); ok && x.Name == "rpc" && strings.HasPrefix(arg.Sel.Name, "Method") {
						pass.Reportf(call.Pos(), "sends rpc.%s directly; use rpc.Call with api.%s so request/result types are checked", arg.Sel.Name, strings.TrimPrefix(arg.Sel.Name, "Method"))
					}
				case *ast.BasicLit:
					if arg.Kind == token.STRING {
						pass.Reportf(call.Pos(), "sends RPC method %s by raw string; use rpc.Call with its api declaration", arg.Value)
					}
				case *ast.Ident:
					if !isSender {
						pass.Reportf(call.Pos(), "sends RPC method chosen dynamically in %s; use rpc.Call with its api declaration", arg.Name)
					}
				}
				return true
			})
		}
	}
	return nil, nil
}

func funcTakesMethodString(fn *ast.FuncDecl) bool {
	if fn.Type.Params == nil {
		return false
	}
	for _, field := range fn.Type.Params.List {
		if id, ok := field.Type.(*ast.Ident); ok && id.Name == "string" {
			if slices.ContainsFunc(field.Names, func(n *ast.Ident) bool { return n.Name == "method" }) {
				return true
			}
		}
	}
	return false
}
