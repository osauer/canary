// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package charthistory

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestMarketHistoryCompletedRequestsDoNotExhaustAdmission(t *testing.T) {
	h := testReader(nil, "")
	// Offline reads still complete and are briefly cached. A rotating research
	// universe must not turn completed entries into occupied work slots.
	for i := range 100 {
		p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: fmt.Sprintf("SYN%d", i), SecType: "STK", Exchange: "NYSE", Currency: "USD"}, Range: "1M"}
		_, err := h.Request(t.Context(), p)
		if err == nil || strings.Contains(err.Error(), "history capacity") {
			t.Fatalf("request %d: want the underlying offline failure, got %v", i, err)
		}
		if len(h.Cache.history) > 64 {
			t.Fatalf("completed request cache grew without bound: %d", len(h.Cache.history))
		}
	}
}

func TestMarketHistoryActiveRequestsStayBounded(t *testing.T) {
	h := testReader(nil, "")
	h.Cache.history = make(map[string]*reading)
	h.Cache.slots = make(chan struct{}, 2)
	for i := range 64 {
		h.Cache.history[fmt.Sprint(i)] = &reading{done: make(chan struct{})}
	}
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Exchange: "NYSE", Currency: "USD"}, Range: "1M"}
	if _, err := h.Request(t.Context(), p); err == nil || !strings.Contains(err.Error(), "history capacity") {
		t.Fatalf("active request bound lost: %v", err)
	}
	// One completed entry is reclaimable; active owners stay intact.
	e := h.Cache.history["0"]
	e.expires = time.Now().Add(time.Minute)
	close(e.done)
	if _, err := h.Request(t.Context(), p); err == nil || strings.Contains(err.Error(), "history capacity") {
		t.Fatalf("completed entry was not reclaimed: %v", err)
	}
	if len(h.Cache.history) != 64 || h.Cache.history["1"] == nil {
		t.Fatal("admission evicted active work")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.Request(ctx, p); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled caller reused work: %v", err)
	}
}

// How long an answer is kept is counted on the daemon's clock: a failed read
// for fifteen seconds of it, however little real time has passed.
func TestMarketHistoryAnswerExpiresOnTheDaemonClock(t *testing.T) {
	h := testReader(nil, "")
	now := time.Date(2030, 1, 2, 15, 0, 0, 0, time.UTC)
	h.Clock = func() time.Time { return now }
	reads := 0
	h.Fetch = func(_ context.Context, _ rpc.MarketHistoryParams, _ int, at time.Time) (*rpc.MarketHistoryResult, error) {
		reads++
		if !at.Equal(now) {
			t.Errorf("read at %s, want the daemon's %s", at, now)
		}
		return nil, errors.New("synthetic outage")
	}
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Exchange: "NYSE", Currency: "USD"}, Range: "1M"}
	for _, step := range []struct {
		after time.Duration
		reads int
	}{{0, 1}, {14 * time.Second, 1}, {2 * time.Second, 2}} {
		now = now.Add(step.after)
		_, _ = h.Request(t.Context(), p)
		if reads != step.reads {
			t.Fatalf("%d reads at %s, want %d", reads, now.Format(time.TimeOnly), step.reads)
		}
	}
}
