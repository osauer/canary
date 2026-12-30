// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

type breadthFetcherFunc func(context.Context, string, int) ([]spx.Bar, error)

func (f breadthFetcherFunc) FetchDaily(ctx context.Context, symbol string, days int) ([]spx.Bar, error) {
	return f(ctx, symbol, days)
}

// The breadth pass saves the names it has completed when it is cancelled, so
// the daemon's stop waits for it before the store closes.
func TestAnOrderlyStopKeepsTheBreadthPassSoFar(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	store, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 5, 18, 21, 30, 0, 0, time.UTC)
	hanging := make(chan struct{})
	s := &Server{coreStore: store, now: func() time.Time { return now }, logger: NewLogger(t.Output(), "error")}
	s.serverCtx, s.serverCancel = context.WithCancel(t.Context())
	s.breadthLane.breadth = spx.New(breadthFetcherFunc(func(ctx context.Context, symbol string, _ int) ([]spx.Bar, error) {
		if symbol != "SYNC" {
			return []spx.Bar{{Date: "2026-05-18", Close: 100}}, nil
		}
		close(hanging)
		<-ctx.Done()
		time.Sleep(200 * time.Millisecond) // the read's own cleanup
		return nil, ctx.Err()
	}), spx.Options{Clock: s.now, Workers: 1, Members: []string{"SYNA", "SYNB", "SYNC"}})
	if err := s.breadthLane.breadth.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	s.startBreadthScheduler()
	<-hanging
	s.Stop()

	reopened, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	restarted := spx.New(breadthFetcherFunc(nil), spx.Options{Members: []string{"SYNA"}})
	if err := restarted.UseCoreStore(reopened); err != nil {
		t.Fatal(err)
	}
	if got := restarted.Windows(); len(got) != 2 {
		t.Fatalf("after an orderly stop the store has %d names, want the 2 completed", len(got))
	}
}

// A read the gateway never answers ends with the stop: the wait for the
// breadth pass must not use up the time the stop has for the other states.
func TestAnOrderlyStopEndsUnansweredBreadthReads(t *testing.T) {
	f := startFakeTWS(t)
	s, _ := sessionLossServer(t, f, "2026-10-07T18:00:00Z")
	s.serverCtx, s.serverCancel = context.WithCancel(t.Context())
	lane := startBreadthLaneForTest(t, s)
	members := []string{"SYNA", "SYNB", "SYNC", "SYND"}
	s.breadthLane.breadth = spx.New(newBreadthFetcher(s.breadthGatewayConnector), spx.Options{
		Logger: s.logger, Clock: s.now, Members: members, Workers: 2, HealthGate: s.breadthLaneHealth,
	})
	s.coreStore = openMarketTestCoreStore(t)
	if err := s.breadthLane.breadth.UseCoreStore(s.coreStore); err != nil {
		t.Fatal(err)
	}
	for i, sym := range members {
		lane.SeedContractDetails(sym, ibkrlib.ContractDetailsLite{Symbol: sym, SecType: "STK", Exchange: "SMART", PrimaryExch: "NASDAQ", Currency: "USD", ConID: 70001 + i})
	}
	s.startBreadthScheduler()
	for deadline := time.Now().Add(5 * time.Second); lane.AnswerPath(time.Now()).InFlight < 2; time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the pass's reads never reached the gateway")
		}
	}
	began := time.Now()
	s.stopServerContextAndWait()
	if took := time.Since(began); took > 2*time.Second {
		t.Fatalf("the stop waited %s for reads without an answer", took)
	}
	if s.breadthLane.breadth.IsRefreshing() {
		t.Fatal("the breadth pass still runs after the stop")
	}
}
