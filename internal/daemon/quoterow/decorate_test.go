// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quoterow

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestDelayedQuoteKeepsProvenanceAndSourceTime(t *testing.T) {
	now := time.Date(2026, 9, 15, 16, 0, 0, 0, time.UTC)
	price := 100.0
	for _, kind := range []string{rpc.MarketDataDelayed, rpc.MarketDataDelayedFrozen} {
		q := &rpc.Quote{Price: &price, Last: &price, PriceSource: "last", DataType: kind, Stale: true, AsOf: now}
		if got := EffectiveDataType(q, marketcal.Market(""), kind); got != kind {
			t.Fatalf("delayed origin became %q", got)
		}
		if at := priceTimeForSource(q, "last", &price, marketcal.Market("")); !at.IsZero() {
			t.Fatal("receipt time became broker price time")
		}
		q.TradeAt = now.Add(-20 * time.Minute)
		if at := priceTimeForSource(q, "last", &price, marketcal.Market("")); !at.Equal(q.TradeAt) {
			t.Fatal("lost delayed broker timestamp")
		}
		if at := priceTimeForSource(q, "bid", &price, marketcal.Market("")); !at.IsZero() {
			t.Fatal("delayed bid invented source time")
		}
	}
	if got := DataTypeName(0, true, false); got != rpc.MarketDataUnknown || rpc.IsLiveDataType(got) {
		t.Fatalf("unknown quote called executable live: %q", got)
	}
}

// TestDelayedFeedQuoteIsNeverFirm witnesses an unentitled index served from
// IBKR's delayed-frozen fallback: without a session calendar nothing else
// marks it, so it used to reach consumers as a firm quote.
func TestDelayedFeedQuoteIsNeverFirm(t *testing.T) {
	hasWarning := func(q *rpc.Quote, code string) bool {
		return slices.ContainsFunc(q.WarningDetails, func(w rpc.DataWarning) bool { return w.Code == code })
	}
	index := &rpc.Quote{
		Symbol:    "SYNTH",
		Contract:  rpc.ContractParams{Symbol: "SYNTH", SecType: "IND", Exchange: "NASDAQ", Currency: "USD"},
		Mark:      new(30470.29296875),
		PrevClose: new(30470.29),
		DataType:  rpc.MarketDataDelayedFrozen,
		AsOf:      time.Date(2026, 9, 24, 12, 10, 0, 0, time.UTC),
	}
	Decorate(index, marketcal.Market(""))
	if index.QuoteQuality != "indicative" || !index.Indicative || !hasWarning(index, "delayed_feed") {
		t.Fatalf("delayed-frozen index served as quality=%q indicative=%t warnings=%+v", index.QuoteQuality, index.Indicative, index.WarningDetails)
	}
	if !index.PriceAt.IsZero() || !index.QuotePriceAt.IsZero() || index.Change == nil {
		t.Fatalf("delayed mark invented a price clock or lost its broker change: at=%s quote_at=%s change=%v", index.PriceAt, index.QuotePriceAt, index.Change)
	}

	open := time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC)
	for _, feed := range []string{rpc.MarketDataDelayed, rpc.MarketDataLive} {
		q := &rpc.Quote{
			Symbol:    "SYNTH",
			Contract:  rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Currency: "USD"},
			Last:      new(100.0),
			PrevClose: new(99.0),
			TradeAt:   open.Add(-5 * time.Minute),
			PriceAt:   open.Add(-5 * time.Minute),
			DataType:  feed,
			AsOf:      open,
		}
		Decorate(q, marketcal.MarketUSEquity)
		delayed := feed == rpc.MarketDataDelayed
		want := "firm"
		if delayed {
			want = "indicative"
		}
		if q.QuoteQuality != want || q.Indicative != delayed || hasWarning(q, "delayed_feed") != delayed {
			t.Fatalf("%s in-session stock: quality=%q indicative=%t warnings=%+v, want %s", feed, q.QuoteQuality, q.Indicative, q.WarningDetails, want)
		}
		if hasWarning(q, "off_hours_quote") {
			t.Fatalf("%s in-session stock called off-hours", feed)
		}
	}
}

// TestDelayedPrintIsHeldToStalenessBeyondItsFeedLag witnesses the in-session
// staleness bound. A delayed print carries its trade time, which IBKR's
// delayed feed serves 15 to 20 minutes late, so a bound written for live
// prices called every ordinary delayed print stale. Live prices keep the
// bound; a delayed price is held to it beyond the feed's lag.
func TestDelayedPrintIsHeldToStalenessBeyondItsFeedLag(t *testing.T) {
	open := time.Date(2026, 9, 23, 15, 0, 0, 0, time.UTC) // Wednesday 11:00 New York
	for _, tc := range []struct {
		feed  string
		age   time.Duration
		stale bool
	}{
		{rpc.MarketDataDelayed, 16 * time.Minute, false},
		{rpc.MarketDataDelayed, 40 * time.Minute, true},
		{rpc.MarketDataLive, 16 * time.Minute, true},
		{rpc.MarketDataLive, 5 * time.Minute, false},
	} {
		q := &rpc.Quote{
			Symbol:    "SYNTH",
			Contract:  rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Currency: "USD"},
			Last:      new(100.0),
			PrevClose: new(99.0),
			TradeAt:   open.Add(-tc.age),
			PriceAt:   open.Add(-tc.age),
			DataType:  tc.feed,
			AsOf:      open,
		}
		Decorate(q, marketcal.MarketUSEquity)
		if q.Stale != tc.stale {
			t.Fatalf("%s print %s old in session: stale=%t (%s), want %t", tc.feed, tc.age, q.Stale, q.StaleReason, tc.stale)
		}
		if tc.feed == rpc.MarketDataDelayed && !tc.stale && (q.QuoteQuality != "indicative" || q.DataType != rpc.MarketDataDelayed) {
			t.Fatalf("current delayed print lost its delayed label: quality=%q data_type=%q", q.QuoteQuality, q.DataType)
		}
	}
}

func TestQuoteTradeClockCannotBecomeAReceiptClock(t *testing.T) {
	received := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	traded := received.Add(-16 * time.Hour)
	q := &rpc.Quote{AsOf: received, Contract: rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Currency: "USD"}}
	FillTicks(q, &ibkrlib.MarketData{Last: 123, LastTradeTime: traded})
	Decorate(q, marketcal.MarketUSEquity)
	if !q.TradeAt.Equal(traded) {
		t.Fatal("quote decoration replaced the broker trade clock with local time")
	}
	q.AsOf = received.Add(time.Hour)
	FillTicks(q, &ibkrlib.MarketData{Last: 123})
	Decorate(q, marketcal.MarketUSEquity)
	if !q.TradeAt.IsZero() {
		t.Fatal("missing broker trade time inherited an earlier trade or receipt clock")
	}
}

func TestDecorateQuoteMarksOldLivePriceStale(t *testing.T) {
	t.Parallel()
	loc := mustLocation(t, "America/New_York")
	last, prev := 652.10, 650.25
	asOf := time.Date(2026, 5, 26, 10, 30, 0, 0, loc)
	q := &rpc.Quote{
		Symbol:    "SPY",
		Last:      &last,
		PrevClose: &prev,
		DataType:  rpc.MarketDataLive,
		PriceAt:   asOf.Add(-20 * time.Minute),
		AsOf:      asOf,
	}

	Decorate(q, marketcal.MarketUSEquity)

	if q.Price == nil || *q.Price != last {
		t.Fatalf("Price = %v, want last %.2f", q.Price, last)
	}
	if q.PriceSource != "last" {
		t.Fatalf("PriceSource = %q, want last", q.PriceSource)
	}
	if q.Change == nil || math.Abs(*q.Change-1.85) > 0.0001 {
		t.Fatalf("Change = %v, want 1.85", q.Change)
	}
	if !q.Stale {
		t.Fatal("expected stale quote during open market")
	}
	if !strings.Contains(q.StaleReason, "20m old") {
		t.Fatalf("StaleReason = %q, want age detail", q.StaleReason)
	}
	if got, want := q.PriceAsOf, "Frozen: May 26 at 10:10:00 AM EDT"; got != want {
		t.Fatalf("PriceAsOf = %q, want %q", got, want)
	}
	if q.DataType != rpc.MarketDataFrozen {
		t.Fatalf("DataType = %q, want frozen for stale selected price", q.DataType)
	}
}

func mustLocation(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatalf("load location %q: %v", name, err)
	}
	return loc
}
