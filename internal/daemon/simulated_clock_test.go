// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/config"
	"github.com/osauer/canary/v3/internal/marketcal"
)

// Only a simulated daemon's executor follows the simulator's clock: with the
// clock advanced an hour, an installed daemon's executor still reads the
// wall clock, and so does a simulated daemon's server.
func TestOnlyASimulatedExecutorFollowsTheSimulatedClock(t *testing.T) {
	t.Cleanup(marketcal.ClearSimulatedSessions)
	if _, err := marketcal.AdvanceSimulatedClock(time.Hour); err != nil {
		t.Fatal(err)
	}
	server := func(simulator bool) *Server {
		cfg := &config.Resolved{}
		cfg.Daemon.SetIdleTimeout(0)
		return New(Options{Config: cfg, Version: "test", Logger: NewLogger(&bytes.Buffer{}, "error"), Simulator: simulator})
	}
	if ahead := time.Until(server(false).tradeProposals.clock()); ahead.Abs() > time.Minute {
		t.Fatalf("an installed daemon's executor is %s off the wall clock", ahead)
	}
	sim := server(true)
	if ahead := time.Until(sim.tradeProposals.clock()); ahead < 59*time.Minute {
		t.Fatalf("a simulated executor is only %s ahead after an hour's advance", ahead)
	}
	if ahead := time.Until(sim.orderNow()); ahead.Abs() > time.Minute {
		t.Fatalf("a simulated daemon's server clock moved %s: only the executor follows the simulator", ahead)
	}
}
