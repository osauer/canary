// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// tapeBrokerFixture answers every tape history read with synthetic daily bars
// named for the requested contract, as the broker would after resolving it.
func tapeBrokerFixture(t *testing.T, reads *atomic.Int32) (time.Time, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error)) {
	t.Helper()
	now, spx, _ := tapeHistories(t)
	ids := map[string]int{}
	for i, c := range markettape.Contracts() {
		ids[c.Symbol] = 1 + i
	}
	return now, func(_ context.Context, p rpc.MarketHistoryParams, _ int, _ time.Time) (*rpc.MarketHistoryResult, error) {
		reads.Add(1)
		r := *spx
		r.Contract = p.Contract
		r.Contract.ConID = ids[p.Contract.Symbol]
		r.Range = p.Range
		r.Points = append([]rpc.MarketHistoryPoint(nil), spx.Points...)
		r.RequestedStart = r.Points[0].At
		r.Start, r.End = r.Points[0].At, r.Points[len(r.Points)-1].At
		return &r, nil
	}
}

// The tape's research inputs live in the shared chart cache, which holds 750
// series and drops the least recently written. A busy day of other chart reads
// pushes them out after the evening collection. An interactive tape read after
// that must still see SPY, VIX and the leaders, and must not replace the
// complete evening capture with a poorer one.
func TestInteractiveTapeAfterChartCacheEvictionKeepsTheEveningCapture(t *testing.T) {
	store := newStateStore(t)
	var reads atomic.Int32
	now, fetch := tapeBrokerFixture(t, &reads)
	s := &Server{coreStore: store, now: func() time.Time { return now }, testSeams: serverTestSeams{marketHistoryFetchForTest: fetch}}

	// The evening collection: every leg through the bounded request path.
	evening, err := s.buildAndArchiveMarketTape(t.Context(), rpc.MarketTapeParams{Sessions: 5}, s.charts().Request)
	if err != nil {
		t.Fatal(err)
	}
	date := evening.Sessions[len(evening.Sessions)-1].Date
	before, _, _, err := markettape.LoadDay(t.Context(), store, date)
	if err != nil || before.Latest.Session.SPY == nil || before.Latest.Session.VIX == nil || before.Latest.Session.Leaders == nil || before.Latest.Session.Leaders.Price == nil {
		t.Fatalf("evening capture incomplete: %+v %v", before.Latest.Session, err)
	}

	// Other chart reads fill the cache past its bound.
	for i := range 751 {
		hash := sha256.Sum256(fmt.Appendf(nil, "other series %d", i))
		if _, err := store.SaveChartCache(t.Context(), hex.EncodeToString(hash[:]), []byte(`{"other":true}`)); err != nil {
			t.Fatal(err)
		}
	}
	// The bounded request path keeps completed reads for a minute; an
	// interactive call hours later finds none of them.
	s.marketCaches.charts = charthistory.Cache{}

	now = now.Add(time.Hour)
	result, err := s.handleMarketTape(t.Context(), &rpc.Request{Params: []byte(`{"sessions":5}`)})
	if err != nil {
		t.Fatal(err)
	}
	row := result.Sessions[len(result.Sessions)-1]
	if row.SPY == nil || row.VIX == nil || row.Leaders == nil || row.Leaders.Price == nil {
		t.Errorf("interactive tape lost its research legs after eviction: spy %v vix %v leaders %+v", row.SPY != nil, row.VIX != nil, row.Leaders)
	}
	after, _, _, err := markettape.LoadDay(t.Context(), store, date)
	if err != nil {
		t.Fatal(err)
	}
	for i, kept := range measuredTapeLegs(after.Latest.Session) {
		if measuredTapeLegs(before.Latest.Session)[i] && !kept {
			t.Errorf("a poorer interactive capture replaced the evening one: leg %d is gone", i)
		}
	}

}

// measuredTapeLegs says which legs of a session were measured.
func measuredTapeLegs(row rpc.MarketTapeSession) []bool {
	leaders := row.Leaders != nil
	return []bool{
		row.SPX != nil, row.QQQ != nil, row.Breadth != nil, row.SPY != nil, row.VIX != nil,
		leaders && row.Leaders.Price != nil,
		leaders && row.Leaders.Companies.Coverage50 == row.Leaders.Companies.CompanyCount,
		leaders && row.Leaders.VolumeCoverage == len(row.Leaders.Members),
	}
}

// tapeHistories are the daily histories of SPX and QQQ. Synthetic
// prices/volumes only; dates exercise the official calendar.
func tapeHistories(t *testing.T) (time.Time, *rpc.MarketHistoryResult, *rpc.MarketHistoryResult) {
	t.Helper()
	now := time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC)
	calendar, err := marketcal.New().Query(marketcal.Query{Market: marketcal.MarketUSEquity, At: now.AddDate(0, 0, -100), Days: 100})
	if err != nil {
		t.Fatal(err)
	}
	spx := &rpc.MarketHistoryResult{Contract: rpc.ContractParams{Symbol: "SPX", SecType: "IND", Exchange: "CBOE", Currency: "USD", ConID: 1}, TimestampKind: "session_date", Interval: "1 day", PriceBasis: "TRADES", RegularHoursOnly: true, AsOf: now.Add(-time.Hour), Source: "synthetic"}
	qqq := *spx
	qqq.Contract = rpc.ContractParams{Symbol: "QQQ", SecType: "STK", Exchange: "SMART", PrimaryExch: "NASDAQ", Currency: "USD", ConID: 2}
	for _, session := range calendar.Sessions {
		if session.Close.IsZero() {
			continue
		}
		date, _ := time.Parse("2006-01-02", session.Date)
		p := rpc.MarketHistoryPoint{At: date, Value: 100 + float64(len(spx.Points)), Volume: new(int64(100))}
		spx.Points = append(spx.Points, p)
		qqq.Points = append(qqq.Points, p)
	}
	return now, spx, &qqq
}

// The recorded sessions are read from the store alone, whatever the broker does.
func TestMarketTapeHistoryNeedsNoBroker(t *testing.T) {
	s := storedServer(t)
	s.now = func() time.Time { return time.Date(2026, 9, 24, 10, 0, 0, 0, time.UTC) }
	got, err := s.handleMarketTape(t.Context(), &rpc.Request{Params: []byte(`{"history":true,"sessions":5}`)})
	if err != nil || got.History == nil || len(got.History.Rows) != 5 || got.Archive.Status != "not_started" {
		t.Fatalf("history: %+v %v", got, err)
	}
	s.marketCaches.marketTapeArchiveFailed.Store(true)
	if got, err = s.handleMarketTape(t.Context(), &rpc.Request{Params: []byte(`{"history":true,"sessions":5}`)}); err != nil || got.Archive.Status != "collection_failed" {
		t.Fatalf("a failed collection is not said: %+v %v", got, err)
	}
}

func TestMarketTapeCollectorBoundsRequestsAndKeepsFailureVisible(t *testing.T) {
	s := &Server{}
	read := func(ctx context.Context) (*rpc.MarketTapeResult, error) {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > charthistory.RefreshWindow || time.Until(deadline) < 3*time.Minute || ibkrlib.RequestPriorityFrom(ctx) != ibkrlib.PriorityBackground {
			t.Fatal("unbounded collection or interactive priority")
		}
		if !s.marketCaches.marketTapeCollecting.Load() {
			t.Fatal("active collection invisible to idle shutdown")
		}
		return nil, context.DeadlineExceeded
	}
	if s.collectMarketTape(t.Context(), read) || !s.marketCaches.marketTapeArchiveFailed.Load() || s.marketCaches.marketTapeCollecting.Load() {
		t.Fatal("failed collection masquerades as success or stays busy")
	}
	store := newStateStore(t)
	now, spx, qqq := tapeHistories(t)
	s.coreStore, s.now = store, func() time.Time { return now }
	var mu sync.Mutex
	var requests []rpc.MarketHistoryParams
	result, err := s.buildAndArchiveMarketTape(t.Context(), rpc.MarketTapeParams{Sessions: 60}, func(_ context.Context, p rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
		mu.Lock()
		requests = append(requests, p)
		mu.Unlock()
		if p.Contract.Symbol == "SPX" {
			return spx, nil
		}
		return qqq, nil
	})
	if err != nil || result.Archive == nil || len(requests) != 15 {
		t.Fatalf("bounded collection: %d %v", len(requests), err)
	}
	allowed := map[string]bool{}
	for _, c := range markettape.Contracts() {
		allowed[c.Symbol] = true
	}
	for _, p := range requests {
		if p.Range != "6M" || !allowed[p.Contract.Symbol] {
			t.Fatal("archive expanded acquisition beyond the fixed benchmark/basket histories")
		}
		delete(allowed, p.Contract.Symbol)
	}
	if len(allowed) != 0 {
		t.Fatal("duplicate request or missing basket member")
	}
	if s.marketCaches.marketTapeArchiveFailed.Load() {
		t.Fatal("successful storage failed to clear failure")
	}
}
