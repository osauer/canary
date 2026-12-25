// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/setuprecord"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestSetupMarkoutCaptureReadsOnlyInsideTheWindowAndResolvesEachFill(t *testing.T) {
	t.Parallel()
	fillAt := markoutET(t, "2026-10-01 10:00")
	clock := &markoutTestClock{at: fillAt.Add(time.Second)}
	s, _ := newMarkoutTestServer(t, filepath.Join(privateTestDir(t), "daemon.db"), clock)
	var reads atomic.Int32
	target := markoutET(t, "2026-10-01 10:30")
	s.setups.setupMarkouts.quote = func(ctx context.Context, contract rpc.ContractParams, budget time.Duration) (setuprecord.MarkoutQuote, error) {
		reads.Add(1)
		if _, ok := ctx.Deadline(); !ok || budget != setupMarkoutQuoteBudget {
			t.Error("markout read is not bounded by the 5-second budget")
		}
		switch contract.ConID {
		case 9001:
			return setuprecord.MarkoutQuote{Bid: new(10.20), Ask: new(10.25), BidSize: new(500.0), AskSize: new(500.0), AsOf: target.Add(-3 * time.Second), DataType: rpc.MarketDataLive}, nil
		case 9101:
			return setuprecord.MarkoutQuote{}, errSetupMarkoutBrokerUnavailable
		default:
			return setuprecord.MarkoutQuote{}, errors.New("exact contract quote unavailable")
		}
	}
	stock, add := markoutFill(fillAt, "ref-1", "exec-1"), markoutFill(fillAt, "ref-2", "exec-2")
	add.ExecShares, add.LastFillPrice = 300, 10.10
	call := markoutFill(fillAt, "ref-3", "exec-3")
	call.SecType, call.ConID, call.Expiry, call.Strike, call.Right, call.Multiplier = "OPT", 9101, "20261120", 25, "C", 100
	other := markoutFill(fillAt, "ref-4", "exec-4")
	other.ConID = 9002
	for _, ev := range []orderbook.OrderJournalEvent{stock, add, call, other} {
		ev.At = clock.at
		s.scheduleSetupMarkoutFill(t.Context(), ev)
	}
	for _, at := range []time.Time{target.Add(-6 * time.Second), target.Add(-5 * time.Second)} {
		clock.at = at
		s.captureDueSetupMarkouts(t.Context(), at)
		s.setups.setupMarkouts.wg.Wait()
	}
	if reads.Load() != 3 {
		t.Fatalf("reads = %d, want one per contract inside the window only", reads.Load())
	}
	s.sweepSetupMarkouts(t.Context(), target.Add(time.Second))
	rows := markoutsByKey(t, s)
	if got := rows["exec-1/t30"]; got.Status != rpc.SetupMarkoutCaptured || *got.Markout != 20 || got.ReadStartedAt.IsZero() || !got.QuoteAsOf.Equal(target.Add(-3*time.Second).UTC()) {
		t.Fatalf("stock capture = %+v", got)
	}
	if got := rows["exec-2/t30"]; got.Status != rpc.SetupMarkoutCaptured || *got.Markout != 30 {
		t.Fatalf("add on the same contract and clock = %+v", got)
	}
	if got := rows["exec-3/t30"]; got.Status != rpc.SetupMarkoutMissing || got.Reason != "broker_unavailable" || got.Contract.SecType != "OPT" {
		t.Fatalf("option without broker = %+v", got)
	}
	if got := rows["exec-4/t30"]; got.Status != rpc.SetupMarkoutMissing || got.Reason != "quote_unavailable" || got.Bid != nil {
		t.Fatalf("failed read = %+v", got)
	}
	for _, key := range []string{"exec-1/next_close", "exec-3/next_close"} {
		if rows[key].Status != rpc.SetupMarkoutPending {
			t.Fatalf("%s resolved before its window: %+v", key, rows[key])
		}
	}
}

func TestSetupMarkoutTargetWithoutAReadLineIsMissedNotCapturedLate(t *testing.T) {
	t.Parallel()
	fillAt := markoutET(t, "2026-10-01 10:00")
	clock := &markoutTestClock{at: fillAt.Add(time.Second)}
	s, _ := newMarkoutTestServer(t, filepath.Join(privateTestDir(t), "daemon.db"), clock)
	s.setups.setupMarkouts.quote = func(context.Context, rpc.ContractParams, time.Duration) (setuprecord.MarkoutQuote, error) {
		t.Error("a target was read without a free market-data line")
		return setuprecord.MarkoutQuote{}, nil
	}
	ev := markoutFill(fillAt, "ref-1", "exec-1")
	ev.At = clock.at
	s.scheduleSetupMarkoutFill(t.Context(), ev)
	for range setupMarkoutMaxReads {
		s.setups.setupMarkouts.reads <- struct{}{}
	}
	target := markoutET(t, "2026-10-01 10:30")
	s.captureDueSetupMarkouts(t.Context(), target.Add(-2*time.Second))
	s.sweepSetupMarkouts(t.Context(), target.Add(-2*time.Second))
	if rows := markoutsByKey(t, s); rows["exec-1/t30"].Status != rpc.SetupMarkoutPending {
		t.Fatal("a target inside its window resolved without a read")
	}
	s.captureDueSetupMarkouts(t.Context(), target.Add(time.Second))
	s.sweepSetupMarkouts(t.Context(), target.Add(time.Second))
	if got := markoutsByKey(t, s)["exec-1/t30"]; got.Status != rpc.SetupMarkoutMissing || got.Reason != "capture_window_missed" {
		t.Fatalf("passed target = %+v", got)
	}
}
