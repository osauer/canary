// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/setups"
)

func TestSetupCoverageStateKeysUseTheStableReasonCode(t *testing.T) {
	for reasons, want := range map[string]string{
		"baseline_history_unavailable: baseline_bars_incomplete (retry after 10:33)": "unavailable:baseline_history_unavailable",
		"current_history_unavailable: context deadline exceeded":                     "unavailable:current_history_unavailable",
		"current_bars_stale": "unavailable:current_bars_stale",
		"":                   "unavailable:unknown",
	} {
		r := &rpc.SetupResult{State: "unavailable", Reasons: []string{reasons}}
		if reasons == "" {
			r.Reasons = nil
		}
		if got := EvaluationState(r); got != want {
			t.Fatalf("%q -> %q, want %q", reasons, got, want)
		}
	}
	if got := EvaluationState(&rpc.SetupResult{State: "confirmed", Reasons: []string{"volume_spike_price_rising"}}); got != "confirmed" {
		t.Fatal(got)
	}
	row := &coverageRow{}
	for i := range coverageStateLimit + 5 {
		row.addState("unavailable:code"+string(rune('a'+i)), 1)
	}
	if len(row.States) != coverageStateLimit || row.States["unavailable:other"] != 6 {
		t.Fatalf("state bound: %d keys, other=%d", len(row.States), row.States["unavailable:other"])
	}
}

func evaluationAt(day, minute int) Evaluation {
	open := time.Date(2026, 9, day, 13, 30, 0, 0, time.UTC)
	return Evaluation{Live: true, Session: setups.Session{Date: open.Format(time.DateOnly), Open: open, Close: open.Add(390 * time.Minute)},
		Contract: rpc.ContractParams{Symbol: "AAA", ConID: 1}, At: open.Add(time.Duration(minute) * time.Minute), State: "watching"}
}

// The stop waits a bounded time for a write that daemon.db holds up, and an
// evaluation that ends after it starts no writer.
func TestSetupCoverageStopsWhileAWriteIsBlocked(t *testing.T) {
	var c Coverage
	log := CoverageLog{Warnf: t.Logf, Infof: t.Logf}
	store := &blockingStore{entered: make(chan struct{}, 1), release: make(chan struct{})}
	c.Count(evaluationAt(30, 6), store, log)
	within(t, store.entered, "the background coverage write")
	stopped := make(chan struct{})
	go func() { defer close(stopped); c.Drain(store, log) }()
	within(t, stopped, "the stop beside a blocked write")
	close(store.release)
	c.mu.Lock()
	done := c.flushDone
	c.mu.Unlock()
	within(t, done, "the released writer")
	c.Count(evaluationAt(30, 11), store, log)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.flushing || c.sessions["2026-09-30"].Contracts[0].Evaluations != 2 {
		t.Fatalf("an evaluation after the stop: writer started %v, session %+v", c.flushing, c.sessions["2026-09-30"])
	}
}

// Evaluations count while the writer stores and a reader reports. The race
// detector is what fails here when one of them leaves the lock out.
func TestSetupCoverageCountsWritesAndReportsTogether(t *testing.T) {
	core := openStore(t, filepath.Join(privateTestDir(t), "daemon.db"))
	defer core.Close()
	var c Coverage
	log := CoverageLog{Warnf: t.Errorf, Infof: t.Logf}
	closed := time.Date(2026, 9, 30, 20, 0, 0, 0, time.UTC)
	done := make(chan struct{})
	var readers, writers sync.WaitGroup
	readers.Go(func() {
		for {
			select {
			case <-done:
				return
			default:
				if _, err := c.Report(t.Context(), nil, rpc.SetupCoverageParams{}, closed); err != nil {
					t.Error(err)
					return
				}
			}
		}
	})
	for i := range 4 {
		writers.Go(func() {
			for k := range 5 {
				c.Count(evaluationAt(21+i, 5*k+6), core, log)
				time.Sleep(time.Millisecond)
			}
		})
	}
	writers.Wait()
	close(done)
	readers.Wait()
	c.Drain(core, log)
	for i := range 4 {
		out, err := (&Coverage{}).Report(t.Context(), core, rpc.SetupCoverageParams{Session: fmt.Sprintf("2026-09-%d", 21+i)}, closed)
		if err != nil || len(out.Contracts) != 1 || out.Contracts[0].Evaluations != 5 || out.Contracts[0].SlotsCovered != 5 {
			t.Fatalf("stored coverage %+v, %v; want 5 evaluations in 5 slots", out, err)
		}
	}
}
