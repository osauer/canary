// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"time"

	"github.com/osauer/canary/v3/internal/marketcal"
)

// The simulated clock in a scenario: the executor reads the simulator's
// clock (marketcal.SimulatedNow), and an advance ends a wait the product
// times in minutes without changing the minutes it times. Sessions, quotes
// and the preview gates stay on the wall clock, so a scenario keeps its
// advances inside an open session.

// advance moves the executor's clock forward by by and returns once the
// executor has finished a pass that read the new time.
func (d *simDesk) advance(by time.Duration) {
	d.t.Helper()
	d.t.Cleanup(marketcal.ClearSimulatedSessions)
	from := d.srv.tradeProposals.queuedCycles.Load()
	if _, err := marketcal.AdvanceSimulatedClock(by); err != nil {
		d.t.Fatal(err)
	}
	d.executorPasses(from, 2)
}

// advanceTo moves the executor's clock forward to at.
func (d *simDesk) advanceTo(at time.Time) {
	d.t.Helper()
	d.advance(at.Sub(marketcal.SimulatedNow()))
}

// executorPasses waits until n executor passes have completed after the
// count from. A pass under way at an advance may have read the earlier
// time; the one after it cannot have. The executor is kicked meanwhile, so
// no pass waits out its wall-clock tick.
func (d *simDesk) executorPasses(from, n uint64) {
	d.t.Helper()
	d.waitFor("the executor to act on the advanced clock", time.Minute, func() bool {
		if d.srv.tradeProposals.queuedCycles.Load() >= from+n {
			return true
		}
		d.srv.tradeProposals.Kick()
		time.Sleep(100 * time.Millisecond)
		return false
	})
}
