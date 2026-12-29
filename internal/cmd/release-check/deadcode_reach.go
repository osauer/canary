// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// encodingMethods are what encoding/json and its relatives look up on a value
// by reflection. The call graph of a command cannot show such a call.
var encodingMethods = []string{"MarshalJSON", "UnmarshalJSON", "MarshalText", "UnmarshalText", "AppendText", "MarshalBinary", "UnmarshalBinary", "AppendBinary"}

// deadFunc is one function the call graph of the shipped commands misses,
// spelled as cmdDeadcode spells it: "file.go Name" or "file.go Type.Method".
type deadFunc struct {
	dir, recv, name string
	results         []string // the package's own types it returns
	body            *ast.BlockStmt
}

// reachedOtherwise returns which of the dead functions are in use although no
// shipped command calls them, each with the reason:
//
//   - an encoding method, which encoding/json calls by reflection;
//   - a function that a public package names, so a client program reaches it;
//   - a function that a test of another package names: deleting it breaks that
//     test, and a _test.go file of its own package cannot serve it;
//   - a function that one of these calls in their own package.
//
// A function that only its own package's tests call is none of these, whatever
// it is called: it belongs in one of their files. files are the tracked Go
// files, relative to root; module is the module path.
func reachedOtherwise(root, module string, files []string, dead map[string]bool) (map[string]string, error) {
	fset := token.NewFileSet()
	parsed := map[string]*ast.File{}
	for _, f := range files {
		if strings.Contains(f, "/testdata/") || strings.HasPrefix(f, "tools/") {
			continue
		}
		file, err := parser.ParseFile(fset, filepath.Join(root, filepath.FromSlash(f)), nil, parser.SkipObjectResolution)
		if os.IsNotExist(err) {
			continue // deleted, not yet committed
		}
		if err != nil {
			return nil, err
		}
		parsed[f] = file
	}

	funcs := map[string]*deadFunc{}
	for k := range dead {
		file, name, _ := strings.Cut(k, " ")
		d := &deadFunc{dir: path.Dir(file), name: name}
		if r, m, ok := strings.Cut(name, "."); ok {
			d.recv, d.name = r, m
		}
		funcs[k] = d
		f := parsed[file]
		if f == nil {
			continue
		}
		for _, decl := range f.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Name.Name == d.name && receiverName(fd) == d.recv {
				d.body = fd.Body
				if fd.Type.Results != nil {
					for _, r := range fd.Type.Results.List {
						d.results = append(d.results, typeName(r.Type))
					}
				}
			}
		}
	}

	why := map[string]string{}
	for k, d := range funcs {
		if d.recv != "" && slices.Contains(encodingMethods, d.name) {
			why[k] = "encoding calls it by reflection"
		}
	}
	for f, file := range parsed {
		reason := ""
		switch {
		case strings.HasSuffix(f, "_test.go"):
			reason = "a test of another package calls it"
		case strings.HasPrefix(f, "pkg/") && !strings.Contains(f, "/internal/") && file.Name.Name != "main":
			reason = "a public package serves it to client programs"
		default:
			continue
		}
		for alias, dir := range moduleImports(file, module) {
			if dir == path.Dir(f) {
				continue // an external test of the package itself
			}
			named, methods := selectors(file, alias)
			for k, d := range funcs {
				if d.dir != dir || why[k] != "" {
					continue
				}
				if d.recv == "" && named[d.name] || d.recv != "" && methods[d.name] && holds(funcs, d, named) {
					why[k] = reason
				}
			}
		}
	}
	for grew := true; grew; {
		grew = false
		for k, d := range funcs {
			if why[k] == "" || d.body == nil {
				continue
			}
			ast.Inspect(d.body, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				for c, called := range funcs {
					if why[c] == "" && called.dir == d.dir && called.recv == "" && called.name == id.Name {
						why[c] = "called by " + d.name + ", which is in use"
						grew = true
					}
				}
				return true
			})
		}
	}
	return why, nil
}

// holds reports whether a file that names these things of d's package can hold
// a value of d's receiver type: it names the type, or a function returning it.
func holds(funcs map[string]*deadFunc, d *deadFunc, named map[string]bool) bool {
	if named[d.recv] {
		return true
	}
	for _, f := range funcs {
		if f.dir == d.dir && f.recv == "" && named[f.name] && slices.Contains(f.results, d.recv) {
			return true
		}
	}
	return false
}

// moduleImports maps the name a file uses for each package of the module it
// imports to the package's directory.
func moduleImports(file *ast.File, module string) map[string]string {
	out := map[string]string{}
	for _, i := range file.Imports {
		p, _ := strconv.Unquote(i.Path.Value)
		dir, ok := strings.CutPrefix(p, module+"/")
		if !ok {
			continue
		}
		name := path.Base(dir)
		if i.Name != nil {
			name = i.Name.Name
		}
		out[name] = dir
	}
	return out
}

// selectors returns what a file names of the package it calls alias, and every
// name it selects from anything else.
func selectors(file *ast.File, alias string) (named, methods map[string]bool) {
	named, methods = map[string]bool{}, map[string]bool{}
	ast.Inspect(file, func(n ast.Node) bool {
		if s, ok := n.(*ast.SelectorExpr); ok {
			if x, ok := s.X.(*ast.Ident); ok && x.Name == alias {
				named[s.Sel.Name] = true
			} else {
				methods[s.Sel.Name] = true
			}
		}
		return true
	})
	return named, methods
}

func receiverName(fd *ast.FuncDecl) string {
	if fd.Recv == nil || len(fd.Recv.List) == 0 {
		return ""
	}
	return typeName(fd.Recv.List[0].Type)
}

// typeName is the name of a type of the file's own package, through pointers
// and type arguments.
func typeName(e ast.Expr) string {
	for {
		switch x := e.(type) {
		case *ast.StarExpr:
			e = x.X
		case *ast.IndexExpr:
			e = x.X
		case *ast.IndexListExpr:
			e = x.X
		case *ast.Ident:
			return x.Name
		default:
			return ""
		}
	}
}
