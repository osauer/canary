// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"os/exec"
	"path"
	"slices"
	"sort"
	"strings"
)

// A place is one comment and where it sits: a package comment, the doc
// comment of a declaration, field or interface method, or a comment on its
// own line inside a function body.
type place struct {
	key   string // "package", "func (T).M", "type T", "field T.F", "value X", "group const X", "body func M"
	file  string
	lines []string // the text after "//" of each line
	start int      // first and last line in file, today only
	end   int
	block bool   // a /* */ comment, never rewritten
	code  string // the code tokens of what the comment documents or sits in
}

type tree map[string][]place // key -> places with that key in one package directory

// A proposal is one damaged comment.
type proposal struct {
	dir, key, file string
	line           int
	verdict        string // "restore" or "hand"
	codeChanged    bool   // the documented code differs from before the cut
	missing        []string
	today, before  []string
	start, end     int
}

func runRestore(apply bool, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("restore", flag.ContinueOnError)
	flags.SetOutput(stderr)
	cut := flags.String("cut", "529ed684", "the commit that cut the comments")
	verbose := flags.Bool("v", false, "print each comment's text today and before the cut")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	dirs := flags.Args()
	if len(dirs) == 0 {
		if apply {
			fmt.Fprintln(stderr, "go-doc-restore: apply needs the package directories to change")
			return 2
		}
		var err error
		if dirs, err = trackedGoDirs(); err != nil {
			fmt.Fprintf(stderr, "go-doc-restore: %v\n", err)
			return 2
		}
	}
	var all []proposal
	counts := map[string]int{}
	for _, dir := range dirs {
		dir = path.Clean(dir)
		props, gone, ambiguous, err := damaged(dir, *cut)
		if err != nil {
			fmt.Fprintf(stderr, "go-doc-restore: %s: %v\n", dir, err)
			return 2
		}
		counts["gone"] += gone
		counts["ambiguous"] += ambiguous
		for _, p := range props {
			counts[p.verdict]++
			if p.verdict == "restore" && p.codeChanged {
				counts["changed"]++
			}
		}
		all = append(all, props...)
	}
	for _, p := range all {
		code := "code-same"
		if p.codeChanged {
			code = "code-changed"
		}
		fmt.Fprintf(stdout, "%s:%d\t%s\t%s\t%s\t%s\n", p.file, p.line, p.verdict, code, p.key, strings.Join(p.missing, ","))
		if *verbose {
			fmt.Fprintf(stdout, "  today:  %s\n  before: %s\n", strings.Join(p.today, "\n          "), strings.Join(p.before, "\n          "))
		}
	}
	fmt.Fprintf(stdout, "go-doc-restore: %d damaged comments still in the tree: %d to restore (%d where the code changed since), %d by hand; %d whose place is gone; %d places not matched uniquely\n",
		counts["restore"]+counts["hand"], counts["restore"], counts["changed"], counts["hand"], counts["gone"], counts["ambiguous"])
	if apply {
		n, err := applyProposals(all)
		if err != nil {
			fmt.Fprintf(stderr, "go-doc-restore: %v\n", err)
			return 1
		}
		fmt.Fprintf(stdout, "go-doc-restore: restored %d comments\n", n)
	}
	return 0
}

func trackedGoDirs() ([]string, error) {
	out, err := exec.Command("git", "ls-files", "*.go").Output()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var dirs []string
	for file := range strings.FieldsSeq(string(out)) {
		if strings.HasSuffix(file, "_test.go") || strings.Contains(file, "testdata/") {
			continue
		}
		if dir := path.Dir(file); !seen[dir] {
			seen[dir] = true
			dirs = append(dirs, dir)
		}
	}
	sort.Strings(dirs)
	return dirs, nil
}

// damaged compares one package directory across the cut and today. It
// returns the proposals, the number of damaged comments whose place no
// longer exists, and the number of places it could not match uniquely.
func damaged(dir, cut string) ([]proposal, int, int, error) {
	before, err := loadRev(cut+"^", dir)
	if err != nil {
		return nil, 0, 0, err
	}
	after, err := loadRev(cut, dir)
	if err != nil {
		return nil, 0, 0, err
	}
	today, err := loadToday(dir)
	if err != nil {
		return nil, 0, 0, err
	}
	var props []proposal
	gone, ambiguous := 0, 0
	keys := make([]string, 0, len(after))
	for key := range after {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if strings.HasPrefix(key, "body ") {
			continue
		}
		for _, a := range after[key] {
			b, ok := match(before[key], after[key], a)
			if !ok {
				ambiguous++
				continue
			}
			if !remainder(a.lines, b.lines, false) {
				continue
			}
			t, ok := match(today[key], after[key], a)
			if !ok {
				gone++
				continue
			}
			if p, ok := classify(dir, t, a, b); ok {
				props = append(props, p)
			}
		}
	}
	// Comments inside function bodies have no name: a comment today is
	// damaged when the same function held it verbatim right after the cut
	// and, before the cut, held exactly one longer comment it is a
	// remainder of, which the cut removed.
	for key, ts := range today {
		if !strings.HasPrefix(key, "body ") {
			continue
		}
		for _, t := range ts {
			afterKey := key
			candidates := bodyCandidates(t, before[key], after[key])
			if len(candidates) == 0 {
				// The function may have been renamed or split since the cut:
				// look through every function body of the package, and
				// accept only a single match.
				afterKey = ""
				candidates = bodyCandidates(t, allBodies(before), allBodies(after))
			}
			if len(candidates) > 1 {
				ambiguous++
			}
			if len(candidates) != 1 {
				continue
			}
			// The cut is proven only when the function held today's text
			// verbatim right after it; otherwise the text was written or
			// edited since, and only a person decides.
			atCut := after[afterKey]
			if afterKey == "" {
				atCut = allBodies(after)
			}
			a := t
			if !containsPlace(atCut, t.lines) {
				a = place{}
			}
			if p, ok := classify(dir, t, a, candidates[0]); ok {
				props = append(props, p)
			}
		}
	}
	source := packageSource(today)
	for i := range props {
		props[i].missing = missingNames(props[i].before, source)
	}
	sort.Slice(props, func(i, j int) bool {
		if props[i].file != props[j].file {
			return props[i].file < props[j].file
		}
		return props[i].line < props[j].line
	})
	return props, gone, ambiguous, nil
}

// bodyCandidates lists the comments before the cut that today's body
// comment t is a remainder of and that the cut removed.
func bodyCandidates(t place, before, after []place) []place {
	var out []place
	for _, b := range before {
		if remainder(t.lines, b.lines, true) && !containsPlace(after, b.lines) {
			out = append(out, b)
		}
	}
	return out
}

// allBodies joins the body comments of every function in a tree.
func allBodies(t tree) []place {
	var out []place
	for key, places := range t {
		if strings.HasPrefix(key, "body ") {
			out = append(out, places...)
		}
	}
	return out
}

// match finds the place in candidates that corresponds to a, a place at the
// cut: the one in the same file, else the only one with that key.
func match(candidates, atCut []place, a place) (place, bool) {
	var sameFile []place
	for _, c := range candidates {
		if path.Base(c.file) == path.Base(a.file) {
			sameFile = append(sameFile, c)
		}
	}
	if len(sameFile) == 1 {
		return sameFile[0], true
	}
	if len(candidates) == 1 && len(atCut) == 1 {
		return candidates[0], true
	}
	return place{}, false
}

// classify decides what to do with a comment the cut damaged, by its text
// today: whole again (dropped), unchanged since the cut ("restore"), or
// edited since ("hand"): a later edit may have removed a line on purpose,
// so only a person restores over it.
func classify(dir string, t, a, b place) (proposal, bool) {
	switch {
	case equalLines(t.lines, b.lines):
		return proposal{}, false
	case equalLines(t.lines, a.lines) && !t.block && !directive(b.lines):
		return newProposal(dir, t, b, "restore"), true
	}
	return newProposal(dir, t, b, "hand"), true
}

func newProposal(dir string, t, b place, verdict string) proposal {
	return proposal{dir: dir, key: t.key, file: t.file, line: t.start, verdict: verdict, today: t.lines, before: b.lines, start: t.start, end: t.end,
		codeChanged: t.code == "" || t.code != b.code}
}

// directive reports whether a comment holds a line a tool reads, which is
// code, not prose: //go:..., //nolint, //lint:, //line, // docgen:...
func directive(lines []string) bool {
	return slices.ContainsFunc(lines, isDirective)
}

func isDirective(text string) bool {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(text, "go:") || strings.HasPrefix(text, "line ") || strings.HasPrefix(text, "export ") || strings.HasPrefix(text, "extern ") {
		return true
	}
	for _, prefix := range []string{"nolint", "lint:", "docgen:", "+build"} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

// remainder reports whether short is what is left of long after lines were
// removed from it: every line of short appears in long, in order, and long
// has more. firstLine also requires both to start with the same line.
func remainder(short, long []string, firstLine bool) bool {
	if len(short) == 0 || len(short) >= len(long) {
		return false
	}
	if firstLine && strings.TrimSpace(short[0]) != strings.TrimSpace(long[0]) {
		return false
	}
	i := 0
	for _, line := range long {
		if i < len(short) && strings.TrimSpace(line) == strings.TrimSpace(short[i]) {
			i++
		}
	}
	return i == len(short)
}

func equalLines(a, b []string) bool {
	return slices.EqualFunc(a, b, func(x, y string) bool { return strings.TrimSpace(x) == strings.TrimSpace(y) })
}

func containsPlace(places []place, lines []string) bool {
	return slices.ContainsFunc(places, func(p place) bool { return equalLines(p.lines, lines) })
}

func loadRev(rev, dir string) (tree, error) {
	out, err := exec.Command("git", "ls-tree", "--name-only", rev, dir+"/").Output()
	if err != nil {
		return nil, fmt.Errorf("git ls-tree %s %s: %w", rev, dir, err)
	}
	t := tree{}
	for file := range strings.FieldsSeq(string(out)) {
		if !goSource(file) {
			continue
		}
		src, err := exec.Command("git", "show", rev+":"+file).Output()
		if err != nil {
			return nil, fmt.Errorf("git show %s:%s: %w", rev, file, err)
		}
		if err := collect(t, file, src); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func loadToday(dir string) (tree, error) {
	out, err := exec.Command("git", "ls-files", dir+"/").Output()
	if err != nil {
		return nil, err
	}
	t := tree{}
	for file := range strings.FieldsSeq(string(out)) {
		if path.Dir(file) != dir || !goSource(file) {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		if err := collect(t, file, src); err != nil {
			return nil, err
		}
	}
	return t, nil
}

func goSource(file string) bool {
	return strings.HasSuffix(file, ".go") && !strings.HasSuffix(file, "_test.go")
}

// collect adds the places of one file to t. Generated files are skipped:
// their comments are the generator's.
func collect(t tree, file string, src []byte) error {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, src, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return err
	}
	if ast.IsGenerated(f) {
		return nil
	}
	codeOf := func(node ast.Node) string {
		return strings.Join(scanCode(src[fset.Position(node.Pos()).Offset:fset.Position(node.End()).Offset]), " ")
	}
	var owner ast.Node
	add := func(key string, group *ast.CommentGroup) {
		if group == nil {
			return
		}
		p := place{key: key, file: file, start: fset.Position(group.Pos()).Line, end: fset.Position(group.End()).Line}
		if owner != nil {
			p.code = codeOf(owner)
		}
		for _, c := range group.List {
			if text, ok := strings.CutPrefix(c.Text, "//"); ok {
				p.lines = append(p.lines, text)
				continue
			}
			p.block = true
			p.lines = append(p.lines, strings.Split(strings.TrimSuffix(strings.TrimPrefix(c.Text, "/*"), "*/"), "\n")...)
		}
		t[key] = append(t[key], p)
	}
	add("package", f.Doc)
	for _, decl := range f.Decls {
		owner = decl
		switch decl := decl.(type) {
		case *ast.FuncDecl:
			key := "func " + funcName(decl)
			add(key, decl.Doc)
			if decl.Body != nil {
				for _, group := range f.Comments {
					if group.Pos() > decl.Body.Lbrace && group.End() < decl.Body.Rbrace && ownLine(src, fset, group) {
						add("body "+key, group)
					}
				}
			}
		case *ast.GenDecl:
			if decl.Tok == token.IMPORT {
				continue
			}
			if decl.Lparen.IsValid() && len(decl.Specs) > 0 {
				add("group "+decl.Tok.String()+" "+specName(decl.Specs[0]), decl.Doc)
			}
			for _, spec := range decl.Specs {
				owner = spec
				doc := specDoc(spec)
				if !decl.Lparen.IsValid() {
					doc = decl.Doc
				}
				switch spec := spec.(type) {
				case *ast.TypeSpec:
					add("type "+spec.Name.Name, doc)
					addMembers(func(key string, field *ast.Field) {
						owner = field
						add(key, field.Doc)
					}, spec)
				case *ast.ValueSpec:
					add("value "+specName(spec), doc)
				}
			}
		}
	}
	return nil
}

func addMembers(add func(string, *ast.Field), spec *ast.TypeSpec) {
	var list *ast.FieldList
	switch t := spec.Type.(type) {
	case *ast.StructType:
		list = t.Fields
	case *ast.InterfaceType:
		list = t.Methods
	}
	if list == nil {
		return
	}
	for _, field := range list.List {
		name := ""
		if len(field.Names) > 0 {
			name = field.Names[0].Name
		} else {
			name = "embedded " + typeString(field.Type)
		}
		add("field "+spec.Name.Name+"."+name, field)
	}
}

func typeString(expr ast.Expr) string {
	var b bytes.Buffer
	ast.Fprint(&b, nil, expr, ast.NotNilFilter)
	return strings.Join(strings.Fields(b.String()), " ")
}

func funcName(decl *ast.FuncDecl) string {
	if decl.Recv == nil || len(decl.Recv.List) == 0 {
		return decl.Name.Name
	}
	recv := decl.Recv.List[0].Type
	for {
		switch e := recv.(type) {
		case *ast.StarExpr:
			recv = e.X
			continue
		case *ast.IndexExpr:
			recv = e.X
			continue
		case *ast.IndexListExpr:
			recv = e.X
			continue
		case *ast.Ident:
			return "(" + e.Name + ")." + decl.Name.Name
		}
		return "(?)." + decl.Name.Name
	}
}

func specName(spec ast.Spec) string {
	switch spec := spec.(type) {
	case *ast.TypeSpec:
		return spec.Name.Name
	case *ast.ValueSpec:
		names := make([]string, 0, len(spec.Names))
		for _, n := range spec.Names {
			names = append(names, n.Name)
		}
		return strings.Join(names, ",")
	}
	return "?"
}

func specDoc(spec ast.Spec) *ast.CommentGroup {
	switch spec := spec.(type) {
	case *ast.TypeSpec:
		return spec.Doc
	case *ast.ValueSpec:
		return spec.Doc
	}
	return nil
}

// ownLine reports whether a comment group starts a line, not trails code.
func ownLine(src []byte, fset *token.FileSet, group *ast.CommentGroup) bool {
	offset := fset.Position(group.Pos()).Offset
	for i := offset - 1; i >= 0; i-- {
		switch src[i] {
		case '\n':
			return true
		case ' ', '\t':
			continue
		default:
			return false
		}
	}
	return true
}

// applyProposals rewrites each "restore" comment with its text from before
// the cut, keeping today's indentation. Files are edited bottom-up.
func applyProposals(props []proposal) (int, error) {
	byFile := map[string][]proposal{}
	for _, p := range props {
		if p.verdict == "restore" {
			byFile[p.file] = append(byFile[p.file], p)
		}
	}
	n := 0
	for file, ps := range byFile {
		src, err := os.ReadFile(file)
		if err != nil {
			return n, err
		}
		lines := strings.SplitAfter(string(src), "\n")
		sort.Slice(ps, func(i, j int) bool { return ps[i].start > ps[j].start })
		for _, p := range ps {
			first := lines[p.start-1]
			indent := first[:len(first)-len(strings.TrimLeft(first, " \t"))]
			if !strings.HasPrefix(strings.TrimLeft(first, " \t"), "//") {
				continue
			}
			replacement := make([]string, 0, len(p.before))
			for _, text := range p.before {
				replacement = append(replacement, indent+"//"+text+"\n")
			}
			lines = slices.Replace(lines, p.start-1, p.end, replacement...)
			n++
		}
		if err := os.WriteFile(file, []byte(strings.Join(lines, "")), 0o644); err != nil {
			return n, err
		}
	}
	return n, nil
}

// scanCode returns the code tokens of src, comments and automatic
// semicolons dropped.
func scanCode(src []byte) []string {
	toks := codeTokens(src)
	out := make([]string, 0, len(toks))
	for _, t := range toks {
		if t.lit != "" {
			out = append(out, t.lit)
		} else {
			out = append(out, t.tok.String())
		}
	}
	return out
}

// missingNames lists the identifiers a restored comment names that no
// longer occur anywhere in its package's source today: a sign the text
// describes code that is gone. Only identifiers shaped like Go names with
// an inner capital or a dot are checked, so ordinary words pass.
func missingNames(lines []string, all string) []string {
	var missing []string
	reported := map[string]bool{}
	for _, line := range lines {
		for _, word := range strings.FieldsFunc(line, func(r rune) bool {
			return !(r == '_' || r == '.' || r >= '0' && r <= '9' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z')
		}) {
			word = strings.Trim(word, ".")
			if !goName(word) || reported[word] {
				continue
			}
			name := word
			if i := strings.LastIndexByte(word, '.'); i >= 0 {
				name = word[i+1:]
			}
			if name != "" && !strings.Contains(all, name) {
				reported[word] = true
				missing = append(missing, word)
			}
		}
	}
	return missing
}

// packageSource joins today's source files of one package directory.
func packageSource(today tree) string {
	var source strings.Builder
	seen := map[string]bool{}
	for _, places := range today {
		for _, p := range places {
			if !seen[p.file] {
				seen[p.file] = true
				if src, err := os.ReadFile(p.file); err == nil {
					source.Write(src)
				}
			}
		}
	}
	return source.String()
}

// goName reports whether word looks like a Go identifier rather than an
// English word: camelCase, PascalCase with an inner capital, or pkg.Name.
func goName(word string) bool {
	if word == "" || strings.Contains(word, "..") {
		return false
	}
	if strings.Contains(word, ".") {
		parts := strings.Split(word, ".")
		last := parts[len(parts)-1]
		return len(last) > 0 && last[0] >= 'A' && last[0] <= 'Z' && parts[0] != "" && parts[0][0] >= 'a' && parts[0][0] <= 'z'
	}
	for i := 1; i < len(word); i++ {
		if word[i] >= 'A' && word[i] <= 'Z' && (word[i-1] >= 'a' && word[i-1] <= 'z') {
			return true
		}
	}
	return false
}
