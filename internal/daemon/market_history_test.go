// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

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
		s.charts().rememberMarketHistory(rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1M"})
		s.charts().refreshMarketHistoryDue(t.Context())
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
