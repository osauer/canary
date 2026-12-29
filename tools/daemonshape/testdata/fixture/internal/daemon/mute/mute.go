// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mute

import (
	"sync"
	"time"

	"github.com/osauer/canary/v5/pkg/ibkr"
)

// UnusedExportedType is exported by a part for nobody.
type UnusedExportedType struct{}

type secret struct{}

// Reveal returns what its caller cannot name.
func Reveal() []*secret {
	_ = time.Now()
	return nil
}

// Send breaks three rules: it has no package comment above it, it sends an
// order and it makes a raw save.
func Send(c *ibkr.Connector) {
	c.SubmitOrder()
	c.SaveChartCache()
}

// Count starts work on a WaitGroup of its own that it never waits for.
func Count() {
	var wg sync.WaitGroup
	wg.Go(func() {})
}
