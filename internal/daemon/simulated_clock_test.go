// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/config"
	"github.com/osauer/canary/v4/internal/marketcal"
)

// Only a simulated daemon's executor follows the simulator's clock: with the
// clock advanced an hour, an installed daemon's executor still reads the
// wall clock, and so does a simulated daemon's server; only a simulated
// daemon's timed waits (after) end on the simulator's clock.
func TestOnlyASimulatedExecutorFollowsTheSimulatedClock(t *testing.T) {
	t.Cleanup(marketcal.ClearSimulatedSessions)
	// An executor that follows the clock, as a simulated daemon's does.
	t.Cleanup(marketcal.OnSimulatedClockAdvance(marketcal.NoteSimulatedExecutorPass))
	if _, err := marketcal.AdvanceSimulatedClock(time.Hour); err != nil {
		t.Fatal(err)
	}
	server := func(simulator bool) *Server {
		cfg := &config.Resolved{}
		cfg.Daemon.SetIdleTimeout(0)
		return New(Options{Config: cfg, Version: "test", Logger: NewLogger(&bytes.Buffer{}, "error"), Simulator: simulator})
	}
	if ahead := time.Until(server(false).engines.tradeProposals.clock()); ahead.Abs() > time.Minute {
		t.Fatalf("an installed daemon's executor is %s off the wall clock", ahead)
	}
	sim := server(true)
	if ahead := time.Until(sim.engines.tradeProposals.clock()); ahead < 59*time.Minute {
		t.Fatalf("a simulated executor is only %s ahead after an hour's advance", ahead)
	}
	if ahead := time.Until(server(false).timedNow()); ahead.Abs() > time.Minute {
		t.Fatalf("an installed daemon's receipts age %s off the wall clock", ahead)
	}
	if ahead := time.Until(sim.timedNow()); ahead < 59*time.Minute {
		t.Fatalf("a simulated daemon's receipts age only %s ahead after an hour's advance", ahead)
	}
	if ahead := time.Until(sim.orderNow()); ahead.Abs() > time.Minute {
		t.Fatalf("a simulated daemon's server clock moved %s: only the executor follows the simulator", ahead)
	}
	// The post-connect order sweep's delay: an installed daemon waits it out
	// on the wall clock; a simulated one ends it when the clock passes it.
	installed, simulated := server(false).after(time.Minute), sim.after(time.Minute)
	if _, err := marketcal.AdvanceSimulatedClock(2 * time.Minute); err != nil {
		t.Fatal(err)
	}
	select {
	case <-simulated:
	case <-time.After(5 * time.Second):
		t.Fatal("a simulated daemon's delay did not end when the clock passed it")
	}
	select {
	case <-installed:
		t.Fatal("an installed daemon's delay ended on the simulator's clock")
	case <-time.After(200 * time.Millisecond):
	}
}
