// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"go/ast"
	"go/types"
	"maps"
	"slices"
	"strings"

	"golang.org/x/tools/go/cfg"
	"golang.org/x/tools/go/packages"
)

// lockGraph is which lock may be taken while which other one is held, in the
// root and its parts: "a -> b" with the place that shows it. Within each
// function body it walks the control-flow graph (golang.org/x/tools/go/cfg)
// using forward may-hold dataflow, so an early-return branch that unlocks and
// exits does not hide the lock still held on the fallthrough path. Across
// functions it follows direct calls.
type lockGraph struct {
	names  map[types.Object]string // a mutex field or variable -> its name
	edges  map[string]string
	direct map[string]map[string]bool // function -> locks it takes itself
	calls  map[string]map[string]bool
	held   []heldCall
}

type heldCall struct {
	locks []string
	fn    string
	at    string
}

func newLockGraph() *lockGraph {
	return &lockGraph{
		names:  map[types.Object]string{},
		edges:  map[string]string{},
		direct: map[string]map[string]bool{},
		calls:  map[string]map[string]bool{},
	}
}

func isMutex(t types.Type) bool {
	n := named(t)
	return n != nil && n.Pkg() != nil && n.Pkg().Path() == "sync" && (n.Name() == "Mutex" || n.Name() == "RWMutex")
}

// prefix is the part's name and a dot, empty for the root.
func prefix(p *types.Package) string {
	if name, part := strings.CutPrefix(p.Path(), rootPath+"/"); part {
		return name + "."
	}
	return ""
}

// declare names the mutexes of one package.
func (g *lockGraph) declare(p *packages.Package) {
	for _, n := range p.Types.Scope().Names() {
		switch o := p.Types.Scope().Lookup(n).(type) {
		case *types.Var:
			if isMutex(o.Type()) {
				g.names[o] = prefix(p.Types) + n
			}
		case *types.TypeName:
			if s, ok := o.Type().Underlying().(*types.Struct); ok && !o.IsAlias() {
				for f := range s.Fields() {
					if isMutex(f.Type()) {
						g.names[f] = prefix(p.Types) + n + "." + f.Name()
					}
				}
			}
		}
	}
}

// lockCall names the lock a call takes or releases.
func (g *lockGraph) lockCall(p *packages.Package, c *ast.CallExpr) (lock, op string) {
	sel, ok := c.Fun.(*ast.SelectorExpr)
	if !ok {
		return "", ""
	}
	switch op = sel.Sel.Name; op {
	case "Lock", "RLock", "Unlock", "RUnlock":
	default:
		return "", ""
	}
	if fn, ok := p.TypesInfo.Uses[sel.Sel].(*types.Func); !ok || fn.Pkg() == nil || fn.Pkg().Path() != "sync" {
		return "", ""
	}
	t := p.TypesInfo.Types[sel.X].Type
	if !isMutex(t) { // embedded
		if n := named(t); n != nil {
			return prefix(n.Pkg()) + n.Name() + ".(embedded)", op
		}
		return "", ""
	}
	var id *ast.Ident
	switch x := ast.Unparen(sel.X).(type) {
	case *ast.SelectorExpr:
		id = x.Sel
	case *ast.Ident:
		id = x
	default:
		return "", ""
	}
	o := p.TypesInfo.Uses[id]
	if v, ok := o.(*types.Var); ok {
		o = v.Origin()
	}
	if n := g.names[o]; n != "" {
		return n, op
	}
	return "", "" // a local mutex cannot be held across functions by name
}

func set(m map[string]map[string]bool, k, v string) {
	if m[k] == nil {
		m[k] = map[string]bool{}
	}
	m[k][v] = true
}

func mayReturnCall(call *ast.CallExpr) bool {
	if id, ok := ast.Unparen(call.Fun).(*ast.Ident); ok && id.Name == "panic" {
		return false
	}
	return true
}

// read records what one function body takes and calls over its control-flow
// graph. A closure or goroutine literal is analysed as a body of its own.
func (g *lockGraph) read(p *packages.Package, owner string, body *ast.BlockStmt) {
	if body == nil {
		return
	}
	deferred := map[*ast.CallExpr]bool{}
	deferredLits := map[*ast.FuncLit]bool{}
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit:
			return false
		case *ast.GoStmt:
			if lit, ok := x.Call.Fun.(*ast.FuncLit); ok {
				g.read(p, owner+"$go"+p.Fset.Position(x.Pos()).String(), lit.Body)
			}
			return false
		case *ast.DeferStmt:
			deferred[x.Call] = true
			if lit, ok := x.Call.Fun.(*ast.FuncLit); ok {
				deferredLits[lit] = true
			}
			return false
		}
		return true
	})

	// Analyse non-goroutine nested closures separately so locks inside a
	// callback do not leak into or inherit the outer stack frame.
	ast.Inspect(body, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.GoStmt:
			return false
		case *ast.FuncLit:
			if !deferredLits[x] {
				g.read(p, owner+"$"+where(p, x.Pos())+p.Fset.Position(x.Pos()).String(), x.Body)
			}
			return false
		}
		return true
	})

	flow := cfg.New(body, mayReturnCall)
	if len(flow.Blocks) == 0 {
		return
	}
	preds := make([][]int32, len(flow.Blocks))
	for _, b := range flow.Blocks {
		if !b.Live {
			continue
		}
		for _, succ := range b.Succs {
			if succ.Live {
				preds[succ.Index] = append(preds[succ.Index], b.Index)
			}
		}
	}

	in := make([]map[string]bool, len(flow.Blocks))
	out := make([]map[string]bool, len(flow.Blocks))
	for i := range flow.Blocks {
		in[i] = map[string]bool{}
		out[i] = map[string]bool{}
	}

	for changed := true; changed; {
		changed = false
		for _, b := range flow.Blocks {
			if !b.Live {
				continue
			}
			curIn := map[string]bool{}
			for _, pi := range preds[b.Index] {
				for k := range out[pi] {
					curIn[k] = true
				}
			}
			in[b.Index] = curIn
			nextOut := g.stepCFGBlock(p, owner, b, maps.Clone(curIn), deferred, false)
			if !maps.Equal(out[b.Index], nextOut) {
				out[b.Index] = nextOut
				changed = true
			}
		}
	}

	for _, b := range flow.Blocks {
		if !b.Live {
			continue
		}
		g.stepCFGBlock(p, owner, b, maps.Clone(in[b.Index]), deferred, true)
	}
}

func (g *lockGraph) stepCFGBlock(
	p *packages.Package,
	owner string,
	b *cfg.Block,
	held map[string]bool,
	deferred map[*ast.CallExpr]bool,
	record bool,
) map[string]bool {
	for _, node := range b.Nodes {
		g.walkLockNode(p, owner, node, held, deferred, record)
	}
	return held
}

func (g *lockGraph) walkLockNode(
	p *packages.Package,
	owner string,
	root ast.Node,
	held map[string]bool,
	deferred map[*ast.CallExpr]bool,
	record bool,
) {
	switch root.(type) {
	case *ast.DeferStmt, *ast.GoStmt, *ast.FuncLit:
		return
	}
	ast.Inspect(root, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.FuncLit, *ast.GoStmt, *ast.DeferStmt:
			return false
		case *ast.CallExpr:
			g.walkLockNode(p, owner, x.Fun, held, deferred, record)
			for _, arg := range x.Args {
				g.walkLockNode(p, owner, arg, held, deferred, record)
			}
			at := where(p, x.Pos())
			if lock, op := g.lockCall(p, x); lock != "" {
				if op == "Lock" || op == "RLock" {
					if record {
						for h := range held {
							g.edge(h, lock, at)
						}
						set(g.direct, owner, lock)
					}
					held[lock] = true
				} else if !deferred[x] {
					delete(held, lock)
				}
				return false
			}
			if !record {
				return false
			}
			var id *ast.Ident
			switch f := ast.Unparen(x.Fun).(type) {
			case *ast.Ident:
				id = f
			case *ast.SelectorExpr:
				id = f.Sel
			}
			if id == nil {
				return false
			}
			if fn, ok := p.TypesInfo.Uses[id].(*types.Func); ok && fn.Pkg() != nil && (fn.Pkg().Path() == rootPath || strings.HasPrefix(fn.Pkg().Path(), rootPath+"/")) {
				name := fn.Origin().FullName()
				set(g.calls, owner, name)
				if len(held) > 0 {
					g.held = append(g.held, heldCall{slices.Sorted(maps.Keys(held)), name, at})
				}
			}
			return false
		}
		return true
	})
}

func (g *lockGraph) edge(a, b, at string) {
	if a == b {
		return // two instances of one type, or a branch: the race run judges it
	}
	if e := a + " -> " + b; g.edges[e] == "" || at < g.edges[e] {
		g.edges[e] = at
	}
}

func (g *lockGraph) add(p *packages.Package) {
	for _, dd := range decls(p) {
		if fd, ok := dd.node.(*ast.FuncDecl); ok && fd.Body != nil {
			g.read(p, dd.objs[0].(*types.Func).FullName(), fd.Body)
		}
	}
}

// close follows the calls made while a lock is held.
func (g *lockGraph) close() {
	takes := map[string]map[string]bool{}
	for f, ls := range g.direct {
		takes[f] = maps.Clone(ls)
	}
	for changed := true; changed; {
		changed = false
		for f, cs := range g.calls {
			for c := range cs {
				for l := range takes[c] {
					if !takes[f][l] {
						set(takes, f, l)
						changed = true
					}
				}
			}
		}
	}
	for _, h := range g.held {
		for l := range takes[h.fn] {
			for _, a := range h.locks {
				g.edge(a, l, h.at)
			}
		}
	}
}

// circles returns each name that "a -> b" edges lead back to, with one way
// round and what each step was found by.
func circles(edges map[string]string) []string {
	next := map[string][]string{}
	for _, e := range slices.Sorted(maps.Keys(edges)) {
		a, b, _ := strings.Cut(e, " -> ")
		next[a] = append(next[a], b)
	}
	var out []string
	seen := map[string]bool{}
	for _, start := range slices.Sorted(maps.Keys(next)) {
		if seen[start] {
			continue
		}
		from := map[string]string{}
		queue := []string{start}
		for len(queue) > 0 {
			x := queue[0]
			queue = queue[1:]
			for _, y := range next[x] {
				if _, ok := from[y]; ok {
					continue
				}
				from[y] = x
				queue = append(queue, y)
			}
		}
		if _, ok := from[start]; !ok {
			continue
		}
		way := []string{start}
		for x := from[start]; x != start; x = from[x] {
			way = append(way, x)
			seen[x] = true
		}
		way = append(way, start)
		slices.Reverse(way)
		var steps []string
		for i := range len(way) - 1 {
			steps = append(steps, way[i]+" -> "+way[i+1]+" ("+edges[way[i]+" -> "+way[i+1]]+")")
		}
		out = append(out, strings.Join(steps, ", "))
	}
	return out
}

// cyclesIn reads the graph of both builds together.
func cyclesIn(edges map[string]int) []string {
	found := map[string]string{}
	for e := range edges {
		found[e] = "see -v"
	}
	return circles(found)
}
