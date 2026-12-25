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

// apart releases a first, and what a goroutine takes is not nested in c.
func (p *pair) apart() {
	p.a.Lock()
	p.a.Unlock()
	p.c.Lock()
	defer p.c.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { p.takeB() })
}

// borrowed returns a pair it was given, which makes it no constructor.
func borrowed(p *cacheRuntime) *cacheRuntime {
	p.rows = nil
	return p
}
