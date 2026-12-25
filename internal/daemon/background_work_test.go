// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/config"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A job keeps the values of the request that started it, not its end.
func TestBackgroundWorkOutlivesItsRequest(t *testing.T) {
	type key struct{}
	var w backgroundWork
	request, leave := context.WithTimeout(context.WithValue(t.Context(), key{}, "kept"), time.Hour)
	leave()
	seen := make(chan context.Context, 1)
	proceed := make(chan struct{})
	w.start(request, func(ctx context.Context) { <-proceed; seen <- ctx; <-ctx.Done() })
	close(proceed)
	ctx := <-seen
	if _, bounded := ctx.Deadline(); ctx.Err() != nil || bounded || ctx.Value(key{}) != "kept" {
		t.Fatalf("job context: err %v, bounded %v, value %v", ctx.Err(), bounded, ctx.Value(key{}))
	}
	w.stopAndWait()
	if ctx.Err() == nil {
		t.Fatal("the job outlived the daemon")
	}
}

// Jobs started while the daemon stops either ran to their end before the stop
// returned or never ran.
func TestBackgroundWorkAdmitsNothingBehindTheStop(t *testing.T) {
	for range 200 {
		var w backgroundWork
		var stopped atomic.Bool
		var late, running atomic.Int32
		var starters sync.WaitGroup
		for range 4 {
			starters.Go(func() {
				for range 20 {
					w.start(t.Context(), func(ctx context.Context) {
						running.Add(1)
						defer running.Add(-1)
						if stopped.Load() {
							late.Add(1)
						}
						<-ctx.Done()
					})
				}
			})
		}
		w.stopAndWait()
		stopped.Store(true)
		if n := running.Load(); n != 0 {
			t.Fatalf("%d jobs ran on after the stop", n)
		}
		starters.Wait()
		if w.start(t.Context(), func(context.Context) {}) {
			t.Fatal("a job was admitted after the stop")
		}
		w.wg.Wait()
		if n := late.Load(); n != 0 {
			t.Fatalf("%d jobs started after the stop", n)
		}
	}
}

// Every read a request leaves behind ends with the daemon: shutdown completes
// while the read is blocked, writes no warning about it, and a request that
// comes in afterwards starts none.
func TestShutdownEndsTheReadsRequestsLeaveBehind(t *testing.T) {
	now := time.Date(2026, time.September, 30, 12, 0, 0, 0, time.UTC)
	stock := rpc.ContractParams{Symbol: "SYNX", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	params := rpc.MarketHistoryParams{Contract: stock, Range: "6M"}
	for name, tc := range map[string]struct {
		// block installs a source that reports each read and holds it until
		// the read's context ends; kick starts a read and returns what its
		// callers wait on, nil when none do.
		block func(s *Server, hold func(context.Context) error)
		kick  func(s *Server) <-chan struct{}
	}{
		"exit replay history": {
			func(s *Server, hold func(context.Context) error) {
				s.testSeams.replayHistoryFetchForTest = func(ctx context.Context, _ rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
					return nil, hold(ctx)
				}
			},
			func(s *Server) <-chan struct{} {
				return s.startReplayFetch(t.Context(), &replayRead{contract: stock, params: params, sources: make([]replaySource, 1)}).done
			},
		},
		"edge levels bars": {
			func(s *Server, hold func(context.Context) error) {
				s.testSeams.setupSourceForTest = blockedSetupSource{newFakeSetupSource(), hold}
			},
			func(s *Server) <-chan struct{} {
				open := time.Date(2026, time.September, 3, 13, 30, 0, 0, time.UTC)
				return s.startLevelFill(t.Context(), nil, map[string][]edgecore.LevelSession{"SYNX": {{Date: "2026-09-03", Open: open, Close: open.Add(390 * time.Minute)}}})
			},
		},
		"market read history": {
			blockChartFetch,
			func(s *Server) <-chan struct{} { s.requestMarketReadHistory(params, now); return nil },
		},
		"market read baseline": {
			blockChartFetch,
			func(s *Server) <-chan struct{} { s.seedMarketReadBaseline("2026-09-30"); return nil },
		},
		"cash interest statements": {
			func(s *Server, hold func(context.Context) error) {
				s.flex.cashInterest.statements = func(ctx context.Context) ([]flexstmt.Statement, error) { return nil, hold(ctx) }
			},
			func(s *Server) <-chan struct{} { s.cashInterestTiers(now); return nil },
		},
	} {
		t.Run(name, func(t *testing.T) {
			log := &lockedBuffer{}
			s := &Server{now: func() time.Time { return now }, coreStore: newStateStore(t), logger: NewLogger(log, "debug"), cfg: &config.Resolved{}}
			entered := make(chan struct{}, 8)
			tc.block(s, func(ctx context.Context) error {
				entered <- struct{}{}
				<-ctx.Done()
				return ctx.Err()
			})
			waiters := tc.kick(s)
			select {
			case <-entered:
			case <-time.After(5 * time.Second):
				t.Fatal("no read started")
			}
			stopServerWithin(t, s)
			requireReleased(t, waiters)
			if lines := logLinesAt(log.String(), "WARN"); len(lines) != 0 {
				t.Errorf("shutdown warned about a read it ended: %q", lines)
			}

			s.marketCaches.marketRead.mu.Lock()
			s.marketCaches.marketRead.requested, s.marketCaches.marketRead.seeded = nil, ""
			s.marketCaches.marketRead.mu.Unlock()
			requireReleased(t, tc.kick(s))
			select {
			case <-entered:
				t.Fatal("a read started after shutdown")
			case <-time.After(50 * time.Millisecond):
			}
		})
	}
}

// The timers a loop leaves behind end with the daemon too, however long they
// still had to run.
func TestShutdownEndsTheTimersLoopsLeaveBehind(t *testing.T) {
	s := &Server{serverCtx: t.Context(), edge: edgeRuntime{edgeWake: make(chan struct{}, 1)}}
	s.scheduleEdgeRebuildAfter(time.Hour)
	s.latchSimulatedRegimeStage(t.Context())
	stopServerWithin(t, s)
	s.scheduleEdgeRebuildAfter(0)
	select {
	case <-s.edge.edgeWake:
		t.Fatal("an Edge rebuild was asked for after shutdown")
	case <-time.After(50 * time.Millisecond):
	}
}

// Shutdown waits for the jobs above, so each broker call they make has to end
// with its context, also at a TWS that has stopped answering.
func TestBackgroundBrokerReadsEndWithTheirContext(t *testing.T) {
	f := startFakeTWS(t) // reads every request and answers none
	s, _ := sessionLossServer(t, f, "2026-10-07T18:00:00Z")
	reads := s.brokerReads()
	binding, ok := reads.Capture()
	if !ok {
		t.Fatal("no session")
	}
	stock := rpc.ContractParams{Symbol: "SYNX", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	contract, _, _, err := normaliseStockQuoteContract(stock)
	if err != nil {
		t.Fatal(err)
	}
	unresolved := brokerIBKR.Instrument(contract)
	contract.ConID = 910011
	resolved := brokerIBKR.Instrument(contract)
	end := time.Date(2026, time.September, 3, 20, 0, 0, 0, time.UTC)
	for name, read := range map[string]func(context.Context) error{
		"chart history": func(ctx context.Context) error {
			_, err := s.charts().Request(ctx, rpc.MarketHistoryParams{Contract: stock, Range: "6M"})
			return err
		},
		"daily bars": func(ctx context.Context) error {
			_, err := reads.ChartBars(ctx, resolved, 30, "1 day", time.Minute)
			return err
		},
		"contract": func(ctx context.Context) error {
			_, err := reads.Resolve(ctx, binding, unresolved, time.Minute)
			return err
		},
		"session bars": func(ctx context.Context) error {
			_, err := reads.SessionBars(ctx, resolved, end.Add(-6*time.Hour), end, time.Minute)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			asked := f.requests.Load()
			done := make(chan error, 1)
			go func() { done <- read(ctx) }()
			for deadline := time.Now().Add(5 * time.Second); f.requests.Load() == asked; time.Sleep(time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatal("the read asked the broker nothing")
				}
			}
			cancel()
			select {
			case err := <-done:
				if err == nil {
					t.Fatal("an unanswered read succeeded")
				}
			case <-time.After(time.Second):
				t.Fatal("the read waited on after its context ended")
			}
		})
	}
}

// blockedSetupSource holds every five-minute read.
type blockedSetupSource struct {
	*fakeSetupSource
	hold func(context.Context) error
}

func (b blockedSetupSource) SessionBars(ctx context.Context, _ broker.Instrument, _, _ time.Time, _ time.Duration) ([]broker.Bar, error) {
	return nil, b.hold(ctx)
}

func blockChartFetch(s *Server, hold func(context.Context) error) {
	s.testSeams.marketHistoryFetchForTest = func(ctx context.Context, _ rpc.MarketHistoryParams, _ int, _ time.Time) (*rpc.MarketHistoryResult, error) {
		return nil, hold(ctx)
	}
}

// requireReleased fails when a caller waiting for a read would wait on.
func requireReleased(t *testing.T, waiters <-chan struct{}) {
	t.Helper()
	if waiters == nil {
		return
	}
	select {
	case <-waiters:
	case <-time.After(time.Second):
		t.Fatal("a caller still waits for a read that shutdown ended")
	}
}

// stopServerWithin runs the shutdown barrier and fails when it does not
// return in good time.
func stopServerWithin(t *testing.T, s *Server) {
	t.Helper()
	done := make(chan struct{})
	go func() { s.stopServerContextAndWait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("shutdown waited for a blocked read")
	}
}
