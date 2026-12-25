// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import "sync"

type pair struct {
	a, b sync.Mutex
	c    sync.Mutex
}

func (p *pair) takeB() {
	p.b.Lock()
	defer p.b.Unlock()
}

// nested takes b while it holds a, through a call.
func (p *pair) nested() {
	p.a.Lock()
	defer p.a.Unlock()
	p.takeB()
}

// earlyExit releases a only on the abort branch; on the fallthrough path a is
// still held when c is acquired, which a CFG walk finds and a lexical walk
// missed.
func (p *pair) earlyExit(abort bool) {
	p.a.Lock()
	if abort {
		p.a.Unlock()
		return
	}
	p.c.Lock()
	p.c.Unlock()
	p.a.Unlock()
}

// apart releases a first, and what a goroutine takes is not nested in c.
func (p *pair) apart() {
	p.a.Lock()
	p.a.Unlock()
	p.c.Lock()
	defer p.c.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { p.takeB() })
	p.helped(&wg)
	wg.Wait()
}

// helped starts work on a group its caller waits for.
func (p *pair) helped(wg *sync.WaitGroup) { wg.Go(func() {}) }

// borrowed returns a pair it was given, which makes it no constructor.
func borrowed(p *cacheRuntime) *cacheRuntime {
	p.rows = nil
	return p
}
