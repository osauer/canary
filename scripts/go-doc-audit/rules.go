// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"fmt"
	"go/ast"
	"go/doc/comment"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

// The rule sets beyond the base rules. Each runs only when -rules names
// it; make check names all three.
const (
	ruleRenderedSources = "GODOC006"
	ruleRenderedFile    = "GODOC007"
	ruleRenderedStart   = "GODOC008"
	ruleUnfinished      = "GODOC009"
	ruleBacktick        = "GODOC010"
	ruleInternalExport  = "GODOC011"
	ruleMissingExample  = "GODOC012"
)

// ruleSet selects the target rule sets added to the base rules.
type ruleSet struct {
	shape    bool
	complete bool
	surface  bool
}

func (r ruleSet) any() bool {
	return r.shape || r.complete || r.surface
}

func parseRuleSet(names string) (ruleSet, error) {
	var rules ruleSet
	for name := range strings.SplitSeq(names, ",") {
		switch strings.TrimSpace(name) {
		case "":
		case "shape":
			rules.shape = true
		case "complete":
			rules.complete = true
		case "surface":
			rules.surface = true
		default:
			return ruleSet{}, fmt.Errorf("unknown rule set %q; want shape, complete or surface", name)
		}
	}
	return rules, nil
}

func parseTestFile(path string) (parsedFile, error) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
	if err != nil {
		return parsedFile{}, fmt.Errorf("parse %s: %w", path, err)
	}
	return parsedFile{path: displayPath(path), fset: fset, file: file}, nil
}

// auditTarget applies the selected target rules. files holds every non-test
// file, generated ones included, because go doc renders a package comment
// from all of them; tests holds the test files, read for examples only.
func auditTarget(files, tests []parsedFile, rules ruleSet) ([]finding, error) {
	if !rules.any() {
		return nil, nil
	}
	groups := make(map[packageKey][]parsedFile)
	for _, file := range files {
		key := packageKey{dir: filepath.Dir(file.path), name: file.file.Name.Name}
		groups[key] = append(groups[key], file)
	}
	keys := make([]packageKey, 0, len(groups))
	for key := range groups {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].dir != keys[j].dir {
			return keys[i].dir < keys[j].dir
		}
		return keys[i].name < keys[j].name
	})

	examples := make(map[string]bool)
	for _, test := range tests {
		for _, decl := range test.file.Decls {
			if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && strings.HasPrefix(fn.Name.Name, "Example") {
				examples[filepath.Dir(test.path)] = true
			}
		}
	}

	root, err := filepath.Abs(".")
	if err != nil {
		return nil, err
	}
	modules := moduleFinder{cache: make(map[string]string)}

	var consts *constIndex
	var findings []finding
	for _, key := range keys {
		group := groups[key]
		sort.Slice(group, func(i, j int) bool { return group[i].path < group[j].path })
		if allGenerated(group) {
			// A wholly generated package is the generator's output: its
			// comments are fixed in the generator, not judged here.
			continue
		}
		contributors := packageDocFiles(group)
		if rules.shape {
			findings = append(findings, auditRenderedShape(key, group, contributors)...)
		}
		if rules.complete {
			findings = append(findings, auditRenderedPackage(key, contributors)...)
			for _, file := range group {
				if !file.generated {
					findings = append(findings, auditFinished(file)...)
				}
			}
		}
		if rules.surface && modules.public(root, key) {
			if consts == nil {
				consts = newConstIndex(root, files)
			}
			findings = append(findings, auditSurface(key, group, examples, consts)...)
		}
	}
	return findings, nil
}

func allGenerated(group []parsedFile) bool {
	for _, file := range group {
		if !file.generated {
			return false
		}
	}
	return true
}

// packageDocFiles returns the files whose package comment go doc renders, in
// the file-name order go/doc concatenates them.
func packageDocFiles(group []parsedFile) []parsedFile {
	var out []parsedFile
	for _, file := range group {
		if file.file.Doc != nil && strings.TrimSpace(file.file.Doc.Text()) != "" {
			out = append(out, file)
		}
	}
	return out
}

// renderedPackageDoc joins the package comments as go/doc does.
func renderedPackageDoc(contributors []parsedFile) string {
	texts := make([]string, 0, len(contributors))
	for _, file := range contributors {
		texts = append(texts, file.file.Doc.Text())
	}
	return strings.Join(texts, "\n")
}

func packageSymbol(key packageKey) string {
	if key.name == "main" {
		return "command " + commandName(key.dir)
	}
	return "package " + key.name
}

// wantPackageStart is the opening the rendered package comment needs:
// "Package <name>", or for a command its program name, capitalised, as
// go.dev/doc/comment describes.
func wantPackageStart(key packageKey) string {
	if key.name != "main" {
		return "Package " + key.name
	}
	name := commandName(key.dir)
	r, size := utf8.DecodeRuneInString(name)
	return string(unicode.ToUpper(r)) + name[size:]
}

func auditRenderedShape(key packageKey, group, contributors []parsedFile) []finding {
	symbol := packageSymbol(key)
	if len(contributors) == 0 {
		file := group[0]
		return []finding{newFinding(file, file.file.Package, ruleRenderedStart, symbol, "go doc renders no package comment")}
	}
	keep := contributors[0]
	for _, file := range contributors {
		if keep.generated && !file.generated {
			keep = file
		}
	}
	for _, file := range contributors {
		if filepath.Base(file.path) == "doc.go" {
			keep = file
		}
	}
	var findings []finding
	if len(contributors) > 1 {
		names := make([]string, 0, len(contributors))
		for _, file := range contributors {
			names = append(names, filepath.Base(file.path))
		}
		for _, file := range contributors {
			if file.path == keep.path {
				continue
			}
			message := fmt.Sprintf("go doc renders the package comment from %d files (%s); this one adds to %s", len(contributors), strings.Join(names, ", "), filepath.Base(keep.path))
			if file.generated {
				message += "; a generated file needs a blank line between its banner and the package clause"
			}
			findings = append(findings, newFinding(file, file.file.Doc.Pos(), ruleRenderedSources, symbol, message))
		}
	}
	if len(group) > 1 && filepath.Base(keep.path) != "doc.go" {
		message := fmt.Sprintf("package of %d files keeps its comment in %s, not doc.go", len(group), filepath.Base(keep.path))
		findings = append(findings, newFinding(keep, keep.file.Doc.Pos(), ruleRenderedFile, symbol, message))
	}
	want := wantPackageStart(key)
	if !startsWithIdentifier(renderedPackageDoc(contributors), want) {
		file := contributors[0]
		findings = append(findings, newFinding(file, file.file.Doc.Pos(), ruleRenderedStart, symbol, fmt.Sprintf("rendered package comment must start with %q", want)))
	}
	return findings
}

func auditRenderedPackage(key packageKey, contributors []parsedFile) []finding {
	if len(contributors) == 0 {
		return nil
	}
	file := contributors[0]
	return judgeComment(file, file.file.Doc.Pos(), renderedPackageDoc(contributors), packageSymbol(key))
}

// auditFinished judges every comment on an exported declaration of a
// hand-written file, the exported fields and interface methods of an
// exported type included, since go doc prints those with the type.
func auditFinished(file parsedFile) []finding {
	var findings []finding
	for _, ref := range exportedDocs(file) {
		findings = append(findings, judgeComment(file, ref.doc.Pos(), ref.doc.Text(), ref.symbol)...)
	}
	return findings
}

type docRef struct {
	doc    *ast.CommentGroup
	symbol string
}

func exportedDocs(file parsedFile) []docRef {
	var refs []docRef
	for _, decl := range file.file.Decls {
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			if !decl.Name.IsExported() || decl.Doc == nil {
				continue
			}
			symbol := decl.Name.Name
			if decl.Recv != nil && len(decl.Recv.List) > 0 {
				if !token.IsExported(receiverBaseName(decl.Recv.List[0].Type)) {
					continue
				}
				symbol = receiverName(decl.Recv.List[0].Type) + "." + symbol
			}
			refs = append(refs, docRef{doc: decl.Doc, symbol: symbol})
		case *ast.GenDecl:
			if decl.Tok == token.IMPORT {
				continue
			}
			first := ""
			for _, spec := range decl.Specs {
				name, _, doc := exportedSpec(spec)
				if name == "" {
					continue
				}
				if first == "" {
					first = name
				}
				if doc != nil {
					refs = append(refs, docRef{doc: doc, symbol: name})
				}
				if spec, ok := spec.(*ast.TypeSpec); ok && spec.Name.IsExported() {
					refs = append(refs, memberDocs(spec)...)
				}
			}
			if first != "" && decl.Doc != nil {
				symbol := first
				if decl.Lparen.IsValid() {
					symbol = decl.Tok.String() + " group"
				}
				refs = append(refs, docRef{doc: decl.Doc, symbol: symbol})
			}
		}
	}
	return refs
}

// memberDocs returns the comments on the exported fields and interface
// methods of an exported type, nested ones included: go doc prints them as
// part of the type's declaration.
func memberDocs(spec *ast.TypeSpec) []docRef {
	var refs []docRef
	ast.Inspect(spec.Type, func(node ast.Node) bool {
		var list *ast.FieldList
		switch node := node.(type) {
		case *ast.StructType:
			list = node.Fields
		case *ast.InterfaceType:
			list = node.Methods
		default:
			return true
		}
		for _, field := range list.List {
			if field.Doc == nil {
				continue
			}
			name := embeddedName(field.Type)
			exported := len(field.Names) == 0 && token.IsExported(name)
			for _, ident := range field.Names {
				if ident.IsExported() {
					exported, name = true, ident.Name
					break
				}
			}
			if exported {
				refs = append(refs, docRef{doc: field.Doc, symbol: spec.Name.Name + "." + name})
			}
		}
		return true
	})
	return refs
}

func embeddedName(expr ast.Expr) string {
	switch expr := expr.(type) {
	case *ast.StarExpr:
		return embeddedName(expr.X)
	case *ast.SelectorExpr:
		return expr.Sel.Name
	case *ast.Ident:
		return expr.Name
	case *ast.IndexExpr:
		return embeddedName(expr.X)
	case *ast.IndexListExpr:
		return embeddedName(expr.X)
	}
	return ""
}

// judgeComment applies the completeness rules to one rendered comment: it
// ends a sentence or a code block, and outside code blocks it holds no
// backtick (go doc prints Markdown backticks literally).
func judgeComment(file parsedFile, pos token.Pos, text, symbol string) []finding {
	if strings.TrimSpace(text) == "" {
		return nil
	}
	var parser comment.Parser
	doc := parser.Parse(text)
	var findings []finding
	if len(doc.Content) == 0 || !blockEnds(doc.Content[len(doc.Content)-1]) {
		findings = append(findings, newFinding(file, pos, ruleUnfinished, symbol, "comment does not end a sentence or a code block: "+quoteEnd(text)))
	}
	if hasBacktick(doc.Content) {
		findings = append(findings, newFinding(file, pos, ruleBacktick, symbol, "comment holds a backtick; write a doc link ([Name]) or an indented code block"))
	}
	return findings
}

func blockEnds(block comment.Block) bool {
	switch block := block.(type) {
	case *comment.Code:
		return true
	case *comment.Paragraph:
		return sentenceEnds(plainText(block.Text))
	case *comment.List:
		if len(block.Items) == 0 {
			return false
		}
		content := block.Items[len(block.Items)-1].Content
		return len(content) > 0 && blockEnds(content[len(content)-1])
	default:
		return false
	}
}

// sentenceEnds reports whether text ends with a full stop, question mark or
// exclamation mark, allowing closing brackets and quotes after it.
func sentenceEnds(text string) bool {
	text = strings.TrimRightFunc(text, unicode.IsSpace)
	text = strings.TrimRight(text, ")]\"'”’»*_")
	r, _ := utf8.DecodeLastRuneInString(text)
	return r == '.' || r == '?' || r == '!'
}

func plainText(texts []comment.Text) string {
	var b strings.Builder
	for _, text := range texts {
		switch text := text.(type) {
		case comment.Plain:
			b.WriteString(string(text))
		case comment.Italic:
			b.WriteString(string(text))
		case *comment.Link:
			b.WriteString(plainText(text.Text))
		case *comment.DocLink:
			b.WriteString("[" + plainText(text.Text) + "]")
		}
	}
	return b.String()
}

func hasBacktick(blocks []comment.Block) bool {
	for _, block := range blocks {
		switch block := block.(type) {
		case *comment.Paragraph:
			if strings.Contains(plainText(block.Text), "`") {
				return true
			}
		case *comment.Heading:
			if strings.Contains(plainText(block.Text), "`") {
				return true
			}
		case *comment.List:
			for _, item := range block.Items {
				if hasBacktick(item.Content) {
					return true
				}
			}
		}
	}
	return false
}

func quoteEnd(text string) string {
	text = strings.TrimSpace(text)
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		text = text[i+1:]
	}
	if utf8.RuneCountInString(text) > 60 {
		runes := []rune(text)
		text = "…" + string(runes[len(runes)-60:])
	}
	return fmt.Sprintf("%q", text)
}

// moduleFinder answers which module a directory belongs to.
type moduleFinder struct {
	cache map[string]string
}

func (m moduleFinder) moduleDir(dir string) string {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return ""
	}
	if got, ok := m.cache[abs]; ok {
		return got
	}
	got := ""
	if _, err := os.Stat(filepath.Join(abs, "go.mod")); err == nil {
		got = abs
	} else if parent := filepath.Dir(abs); parent != abs {
		got = m.moduleDir(parent)
	}
	m.cache[abs] = got
	return got
}

// public reports whether a package is importable from the module rooted at
// root: it belongs to that module, is not a command, and sits under no
// internal or testdata directory.
func (m moduleFinder) public(root string, key packageKey) bool {
	if key.name == "main" || m.moduleDir(key.dir) != root {
		return false
	}
	abs, err := filepath.Abs(key.dir)
	if err != nil {
		return false
	}
	rel, err := filepath.Rel(root, abs)
	if err != nil {
		return false
	}
	for part := range strings.SplitSeq(filepath.ToSlash(rel), "/") {
		if part == "internal" || part == "testdata" {
			return false
		}
	}
	return true
}

// auditSurface applies the public-surface rules: no exported identifier of
// a public package resolves to a type declared under internal/, where go doc
// shows its reader a name they cannot open, and the package carries at
// least one example. An identifier resolves to an internal type when it is
// declared as one (an alias, a defined type, a typed constant or variable)
// or names one in its exported signature or fields.
func auditSurface(key packageKey, group []parsedFile, examples map[string]bool, consts *constIndex) []finding {
	symbol := packageSymbol(key)
	var findings []finding
	for _, file := range group {
		if file.generated {
			continue
		}
		internal := internalImports(file.file)
		if len(internal) == 0 {
			continue
		}
		report := func(pos token.Pos, name, what string, refs []string) {
			for _, ref := range refs {
				findings = append(findings, newFinding(file, pos, ruleInternalExport, name, fmt.Sprintf("%s %s, declared in %s", what, ref, consts.dir(internal[strings.SplitN(ref, ".", 2)[0]]))))
			}
		}
		for _, decl := range file.file.Decls {
			switch decl := decl.(type) {
			case *ast.FuncDecl:
				if !decl.Name.IsExported() {
					continue
				}
				name := decl.Name.Name
				if decl.Recv != nil && len(decl.Recv.List) > 0 {
					if !token.IsExported(receiverBaseName(decl.Recv.List[0].Type)) {
						continue
					}
					name = receiverName(decl.Recv.List[0].Type) + "." + name
				}
				report(decl.Name.Pos(), name, "signature names", internalRefs(decl.Type, internal))
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					switch spec := spec.(type) {
					case *ast.TypeSpec:
						if !spec.Name.IsExported() {
							continue
						}
						if pkg, name, ok := internalSelector(spec.Type, internal); ok {
							kind := "type alias for"
							if !spec.Assign.IsValid() {
								kind = "defined type from"
							}
							report(spec.Name.Pos(), spec.Name.Name, kind, []string{pkg + "." + name})
							continue
						}
						for _, member := range exportedMembers(spec) {
							report(member.pos, spec.Name.Name+"."+member.name, "member type names", internalRefs(member.typ, internal))
						}
					case *ast.ValueSpec:
						for i, ident := range spec.Names {
							if !ident.IsExported() {
								continue
							}
							if spec.Type != nil {
								report(ident.Pos(), ident.Name, decl.Tok.String()+" of type", internalRefs(spec.Type, internal))
								continue
							}
							// A constant copied from an internal package has
							// that constant's type: internal when the source
							// is typed, a basic type when it is not.
							if decl.Tok != token.CONST || i >= len(spec.Values) {
								continue
							}
							if pkg, name, ok := internalSelector(spec.Values[i], internal); ok && consts.typed(internal[pkg], name) {
								report(ident.Pos(), ident.Name, "constant of the internal type of", []string{pkg + "." + name})
							}
						}
					}
				}
			}
		}
	}
	if !examples[key.dir] {
		file := group[0]
		findings = append(findings, newFinding(file, file.file.Package, ruleMissingExample, symbol, "public package has no Example function"))
	}
	return findings
}

// constIndex records, per import path of the audited module, which
// exported constants carry a declared type.
type constIndex struct {
	module string
	consts map[string]map[string]bool
}

func newConstIndex(root string, files []parsedFile) *constIndex {
	index := &constIndex{consts: make(map[string]map[string]bool)}
	data, err := os.ReadFile(filepath.Join(root, "go.mod"))
	if err != nil {
		return index
	}
	module := ""
	for line := range strings.SplitSeq(string(data), "\n") {
		if rest, ok := strings.CutPrefix(strings.TrimSpace(line), "module "); ok {
			module = strings.TrimSpace(rest)
			break
		}
	}
	if module == "" {
		return index
	}
	index.module = module
	for _, file := range files {
		abs, err := filepath.Abs(filepath.Dir(file.path))
		if err != nil {
			continue
		}
		rel, err := filepath.Rel(root, abs)
		if err != nil || strings.HasPrefix(rel, "..") {
			continue
		}
		path := module
		if rel != "." {
			path += "/" + filepath.ToSlash(rel)
		}
		for _, decl := range file.file.Decls {
			gen, ok := decl.(*ast.GenDecl)
			if !ok || gen.Tok != token.CONST {
				continue
			}
			typed := false
			for _, spec := range gen.Specs {
				value := spec.(*ast.ValueSpec)
				switch {
				case value.Type != nil:
					typed = true
				case len(value.Values) > 0:
					// A conversion such as Code("x") is typed; a literal
					// is not. An omitted value repeats the previous line.
					_, typed = value.Values[0].(*ast.CallExpr)
				}
				for _, ident := range value.Names {
					if index.consts[path] == nil {
						index.consts[path] = make(map[string]bool)
					}
					index.consts[path][ident.Name] = typed
				}
			}
		}
	}
	return index
}

func (c *constIndex) typed(path, name string) bool {
	return c.consts[path][name]
}

// dir names an import path of the module by its directory.
func (c *constIndex) dir(path string) string {
	if rest, ok := strings.CutPrefix(path, c.module+"/"); ok && c.module != "" {
		return rest
	}
	return path
}

type member struct {
	name string
	pos  token.Pos
	typ  ast.Expr
}

// exportedMembers returns the exported fields and interface methods of a
// struct or interface type; a nested type is judged as part of its field.
func exportedMembers(spec *ast.TypeSpec) []member {
	var out []member
	ast.Inspect(spec.Type, func(node ast.Node) bool {
		var list *ast.FieldList
		switch node := node.(type) {
		case *ast.StructType:
			list = node.Fields
		case *ast.InterfaceType:
			list = node.Methods
		default:
			return true
		}
		for _, field := range list.List {
			if len(field.Names) == 0 {
				if name := embeddedName(field.Type); token.IsExported(name) {
					out = append(out, member{name: name, pos: field.Type.Pos(), typ: field.Type})
				}
				continue
			}
			for _, ident := range field.Names {
				if ident.IsExported() {
					out = append(out, member{name: ident.Name, pos: ident.Pos(), typ: field.Type})
				}
			}
		}
		return false
	})
	return out
}

// internalRefs lists, as pkg.Name, every identifier of an internal package
// that a type expression names, however deeply nested.
func internalRefs(expr ast.Expr, internal map[string]string) []string {
	var refs []string
	seen := make(map[string]bool)
	ast.Inspect(expr, func(node ast.Node) bool {
		sel, ok := node.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if ident, ok := sel.X.(*ast.Ident); ok {
			if _, ok := internal[ident.Name]; ok {
				ref := ident.Name + "." + sel.Sel.Name
				if !seen[ref] {
					seen[ref] = true
					refs = append(refs, ref)
				}
			}
		}
		return false
	})
	return refs
}

// internalImports maps each import name of a file that refers to an
// internal package to its import path.
func internalImports(file *ast.File) map[string]string {
	out := make(map[string]string)
	for _, spec := range file.Imports {
		path := strings.Trim(spec.Path.Value, "\"`")
		if !isInternalPath(path) {
			continue
		}
		name := filepath.Base(path)
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name == "_" || name == "." {
			continue
		}
		out[name] = path
	}
	return out
}

func isInternalPath(path string) bool {
	for part := range strings.SplitSeq(path, "/") {
		if part == "internal" {
			return true
		}
	}
	return false
}

// internalSelector reports whether expr names, at its top level, an
// identifier of an internal package: pkg.Name, *pkg.Name, pkg.Name[T]. It
// returns the import name and the identifier.
func internalSelector(expr ast.Expr, internal map[string]string) (string, string, bool) {
	for {
		switch e := expr.(type) {
		case *ast.StarExpr:
			expr = e.X
			continue
		case *ast.ParenExpr:
			expr = e.X
			continue
		case *ast.IndexExpr:
			expr = e.X
			continue
		case *ast.IndexListExpr:
			expr = e.X
			continue
		case *ast.SelectorExpr:
			ident, ok := e.X.(*ast.Ident)
			if !ok {
				return "", "", false
			}
			_, ok = internal[ident.Name]
			return ident.Name, e.Sel.Name, ok
		}
		return "", "", false
	}
}
