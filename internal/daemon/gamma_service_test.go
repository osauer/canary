// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The daemon calls Start after every handshake. Only the first call may kick a
// compute, and without a connector that kick computes nothing.
func TestGammaStartKicksOnceAndNeedsAConnector(t *testing.T) {
	deps := testGammaDeps(t, &gammaCaptureLog{})
	var callers []string
	deps.Connector = func(caller string) *ibkrlib.Connector {
		callers = append(callers, caller)
		return nil
	}
	s := newGammaService("", deps)
	s.Start(t.Context())
	s.Start(t.Context())
	if len(callers) != 1 || callers[0] != "startup" {
		t.Fatalf("connector asked for by %v, want one startup kick", callers)
	}
	if s.IsComputing() {
		t.Fatal("a kick without a connector started a compute")
	}
	if env := s.snapshotCurrent(rpc.GammaZeroScopeCombined, time.Now); env.Status != rpc.GammaZeroStatusCold {
		t.Fatalf("status = %s, want cold", env.Status)
	}
}

// With the options session closed and no gamma result held, the spot comes from
// the previous close the daemon retains.
func TestGammaClosedSessionSpotFallsBackToThePreviousClose(t *testing.T) {
	deps := testGammaDeps(t, &gammaCaptureLog{})
	deps.PrevClose = func(symbol string, _ time.Time) float64 {
		if symbol != "SPY" {
			t.Fatalf("previous close asked for %q, want SPY", symbol)
		}
		return 585.25
	}
	if got := newGammaService("", deps).lastOptionsSessionSpot("spy ", time.Now()); got != 585.25 {
		t.Fatalf("lastOptionsSessionSpot = %.2f, want 585.25", got)
	}
}
