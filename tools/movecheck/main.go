// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Movecheck proves that code was moved and not changed: it compares the
// declarations of internal/daemon, parts included, in two trees token by
// token. Comments, imports, the package names of the daemon's parts and the
// case of an identifier's first letter do not count, so a move that only
// exports names shows no difference. What it prints is what a reviewer reads:
// every declaration that changed, went or came. A struct field without a json
// tag whose case changed is printed too, since it changes what is encoded.
//
//	git archive <before> internal/daemon | tar -x -C <old tree>
//	go -C tools run ./movecheck <old tree> <new tree> [-tests] [-r old=new,...]
package main

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/scanner"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type decl struct{ key, body, file, fields string }

func low(s string) string {
	r, n := utf8.DecodeRuneInString(s)
	return string(unicode.ToLower(r)) + s[n:]
}

func load(root string, tests bool, parts map[string]bool, ren map[string]string) []decl {
	var out []decl
	filepath.WalkDir(filepath.Join(root, "internal/daemon"), func(p string, d os.DirEntry, err error) error {
		if err != nil {
			panic(err)
		}
		if d.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") != tests || strings.Contains(p, "/testdata/") {
			return nil
		}
		src, _ := os.ReadFile(p)
		fs := token.NewFileSet()
		f, err := parser.ParseFile(fs, p, src, 0)
		if err != nil {
			panic(err)
		}
		norm := func(n ast.Node) string {
			b := src[fs.Position(n.Pos()).Offset:fs.Position(n.End()).Offset]
			var s scanner.Scanner
			sf := token.NewFileSet()
			s.Init(sf.AddFile("", -1, len(b)), b, func(token.Position, string) {}, 0)
			type tk struct {
				t token.Token
				l string
			}
			var ts []tk
			for {
				_, t, l := s.Scan()
				if t == token.EOF {
					break
				}
				if t == token.SEMICOLON {
					continue
				}
				ts = append(ts, tk{t, l})
			}
			var w strings.Builder
			for i := 0; i < len(ts); i++ {
				if ts[i].t == token.IDENT {
					if i+1 < len(ts) && ts[i+1].t == token.PERIOD && parts[ts[i].l] && (i == 0 || ts[i-1].t != token.PERIOD) {
						i++
						continue
					}
					l := low(ts[i].l)
					if v, ok := ren[l]; ok {
						l = v
					}
					w.WriteString(l + " ")
				} else if ts[i].l != "" {
					if ts[i].t == token.COMMA {
						continue
					}
					w.WriteString(ts[i].l + " ")
				} else {
					w.WriteString(ts[i].t.String() + " ")
				}
			}
			return w.String()
		}
		rel, _ := filepath.Rel(filepath.Join(root, "internal/daemon"), p)
		add := func(name string, n ast.Node) {
			k := low(name)
			if v, ok := ren[k]; ok {
				k = v
			}
			out = append(out, decl{k, norm(n), rel, plainFields(n)})
		}
		for _, x := range f.Decls {
			switch x := x.(type) {
			case *ast.FuncDecl:
				n := x.Name.Name
				if x.Recv != nil {
					t := x.Recv.List[0].Type
					if s, ok := t.(*ast.StarExpr); ok {
						t = s.X
					}
					if ix, ok := t.(*ast.IndexExpr); ok {
						t = ix.X
					}
					if id, ok := t.(*ast.Ident); ok {
						r := low(id.Name)
						if v, ok := ren[r]; ok {
							r = v
						}
						m := low(n)
						if v, ok := ren[m]; ok {
							m = v
						}
						n = r + "." + m
					}
				}
				x.Doc = nil
				add(n, x)
			case *ast.GenDecl:
				for _, s := range x.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						add(s.Name.Name, s)
					case *ast.ValueSpec:
						add(s.Names[0].Name, s)
					}
				}
			}
		}
		return nil
	})
	return out
}

const usage = `usage: movecheck <old tree> <new tree> [-tests] [-r old=new,...]

Compares the declarations of internal/daemon in two trees and prints every one
that changed, went or came. Give absolute paths: "go -C tools run" starts in
tools.

  -tests  compare the test files instead of the product code
  -r      names that were changed on purpose, old=new, separated by commas
`

// arguments reads the command line; an error says what is wrong with it.
func arguments(args []string) (old, now string, tests bool, ren map[string]string, err error) {
	ren = map[string]string{}
	var trees []string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; {
		case a == "-tests":
			tests = true
		case a == "-r" && i+1 < len(args):
			i++
			for kv := range strings.SplitSeq(args[i], ",") {
				k, v, ok := strings.Cut(kv, "=")
				if !ok || k == "" || v == "" {
					return "", "", false, nil, fmt.Errorf("-r takes old=new, not %q", kv)
				}
				ren[low(k)] = low(v)
			}
		case strings.HasPrefix(a, "-"):
			return "", "", false, nil, fmt.Errorf("%s is unknown or lacks its value", a)
		default:
			trees = append(trees, a)
		}
	}
	if len(trees) != 2 {
		return "", "", false, nil, fmt.Errorf("two trees are needed, got %d", len(trees))
	}
	for _, t := range trees {
		if info, err := os.Stat(filepath.Join(t, "internal/daemon")); err != nil || !info.IsDir() {
			return "", "", false, nil, fmt.Errorf("%s holds no internal/daemon", t)
		}
	}
	return trees[0], trees[1], tests, ren, nil
}

func main() {
	old, now, tests, ren, err := arguments(os.Args[1:])
	if err != nil {
		fmt.Fprintf(os.Stderr, "movecheck: %v\n\n%s", err, usage)
		os.Exit(2)
	}
	parts := map[string]bool{}
	for _, r := range []string{old, now} {
		es, _ := os.ReadDir(filepath.Join(r, "internal/daemon"))
		for _, e := range es {
			if e.IsDir() {
				parts[e.Name()] = true
			}
		}
	}
	a, b := load(old, tests, parts, ren), load(now, tests, parts, ren)
	was := map[string]string{}
	for _, d := range a {
		if d.fields != "" {
			was[d.key] = d.fields
		}
	}
	for _, d := range b {
		if w, ok := was[d.key]; ok && w != d.fields && strings.EqualFold(w, d.fields) {
			fmt.Printf("FIELDS  %s  %s: %s -> %s\n", d.key, d.file, w, d.fields)
		}
	}
	count := map[string]int{}
	for _, d := range b {
		count[d.key+"\x00"+d.body]++
	}
	var gone []decl
	for _, d := range a {
		if k := d.key + "\x00" + d.body; count[k] > 0 {
			count[k]--
		} else {
			gone = append(gone, d)
		}
	}
	left := map[string][]decl{}
	for _, d := range b {
		if k := d.key + "\x00" + d.body; count[k] > 0 {
			count[k]--
			left[d.key] = append(left[d.key], d)
		}
	}
	fmt.Printf("declarations: %d before, %d after, %d identical\n", len(a), len(b), len(a)-len(gone))
	sort.Slice(gone, func(i, j int) bool { return gone[i].key < gone[j].key })
	for _, d := range gone {
		if m := left[d.key]; len(m) > 0 {
			left[d.key] = m[1:]
			fmt.Printf("CHANGED %s  %s -> %s\n", d.key, d.file, m[0].file)
			diff(d.body, m[0].body)
		} else {
			fmt.Printf("REMOVED %s  %s\n", d.key, d.file)
		}
	}
	var ks []string
	for k, m := range left {
		if len(m) > 0 {
			ks = append(ks, k)
		}
	}
	sort.Strings(ks)
	for _, k := range ks {
		for _, d := range left[k] {
			fmt.Printf("ADDED   %s  %s\n", k, d.file)
		}
	}
}

// diff prints the differing middle of two token lists.
func diff(a, b string) {
	x, y := strings.Fields(a), strings.Fields(b)
	i := 0
	for i < len(x) && i < len(y) && x[i] == y[i] {
		i++
	}
	j := 0
	for j < len(x)-i && j < len(y)-i && x[len(x)-1-j] == y[len(y)-1-j] {
		j++
	}
	cut := func(s []string) string {
		if len(s) > 60 {
			return strings.Join(s[:60], " ") + fmt.Sprintf(" … (%d tokens)", len(s))
		}
		return strings.Join(s, " ")
	}
	fmt.Printf("\t- %s\n\t+ %s\n", cut(x[i:len(x)-j]), cut(y[i:len(y)-j]))
}

// plainFields lists a struct's field names without a json tag, case kept.
func plainFields(n ast.Node) string {
	t, ok := n.(*ast.TypeSpec)
	if !ok {
		return ""
	}
	s, ok := t.Type.(*ast.StructType)
	if !ok {
		return ""
	}
	var names []string
	for _, f := range s.Fields.List {
		if f.Tag != nil && strings.Contains(f.Tag.Value, "json:") {
			continue
		}
		for _, x := range f.Names {
			names = append(names, x.Name)
		}
	}
	return strings.Join(names, ",")
}
