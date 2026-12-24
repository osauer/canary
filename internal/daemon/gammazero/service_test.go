// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammazero

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The daemon calls Start after every handshake. Only the first call may kick a
// compute, and without a connector that kick computes nothing.
func TestGammaStartKicksOnceAndNeedsAConnector(t *testing.T) {
	deps := testDeps(&gammaCaptureLog{})
	var callers []string
	deps.Connector = func(caller string) *ibkrlib.Connector {
		callers = append(callers, caller)
		return nil
	}
	s := New("", deps)
	s.Start(t.Context())
	s.Start(t.Context())
	if len(callers) != 1 || callers[0] != "startup" {
		t.Fatalf("connector asked for by %v, want one startup kick", callers)
	}
	if s.IsComputing() {
		t.Fatal("a kick without a connector started a compute")
	}
	if env := s.Snapshot(rpc.GammaZeroScopeCombined, time.Now); env.Status != rpc.GammaZeroStatusCold {
		t.Fatalf("status = %s, want cold", env.Status)
	}
}

// With the options session closed and no gamma result held, the spot comes from
// the previous close the daemon retains.
func TestGammaClosedSessionSpotFallsBackToThePreviousClose(t *testing.T) {
	deps := testDeps(&gammaCaptureLog{})
	deps.PrevClose = func(symbol string, _ time.Time) float64 {
		if symbol != "SPY" {
			t.Fatalf("previous close asked for %q, want SPY", symbol)
		}
		return 585.25
	}
	if got := New("", deps).lastOptionsSessionSpot("spy ", time.Now()); got != 585.25 {
		t.Fatalf("lastOptionsSessionSpot = %.2f, want 585.25", got)
	}
}

// A read can ask for a compute after the first connection and before Start.
// That compute runs on without its caller, and the context given to Start ends
// it like any other.
func TestGammaStartContextEndsAComputeAskedForBeforeStart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		deps := testDeps(&gammaCaptureLog{})
		deps.HoldUnderlying = func(ctx context.Context, _ string) (func(), error) {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		s := New("", deps)
		request, hangUp := context.WithCancel(t.Context())
		if _, err := s.Read(request, nil, rpc.GammaZeroSPXParams{Force: true}); err != nil {
			t.Fatal(err)
		}
		hangUp()
		synctest.Wait()
		if !s.IsComputing() {
			t.Fatal("the compute ended with the request that asked for it")
		}
		daemon, stop := context.WithCancel(t.Context())
		s.Start(daemon)
		stop()
		synctest.Wait()
		if s.IsComputing() {
			t.Fatal("the compute outlived the context given to Start")
		}
	})
}
