// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package good is a part that keeps the rules.
package good

import "sync"

// Limit is what good exports.
const Limit = 3

// Box guards a number.
type Box struct {
	mu sync.Mutex
	n  int
}

// NewBox builds a Box.
func NewBox(n int) *Box {
	b := &Box{}
	b.n = n
	return b
}

// Add changes the number.
func (b *Box) Add(n int) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.n += n
	return b.n
}

type reader interface{ Read() int }

// From adds what r reads; the caller passes what it has.
func (b *Box) From(r reader) int { return b.Add(r.Read()) }

// Twice doubles n.
func Twice(n int) int { return n * 2 }
