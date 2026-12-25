// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package lendingmarket

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/rpc"
)

func fixture(t *testing.T) (rpc.ContractParams, *rpc.MarketHistoryResult, time.Time) {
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
	c, h, now := fixture(t)
	r := Project(c, h, nil, now)
	if r.Status != "available" || *r.AvgDollarVolume20D != 20000000 || *r.YTDChangePct != 100 || r.YTDBaseDate != "2025-12-31" || r.VolumeDate != "2026-10-02" || r.PriceKind != "close" {
		t.Fatalf("wrong projection: %+v", r)
	}
	if err := rpc.ValidateLendingMarketResult(rpc.LendingMarketResult{Kind: "lending_market", Symbols: []string{"AAA"}, Rows: []rpc.LendingMarketRow{r}}, []string{"AAA"}); err != nil {
		t.Fatal(err)
	}
	h.Points[len(h.Points)-3].Volume = nil
	if r = Project(c, h, nil, now); r.AvgDollarVolume20D != nil || r.Price == nil {
		t.Fatal("missing volume must withhold liquidity only")
	}
	h.Points = h.Points[30:]
	for i, p := range h.Points {
		if p.At.Format(time.DateOnly) == "2025-12-31" {
			h.Points = append(h.Points[:i], h.Points[i+1:]...)
			break
		}
	}
	if r = Project(c, h, nil, now); r.YTDChangePct != nil {
		t.Fatal("must not substitute first YTD price for year-end baseline")
	}
	h.Contract.ConID++
	if r = Project(c, h, nil, now); r.Price != nil {
		t.Fatal("wrong contract accepted")
	}
}

func TestLendingMarketIntradayAndFrozenFallback(t *testing.T) {
	c, h, now := fixture(t)
	q := &rpc.Quote{Contract: c, Last: new(21.0), PrevClose: new(20.0), TradeAt: now.Add(-time.Minute), DataType: rpc.MarketDataDelayed, Volume: new(int64(300000))}
	r := Project(c, h, q, now)
	if r.PriceKind != "delayed" || *r.Price != 21 || r.DayChangePct == nil || *r.DayChangePct < 4.99 || *r.YTDChangePct != 100 {
		t.Fatal("intraday context changed completed-close YTD")
	}
	q.TradeAt = now.Add(-time.Hour)
	if r = Project(c, h, q, now); r.PriceKind != "close" || *r.Volume != 1000000 {
		t.Fatal("old trade masqueraded as intraday")
	}
	q.TradeAt = now.Add(time.Minute)
	if r = Project(c, h, q, now); r.PriceKind != "close" {
		t.Fatal("future trade accepted")
	}
	h.Points = h.Points[:len(h.Points)-1]
	if r = Project(c, h, nil, now); r.Price != nil || r.AvgDollarVolume20D != nil {
		t.Fatal("missing final session must not become current data")
	}
}

func TestLendingDatedWeekendPriceSurvivesYearHistoryFailure(t *testing.T) {
	c, _, now := fixture(t)
	closeAt := time.Date(2026, 10, 2, 20, 0, 0, 0, time.UTC)
	empty := Project(c, nil, nil, now)
	q := &rpc.Quote{Contract: c, RegularClose: new(20.0), RegularCloseAt: closeAt, RegularChangePct: new(2.0), PrevClose: new(19.0), Last: new(21.0)}
	price := OverlayQuote(empty, c, q, now)
	if price.Price == nil || *price.Price != 20 || !price.PriceAt.Equal(closeAt) || price.PriceKind != "close" || price.YTDChangePct != nil {
		t.Fatalf("weekend dated close lost or wrong source: %+v", price)
	}
	failed := Project(c, nil, nil, now.Add(time.Minute))
	retained := RetainCompletedPrice(price, failed, "2026-10-02")
	if retained.Price == nil || *retained.Price != 20 {
		t.Fatal("year-history failure erased phase-one close")
	}
	if RetainCompletedPrice(price, failed, "2026-10-05").Price != nil {
		t.Fatal("old session close renewed after next session")
	}
	q.RegularCloseAt = time.Time{}
	if OverlayQuote(empty, c, q, now).Price != nil {
		t.Fatal("undated last/prev-close invented a price date")
	}
	q.RegularCloseAt = closeAt.AddDate(0, 0, -1)
	if OverlayQuote(empty, c, q, now).Price != nil {
		t.Fatal("older regular close promoted to latest session")
	}
}

func TestLendingThinEnrichmentPreservesMatchingCompletedFields(t *testing.T) {
	c, h, now := fixture(t)
	old := Project(c, h, nil, now)
	thin := old
	thin.Volume = nil
	thin.VolumeDate = ""
	thin.DayChangePct = nil
	thin.AvgDollarVolume20D = nil
	thin.LiquidityAsOf = ""
	thin.YTDChangePct = nil
	thin.YTDAsOf = ""
	thin.YTDBaseDate = ""
	thin.Status = "partial"
	got := RetainCompletedPrice(old, thin, "2026-10-02")
	if got.Volume == nil || got.AvgDollarVolume20D == nil || got.DayChangePct == nil || got.YTDChangePct == nil {
		t.Fatal("thin yearly history erased independently dated price-phase fields")
	}
	thin.Price = new(25.0)
	got = RetainCompletedPrice(old, thin, "2026-10-02")
	if got.DayChangePct != nil || got.AvgDollarVolume20D != nil || got.YTDChangePct != nil {
		t.Fatal("corrected close inherited mismatched return/turnover metrics")
	}
}
