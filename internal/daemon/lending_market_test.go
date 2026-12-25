// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/marketevents"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func lendingMarketFixture(t *testing.T) (rpc.ContractParams, *rpc.MarketHistoryResult, time.Time) {
	t.Helper()
	now := time.Date(2026, 10, 4, 10, 0, 0, 0, time.UTC)
	c := rpc.ContractParams{Symbol: "AAA", ConID: 91001, SecType: "STK", Currency: "USD", Exchange: "SMART"}
	h := &rpc.MarketHistoryResult{Contract: c, Interval: "1 day", TimestampKind: "session_date", PriceBasis: "TRADES", AsOf: now}
	h.Points = append(h.Points, rpc.MarketHistoryPoint{At: time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC), Value: 10, Volume: new(int64(1000000))})
	sessions, err := markettape.ArchiveCalendar(now.AddDate(0, 0, -370), 372)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range sessions {
		if s.Close.After(now) {
			continue
		}
		at, _ := time.Parse(time.DateOnly, s.Date)
		v := int64(1000000)
		price := 10.0
		if at.Year() == 2026 {
			price = 20
		}
		h.Points = append(h.Points, rpc.MarketHistoryPoint{At: at, Value: price, Volume: &v})
	}
	return c, h, now
}
func TestLendingMarketCompletedDatesAndGaps(t *testing.T) {
	c, h, now := lendingMarketFixture(t)
	r := projectLendingMarket(c, h, nil, now)
	if r.Status != "available" || *r.AvgDollarVolume20D != 20000000 || *r.YTDChangePct != 100 || r.YTDBaseDate != "2025-12-31" || r.VolumeDate != "2026-10-02" || r.PriceKind != "close" {
		t.Fatalf("wrong projection: %+v", r)
	}
	if err := rpc.ValidateLendingMarketResult(rpc.LendingMarketResult{Kind: "lending_market", Symbols: []string{"AAA"}, Rows: []rpc.LendingMarketRow{r}}, []string{"AAA"}); err != nil {
		t.Fatal(err)
	}
	h.Points[len(h.Points)-3].Volume = nil
	if r = projectLendingMarket(c, h, nil, now); r.AvgDollarVolume20D != nil || r.Price == nil {
		t.Fatal("missing volume must withhold liquidity only")
	}
	h.Points = h.Points[30:]
	for i, p := range h.Points {
		if p.At.Format(time.DateOnly) == "2025-12-31" {
			h.Points = append(h.Points[:i], h.Points[i+1:]...)
			break
		}
	}
	if r = projectLendingMarket(c, h, nil, now); r.YTDChangePct != nil {
		t.Fatal("must not substitute first YTD price for year-end baseline")
	}
	h.Contract.ConID++
	if r = projectLendingMarket(c, h, nil, now); r.Price != nil {
		t.Fatal("wrong contract accepted")
	}
}
func TestLendingMarketIntradayAndFrozenFallback(t *testing.T) {
	c, h, now := lendingMarketFixture(t)
	q := &rpc.Quote{Contract: c, Last: new(21.0), PrevClose: new(20.0), TradeAt: now.Add(-time.Minute), DataType: rpc.MarketDataDelayed, Volume: new(int64(300000))}
	r := projectLendingMarket(c, h, q, now)
	if r.PriceKind != "delayed" || *r.Price != 21 || r.DayChangePct == nil || *r.DayChangePct < 4.99 || *r.YTDChangePct != 100 {
		t.Fatal("intraday context changed completed-close YTD")
	}
	q.TradeAt = now.Add(-time.Hour)
	if r = projectLendingMarket(c, h, q, now); r.PriceKind != "close" || *r.Volume != 1000000 {
		t.Fatal("old trade masqueraded as intraday")
	}
	q.TradeAt = now.Add(time.Minute)
	if r = projectLendingMarket(c, h, q, now); r.PriceKind != "close" {
		t.Fatal("future trade accepted")
	}
	h.Points = h.Points[:len(h.Points)-1]
	if r = projectLendingMarket(c, h, nil, now); r.Price != nil || r.AvgDollarVolume20D != nil {
		t.Fatal("missing final session must not become current data")
	}
}

func TestLendingMarketBoundedInterestIdentityAndExpiry(t *testing.T) {
	c, _, now := lendingMarketFixture(t)
	s := &Server{now: func() time.Time { return now }}
	m := &syntheticMarketEvents{now: &now}
	s.marketCaches.marketEvents = m.cache()
	friday := time.Date(2026, 10, 2, 19, 0, 0, 0, time.UTC)
	list := func(at time.Time, conID string) {
		t.Helper()
		m.deliver(t, s.marketCaches.marketEvents, at, marketevents.BorrowFeeEntry{AsOf: at, SourceURL: "ftp://synthetic.invalid/usa.txt", Symbols: map[string]marketevents.BorrowFeeRecord{"AAA": {Symbol: "AAA", ConID: conID, Currency: "USD"}}})
	}
	list(friday, "91001")
	s.marketCaches.lendingMarket.entries = map[string]lendingMarketEntry{}
	for i := range lendingMarketCapacity {
		s.marketCaches.lendingMarket.entries[fmt.Sprint(i)] = lendingMarketEntry{until: now.Add(time.Minute)}
	}
	raw, _ := json.Marshal(rpc.LendingMarketParams{Symbols: []string{"AAA"}})
	read := func() rpc.LendingMarketRow {
		t.Helper()
		r, err := s.handleLendingMarket(t.Context(), &rpc.Request{Params: raw})
		if err != nil {
			t.Fatal(err)
		}
		return r.Rows[0]
	}
	if r := read(); r.Status != "pending" || len(s.marketCaches.lendingMarket.entries) != lendingMarketCapacity {
		t.Fatal("capacity was not bounded")
	}
	s.marketCaches.lendingMarket.entries["0"] = lendingMarketEntry{until: now.Add(-time.Second)}
	if r := read(); r.Status != "pending" || r.Contract != c || len(s.marketCaches.lendingMarket.entries) != lendingMarketCapacity {
		t.Fatal("expired interest was not reclaimed")
	}
	s.marketCaches.lendingMarket.entries["AAA"] = lendingMarketEntry{contract: c, until: now.Add(time.Minute), row: rpc.LendingMarketRow{Status: "available", Price: new(20.0), ValidUntil: now.Add(-time.Second)}}
	if r := read(); r.Price != nil || r.Status != "pending" {
		t.Fatal("expired financial fields served")
	}
	list(friday.Add(time.Hour-time.Minute), "91002")
	if r := read(); r.Contract.ConID != 91002 || r.Price != nil {
		t.Fatal("contract identity change retained prior evidence")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.startLendingMarketRefresh(ctx)
	done := make(chan struct{})
	go func() { s.marketCaches.marketData.loopWG.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("market worker did not join on shutdown")
	}
}

// Delisted names that IBKR's short-stock file still lists answer "no security
// definition" for their conID. The worker once asked every five minutes, a
// WARN per name, about 200 lines an hour; later it still asked once per
// broker session, 52 lines over five reconnects and restarts. The verdict on
// a conID now outlives both and lapses after a month.
func TestLendingMarketParksAContractTheBrokerDoesNotKnow(t *testing.T) {
	c, _, now := lendingMarketFixture(t)
	clock := now
	store := openAlertRegistryTestStore(t, alertRegistryTestPath(t))
	t.Cleanup(func() { _ = store.Close() })
	sessionCurrent := true
	newServer := func() *Server {
		s := &Server{coreStore: store, now: func() time.Time { return clock }}
		s.testSeams.marketHistorySessionCurrentForTest = func(broker.SessionBinding) bool { return sessionCurrent }
		s.marketCaches.lendingMarket.entries = map[string]lendingMarketEntry{"AAA": {contract: c, family: "lending", until: clock.Add(24 * time.Hour)}}
		return s
	}
	s := newServer()
	reads := 0
	read := func(context.Context, lendingMarketEntry) (rpc.LendingMarketRow, rpc.LendingMarketRow, error) {
		reads++
		empty := projectLendingMarket(c, nil, nil, clock)
		return empty, empty, fmt.Errorf("chart: %w", ibkrlib.ErrContractNoDefinition)
	}
	visible := func() rpc.LendingMarketRow {
		return lendingMarketVisible(s.marketCaches.lendingMarket.entries["AAA"], clock, lendingCompletedSession(clock))
	}
	s.refreshLendingMarketOnce(t.Context(), read)
	if row := visible(); reads != 1 || row.Status != "unavailable" || !strings.Contains(row.Detail, "does not recognise") {
		t.Fatalf("verdict not recorded: reads=%d row=%+v", reads, row)
	}
	// The old five-minute retry, past the session floor, then a new session.
	for _, step := range []time.Duration{lendingMarketLifetime, marketHistoryDefinitionMissFloor} {
		clock = clock.Add(step + time.Second)
		s.refreshLendingMarketOnce(t.Context(), read)
	}
	sessionCurrent = false
	clock = clock.Add(marketHistoryDefinitionMissFloor + time.Second)
	s.refreshLendingMarketOnce(t.Context(), read)
	if row := visible(); reads != 1 || row.Status != "unavailable" {
		t.Fatalf("asked again after a broker session change: reads=%d row=%+v", reads, row)
	}
	// A daemon restart reads the verdict back from the store.
	s = newServer()
	clock = clock.Add(time.Hour)
	s.refreshLendingMarketOnce(t.Context(), read)
	if row := visible(); reads != 1 || row.Status != "unavailable" {
		t.Fatalf("asked again after a restart: reads=%d row=%+v", reads, row)
	}
	clock = now.Add(lendingContractVerdictMemory + time.Second)
	s.marketCaches.lendingMarket.entries["AAA"] = lendingMarketEntry{contract: c, family: "lending", until: clock.Add(24 * time.Hour)}
	s.refreshLendingMarketOnce(t.Context(), read)
	if reads != 2 {
		t.Fatalf("a lapsed verdict did not ask again: reads=%d", reads)
	}
}

// A contract the worker knows only by symbol has no conID to remember; its
// verdict holds for the broker session alone.
func TestLendingMarketVerdictWithoutConIDHoldsForTheSession(t *testing.T) {
	c, _, now := lendingMarketFixture(t)
	c.ConID = 0
	clock := now
	s := &Server{now: func() time.Time { return clock }}
	sessionCurrent := true
	s.testSeams.marketHistorySessionCurrentForTest = func(broker.SessionBinding) bool { return sessionCurrent }
	s.marketCaches.lendingMarket.entries = map[string]lendingMarketEntry{"AAA": {contract: c, family: "lending", until: now.Add(24 * time.Hour), focusFamily: "lending", focusUntil: now.Add(2 * time.Hour)}}
	reads := 0
	read := func(ctx context.Context, _ lendingMarketEntry) (rpc.LendingMarketRow, rpc.LendingMarketRow, error) {
		reads++
		// The worker records the verdict itself, so the broker's echo of it
		// must not log as a warning per delisted name.
		if !ibkrlib.DefinitionMissClassified(ctx) {
			t.Error("lending read does not mark its definition misses as classified")
		}
		empty := projectLendingMarket(c, nil, nil, clock)
		return empty, empty, fmt.Errorf("chart: %w", ibkrlib.ErrContractNoDefinition)
	}
	s.refreshLendingMarketOnce(t.Context(), read)
	clock = clock.Add(marketHistoryDefinitionMissFloor + time.Second)
	s.refreshLendingMarketOnce(t.Context(), read)
	if reads != 1 || len(s.marketCaches.lendingMarket.verdicts) != 0 {
		t.Fatalf("session verdict: reads=%d verdicts=%d", reads, len(s.marketCaches.lendingMarket.verdicts))
	}
	sessionCurrent = false
	clock = clock.Add(marketHistoryDefinitionMissFloor + time.Second)
	s.refreshLendingMarketOnce(t.Context(), read)
	if reads != 2 {
		t.Fatalf("a new broker session did not ask again: reads=%d", reads)
	}
}

func TestLendingContractVerdictIsTheBrokersAnswerOnly(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{fmt.Errorf("chart: %w", ibkrlib.ErrContractNoDefinition), true},
		{ibkrlib.ErrSymbolInactive, true},
		{&ibkrlib.HistoricalRequestError{Code: 162, Message: "Historical Market Data Service error message:Unknown contract"}, true},
		{&ibkrlib.HistoricalRequestError{Code: 162, Message: "Historical Market Data Service error message:HMDS query returned no data"}, false},
		{&ibkrlib.HistoricalRequestError{Code: 162, Message: "historical data pacing violation"}, false},
		{context.DeadlineExceeded, false},
		{nil, false},
	} {
		if got := lendingContractVerdict(tc.err); got != tc.want {
			t.Errorf("lendingContractVerdict(%v) = %t, want %t", tc.err, got, tc.want)
		}
	}
}
