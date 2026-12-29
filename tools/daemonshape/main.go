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
//	import      no part imports the root, tests included, and the parts do
//	            not import one another in a circle; neither is ever listed. A
//	            part imports a broker client, and a package outside the daemon
//	            imports a part, only where
//	            internal/daemon/testdata/broker-boundary.txt names it; that
//	            file is changed by hand
//	misplaced   a file of the root holds more than maxFree lines of
//	            declarations that never reach Server, and no declaration of
//	            it names what the preview, the send or the staging of an
//	            order is asked with or answers
//	global      a package variable changes after it is declared
//	goroutine   reported for a reader, never a failure: a go statement starts
//	            work nobody waits for by construction;
//	            one whose function calls Done on a WaitGroup field is waited
//	            for by whoever holds that field, and one that closes or sends
//	            on a channel its starter receives from is waited for there
//	write       a part calls a method that sends the broker an order
//	save        a file outside the store writes a stored document by a raw
//	            write call instead of Store.SaveStateDocument; this one counts
//	            all of internal, cmd and pkg, and canaryvet names a new file
//	forward     a declaration only renames or passes on what a part exports
//	surface     a part exports a function, constant or variable that no other
//	            package uses, its tests included, or a signature with a type
//	            that has no exported name
//
//	total       the root's lines that need nothing of Server, in all files, and
//	            the methods of Server, and of a type that has it for a field,
//	            with the functions that take it; so neither a split file nor
//	            a Server parameter hides a breach
//	lock        locks are taken in a circle: one is taken while another is
//	            held, and somewhere the other way round. A new pair of locks
//	            is no breach and is not listed
//
// The [accepted] section holds breaches that are right as they are, each with
// its reason, and is edited by hand. They no longer count as open. For the
// reported rule it is the record of what was read, and a reason may name a
// defect.
//
// Both product builds count, default and -tags trading. Run from tools/:
//
//	go run ./daemonshape          check the code against the list
//	go run ./daemonshape -write   shrink the list to what the code still owes
//	go run ./daemonshape -locks   print which lock is taken under which other
//	go run ./daemonshape -edges   print which part imports which, for a reader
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
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"
	"golang.org/x/tools/go/packages"
)

const (
	module   = "github.com/osauer/canary/v5"
	rootPath = module + "/internal/daemon"
	listPath = "internal/daemon/testdata/shape-debt.txt"
	gatePath = "internal/daemon/testdata/broker-boundary.txt"
	archPath = "docs/internals/architecture.md"

	// maxFree is how many lines that need nothing of the daemon a root file
	// may keep beside their caller.
	maxFree = 150

	// maxPartFanout is how many sibling daemon parts a part may import before
	// it is tracked in [fanout] and barred from growing further coupling.
	maxPartFanout = 5
)

// sections are the list's sections in the order they are written.
var sections = []string{"doc", "fanout", "misplaced", "global", "clock", "write", "save", "forward", "surface", "total"}

// reported is the rule whose findings are printed for a reader and never fail
// the check: the fact it states is nearly always right, but most of the work it
// finds is sound. Only its [accepted] lines stand in the list.
const reported = "goroutine"

// retired are sections the list no longer has. An older branch can bring one
// back; the check says so and -write drops it.
var retired = []string{"edge", "lock", reported}

// brokerClients are the packages that hold a connection to a broker, with
// what lies below them.
var brokerClients = []string{module + "/pkg/ibkr", module + "/pkg/futu"}

// brokerWrite matches the connector methods that place, cancel, stage or
// preview an order; scripts/test-sim-scope.sh uses the same names.
var brokerWrite = regexp.MustCompile(`^(Submit(Paper)?Order|Cancel(Paper)?Order|StageOrder|PlaceOrder|PreviewOrderWhatIf)`)

// rawSave matches the store's unconditional document writes; tools/canaryvet
// uses the same names.
var rawSave = regexp.MustCompile(`^(CompareAndSwapStateDocument(With(Events|Observations|BoundObservations))?|AppendEventsAtStateRevision|SaveChartCache|SaveSetupCoverage)$`)

func main() {
	root := flag.String("C", "..", "Canary repository root")
	write := flag.Bool("write", false, "shrink the list to what the code still owes")
	verbose := flag.Bool("v", false, "print every breach")
	locks := flag.Bool("locks", false, "print which lock is taken while which other one is held")
	edges := flag.Bool("edges", false, "print which part imports which part or broker client")
	flag.Parse()
	if err := run(os.Stdout, *root, *write, *locks, *edges, *verbose); err != nil {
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

func run(out io.Writer, root string, write, locks, edges, verbose bool) error {
	now, imports, order := debt{}, map[string]bool{}, map[string]string{}
	var (
		used        map[export]bool
		rootImports map[string]bool
		builds      = map[string][]*packages.Package{}
		mu          sync.Mutex
		eg          errgroup.Group
	)
	eg.Go(func() error {
		var err error
		used, rootImports, err = testUses(root)
		return err
	})
	for _, tags := range []string{"", "trading"} {
		eg.Go(func() error {
			pkgs, err := load(root, tags)
			if err != nil {
				return fmt.Errorf("build %q: %w", tags, err)
			}
			mu.Lock()
			builds[tags] = pkgs
			mu.Unlock()
			return nil
		})
	}
	if err := eg.Wait(); err != nil {
		return err
	}
	for _, tags := range []string{"", "trading"} {
		uses(builds[tags], used) // an export only one build uses is used
	}
	var aeg errgroup.Group
	results := map[string]debt{}
	for _, tags := range []string{"", "trading"} {
		aeg.Go(func() error {
			b, taken, err := analyse(root, builds[tags], used)
			if err != nil {
				return fmt.Errorf("build %q: %w", tags, err)
			}
			mu.Lock()
			results[tags] = b
			maps.Copy(imports, daemonImports(builds[tags]))
			maps.Copy(order, taken)
			mu.Unlock()
			return nil
		})
	}
	if err := aeg.Wait(); err != nil {
		return err
	}
	for _, tags := range []string{"", "trading"} {
		for section, entries := range results[tags] {
			for e, n := range entries {
				if n > now[section][e] {
					now.add(section, e, n-now[section][e])
				}
			}
		}
	}
	for part := range rootImports {
		imports[part+" (tests) -> "+rootName] = true
	}
	if edges {
		for _, e := range slices.Sorted(maps.Keys(imports)) {
			fmt.Fprintln(out, e)
		}
	}
	if locks {
		for _, e := range slices.Sorted(maps.Keys(order)) {
			fmt.Fprintf(out, "%s (%s)\n", e, order[e])
		}
	}
	if edges || locks {
		return nil
	}
	boundary, err := readBoundary(filepath.Join(root, gatePath))
	if err != nil {
		return err
	}
	if p := importProblems(imports, boundary); len(p) > 0 {
		return errors.New("\n" + strings.Join(p, "\n") + "\nthe rules: internal-docs/guides/daemon-shape.md")
	}
	if c := circles(order); len(c) > 0 {
		return errors.New("locks are taken in a circle:\n" + strings.Join(c, "\n"))
	}
	path := filepath.Join(root, listPath)
	recorded, accepted, err := readList(path)
	if err != nil {
		return err
	}
	if err := accepted.apply(now); err != nil {
		return err
	}
	for _, s := range sections {
		total := 0
		for _, n := range now[s] {
			total += n
		}
		fmt.Fprintf(out, "daemonshape: %-9s %4d entries, %6d\n", s, len(now[s]), total)
		if verbose {
			for _, e := range slices.Sorted(maps.Keys(now[s])) {
				fmt.Fprintf(out, "\t%s %d\n", e, now[s][e])
			}
		}
	}
	fmt.Fprintf(out, "daemonshape: accepted  %4d entries\n", len(accepted))
	for _, line := range forReader(now, accepted) {
		fmt.Fprintln(out, line)
	}
	for _, e := range slices.Sorted(maps.Keys(now["total"])) {
		if n, r := now["total"][e], recorded["total"][e]; n > r {
			fmt.Fprintf(out, "daemonshape: %s: %d, up from %d (for information)\n", e, n, r)
		}
	}
	if write {
		if len(recorded) > 0 {
			if p := grown(now, recorded); len(p) > 0 {
				return errors.New("the list only shrinks:\n" + strings.Join(p, "\n"))
			}
		}
		return writeList(path, now, accepted)
	}
	problems := slices.Concat(leftover(recorded), grown(now, recorded), stale(now, recorded))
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

// forReader says what the reported rule found: a heading with the number of
// accepted cases, then each file with a case nobody has read, or with fewer
// than its accepted line says.
func forReader(now debt, accepted exceptions) []string {
	var lines []string
	bound, read := map[string]int{}, 0
	for _, x := range accepted {
		if x.section == reported {
			bound[x.entry] += x.count
			read += min(x.count, now[reported][x.entry])
		}
	}
	files := maps.Clone(bound)
	maps.Copy(files, now[reported])
	for _, e := range slices.Sorted(maps.Keys(files)) {
		switch n, r := now[reported][e], bound[e]; {
		case n > r:
			lines = append(lines, fmt.Sprintf("\t%s: %s %d, accepted %d", reported, e, n, r))
		case n < r:
			lines = append(lines, fmt.Sprintf("\t%s: %s is down to %d, accepted %d: correct its [accepted] line", reported, e, n, r))
		}
	}
	return append([]string{fmt.Sprintf("daemonshape: for a reader, not a failure: background work that nothing is seen to wait for at shutdown (%d accepted, not shown)", read)}, lines...)
}

// apply takes the accepted breaches off what the code owes. An exception the
// code has outgrown fails like any other entry, and so does one it no longer
// needs. The reported rule is not held to its lines.
func (x exceptions) apply(d debt) error {
	var p []string
	for _, e := range x {
		if e.section == reported {
			continue
		}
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
		if s == "total" {
			continue // a guide: a sound change may add to it
		}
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
				p = append(p, fmt.Sprintf("%s: %s is down to %d from %d: shrink the list with go -C tools run ./daemonshape -write", s, e, n, r))
			}
		}
	}
	return p
}

// leftover names the retired sections a list still has.
func leftover(recorded debt) []string {
	var p []string
	for _, s := range retired {
		if len(recorded[s]) > 0 {
			p = append(p, fmt.Sprintf("the list has no section [%s] any more; drop it with go -C tools run ./daemonshape -write", s))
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

// analyse reads one build: what it owes, and which lock is taken where while
// which other one is held.
func analyse(root string, pkgs []*packages.Package, used map[export]bool) (debt, map[string]string, error) {
	arch, err := os.ReadFile(filepath.Join(root, archPath))
	if err != nil {
		return nil, nil, err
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
	for _, p := range pkgs {
		rawSaves(p, d)
		name, part := strings.CutPrefix(p.PkgPath, rootPath+"/")
		siblingParts := 0
		for path := range p.Imports {
			if part && strings.HasPrefix(path, rootPath+"/") {
				siblingParts++
			}
		}
		if part && siblingParts > maxPartFanout {
			d.add("fanout", name, siblingParts)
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
			wallClocks(p, d)
		} else {
			misplaced(p, d)
			forwards(p, d)
		}
		globals(p, d)
		goroutines(p, d)
	}
	return d, graph.edges, nil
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

// orderSteps are the requests and replies of the steps that put a new order on
// its way: its preview, its send and its staging. A change and a cancel answer
// with the order's record, which belongs in a part, so they are not here.
var orderSteps = []string{
	"OrderPreviewParams", "OrderPreviewResult",
	"OrderPlaceParams", "OrderPlaceResult",
	"OrderStageParams", "OrderStageResult",
}

// orderTypes are the orderSteps and the types they are made of. A type whose
// name does not speak of an order, such as the contract, is left out: a quote
// and a chart name it too.
func orderTypes(p *packages.Package) map[*types.TypeName]bool {
	out := map[*types.TypeName]bool{}
	rpc := p.Imports[module+"/internal/rpc"]
	if rpc == nil {
		return out
	}
	var collect func(t types.Type)
	collect = func(t types.Type) {
		t = types.Unalias(t)
		if e, ok := t.(interface{ Elem() types.Type }); ok { // pointer, slice, array, map
			collect(e.Elem())
			return
		}
		n := named(t)
		if n == nil || out[n] || !strings.Contains(n.Name(), "Order") {
			return
		}
		out[n] = true
		if s, ok := n.Type().Underlying().(*types.Struct); ok {
			for f := range s.Fields() {
				collect(f.Type())
			}
		}
	}
	for _, name := range orderSteps {
		if o := rpc.Types.Scope().Lookup(name); o != nil {
			collect(o.Type())
		}
	}
	return out
}

// misplaced finds the root's code that never reaches Server, through any
// chain of declarations, and counts its lines by file. A file with a
// declaration that names one of the orderTypes holds a check or a term of an
// order, which stays in the root beside the send, and is not counted.
func misplaced(p *packages.Package, d debt) {
	server := p.Types.Scope().Lookup("Server")
	order, orderFile := orderTypes(p), map[string]bool{}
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
				o := p.TypesInfo.Uses[id]
				if t, ok := o.(*types.TypeName); ok && order[named(t.Type())] {
					orderFile[where(p, id.Pos())] = true
				}
				if o != nil && o.Pkg() == p.Types {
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
		if n > maxFree && !orderFile[f] {
			d.add("misplaced", f, n)
		}
	}
}

// holdsServer reports whether a function has Server (or any type transitively
// carrying Server) as receiver or parameter.
func holdsServer(dd decl, server types.Object) bool {
	if server == nil {
		return false
	}
	fn, ok := dd.objs[0].(*types.Func)
	if !ok {
		return false
	}
	sig := fn.Type().(*types.Signature)
	if sig.Recv() != nil && typeCarriesServer(sig.Recv().Type(), server, map[types.Type]bool{}) {
		return true
	}
	for v := range sig.Params().Variables() {
		if typeCarriesServer(v.Type(), server, map[types.Type]bool{}) {
			return true
		}
	}
	return false
}

// typeCarriesServer reports whether t is Server or transitively holds Server
// through pointers, containers, nested structs, or function signatures.
func typeCarriesServer(t types.Type, server types.Object, seen map[types.Type]bool) bool {
	if t == nil {
		return false
	}
	t = types.Unalias(t)
	if n := named(t); n != nil && n == server {
		return true
	}
	if seen[t] {
		return false
	}
	seen[t] = true
	switch u := t.Underlying().(type) {
	case *types.Pointer:
		return typeCarriesServer(u.Elem(), server, seen)
	case *types.Slice:
		return typeCarriesServer(u.Elem(), server, seen)
	case *types.Array:
		return typeCarriesServer(u.Elem(), server, seen)
	case *types.Chan:
		return typeCarriesServer(u.Elem(), server, seen)
	case *types.Map:
		return typeCarriesServer(u.Key(), server, seen) || typeCarriesServer(u.Elem(), server, seen)
	case *types.Struct:
		for f := range u.Fields() {
			if typeCarriesServer(f.Type(), server, seen) {
				return true
			}
		}
	case *types.Signature:
		for v := range u.Params().Variables() {
			if typeCarriesServer(v.Type(), server, seen) {
				return true
			}
		}
		for v := range u.Results().Variables() {
			if typeCarriesServer(v.Type(), server, seen) {
				return true
			}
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
			case *ast.CallExpr: // atomic.AddInt64(&v, 1)
				if sel, ok := n.Fun.(*ast.SelectorExpr); ok && len(n.Args) > 0 {
					fn, _ := p.TypesInfo.Uses[sel.Sel].(*types.Func)
					if u, ok := n.Args[0].(*ast.UnaryExpr); ok && u.Op == token.AND && fn != nil && fn.Pkg() != nil && fn.Pkg().Path() == "sync/atomic" {
						changed[base(u.X)] = true
					}
				}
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

// surface finds what a part exports for nobody: functions, constants,
// variables, and exported types neither named outside the part nor reachable
// through the signature or fields of a used export.
func surface(pkgs []*packages.Package, used map[export]bool, d debt) {
	for _, p := range pkgs {
		if !strings.HasPrefix(p.PkgPath, rootPath+"/") {
			continue
		}
		liveTypes := reachablePartTypes(p, used)
		for _, n := range p.Types.Scope().Names() {
			o := p.Types.Scope().Lookup(n)
			for _, m := range hiddenIn(o) {
				d.add("surface", m+" in "+where(p, o.Pos()), 1)
			}
			if !o.Exported() {
				continue
			}
			if tn, isType := o.(*types.TypeName); isType {
				if !liveTypes[tn] {
					d.add("surface", n+" in "+where(p, o.Pos()), 1)
				}
				continue
			}
			if used[export{p.PkgPath, n}] {
				continue
			}
			d.add("surface", n+" in "+where(p, o.Pos()), 1)
		}
	}
}

func reachablePartTypes(p *packages.Package, used map[export]bool) map[*types.TypeName]bool {
	live := map[*types.TypeName]bool{}
	var queue []*types.TypeName
	seenTypes := map[types.Type]bool{}

	var collect func(t types.Type)
	collect = func(t types.Type) {
		if t == nil {
			return
		}
		t = types.Unalias(t)
		if seenTypes[t] {
			return
		}
		seenTypes[t] = true
		if namedType, ok := t.(*types.Named); ok {
			if tn := namedType.Origin().Obj(); tn != nil && tn.Pkg() == p.Types && tn.Exported() && !live[tn] {
				live[tn] = true
				queue = append(queue, tn)
			}
			if targs := namedType.TypeArgs(); targs != nil {
				for i := range targs.Len() {
					collect(targs.At(i))
				}
			}
		}
		switch u := t.Underlying().(type) {
		case *types.Pointer:
			collect(u.Elem())
		case *types.Slice:
			collect(u.Elem())
		case *types.Array:
			collect(u.Elem())
		case *types.Chan:
			collect(u.Elem())
		case *types.Map:
			collect(u.Key())
			collect(u.Elem())
		case *types.Signature:
			for v := range u.Params().Variables() {
				collect(v.Type())
			}
			for v := range u.Results().Variables() {
				collect(v.Type())
			}
		}
	}

	for _, n := range p.Types.Scope().Names() {
		o := p.Types.Scope().Lookup(n)
		if !o.Exported() || !used[export{p.PkgPath, n}] {
			continue
		}
		if tn, isType := o.(*types.TypeName); isType {
			if !live[tn] {
				live[tn] = true
				queue = append(queue, tn)
			}
			continue
		}
		collect(o.Type())
	}

	for len(queue) > 0 {
		tn := queue[0]
		queue = queue[1:]
		collect(tn.Type())
		if namedType, ok := types.Unalias(tn.Type()).(*types.Named); ok {
			for m := range namedType.Methods() {
				if m.Exported() {
					collect(m.Type())
				}
			}
		}
		switch u := tn.Type().Underlying().(type) {
		case *types.Struct:
			for f := range u.Fields() {
				if f.Exported() {
					collect(f.Type())
				}
			}
		case *types.Interface:
			for m := range u.Methods() {
				if m.Exported() {
					collect(m.Type())
				}
			}
		}
	}
	return live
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

// testUses reads what the test files name in other packages, and which parts'
// test files import the root. Test files are parsed only: an import name in
// front of a selector settles it.
func testUses(root string) (map[export]bool, map[string]bool, error) {
	used := map[export]bool{}
	rootImports := map[string]bool{}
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
		if dir, ok := strings.CutPrefix(filepath.ToSlash(filepath.Dir(path)), filepath.ToSlash(filepath.Join(root, "internal/daemon"))+"/"); ok {
			for _, i := range f.Imports {
				if i.Path.Value == strconv.Quote(rootPath) {
					rootImports[dir] = true
				}
			}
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
	return used, rootImports, err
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

// collected reports whether the function that starts a goroutine receives from
// a channel the goroutine closes or sends on, itself or in a function it
// returns. in is the outermost function around the go statement.
func collected(p *packages.Package, in ast.Node, g *ast.GoStmt) bool {
	lit, ok := g.Call.Fun.(*ast.FuncLit)
	if !ok {
		return false
	}
	variable := func(e ast.Expr) types.Object {
		if id, ok := ast.Unparen(e).(*ast.Ident); ok {
			return p.TypesInfo.Uses[id]
		}
		return nil
	}
	gives := map[types.Object]bool{}
	ast.Inspect(lit.Body, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.SendStmt:
			gives[variable(n.Chan)] = true
		case *ast.CallExpr:
			if id, ok := n.Fun.(*ast.Ident); ok && id.Name == "close" && len(n.Args) == 1 {
				gives[variable(n.Args[0])] = true
			}
		}
		return true
	})
	delete(gives, nil)
	found := false
	ast.Inspect(in, func(n ast.Node) bool {
		if n == g {
			return false
		}
		switch n := n.(type) {
		case *ast.UnaryExpr:
			found = found || n.Op == token.ARROW && gives[variable(n.X)]
		case *ast.RangeStmt:
			found = found || gives[variable(n.X)]
		}
		return true
	})
	return found
}

// unwaited reports a WaitGroup.Go call on a variable of the function itself
// that the function never waits for. A group it was given is its caller's.
func unwaited(p *packages.Package, in ast.Node, c *ast.CallExpr) bool {
	from := in.Pos()
	if fd, ok := in.(*ast.FuncDecl); ok && fd.Body != nil {
		from = fd.Body.Pos()
	}
	local := func(c *ast.CallExpr, method string) types.Object {
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != method {
			return nil
		}
		id, ok := ast.Unparen(sel.X).(*ast.Ident)
		if !ok {
			return nil
		}
		v, ok := p.TypesInfo.Uses[id].(*types.Var)
		if !ok || v.Pos() < from || v.Pos() > in.End() {
			return nil
		}
		if n := named(v.Type()); n == nil || n.Pkg() == nil || n.Pkg().Path() != "sync" || n.Name() != "WaitGroup" {
			return nil
		}
		return v
	}
	group := local(c, "Go")
	if group == nil {
		return false
	}
	found := false
	ast.Inspect(in, func(n ast.Node) bool {
		if w, ok := n.(*ast.CallExpr); ok && local(w, "Wait") == group {
			found = true
		}
		return !found
	})
	return !found
}

func goroutines(p *packages.Package, d debt) {
	for _, dd := range decls(p) {
		ast.Inspect(dd.node, func(n ast.Node) bool {
			if c, ok := n.(*ast.CallExpr); ok && unwaited(p, dd.node, c) {
				d.add("goroutine", where(p, c.Pos()), 1)
			}
			if g, ok := n.(*ast.GoStmt); ok && !waited(p, g) && !collected(p, dd.node, g) {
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

// rawSaves counts the raw document writes of a package outside the store, by
// file from the repository root.
func rawSaves(p *packages.Package, d debt) {
	if p.PkgPath == rootPath+"/corestore" {
		return
	}
	for id, o := range p.TypesInfo.Uses {
		if fn, ok := o.(*types.Func); ok && rawSave.MatchString(fn.Name()) && fn.Type().(*types.Signature).Recv() != nil {
			file := filepath.Base(p.Fset.Position(id.Pos()).Filename)
			d.add("save", strings.TrimPrefix(p.PkgPath, module+"/")+"/"+file, 1)
		}
	}
}

func wallClocks(p *packages.Package, d debt) {
	for id, o := range p.TypesInfo.Uses {
		fn, ok := o.(*types.Func)
		if !ok || fn.Pkg() == nil || fn.Pkg().Path() != "time" {
			continue
		}
		switch fn.Name() {
		case "Now", "Since", "Until":
			d.add("clock", where(p, id.Pos()), 1)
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
# tools/daemonshape. Each line is an entry and its count. The list only
# shrinks: make daemon-shape-check fails on a new or larger entry and on one
# the code no longer needs. Shrink it with:
#	go -C tools run ./daemonshape -write
# [accepted] holds breaches that are right as they are, by hand too:
#	<section>: <entry> <count> # <reason>
# A goroutine line there records what a reader found, a defect included. It
# never fails the check.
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
			if section != "accepted" && !slices.Contains(sections, section) && !slices.Contains(retired, section) {
				return nil, nil, fmt.Errorf("%s: unknown section %q", path, section)
			}
			continue
		}
		x := exception{section: section}
		if section == "accepted" {
			var ok, reasoned bool
			x.section, line, ok = strings.Cut(line, ": ")
			line, x.reason, reasoned = strings.Cut(line, " # ")
			if !ok || !reasoned || x.reason == "" || x.section == "total" || x.section != reported && !slices.Contains(sections, x.section) {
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
