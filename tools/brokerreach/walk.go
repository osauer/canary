// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"go/token"
	"go/types"

	"golang.org/x/tools/go/callgraph"
	"golang.org/x/tools/go/ssa"
)

// walk collects what one route can reach.
//
// The call graph keeps one node per function, so a call of a function-valued
// parameter has an edge to every value that any caller passes. Followed as
// they stand, those edges join each caller of a shared runner to the jobs of
// all the others. The walk already counts a function value for the function
// that makes it (funcValues), so it follows such a call only when the value
// may have been made outside the walk.
type walk struct {
	graph   *callgraph.Graph
	origins *origins
	stops   map[*ssa.Function]bool
	seen    map[*ssa.Function]bool
	order   []*ssa.Function

	// foreign are the closures that were entered through a value the walk did
	// not see made: what they capture may come from outside as well.
	foreign map[*ssa.Function]bool
	// opaque are the function parameters that may hold a value the walk did
	// not see made.
	opaque map[*ssa.Parameter]bool

	args  []passed
	calls []*callgraph.Edge // calls of a function value, not followed so far
}

// passed is a function handed to a parameter by a call the walk has seen.
type passed struct {
	param *ssa.Parameter
	arg   ssa.Value
}

// reachable lists the functions the roots can reach, not following calls out
// of a stop: the seam and the table builders.
func reachable(graph *callgraph.Graph, origins *origins, roots []*ssa.Function, stops map[*ssa.Function]bool) []*ssa.Function {
	w := &walk{
		graph: graph, origins: origins, stops: stops,
		seen: map[*ssa.Function]bool{}, foreign: map[*ssa.Function]bool{}, opaque: map[*ssa.Parameter]bool{},
	}
	for _, fn := range roots {
		w.enterFromOutside(fn)
	}
	// Each round visits what is new, then asks again about the values that
	// looked known: a value only ever turns from known to unknown.
	for next := 0; ; {
		for ; next < len(w.order); next++ {
			w.visit(w.order[next])
		}
		if !w.recheck() {
			return w.order
		}
	}
}

func (w *walk) enter(fn *ssa.Function) {
	if !w.seen[fn] {
		w.seen[fn] = true
		w.order = append(w.order, fn)
	}
}

// enterValue enters a function made into a value inside the walk: what it
// captures is known, and what it will be called with is not.
func (w *walk) enterValue(fn *ssa.Function) {
	w.enter(fn)
	for _, p := range fn.Params {
		w.opaque[p] = true
	}
}

// enterFromOutside enters a function through a value the walk did not see made.
func (w *walk) enterFromOutside(fn *ssa.Function) {
	w.enterValue(fn)
	w.foreign[fn] = true
}

func (w *walk) visit(fn *ssa.Function) {
	if w.stops[fn] {
		return
	}
	// A closure made here may run wherever it is passed.
	for _, f := range fn.AnonFuncs {
		w.enterValue(f)
	}
	for _, f := range funcValues(fn) {
		w.enterValue(f)
	}
	node := w.graph.Nodes[fn]
	if node == nil {
		return
	}
	for _, e := range node.Out {
		callee := e.Callee.Func
		if !inModule(callee) {
			continue
		}
		switch {
		case e.Site == nil || e.Site.Common().IsInvoke():
			w.enterFromOutside(callee)
		case e.Site.Common().StaticCallee() == callee:
			w.enter(callee)
			for i, p := range callee.Params {
				if isFunc(p.Type()) {
					w.args = append(w.args, passed{p, e.Site.Common().Args[i]})
				}
			}
		default:
			w.calls = append(w.calls, e)
		}
	}
}

// recheck marks the parameters that turn out to hold an unknown value and
// follows the calls of one, and reports whether anything changed.
func (w *walk) recheck() bool {
	changed := false
	args := w.args[:0]
	for _, a := range w.args {
		switch {
		case w.opaque[a.param]:
		case w.known(a.arg):
			args = append(args, a)
		default:
			w.opaque[a.param] = true
			changed = true
		}
	}
	w.args = args
	calls := w.calls[:0]
	for _, e := range w.calls {
		if w.known(e.Site.Common().Value) {
			calls = append(calls, e)
			continue
		}
		w.enterFromOutside(e.Callee.Func)
		changed = true
	}
	w.calls = calls
	return changed
}

// known reports that every function v can hold was made inside the walk, or
// that v is nil.
func (w *walk) known(v ssa.Value) bool {
	o := w.origins.of(v)
	if o.unknown {
		return false
	}
	for p := range o.params {
		if w.opaque[p] {
			return false
		}
	}
	for fn := range o.captured {
		if w.foreign[fn] {
			return false
		}
	}
	return true
}

// origins remembers where function values come from; that does not depend on
// the route, so the walks share it.
type origins struct{ memo map[ssa.Value]*origin }

func newOrigins() *origins { return &origins{memo: map[ssa.Value]*origin{}} }

// origin is where a function value comes from, traced within the function
// that holds it and the functions that one is nested in. A function or a
// closure made there leaves no mark.
type origin struct {
	unknown  bool                    // a field, a global, a call's result: anything not traced
	params   map[*ssa.Parameter]bool // function parameters it may be
	captured map[*ssa.Function]bool  // closures it was captured by on the way
	visited  map[ssa.Value]bool
}

func (o *origins) of(v ssa.Value) *origin {
	got := o.memo[v]
	if got == nil {
		got = &origin{params: map[*ssa.Parameter]bool{}, captured: map[*ssa.Function]bool{}, visited: map[ssa.Value]bool{}}
		got.trace(v)
		o.memo[v] = got
	}
	return got
}

func (o *origin) trace(v ssa.Value) {
	if o.unknown || o.visited[v] {
		return
	}
	o.visited[v] = true
	switch v := v.(type) {
	case *ssa.Function, *ssa.MakeClosure, *ssa.Const:
	case *ssa.Parameter:
		if isFunc(v.Type()) {
			o.params[v] = true
		} else {
			o.unknown = true
		}
	case *ssa.ChangeType:
		o.trace(v.X)
	case *ssa.Phi:
		for _, e := range v.Edges {
			o.trace(e)
		}
	case *ssa.FreeVar:
		for _, b := range o.bindings(v) {
			o.trace(b)
		}
	case *ssa.UnOp:
		if v.Op == token.MUL {
			o.traceVariable(v.X)
		} else {
			o.unknown = true
		}
	default:
		o.unknown = true
	}
}

// traceVariable traces everything stored in the local variable at addr, by
// its function or by a closure that captures it.
func (o *origin) traceVariable(addr ssa.Value) {
	switch a := addr.(type) {
	case *ssa.FreeVar:
		for _, b := range o.bindings(a) {
			o.traceVariable(b)
		}
	case *ssa.Alloc:
		if !o.visited[a] {
			o.visited[a] = true
			o.traceStores(a)
		}
	default:
		o.unknown = true
	}
}

func (o *origin) traceStores(addr ssa.Value) {
	for _, ref := range *addr.Referrers() {
		switch r := ref.(type) {
		case *ssa.Store:
			if r.Addr != addr {
				o.unknown = true // the address itself is stored somewhere
				return
			}
			o.trace(r.Val)
		case *ssa.UnOp, *ssa.DebugRef:
		case *ssa.MakeClosure:
			fn := r.Fn.(*ssa.Function)
			for i, b := range r.Bindings {
				if b == addr {
					o.traceStores(fn.FreeVars[i])
				}
			}
		default:
			o.unknown = true
			return
		}
	}
}

// bindings are the values the enclosing function gives a captured variable.
func (o *origin) bindings(v *ssa.FreeVar) []ssa.Value {
	fn := v.Parent()
	o.captured[fn] = true
	var out []ssa.Value
	if fn.Parent() != nil {
		for _, blk := range fn.Parent().Blocks {
			for _, instr := range blk.Instrs {
				mc, ok := instr.(*ssa.MakeClosure)
				if !ok || mc.Fn != fn {
					continue
				}
				for i, fv := range fn.FreeVars {
					if fv == v {
						out = append(out, mc.Bindings[i])
					}
				}
			}
		}
	}
	if len(out) == 0 {
		o.unknown = true
	}
	return out
}

func isFunc(t types.Type) bool {
	_, ok := t.Underlying().(*types.Signature)
	return ok
}
