// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"sync"
	"testing"
	"time"
)

// waitAll returns a func that blocks until n callers arrived, or fails.
func waitAll(t *testing.T, n int) func() {
	var mu sync.Mutex
	arrived, all := 0, make(chan struct{})
	return func() {
		mu.Lock()
		if arrived++; arrived == n {
			close(all)
		}
		mu.Unlock()
		select {
		case <-all:
		case <-time.After(2 * time.Second):
			t.Errorf("only %d of %d ran at once", arrived, n)
		}
	}
}

func TestAddDiscoveryRunsAllFourHorizonsAtOnce(t *testing.T) {
	barrier := waitAll(t, 4)
	addParallel(4, addHorizonSlots, func(int) { barrier() })
}
