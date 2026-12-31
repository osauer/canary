// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	_ "embed"
	"go/ast"
	"go/token"
	"go/types"
	"path/filepath"
	"strconv"
	"strings"

	"golang.org/x/tools/go/analysis"
)

//go:embed test_sleep_debt.txt
var testSleepDebtRaw string

var testSleepCaps = parseTestSleepDebt(testSleepDebtRaw)

func parseTestSleepDebt(raw string) map[string]int {
	out := map[string]int{}
	for line := range strings.SplitSeq(raw, "\n") {
		line, _, _ = strings.Cut(line, "#")
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		file, countStr, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		n, err := strconv.Atoi(strings.TrimSpace(countStr))
		if err != nil || n < 0 {
			continue
		}
		out[strings.TrimSpace(file)] = n
	}
	return out
}

// TestQualityAnalyzer enforces compile-time nogo-style test quality guardrails:
//   - rejects hollow Test* functions with no failure/assertion paths
//   - rejects unconditional t.Skip / t.Skipf / t.SkipNow calls
//   - ratchets real wall-clock time.Sleep calls outside testing/synctest
//   - rejects //nolint, //lint:ignore, and //go:build ignore escapes in tests
var TestQualityAnalyzer = &analysis.Analyzer{
	Name: "testquality",
	Doc:  "enforce test quality invariants (no hollow tests, no unconditional skips, wall-clock sleep ratchet, no lint escapes)",
	Run:  runTestQuality,
}

func runTestQuality(pass *analysis.Pass) (any, error) {
	relPkg, ok := canaryConfig.Rel(pass.Pkg.Path())
	if !ok {
		return nil, nil
	}
	// Strip _test suffix for external test packages (package foo_test).
	relPkg = strings.TrimSuffix(relPkg, "_test")
	for _, skip := range canaryConfig.SkipDirs {
		if relPkg == skip || strings.HasPrefix(relPkg, skip+"/") {
			return nil, nil
		}
	}

	var testFiles []*ast.File
	pkgFuncs := map[types.Object]*ast.FuncDecl{}
	for _, f := range pass.Files {
		name := filepath.Base(pass.Fset.File(f.Pos()).Name())
		if !strings.HasSuffix(name, "_test.go") {
			continue
		}
		testFiles = append(testFiles, f)
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Body != nil {
				if obj := pass.TypesInfo.Defs[fd.Name]; obj != nil {
					pkgFuncs[obj] = fd
				}
			}
		}
	}
	if len(testFiles) == 0 {
		return nil, nil
	}

	hasAssertionMemo := map[types.Object]bool{}
	for _, f := range testFiles {
		baseName := filepath.Base(pass.Fset.File(f.Pos()).Name())
		relFile := relPkg + "/" + baseName
		if relPkg == "." || relPkg == "" {
			relFile = baseName
		}

		checkLintEscapes(pass, f)

		var sleepPositions []token.Pos
		collectWallClockSleeps(pass, f, false, &sleepPositions)
		capCount := testSleepCaps[relFile]
		if len(sleepPositions) > capCount {
			pass.Reportf(sleepPositions[capCount], "wall-clock time.Sleep in %s (%d calls) exceeds ratchet cap %d; use testing/synctest or synchronization instead", relFile, len(sleepPositions), capCount)
		}

		for _, decl := range f.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil || fd.Recv != nil {
				continue
			}
			checkUnconditionalSkips(pass, fd.Body, false)
			if isTopLevelTestFunc(pass, fd) {
				visiting := map[types.Object]bool{}
				if !bodyHasAssertion(pass, fd.Body, pkgFuncs, hasAssertionMemo, visiting) {
					pass.Reportf(fd.Name.Pos(), "%s has no assertions or failure paths; assert a concrete invariant or delete the hollow test", fd.Name.Name)
				}
			}
		}
	}
	return nil, nil
}

func checkLintEscapes(pass *analysis.Pass, f *ast.File) {
	for _, cg := range f.Comments {
		for _, c := range cg.List {
			text := strings.TrimSpace(strings.TrimPrefix(c.Text, "//"))
			fields := strings.Fields(text)
			if len(fields) == 0 {
				continue
			}
			switch {
			case strings.HasPrefix(fields[0], "nolint"):
				pass.Reportf(c.Pos(), "test disables checks via %q; fix the underlying issue instead of silencing the gate", fields[0])
			case strings.HasPrefix(text, "go:build ignore") || strings.HasPrefix(text, "+build ignore"):
				pass.Reportf(c.Pos(), "test disables compilation via %q; remove dead tests instead of hiding them", fields[0])
			case fields[0] == "lint:ignore":
				// Staticcheck's documented suppression requires a specific rule code + non-empty reason.
				if len(fields) < 3 {
					pass.Reportf(c.Pos(), "bare %q without rule code and reason; fix the issue or justify the specific rule", fields[0])
				}
			}
		}
	}
}

func isTopLevelTestFunc(pass *analysis.Pass, fd *ast.FuncDecl) bool {
	if !strings.HasPrefix(fd.Name.Name, "Test") || fd.Name.Name == "TestMain" {
		return false
	}
	if fd.Type.Params == nil || len(fd.Type.Params.List) != 1 {
		return false
	}
	t := pass.TypesInfo.TypeOf(fd.Type.Params.List[0].Type)
	return isTestingT(t)
}

func isTestingT(t types.Type) bool {
	if t == nil {
		return false
	}
	ptr, ok := t.(*types.Pointer)
	if ok {
		t = ptr.Elem()
	}
	named, ok := t.(*types.Named)
	if !ok || named.Obj() == nil || named.Obj().Pkg() == nil {
		return false
	}
	if named.Obj().Pkg().Path() != "testing" {
		return false
	}
	n := named.Obj().Name()
	return n == "T" || n == "TB" || n == "F"
}

func isTestingTBOrT(t types.Type) bool {
	if isTestingT(t) {
		return true
	}
	if t == nil {
		return false
	}
	if named, ok := t.(*types.Named); ok && named.Obj() != nil && named.Obj().Pkg() != nil {
		return named.Obj().Pkg().Path() == "testing" && named.Obj().Name() == "TB"
	}
	return false
}

var testingFailureMethods = map[string]bool{
	"Error":   true,
	"Errorf":  true,
	"Fatal":   true,
	"Fatalf":  true,
	"Fail":    true,
	"FailNow": true,
	"Skip":    true,
	"Skipf":   true,
	"SkipNow": true,
}

var testingSkipMethods = map[string]bool{
	"Skip":    true,
	"Skipf":   true,
	"SkipNow": true,
}

func checkUnconditionalSkips(pass *analysis.Pass, node ast.Node, guarded bool) {
	if node == nil {
		return
	}
	switch x := node.(type) {
	case *ast.IfStmt:
		condGuarded := guarded || !isConstantTrue(x.Cond)
		checkUnconditionalSkips(pass, x.Init, guarded)
		checkUnconditionalSkips(pass, x.Body, condGuarded)
		checkUnconditionalSkips(pass, x.Else, guarded || isConstantFalse(x.Cond))
	case *ast.SwitchStmt:
		checkUnconditionalSkips(pass, x.Init, guarded)
		checkUnconditionalSkips(pass, x.Body, true)
	case *ast.TypeSwitchStmt:
		checkUnconditionalSkips(pass, x.Init, guarded)
		checkUnconditionalSkips(pass, x.Body, true)
	case *ast.SelectStmt:
		checkUnconditionalSkips(pass, x.Body, true)
	case *ast.CallExpr:
		if sel, ok := ast.Unparen(x.Fun).(*ast.SelectorExpr); ok && testingSkipMethods[sel.Sel.Name] {
			if isTestingTBOrT(pass.TypesInfo.TypeOf(sel.X)) && !guarded {
				pass.Reportf(x.Pos(), "unconditional %s disables this test; guard skips on an explicit environment/capability check or remove the dead test", sel.Sel.Name)
			}
		}
		// Inspect subtests (t.Run("...", func(t *testing.T) { ... })) with fresh unguarded state.
		for _, arg := range x.Args {
			if fl, ok := arg.(*ast.FuncLit); ok {
				checkUnconditionalSkips(pass, fl.Body, false)
			} else {
				checkUnconditionalSkips(pass, arg, guarded)
			}
		}
	case *ast.BlockStmt:
		for _, stmt := range x.List {
			checkUnconditionalSkips(pass, stmt, guarded)
		}
	case *ast.ForStmt:
		checkUnconditionalSkips(pass, x.Body, guarded)
	case *ast.RangeStmt:
		checkUnconditionalSkips(pass, x.Body, guarded)
	case *ast.CaseClause:
		for _, stmt := range x.Body {
			checkUnconditionalSkips(pass, stmt, guarded)
		}
	case *ast.CommClause:
		for _, stmt := range x.Body {
			checkUnconditionalSkips(pass, stmt, guarded)
		}
	case *ast.ExprStmt:
		checkUnconditionalSkips(pass, x.X, guarded)
	case *ast.DeferStmt:
		checkUnconditionalSkips(pass, x.Call, guarded)
	case *ast.GoStmt:
		checkUnconditionalSkips(pass, x.Call, guarded)
	}
}

func isConstantTrue(e ast.Expr) bool {
	if e == nil {
		return false
	}
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		return x.Name == "true"
	case *ast.UnaryExpr:
		return x.Op == token.NOT && isConstantFalse(x.X)
	}
	return false
}

func isConstantFalse(e ast.Expr) bool {
	if e == nil {
		return false
	}
	switch x := ast.Unparen(e).(type) {
	case *ast.Ident:
		return x.Name == "false"
	case *ast.UnaryExpr:
		return x.Op == token.NOT && isConstantTrue(x.X)
	}
	return false
}

func collectWallClockSleeps(pass *analysis.Pass, node ast.Node, inSynctest bool, out *[]token.Pos) {
	if node == nil {
		return
	}
	ast.Inspect(node, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if isSynctestCall(pass, call) {
			return false // sleeps inside synctest.Test / synctest.Run are virtualized
		}
		if !inSynctest && isTimeSleepCall(pass, call) {
			*out = append(*out, call.Pos())
		}
		return true
	})
}

func isSynctestCall(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || (sel.Sel.Name != "Test" && sel.Sel.Name != "Run") {
		return false
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == "testing/synctest"
}

func isTimeSleepCall(pass *analysis.Pass, call *ast.CallExpr) bool {
	sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "Sleep" {
		return false
	}
	fn, ok := pass.TypesInfo.Uses[sel.Sel].(*types.Func)
	return ok && fn.Pkg() != nil && fn.Pkg().Path() == "time"
}

func bodyHasAssertion(pass *analysis.Pass, node ast.Node, pkgFuncs map[types.Object]*ast.FuncDecl, memo, visiting map[types.Object]bool) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if found {
			return false
		}
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && id.Name == "panic" {
			if _, isBuiltin := pass.TypesInfo.Uses[id].(*types.Builtin); isBuiltin {
				found = true
				return false
			}
		}
		if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok {
			if testingFailureMethods[sel.Sel.Name] && isTestingTBOrT(pass.TypesInfo.TypeOf(sel.X)) {
				found = true
				return false
			}
		}
		// Resolve callee: either a same-package helper we can walk, or an external
		// helper receiving *testing.T / testing.TB (e.g. analysistest.Run, testutil.*).
		var callee types.Object
		switch f := ast.Unparen(call.Fun).(type) {
		case *ast.Ident:
			callee = pass.TypesInfo.Uses[f]
		case *ast.SelectorExpr:
			callee = pass.TypesInfo.Uses[f.Sel]
		}
		if callee != nil {
			if fd, ok := pkgFuncs[callee]; ok {
				if val, done := memo[callee]; done {
					if val {
						found = true
						return false
					}
				} else if !visiting[callee] {
					visiting[callee] = true
					res := bodyHasAssertion(pass, fd.Body, pkgFuncs, memo, visiting)
					delete(visiting, callee)
					memo[callee] = res
					if res {
						found = true
						return false
					}
				}
			} else if fn, ok := callee.(*types.Func); ok && fn.Pkg() != nil && fn.Pkg().Path() != pass.Pkg.Path() {
				// Imported test helper accepting *testing.T / testing.TB (e.g. analysistest.Run, quick.Check).
				for _, arg := range call.Args {
					if isTestingTBOrT(pass.TypesInfo.TypeOf(arg)) {
						found = true
						return false
					}
				}
			}
		}
		// A local func value (closure variable) called with *testing.T / testing.TB
		// that is defined in this function body is already inspected by ast.Inspect.
		// Handle function-typed parameters / struct fields passed *testing.T as delegating checks.
		if callee == nil || pkgFuncs[callee] == nil {
			if _, isSel := ast.Unparen(call.Fun).(*ast.SelectorExpr); isSel {
				if sig, ok := pass.TypesInfo.TypeOf(call.Fun).(*types.Signature); ok && sig != nil {
					for _, arg := range call.Args {
						if isTestingTBOrT(pass.TypesInfo.TypeOf(arg)) {
							// Exclude t.Run / t.Cleanup / t.Setenv / t.TempDir / t.Log* etc. on *testing.T itself.
							if sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr); ok && isTestingTBOrT(pass.TypesInfo.TypeOf(sel.X)) {
								continue
							}
							found = true
							return false
						}
					}
				}
			}
		}
		return true
	})
	return found
}
