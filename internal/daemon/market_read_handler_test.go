// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

func syntheticPositions(symbols ...string) *rpc.PositionsResult {
	out := &rpc.PositionsResult{Authority: &rpc.AccountDataAuthority{Availability: rpc.AccountDataAvailable, Freshness: rpc.AccountDataFreshnessCurrent}}
	for i, sym := range symbols {
		out.ByUnderlying = append(out.ByUnderlying, rpc.PositionGroup{Underlying: sym,
			Stock: &rpc.PositionView{Symbol: sym, SecType: "STK", Currency: "USD", ConID: 9000 + i}})
	}
	return out
}

// The held names are picked as market.snapshot picks them, capped as there.
func TestMarketReadHoldingsFollowThePositions(t *testing.T) {
	var symbols []string
	for i := range marketReadHeldCap + 2 {
		symbols = append(symbols, fmt.Sprintf("HLD%c", 'A'+i))
	}
	positions := syntheticPositions(symbols...)
	positions.ByUnderlying = append(positions.ByUnderlying, positions.ByUnderlying[0])
	s := &Server{testSeams: serverTestSeams{positionsForTest: func(context.Context) (*rpc.PositionsResult, error) { return positions, nil }}}
	got, truncated, reason := s.marketReadHoldings(t.Context())
	if len(got) != marketReadHeldCap || !truncated || reason != "" || got[0].Contract.Symbol != "HLDA" || got[0].Contract.ConID != 9000 {
		t.Fatalf("holdings %d truncated %v reason %q", len(got), truncated, reason)
	}
	positions.Authority.Freshness = rpc.AccountDataFreshnessStale
	if _, _, reason := s.marketReadHoldings(t.Context()); reason == "" {
		t.Fatal("stale positions served")
	}
	s.testSeams.positionsForTest = func(context.Context) (*rpc.PositionsResult, error) { return nil, context.DeadlineExceeded }
	if _, _, reason := s.marketReadHoldings(t.Context()); reason != "positions not readable" {
		t.Fatalf("unreadable positions: %q", reason)
	}
}

// The chart series market.snapshot keeps warm for a holding are the ones
// the read looks up: both spell the contract the same way.
func TestMarketReadHeldSharesTheSnapshotSeries(t *testing.T) {
	g := syntheticPositions("HLDA").ByUnderlying[0]
	g.Stock.Exchange = "NASDAQ"
	contract, ok := rpc.UnderlyingMarketContract(g)
	if !ok {
		t.Fatal("no contract")
	}
	_, echoed, _, err := normaliseStockQuoteContract(contract)
	if err != nil {
		t.Fatal(err)
	}
	for _, rng := range []string{"1D", "6M"} {
		follow := rng
		if rng == "6M" {
			follow = "1Y" // market.snapshot follows the year; it is the same daily series
		}
		a, _, errA := (&Server{}).charts().Identity(rpc.MarketHistoryParams{Contract: contract, Range: rng})
		b, _, errB := (&Server{}).charts().Identity(rpc.MarketHistoryParams{Contract: echoed, Range: follow})
		if errA != nil || errB != nil || a != b {
			t.Fatalf("%s: read key %s, snapshot key %s (%v %v)", rng, a, b, errA, errB)
		}
	}
}

// Eight held names whose quotes never answer leave the read inside its
// budget, every row marked unavailable with a reason; the core looks still
// answer.
func TestMarketReadHeldQuotesThatNeverAnswerStayInsideTheBudget(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	var symbols []string
	for i := range 8 {
		symbols = append(symbols, fmt.Sprintf("HLD%c", 'A'+i))
	}
	asked := make(chan string, 64)
	now := time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC)
	s := &Server{
		now: func() time.Time { return now },
		testSeams: serverTestSeams{
			positionsForTest: func(context.Context) (*rpc.PositionsResult, error) { return syntheticPositions(symbols...), nil },
			marketReadLookForTest: func(ctx context.Context, c rpc.ContractParams) (broker.BriefQuote, string, error) {
				if !strings.HasPrefix(c.Symbol, "HLD") {
					return broker.BriefQuote{Last: 50, Close: 49, Open: 49.5}, "", nil
				}
				asked <- c.Symbol
				<-release // a quote that never answers within the read
				return broker.BriefQuote{}, "", context.DeadlineExceeded
			},
		},
	}
	start := time.Now()
	r, err := s.handleMarketRead(t.Context(), &rpc.Request{})
	took := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	if took > marketReadBudget+time.Second {
		t.Fatalf("the read took %s, over its %s budget", took, marketReadBudget)
	}
	if r.Held == nil || len(r.Held.Rows) != len(symbols) {
		t.Fatalf("held rows %+v", r.Held)
	}
	for _, row := range r.Held.Rows {
		if row.Last != nil || row.LastUnavailable == "" || row.PositionUnavailable == "" || row.DayUnavailable == "" {
			t.Errorf("%s: unanswered quote not marked unavailable: %+v", row.Symbol, row)
		}
	}
	if len(asked) != marketReadHeldParallel {
		t.Errorf("%d held looks in flight, want the pool of %d", len(asked), marketReadHeldParallel)
	}
	if r.Leaders == nil || len(r.Leaders.Rows) == 0 || r.Leaders.Rows[0].Last == nil {
		t.Errorf("held looks crowded out the leaders: %+v", r.Leaders)
	}
}

// The positions read can probe the broker while it prewarms quotes; one
// that never answers leaves the rest of the read inside its budget and the
// held block says why it has no rows.
func TestMarketReadHeldPositionsThatNeverAnswerStayInsideTheBudget(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	now := time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC)
	s := &Server{
		now: func() time.Time { return now },
		testSeams: serverTestSeams{
			positionsForTest: func(context.Context) (*rpc.PositionsResult, error) {
				<-release
				return nil, context.DeadlineExceeded
			},
			marketReadLookForTest: func(context.Context, rpc.ContractParams) (broker.BriefQuote, string, error) {
				return broker.BriefQuote{Last: 50, Close: 49, Open: 49.5}, "", nil
			},
		},
	}
	start := time.Now()
	r, err := s.handleMarketRead(t.Context(), &rpc.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > marketReadBudget+time.Second {
		t.Fatalf("the read took %s, over its %s budget", took, marketReadBudget)
	}
	if r.Held == nil || len(r.Held.Rows) != 0 || r.Held.RowsUnavailable != "positions not read within the read's budget" {
		t.Fatalf("held block %+v", r.Held)
	}
	if r.Leaders == nil || len(r.Leaders.Rows) == 0 || r.Leaders.Rows[0].Last == nil {
		t.Errorf("the positions read held up the leaders: %+v", r.Leaders)
	}
}

// The futures looks and the Nasdaq looks stay inside the read's budget when
// a quote never answers.
func TestMarketReadQuoteLooksStayInsideTheBudget(t *testing.T) {
	for _, tc := range []struct {
		name string
		now  time.Time
		want []string
	}{
		{"before the open", time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC), []string{"ES", "NQ"}},
		{"in the session", time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC), []string{"NDX", "QQQ"}},
	} {
		release := make(chan struct{})
		asked := make(chan string, 64)
		now := tc.now
		s := &Server{
			now: func() time.Time { return now },
			testSeams: serverTestSeams{
				marketReadLookForTest: func(ctx context.Context, c rpc.ContractParams) (broker.BriefQuote, string, error) {
					if !slices.Contains(tc.want, c.Symbol) {
						return broker.BriefQuote{}, "", context.DeadlineExceeded
					}
					asked <- c.Symbol
					<-release // a quote that never answers within the read
					return broker.BriefQuote{}, "", context.DeadlineExceeded
				},
			},
		}
		start := time.Now()
		r, err := s.handleMarketRead(t.Context(), &rpc.Request{})
		took := time.Since(start)
		close(release)
		if err != nil {
			t.Fatal(err)
		}
		if took > marketReadBudget+time.Second {
			t.Fatalf("%s: the read took %s, over its %s budget", tc.name, took, marketReadBudget)
		}
		seen := map[string]bool{}
		for len(asked) > 0 {
			seen[<-asked] = true
		}
		for _, sym := range tc.want {
			if !seen[sym] {
				t.Errorf("%s: %s was not looked at (%v)", tc.name, sym, seen)
			}
		}
		switch {
		case r.Session.State == rpc.MarketReadPre && (r.Indicated == nil || r.Indicated.IndexUnavailable == "" || r.Indicated.NasdaqUnavailable == ""):
			t.Errorf("%s: unanswered futures not marked unavailable: %+v", tc.name, r.Indicated)
		case r.Session.State == rpc.MarketReadOpen && (r.Relative == nil || r.Relative.NasdaqUnavailable == ""):
			t.Errorf("%s: unanswered Nasdaq not marked unavailable: %+v", tc.name, r.Relative)
		}
	}
}

// marketReadClockServer is a server without a broker on a clock the test
// advances. The history reads a poll starts in the background read it too.
func marketReadClockServer(at time.Time) (s *Server, advance func(time.Duration)) {
	var clock atomic.Int64
	clock.Store(at.UnixNano())
	return &Server{now: func() time.Time { return time.Unix(0, clock.Load()).UTC() }}, func(d time.Duration) { clock.Add(int64(d)) }
}

// Callers within the cache window share one read; a caller after it gets a
// new one. Without a broker every input is missing, and the read says so.
func TestMarketReadAnswersPollersFromOneRead(t *testing.T) {
	s, advance := marketReadClockServer(time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC))
	first, err := s.handleMarketRead(t.Context(), &rpc.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if first.Session.State != rpc.MarketReadOpen || first.Index.PriorUnavailable == "" || len(first.Tags) != 0 {
		t.Fatalf("read without a broker: %+v", first)
	}
	advance(marketReadCacheFor - time.Second)
	if again, err := s.handleMarketRead(t.Context(), &rpc.Request{}); err != nil || again != first {
		t.Fatalf("a caller inside the window started another read: %v", err)
	}
	advance(2 * time.Second)
	if later, err := s.handleMarketRead(t.Context(), &rpc.Request{}); err != nil || later == first || !later.AsOf.Equal(s.now()) {
		t.Fatalf("a caller after the window got the old read: %v", err)
	}
	if _, err := s.handleMarketRead(t.Context(), &rpc.Request{Params: []byte(`{"symbol":"SPY"}`)}); err == nil {
		t.Error("a caller-supplied symbol was accepted")
	}
}
