// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package daemon is the fixture's root.
package daemon

import (
	"sync"

	"github.com/osauer/canary/v5/internal/daemon/good"
)

// Server is the running daemon.
type Server struct {
	cache cacheRuntime
	box   *good.Box
}

type cacheRuntime struct {
	mu   sync.Mutex
	rows map[string]int
	wg   sync.WaitGroup
}

func (c *cacheRuntime) get(k string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.rows[k]
}

const limit = good.Limit

func twice(n int) int { return good.Twice(n) }

// Handle asks both owners, which is allowed.
func (s *Server) Handle(k string) int { return twice(s.cache.get(k)) + s.box.Add(limit) }
