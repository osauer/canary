// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A followed series failing on an unavailable broker joins the open gateway
// or backend-link incident instead of warning every cycle; once the incident
// closes, the same failure warns again on its own.
func TestMarketHistoryRefreshJoinsBrokerOutage(t *testing.T) {
	log := &bytes.Buffer{}
	clock, reads := time.Now(), 0
	s := &Server{logger: NewLogger(log, "warn"), now: func() time.Time { return clock }}
	s.testSeams.marketHistoryFetchForTest = func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
		reads++
		return nil, fmt.Errorf("%w: TWS resets the handshake", ibkrlib.ErrIBKRUnavailable)
	}
	refresh := func() {
		// Past the backoff of the failure before it, with a request of its own.
		clock = clock.Add(16 * time.Minute)
		s.charts().Follow(rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1M"})
		s.charts().RefreshDue(t.Context())
	}
	s.logGatewayUnavailable("synthetic outage")
	for range 3 {
		refresh()
	}
	if reads == 0 || strings.Contains(log.String(), "market history refresh") {
		t.Fatalf("series warned behind the open gateway incident: %d reads %q", reads, log.String())
	}
	s.logGatewayRecovered()
	log.Reset()
	down := true
	s.testSeams.backendLink = func() ibkrlib.BackendLinkReport { return ibkrlib.BackendLinkReport{Down: down} }
	refresh()
	if strings.Contains(log.String(), "market history refresh") {
		t.Fatalf("series warned behind the backend-link outage: %q", log.String())
	}
	down = false
	refresh()
	if !strings.Contains(log.String(), "market history refresh SPY 1M: IBKR connection unavailable") {
		t.Fatalf("standalone broker failure must still warn: %q", log.String())
	}
}

func TestMarketHistoryWorkerJoinsShutdown(t *testing.T) {
	s := &Server{}
	ctx, cancel := context.WithCancel(t.Context())
	s.serverCancel = cancel
	s.startMarketHistoryRefresh(ctx)
	// Hold an in-flight publication at the persistence boundary. Shutdown
	// must not return and allow its caller to close SQLite while it is held.
	s.marketCaches.marketLoopWG.Add(1)
	done := make(chan struct{})
	go func() { s.stopServerContextAndWait(); close(done) }()
	select {
	case <-done:
		t.Fatal("shutdown passed an in-flight history publication")
	case <-time.After(20 * time.Millisecond):
	}
	s.marketCaches.marketLoopWG.Done()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("history worker survived shutdown")
	}
}

// Intraday bars wait up to half an hour for their save. A daemon that stops
// in order stores them first, so the next start serves the newest bar read.
func TestAnOrderlyStopSavesTheNewestChartBars(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	clock := time.Date(2026, 9, 15, 14, 0, 0, 0, time.UTC)
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{ConID: 654321, Symbol: "SYNF", SecType: "FUT", Exchange: "CME", Currency: "USD", Expiry: "20261218"}, Range: "1D"}
	var bars []rpc.MarketHistoryPoint
	start := func() *Server {
		t.Helper()
		store, err := corestore.Open(t.Context(), corestore.Options{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		s := &Server{coreStore: store, now: func() time.Time { return clock }}
		s.testSeams.marketHistoryFetchForTest = func(_ context.Context, p rpc.MarketHistoryParams, _ int, now time.Time) (*rpc.MarketHistoryResult, error) {
			bars = append(bars, rpc.MarketHistoryPoint{At: now.Add(-5 * time.Minute), Value: 100})
			return &rpc.MarketHistoryResult{Contract: p.Contract, Range: p.Range, Interval: "5 mins", TimestampKind: "instant", PriceBasis: "TRADES", AsOf: now,
				RequestedStart: now.AddDate(0, 0, -1), Start: bars[0].At, End: bars[len(bars)-1].At, Points: slices.Clone(bars)}, nil
		}
		return s
	}
	s := start()
	if _, err := s.charts().Serve(t.Context(), p); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(5 * time.Minute)
	s.charts().RefreshDue(t.Context())
	key, _, err := s.charts().Identity(p)
	if err != nil {
		t.Fatal(err)
	}
	if doc, ok, err := s.coreStore.LoadChartCache(t.Context(), key); err != nil || !ok || doc.Revision != 1 || len(bars) != 2 {
		t.Fatalf("the test needs a bar that waits for its save: %d bars read, revision %d, %v", len(bars), doc.Revision, err)
	}
	s.Stop()

	got, err := start().charts().Retained(t.Context(), p)
	if err != nil || got == nil || len(got.Points) != 2 || !got.AsOf.Equal(clock) {
		t.Fatalf("after an orderly stop the series is %+v, want both bars as of %s: %v", got, clock, err)
	}
}
