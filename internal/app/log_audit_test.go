// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package app

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// TestProductionAppLoggingIsLeveled rejects production app emitters that could
// write unlevelled lines instead of single-line log/slog records.
func TestProductionAppLoggingIsLeveled(t *testing.T) {
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{filepath.Join(root, "cmd", "canary", "app.go")}
	err = filepath.WalkDir(filepath.Join(root, "internal", "app"), func(p string, d os.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || !strings.HasSuffix(d.Name(), ".go") || strings.HasSuffix(d.Name(), "_test.go") {
			return nil
		}
		paths = append(paths, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	fset := token.NewFileSet()
	serveFound := false
	for _, p := range paths {
		file, parseErr := parser.ParseFile(fset, p, nil, 0)
		if parseErr != nil {
			t.Fatalf("parse %s: %v", p, parseErr)
		}
		rel, _ := filepath.Rel(root, p)
		imports := make(map[string]string, len(file.Imports))
		for _, spec := range file.Imports {
			impPath, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				continue
			}
			name := filepath.Base(impPath)
			if spec.Name != nil {
				name = spec.Name.Name
			}
			imports[name] = impPath
			if impPath == "log" {
				t.Errorf("%s:%d: production app imports standard log as %q", rel, fset.Position(file.Pos()).Line, name)
			}
		}

		ast.Inspect(file, func(node ast.Node) bool {
			call, ok := node.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if imports[pkg.Name] == "log" {
				switch sel.Sel.Name {
				case "Print", "Printf", "Println", "Fatal", "Fatalf", "Fatalln", "Panic", "Panicf", "Panicln":
					t.Errorf("%s:%d: standard log call can emit an unlevelled production line", rel, fset.Position(call.Pos()).Line)
				}
			}
			if imports[pkg.Name] == "log/slog" {
				switch sel.Sel.Name {
				case "Debug", "Info", "Warn", "Error", "Log":
					if len(call.Args) > 0 {
						if lit, ok := call.Args[0].(*ast.BasicLit); ok && lit.Kind == token.STRING {
							if val, err := strconv.Unquote(lit.Value); err == nil && strings.ContainsAny(val, "\r\n") {
								t.Errorf("%s:%d: slog message contains a newline", rel, fset.Position(call.Pos()).Line)
							}
						}
					}
				}
			}
			return true
		})

		if filepath.ToSlash(rel) == "cmd/canary/app.go" {
			for _, decl := range file.Decls {
				fn, ok := decl.(*ast.FuncDecl)
				if !ok || fn.Name.Name != "runAppServeWithIO" {
					continue
				}
				serveFound = true
				ast.Inspect(fn.Body, func(node ast.Node) bool {
					call, ok := node.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					pkg, ok := sel.X.(*ast.Ident)
					if !ok || imports[pkg.Name] != "fmt" {
						return true
					}
					switch sel.Sel.Name {
					case "Print", "Printf", "Println", "Fprint", "Fprintf", "Fprintln":
						t.Errorf("%s:%d: runAppServeWithIO writes via fmt.%s instead of the leveled app logger", rel, fset.Position(call.Pos()).Line, sel.Sel.Name)
					}
					return true
				})
			}
		}
	}
	if !serveFound {
		t.Fatal(fmt.Sprintf("%s: runAppServeWithIO not found; production serve-path log audit has no anchor", "cmd/canary/app.go"))
	}
}
