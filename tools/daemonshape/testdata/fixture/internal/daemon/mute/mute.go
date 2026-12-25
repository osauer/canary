// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mute

import (
	"sync"
	"sync/atomic"

	"github.com/osauer/canary/v5/internal/daemon/good"
	"github.com/osauer/canary/v5/pkg/ibkr"
)

var last int

type secret struct{}

// Reveal returns what its caller cannot name.
func Reveal() []*secret { return nil }

// Send breaks three rules: it has no package comment above it, it changes a
// package variable and it sends an order.
func Send(c *ibkr.Connector) {
	last = good.Twice(last)
	c.SubmitOrder()
}

var calls int64

// Count changes a package variable through sync/atomic and starts work on a
// WaitGroup of its own that it never waits for.
func Count() {
	atomic.AddInt64(&calls, 1)
	var wg sync.WaitGroup
	wg.Go(func() {})
}
