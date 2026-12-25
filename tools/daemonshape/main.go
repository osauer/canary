// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Daemonshape holds internal/daemon and its parts to the shape rules in
// internal-docs/guides/daemon-shape.md. What the code still owes is listed in
// internal/daemon/testdata/shape-debt.txt, and that list only shrinks: a new
// breach fails, and so does an entry the code no longer needs.
//
// The rules it checks, by the section names of the list:
//
//	doc         a part says what it does in its package comment and stands in
//	            the architecture page's table
//	edge        a part imports another part, or a broker client, only where
//	            the [edge] section says so; this section is the design, not
//	            debt, and changes by hand
//	misplaced   a file of the root holds more than maxFree lines of
//	            declarations that never reach Server
//	state       what a type with a lock guards is read or written outside its
//	            methods, its constructors and its own file; a field that is
//	            itself an owner with methods may be reached to call it. Of
//	            Server and the groups it holds by value only mutexes, maps
//	            and channels count, and only those that more than one file
//	            touches: the rest is set once at start, guards itself, or has
//	            one file for its owner
//	global      a package variable changes after it is declared
//	goroutine   a go statement starts work nobody waits for by construction;
//	            one whose function calls Done on a WaitGroup field is waited
//	            for by whoever holds that field
//	write       a part calls a method that sends the broker an order
//	forward     a declaration only renames or passes on what a part exports
//	surface     a part exports a function, constant or variable that no other
//	            package uses, its tests included, or a signature with a type
//	            that has no exported name
//
//	total       the root's lines that need nothing of Server, in all files, and
//	            the methods of Server with the functions that take it; so
//	            neither a split file nor a Server parameter hides a breach
//	lock        which lock is taken while another is held; like [edge] it is
//	            the design, and a cycle in it always fails
//
// The [accepted] section holds breaches that are right as they are, each with
// its reason, and is edited by hand. They no longer count as open.
//
// Both product builds count, default and -tags trading. Run from tools/:
//
//	go run ./daemonshape          check the code against the list
//	go run ./daemonshape -write   shrink the list to what the code still owes
//	go run ./daemonshape -locks   write the [lock] section anew; read its diff
//	go run ./daemonshape -v       print every breach
package main

import (
	"bufio"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/tools/go/packages"
)

const (
	module   = "github.com/osauer/canary/v5"
	rootPath = module + "/internal/daemon"
	listPath = "internal/daemon/testdata/shape-debt.txt"
	archPath = "docs/docs/internals/architecture.md"

	// maxFree is how many lines that need nothing of the daemon a root file
	// may keep beside their caller.
	maxFree = 150
)

// sections are the list's sections in the order they are written.
var sections = []string{"edge", "doc", "misplaced", "state", "global", "goroutine", "write", "forward", "surface", "total", "lock"}

// brokerWrite matches the connector methods that place, cancel, stage or
// preview an order; scripts/test-sim-scope.sh uses the same names.
var brokerWrite = regexp.MustCompile(`^(Submit(Paper)?Order|Cancel(Paper)?Order|StageOrder|PlaceOrder|PreviewOrderWhatIf)`)

func main() {
	root := flag.String("C", "..", "Canary repository root")
	write := flag.Bool("write", false, "shrink the list to what the code still owes")
	verbose := flag.Bool("v", false, "print every breach")
	locks := flag.Bool("locks", false, "write the list's lock order anew from the code")
	flag.Parse()
	if err := run(*root, *write || *locks, *locks, *verbose); err != nil {
		fmt.Fprintln(os.Stderr, "daemonshape:", err)
		os.Exit(1)
	}
}

// debt is section -> entry -> count.
type debt map[string]map[string]int

func (d debt) add(section, entry string, n int) {
	if d[section] == nil {
		d[section] = map[string]int{}
	}
	d[section][entry] += n
}

func run(root string, write, locks, verbose bool) error {
	now := debt{}
	used, err := testUses(root)
	if err != nil {
		return err
	}
	builds := map[string][]*packages.Package{}
	for _, tags := range []string{"", "trading"} {
		pkgs, err := load(root, tags)
		if err != nil {
			return fmt.Errorf("build %q: %w", tags, err)
		}
		builds[tags] = pkgs
		uses(pkgs, used) // an export only one build uses is used
	}
	for _, tags := range []string{"", "trading"} {
		b, err := analyse(root, builds[tags], used)
		if err != nil {
			return fmt.Errorf("build %q: %w", tags, err)
		}
		for section, entries := range b {
			for e, n := range entries {
				if n > now[section][e] {
					now.add(section, e, n-now[section][e])
				}
			}
		}
	}
	if c := cyclesIn(now["lock"]); len(c) > 0 {
		return errors.New("locks are taken in a circle:\n" + strings.Join(c, "\n"))
	}
	path := filepath.Join(root, listPath)
	recorded, accepted, err := readList(path)
	if err != nil && !(write && errors.Is(err, os.ErrNotExist)) {
		return err
	}
	if err := accepted.apply(now); err != nil {
		return err
	}
	for _, s := range sections[1:] {
		total := 0
		for _, n := range now[s] {
			total += n
		}
		fmt.Printf("daemonshape: %-9s %4d entries, %6d\n", s, len(now[s]), total)
		if verbose {
			for _, e := range slices.Sorted(maps.Keys(now[s])) {
				fmt.Printf("\t%s %d\n", e, now[s][e])
			}
		}
	}
	fmt.Printf("daemonshape: accepted  %4d entries\n", len(accepted))
	if write {
		if len(recorded) > 0 {
			if locks {
				recorded["lock"] = now["lock"]
			}
			if p := grown(now, recorded); len(p) > 0 {
				return errors.New("the list only shrinks:\n" + strings.Join(p, "\n"))
			}
			now["edge"] = recorded["edge"]
		}
		return writeList(path, now, accepted)
	}
	problems := append(grown(now, recorded), stale(now, recorded)...)
	if len(problems) > 0 {
		return errors.New("\n" + strings.Join(problems, "\n") + "\nthe rules: internal-docs/guides/daemon-shape.md")
	}
	return nil
}

// exception is a breach that is right as it is.
type exception struct {
	section, entry string
	count          int
	reason         string
}

type exceptions []exception

// apply takes the accepted breaches off what the code owes. An exception the
// code has outgrown fails like any other entry, and so does one it no longer
// needs.
func (x exceptions) apply(d debt) error {
	var p []string
	for _, e := range x {
		if n := d[e.section][e.entry]; n > e.count || n == 0 {
			p = append(p, fmt.Sprintf("accepted %s: %s is %d in the code, %d in the list: look at it again", e.section, e.entry, n, e.count))
			continue
		}
		delete(d[e.section], e.entry)
	}
	if len(p) > 0 {
		return errors.New("\n" + strings.Join(p, "\n"))
	}
	return nil
}

func grown(now, recorded debt) []string {
	var p []string
	for _, s := range sections {
		for _, e := range slices.Sorted(maps.Keys(now[s])) {
			if n, r := now[s][e], recorded[s][e]; n > r {
				p = append(p, fmt.Sprintf("%s: %s %d, allowed %d", s, e, n, r))
			}
		}
	}
	return p
}

func stale(now, recorded debt) []string {
	var p []string
	for _, s := range sections {
		if s == "total" {
			continue // every small edit moves it; -write takes it down
		}
		for _, e := range slices.Sorted(maps.Keys(recorded[s])) {
			if n, r := now[s][e], recorded[s][e]; n < r {
				p = append(p, fmt.Sprintf("%s: %s is down to %d from %d: shrink the list (edge by hand, lock with -locks, the rest with go -C tools run ./daemonshape -write)", s, e, n, r))
			}
		}
	}
	return p
}

func load(root, tags string) ([]*packages.Package, error) {
	cfg := &packages.Config{Mode: packages.LoadSyntax, Dir: root}
	if tags != "" {
		cfg.BuildFlags = []string{"-tags=" + tags}
	}
	pkgs, err := packages.Load(cfg, "./internal/...", "./cmd/...", "./pkg/...")
	if err != nil {
		return nil, err
	}
	if packages.PrintErrors(pkgs) > 0 {
		return nil, errors.New("package errors")
	}
	return pkgs, nil
}

func analyse(root string, pkgs []*packages.Package, used map[export]bool) (debt, error) {
	arch, err := os.ReadFile(filepath.Join(root, archPath))
	if err != nil {
		return nil, err
	}
	d := debt{}
	surface(pkgs, used, d)
	graph := newLockGraph()
	inDaemon := func(p *packages.Package) bool {
		return p.PkgPath == rootPath || strings.HasPrefix(p.PkgPath, rootPath+"/")
	}
	for _, p := range pkgs {
		if inDaemon(p) {
			graph.declare(p)
		}
	}
	for _, p := range pkgs {
		if inDaemon(p) {
			graph.add(p)
		}
	}
	graph.close()
	for e := range graph.edges {
		d.add("lock", e, 1)
	}
	for _, p := range pkgs {
		name, part := strings.CutPrefix(p.PkgPath, rootPath+"/")
		importer := name
		if !part {
			importer = strings.TrimPrefix(p.PkgPath, module+"/")
		}
		for path := range p.Imports {
			to, isPart := strings.CutPrefix(path, rootPath+"/")
			client := part && (path == module+"/pkg/ibkr" || path == module+"/pkg/futu")
			switch {
			case client:
				d.add("edge", importer+" -> "+strings.TrimPrefix(path, module+"/"), 1)
			case path == rootPath && part:
				d.add("edge", importer+" -> internal/daemon", 1)
			case isPart && p.PkgPath != rootPath:
				d.add("edge", importer+" -> "+to, 1)
			}
		}
		if !inDaemon(p) {
			continue
		}
		if part {
			if !slices.ContainsFunc(p.Syntax, func(f *ast.File) bool { return f.Doc != nil }) {
				d.add("doc", name+" has no package comment", 1)
			}
			if !strings.Contains(string(arch), "`"+name+"`") {
				d.add("doc", name+" is not in the architecture table", 1)
			}
			brokerWrites(p, name, d)
		} else {
			misplaced(p, d)
			forwards(p, d)
		}
		state(p, d)
		globals(p, d)
		goroutines(p, d)
	}
	return d, nil
}

// where names a file of the daemon: bare in the root, part/file in a part.
func where(p *packages.Package, pos token.Pos) string {
	f := filepath.Base(p.Fset.Position(pos).Filename)
	if name, part := strings.CutPrefix(p.PkgPath, rootPath+"/"); part {
		return name + "/" + f
	}
	return f
}

// recvNamed is the type a method belongs to, nil for a function.
func recvNamed(o types.Object) *types.TypeName {
	fn, ok := o.(*types.Func)
	if !ok || fn.Type().(*types.Signature).Recv() == nil {
		return nil
	}
	return named(fn.Type().(*types.Signature).Recv().Type())
}

func named(t types.Type) *types.TypeName {
	if q, ok := types.Unalias(t).(*types.Pointer); ok {
		t = q.Elem()
	}
	if n, ok := types.Unalias(t).(*types.Named); ok {
		return n.Origin().Obj()
	}
	return nil
}

// decl is one package-level declaration.
type decl struct {
	objs []types.Object
	node ast.Node
}

func decls(p *packages.Package) []decl {
	var out []decl
	for _, f := range p.Syntax {
		for _, x := range f.Decls {
			switch x := x.(type) {
			case *ast.FuncDecl:
				out = append(out, decl{[]types.Object{p.TypesInfo.Defs[x.Name]}, x})
			case *ast.GenDecl:
				for _, s := range x.Specs {
					switch s := s.(type) {
					case *ast.TypeSpec:
						out = append(out, decl{[]types.Object{p.TypesInfo.Defs[s.Name]}, s})
					case *ast.ValueSpec:
						d := decl{node: s}
						for _, n := range s.Names {
							d.objs = append(d.objs, p.TypesInfo.Defs[n])
						}
						out = append(out, d)
					}
				}
			}
		}
	}
	return out
}

// misplaced finds the root's code that never reaches Server, through any
// chain of declarations, and counts its lines by file.
func misplaced(p *packages.Package, d debt) {
	server := p.Types.Scope().Lookup("Server")
	users := map[types.Object][]int{}
	all := decls(p)
	needs := make([]bool, len(all))
	var work []int
	mark := func(i int) {
		if !needs[i] {
			needs[i] = true
			work = append(work, i)
		}
	}
	for i, dd := range all {
		for _, o := range dd.objs {
			if o == server || (o != nil && recvNamed(o) == server) {
				mark(i)
			}
		}
		if holdsServer(dd, server) {
			d.add("total", "methods of Server and functions that take it", 1)
		}
		ast.Inspect(dd.node, func(n ast.Node) bool {
			if id, ok := n.(*ast.Ident); ok {
				if o := p.TypesInfo.Uses[id]; o != nil && o.Pkg() == p.Types {
					if fn, ok := o.(*types.Func); ok {
						o = fn.Origin()
					}
					users[o] = append(users[o], i)
				}
			}
			return true
		})
	}
	for _, i := range users[server] {
		mark(i)
	}
	for len(work) > 0 {
		i := work[len(work)-1]
		work = work[:len(work)-1]
		for _, o := range all[i].objs {
			for _, u := range users[o] {
				mark(u)
			}
		}
	}
	free := map[string]int{}
	for i, dd := range all {
		if !needs[i] {
			free[where(p, dd.node.Pos())] += p.Fset.Position(dd.node.End()).Line - p.Fset.Position(dd.node.Pos()).Line + 1
		}
	}
	for f, n := range free {
		d.add("total", "lines that need nothing of Server", n)
		if n > maxFree {
			d.add("misplaced", f, n)
		}
	}
}

// holdsServer reports whether a function has Server as receiver or parameter.
func holdsServer(dd decl, server types.Object) bool {
	fn, ok := dd.objs[0].(*types.Func)
	if !ok {
		return false
	}
	if recvNamed(fn) == server {
		return true
	}
	for v := range fn.Type().(*types.Signature).Params().Variables() {
		if n := named(v.Type()); n != nil && n == server {
			return true
		}
	}
	return false
}

// guarded reports whether a struct holds a lock or an atomic of its own.
func guarded(s *types.Struct) bool {
	for f := range s.Fields() {
		n := named(f.Type())
		if n == nil || n.Pkg() == nil {
			continue
		}
		if n.Pkg().Path() == "sync/atomic" || n.Pkg().Path() == "sync" && (n.Name() == "Mutex" || n.Name() == "RWMutex") {
			return true
		}
	}
	return false
}

// service reports whether t is a type of this module with methods of its own
// behind a pointer: reaching such a field is how its owner is called.
func service(t types.Type) bool {
	n := named(t)
	if n == nil || n.Pkg() == nil || !strings.HasPrefix(n.Pkg().Path(), module) {
		return false
	}
	if types.IsInterface(n.Type()) {
		return true
	}
	nt, ok := n.Type().(*types.Named)
	if !ok {
		return false
	}
	for m := range nt.Methods() {
		if _, ptr := m.Type().(*types.Signature).Recv().Type().(*types.Pointer); ptr {
			return true
		}
	}
	return false
}

// groups are Server and the structs it holds by value.
func groups(p *packages.Package) map[*types.TypeName]bool {
	g := map[*types.TypeName]bool{}
	t, ok := p.Types.Scope().Lookup("Server").(*types.TypeName)
	if !ok {
		return g
	}
	g[t] = true
	for f := range t.Type().Underlying().(*types.Struct).Fields() {
		if n, ok := types.Unalias(f.Type()).(*types.Named); ok && n.Obj().Pkg() == p.Types {
			g[n.Obj()] = true
		}
	}
	return g
}

// shared reports whether a field is a mutex, a map or a channel: what needs a
// discipline between its users. An atomic, a WaitGroup or a sync.Map keeps
// its own.
func shared(t types.Type) bool {
	switch t.Underlying().(type) {
	case *types.Map, *types.Chan:
		return true
	}
	return isMutex(t)
}

// builds reports whether a function makes a value of t: T{…} or new(T). Only
// then does returning one make it a constructor.
func builds(p *packages.Package, fd *ast.FuncDecl, t *types.TypeName) bool {
	found := false
	ast.Inspect(fd, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CompositeLit:
			found = found || named(p.TypesInfo.Types[n].Type) == t
		case *ast.CallExpr:
			if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "new" && len(n.Args) == 1 {
				found = found || named(p.TypesInfo.Types[n.Args[0]].Type) == t
			}
		}
		return !found
	})
	return found
}

// state counts, per guarded type and file, the uses of what it guards from
// outside: neither its methods, nor its constructors, nor its file.
func state(p *packages.Package, d debt) {
	owner := map[types.Object]*types.TypeName{}
	group := groups(p)
	users := map[types.Object]map[string]bool{} // field -> files that touch it
	for id, o := range p.TypesInfo.Uses {
		if v, ok := o.(*types.Var); ok && v.IsField() {
			if users[v.Origin()] == nil {
				users[v.Origin()] = map[string]bool{}
			}
			users[v.Origin()][where(p, id.Pos())] = true
		}
	}
	for _, n := range p.Types.Scope().Names() {
		t, ok := p.Types.Scope().Lookup(n).(*types.TypeName)
		if !ok || t.IsAlias() {
			continue
		}
		if s, ok := t.Type().Underlying().(*types.Struct); ok && guarded(s) {
			for f := range s.Fields() {
				if !service(f.Type()) && (!group[t] || shared(f.Type()) && len(users[f]) > 1) {
					owner[f] = t
				}
			}
		}
	}
	for _, dd := range decls(p) {
		fd, ok := dd.node.(*ast.FuncDecl)
		if !ok {
			continue
		}
		mine := map[*types.TypeName]bool{recvNamed(dd.objs[0]): true}
		for v := range dd.objs[0].Type().(*types.Signature).Results().Variables() {
			if t := named(v.Type()); t != nil && builds(p, fd, t) {
				mine[t] = true
			}
		}
		inner := map[ast.Expr]bool{} // reached through on the way to a counted field
		ast.Inspect(fd, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || inner[sel] {
				return true
			}
			v, ok := p.TypesInfo.Uses[sel.Sel].(*types.Var)
			if !ok {
				return true
			}
			if t := owner[v.Origin()]; t != nil && !mine[t] && where(p, t.Pos()) != where(p, sel.Pos()) {
				d.add("state", t.Name()+" in "+where(p, sel.Pos()), 1)
				inner[ast.Unparen(sel.X)] = true
			}
			return true
		})
	}
}

// globals finds package variables that change after their declaration: an
// assignment, or a variable whose type holds a lock.
func globals(p *packages.Package, d debt) {
	scope := p.Types.Scope()
	base := func(e ast.Expr) types.Object {
		for {
			switch x := ast.Unparen(e).(type) {
			case *ast.IndexExpr:
				e = x.X
			case *ast.SelectorExpr:
				e = x.X
			case *ast.StarExpr:
				e = x.X
			case *ast.Ident:
				if v, ok := p.TypesInfo.Uses[x].(*types.Var); ok && v.Parent() == scope {
					return v
				}
				return nil
			default:
				return nil
			}
		}
	}
	changed := map[types.Object]bool{}
	for _, dd := range decls(p) {
		if fd, ok := dd.node.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.Name == "init" {
			continue
		}
		ast.Inspect(dd.node, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.AssignStmt:
				for _, l := range n.Lhs {
					changed[base(l)] = true
				}
			case *ast.IncDecStmt:
				changed[base(n.X)] = true
			}
			return true
		})
		for _, o := range dd.objs {
			if v, ok := o.(*types.Var); ok {
				if t := named(v.Type()); t != nil && t.Pkg() != nil && strings.HasPrefix(t.Pkg().Path(), "sync") {
					changed[v] = true
				} else if s, ok := v.Type().Underlying().(*types.Struct); ok && guarded(s) {
					changed[v] = true
				}
			}
		}
	}
	for o := range changed {
		if o != nil {
			d.add("global", o.Name()+" in "+where(p, o.Pos()), 1)
		}
	}
}

// surface finds what a part exports for nobody. A type may be exported
// because a signature names it, so only functions, constants and variables
// count.
func surface(pkgs []*packages.Package, used map[export]bool, d debt) {
	for _, p := range pkgs {
		if !strings.HasPrefix(p.PkgPath, rootPath+"/") {
			continue
		}
		for _, n := range p.Types.Scope().Names() {
			o := p.Types.Scope().Lookup(n)
			for _, m := range hiddenIn(o) {
				d.add("surface", m+" in "+where(p, o.Pos()), 1)
			}
			if _, isType := o.(*types.TypeName); isType || !o.Exported() || used[export{p.PkgPath, n}] {
				continue
			}
			d.add("surface", n+" in "+where(p, o.Pos()), 1)
		}
	}
}

// uses adds what the packages name in one another.
func uses(pkgs []*packages.Package, used map[export]bool) {
	for _, p := range pkgs {
		for _, o := range p.TypesInfo.Uses {
			if o.Pkg() != nil && o.Pkg() != p.Types && o.Parent() == o.Pkg().Scope() {
				used[export{o.Pkg().Path(), o.Name()}] = true
			}
		}
	}
}

// hiddenIn names the exported function, or the exported methods of the
// exported type, that take or return an unexported type of their own part:
// a caller can hold such a value but not name it. An interface does not count:
// it says what the part needs, and the caller passes what it has.
func hiddenIn(o types.Object) []string {
	if !o.Exported() {
		return nil
	}
	var fns []*types.Func
	switch o := o.(type) {
	case *types.Func:
		fns = append(fns, o)
	case *types.TypeName:
		if n, ok := o.Type().(*types.Named); ok && !types.IsInterface(n) {
			for m := range n.Methods() {
				if m.Exported() {
					fns = append(fns, m)
				}
			}
		}
	}
	var out []string
	for _, f := range fns {
		sig := f.Type().(*types.Signature)
		hidden := false
		for _, vars := range []*types.Tuple{sig.Params(), sig.Results()} {
			for v := range vars.Variables() {
				t := types.Unalias(v.Type())
				for {
					e, ok := t.(interface{ Elem() types.Type }) // pointer, slice, array, map, channel
					if !ok {
						break
					}
					t = types.Unalias(e.Elem())
				}
				if n := named(t); n != nil && n.Pkg() == f.Pkg() && !n.Exported() && !types.IsInterface(n.Type()) {
					hidden = true
				}
			}
		}
		if !hidden {
			continue
		}
		if r := recvNamed(f); r != nil {
			out = append(out, r.Name()+"."+f.Name()+" has a hidden type")
		} else {
			out = append(out, f.Name()+" has a hidden type")
		}
	}
	return out
}

type export struct{ path, name string }

// testUses reads what the test files name in other packages. Test files are
// parsed only: an import name in front of a selector settles it.
func testUses(root string) (map[export]bool, error) {
	used := map[export]bool{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, e os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() {
			if n := e.Name(); path != root && (n == "testdata" || n == "node_modules" || strings.HasPrefix(n, ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, "_test.go") {
			return nil
		}
		f, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
		if err != nil {
			return err
		}
		names := map[string]string{}
		for _, i := range f.Imports {
			p, _ := strconv.Unquote(i.Path.Value)
			if !strings.HasPrefix(p, rootPath+"/") {
				continue
			}
			n := p[strings.LastIndexByte(p, '/')+1:]
			if i.Name != nil {
				n = i.Name.Name
			}
			names[n] = p
		}
		if len(names) == 0 {
			return nil
		}
		ast.Inspect(f, func(n ast.Node) bool {
			if s, ok := n.(*ast.SelectorExpr); ok {
				if x, ok := s.X.(*ast.Ident); ok && names[x.Name] != "" {
					used[export{names[x.Name], s.Sel.Name}] = true
				}
			}
			return true
		})
		return nil
	})
	return used, err
}

// waited reports whether a goroutine's own function calls Done on a WaitGroup
// that is a field: the old spelling of the field's Go method.
func waited(p *packages.Package, g *ast.GoStmt) bool {
	lit, ok := g.Call.Fun.(*ast.FuncLit)
	if !ok {
		return false
	}
	found := false
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		c, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Done" {
			return true
		}
		if x, ok := sel.X.(*ast.SelectorExpr); ok {
			if v, ok := p.TypesInfo.Uses[x.Sel].(*types.Var); ok && v.IsField() {
				n := named(v.Type())
				found = found || n != nil && n.Pkg() != nil && n.Pkg().Path() == "sync" && n.Name() == "WaitGroup"
			}
		}
		return true
	})
	return found
}

func goroutines(p *packages.Package, d debt) {
	for _, f := range p.Syntax {
		ast.Inspect(f, func(n ast.Node) bool {
			if g, ok := n.(*ast.GoStmt); ok && !waited(p, g) {
				d.add("goroutine", where(p, g.Pos()), 1)
			}
			return true
		})
	}
}

func brokerWrites(p *packages.Package, name string, d debt) {
	for id, o := range p.TypesInfo.Uses {
		if fn, ok := o.(*types.Func); ok && brokerWrite.MatchString(fn.Name()) && fn.Type().(*types.Signature).Recv() != nil {
			d.add("write", name+" calls "+fn.Name()+" in "+where(p, id.Pos()), 1)
		}
	}
}

// forwards finds root declarations that only rename what a part exports: an
// alias, a constant or variable set to it, or a function whose whole body
// passes its own parameters on.
func forwards(p *packages.Package, d debt) {
	fromPart := func(e ast.Expr) bool {
		sel, ok := ast.Unparen(e).(*ast.SelectorExpr)
		if !ok {
			return false
		}
		o := p.TypesInfo.Uses[sel.Sel]
		if o == nil || o.Pkg() == nil || o.Parent() != o.Pkg().Scope() {
			return false
		}
		return strings.HasPrefix(o.Pkg().Path(), rootPath+"/")
	}
	for _, dd := range decls(p) {
		found := false
		switch x := dd.node.(type) {
		case *ast.TypeSpec:
			found = x.Assign.IsValid() && fromPart(x.Type)
		case *ast.ValueSpec:
			found = len(x.Values) > 0 && !slices.ContainsFunc(x.Values, func(e ast.Expr) bool { return !fromPart(e) })
		case *ast.FuncDecl:
			if x.Recv != nil || x.Body == nil || len(x.Body.List) != 1 {
				break
			}
			var call ast.Expr
			switch s := x.Body.List[0].(type) {
			case *ast.ReturnStmt:
				if len(s.Results) == 1 {
					call = s.Results[0]
				}
			case *ast.ExprStmt:
				call = s.X
			}
			c, ok := call.(*ast.CallExpr)
			if !ok || !fromPart(c.Fun) {
				break
			}
			var params []types.Object
			for _, f := range x.Type.Params.List {
				for _, n := range f.Names {
					params = append(params, p.TypesInfo.Defs[n])
				}
			}
			found = len(params) == len(c.Args)
			for i := range min(len(params), len(c.Args)) {
				id, ok := c.Args[i].(*ast.Ident)
				found = found && ok && p.TypesInfo.Uses[id] == params[i]
			}
		}
		if found {
			d.add("forward", dd.objs[0].Name()+" in "+where(p, dd.node.Pos()), 1)
		}
	}
}

const header = `# What internal/daemon still owes the rules in
# internal-docs/guides/daemon-shape.md, found from the code by
# tools/daemonshape. Each line is an entry and its count. Everything but
# [edge] only shrinks: make daemon-shape-check fails on a new or larger entry
# and on one the code no longer needs. Shrink it with:
#	go -C tools run ./daemonshape -write
# [edge] is the design: which part may import which other part or a broker
# client, and who outside the daemon may import a part. Edit it by hand.
# [lock] is which lock is taken while another is held. A new pair fails until
# you have read it and run: go -C tools run ./daemonshape -locks
# [accepted] holds breaches that are right as they are, by hand too:
#	<section>: <entry> <count> # <reason>
`

func writeList(path string, d debt, accepted exceptions) error {
	var b strings.Builder
	b.WriteString(header)
	for _, s := range sections {
		fmt.Fprintf(&b, "\n[%s]\n", s)
		for _, e := range slices.Sorted(maps.Keys(d[s])) {
			fmt.Fprintf(&b, "%s %d\n", e, d[s][e])
		}
	}
	b.WriteString("\n[accepted]\n")
	for _, x := range accepted {
		fmt.Fprintf(&b, "%s: %s %d # %s\n", x.section, x.entry, x.count, x.reason)
	}
	return os.WriteFile(path, []byte(b.String()), 0o644)
}

func readList(path string) (debt, exceptions, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	d, section := debt{}, ""
	var accepted exceptions
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if s, ok := strings.CutPrefix(line, "["); ok {
			section = strings.TrimSuffix(s, "]")
			if section != "accepted" && !slices.Contains(sections, section) {
				return nil, nil, fmt.Errorf("%s: unknown section %q", path, section)
			}
			continue
		}
		x := exception{section: section}
		if section == "accepted" {
			var ok, reasoned bool
			x.section, line, ok = strings.Cut(line, ": ")
			line, x.reason, reasoned = strings.Cut(line, " # ")
			if !ok || !reasoned || x.reason == "" || x.section == "edge" || x.section == "lock" || x.section == "total" || !slices.Contains(sections, x.section) {
				return nil, nil, fmt.Errorf("%s: accepted entry %q needs a section and a reason", path, sc.Text())
			}
		}
		i := strings.LastIndexByte(line, ' ')
		if section == "" || i < 0 {
			return nil, nil, fmt.Errorf("%s: stray line %q", path, line)
		}
		x.entry = line[:i]
		if x.count, err = strconv.Atoi(line[i+1:]); err != nil {
			return nil, nil, fmt.Errorf("%s: %q has no count", path, line)
		}
		if section == "accepted" {
			accepted = append(accepted, x)
		} else {
			d.add(section, x.entry, x.count)
		}
	}
	return d, accepted, sc.Err()
}
