// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestUnderlyingQuoteRetainsHeldStockIdentity(t *testing.T) {
	g := rpc.PositionGroup{Underlying: "SYNTH", Stock: &rpc.PositionView{ConID: 91, Symbol: "SYNTH", SecType: "STOCK", Currency: "EUR", Exchange: "IBIS"}}
	c, ok := rpc.UnderlyingMarketContract(g)
	if !ok || c.ConID != 91 || c.Currency != "EUR" || c.Exchange != "IBIS" {
		t.Fatal("held identity lost")
	}
	g.Stock = nil
	g.Options = []rpc.PositionView{{Symbol: "SYNTH", Currency: "USD"}}
	c, ok = rpc.UnderlyingMarketContract(g)
	if !ok || c.SecType != "STK" || c.ConID != 0 {
		t.Fatal("option identity masquerades as underlying")
	}
}

// TestMarketSnapshotCountsDelayedPreviousCloseAsCovered witnesses the
// unentitled index served off-session from IBKR's delayed-frozen feed: it
// carries only a previous close, with no current price and no regular close,
// and made every market snapshot partial although delayed prices are
// accepted with their labels. It is covered and named as delayed; rows with
// nothing to display stay missing.
func TestMarketSnapshotCountsDelayedPreviousCloseAsCovered(t *testing.T) {
	offSession := time.Date(2026, 9, 25, 2, 0, 0, 0, time.UTC)
	quote := func(dataType string) *rpc.Quote {
		q := &rpc.Quote{Symbol: "SYNX", Contract: rpc.ContractParams{Symbol: "SYNX", SecType: "IND", Exchange: "NASDAQ", Currency: "USD"}, PrevClose: new(24000.5), DataType: dataType, AsOf: offSession}
		quotes.Decorate(q, marketcal.Market(""))
		return q
	}
	delayed := quote(rpc.MarketDataDelayedFrozen)
	if delayed.PriceSource != "prev_close" || delayed.DataType != rpc.MarketDataPrevClose || delayed.FeedType != rpc.MarketDataDelayedFrozen || delayed.QuotePrice != nil || delayed.RegularClose != nil || delayed.Price == nil {
		t.Fatalf("fixture is not the delayed-frozen previous-close shape: %+v", delayed)
	}
	if delayed.QuoteQuality != "prev_close" || !slices.ContainsFunc(delayed.WarningDetails, func(w rpc.DataWarning) bool { return w.Code == "delayed_feed" }) {
		t.Fatalf("delayed previous close lost its labels: quality=%q warnings=%+v", delayed.QuoteQuality, delayed.WarningDetails)
	}
	live := &rpc.Quote{Symbol: "SYNL", Contract: rpc.ContractParams{Symbol: "SYNL", SecType: "IND", Currency: "USD"}, Last: new(5000.0), PrevClose: new(4990.0), DataType: rpc.MarketDataFrozen, AsOf: offSession}
	quotes.Decorate(live, marketcal.Market(""))
	snapshot := func(extra ...rpc.MarketInstrument) *rpc.MarketSnapshotResult {
		result := &rpc.MarketSnapshotResult{CoverageStatus: "complete", Instruments: []rpc.MarketInstrument{
			{Key: "nasdaq", Name: "Synthetic delayed index", Kind: "index", Quote: delayed},
			{Key: "sp500", Name: "Synthetic live index", Kind: "index", Quote: live},
		}}
		result.Underlyings = extra
		markMarketSnapshotCoverage(result)
		return result
	}
	if got := snapshot(); got.CoverageStatus != "complete" || !slices.Equal(got.Delayed, []string{"Synthetic delayed index"}) {
		t.Fatalf("delayed previous close counted as missing: coverage=%s delayed=%v", got.CoverageStatus, got.Delayed)
	}
	stale := *quote(rpc.MarketDataDelayedFrozen)
	stale.Stale = true
	for name, row := range map[string]rpc.MarketInstrument{
		"error":                   {Name: "SYNE", Error: "no ticks"},
		"no quote":                {Name: "SYNN"},
		"live previous close":     {Name: "SYNP", Quote: quote(rpc.MarketDataLive)},
		"stale delayed":           {Name: "SYNS", Quote: &stale},
		"delayed without a close": {Name: "SYND", Quote: &rpc.Quote{Symbol: "SYND", DataType: rpc.MarketDataDelayedFrozen}},
	} {
		if got := snapshot(row); got.CoverageStatus != "partial" {
			t.Fatalf("%s row counted as covered", name)
		}
	}
}

// TestMarketSnapshotFollowsHistoryOnlyForPricedRows witnesses the delisted
// holding whose code-200 stale shell still carries the position ConID: the
// snapshot followed its 1D and 1Y history, so the background refresh asked
// IBKR for a definition every broker session. Only a row the broker priced
// is followed.
func TestMarketSnapshotFollowsHistoryOnlyForPricedRows(t *testing.T) {
	contract := func(conID int, symbol string) rpc.ContractParams {
		return rpc.ContractParams{ConID: conID, Symbol: symbol, SecType: "STK", Exchange: "SMART", Currency: "USD"}
	}
	priced := contract(900101, "SYNP")
	dead := contract(900102, "SYNTHQ")
	result := &rpc.MarketSnapshotResult{Underlyings: []rpc.MarketInstrument{
		{Key: "SYNP", Name: "SYNP", Kind: "underlying", Quote: &rpc.Quote{Symbol: "SYNP", Contract: priced, QuotePrice: new(12.5)}},
		{Key: "SYNTHQ", Name: "SYNTHQ", Kind: "underlying", Quote: &rpc.Quote{Symbol: "SYNTHQ", Contract: dead, Stale: true, StaleReason: `subscription "SYNTHQ" rejected by gateway: code=200 msg=No security definition has been found for the request`}},
	}}
	followed := map[string]bool{}
	s := &Server{testSeams: serverTestSeams{marketHistoryFetchForTest: func(_ context.Context, p rpc.MarketHistoryParams, _ int, _ time.Time) (*rpc.MarketHistoryResult, error) {
		if p.Contract.ConID != priced.ConID && p.Contract.ConID != dead.ConID {
			t.Errorf("followed %+v", p.Contract)
		}
		followed[p.Contract.Symbol+" "+p.Range] = true
		return nil, errors.New("synthetic")
	}}}
	s.followSnapshotHistory(result)
	s.charts().RefreshDue(t.Context())
	for _, r := range []string{"1D", "1Y"} {
		if !followed["SYNP "+r] {
			t.Fatalf("priced row lost its %s history interest", r)
		}
		if followed["SYNTHQ "+r] {
			t.Fatalf("code-200 shell registered %s history interest", r)
		}
	}
	if len(followed) != 2 {
		t.Fatalf("interest = %v, want the priced row's 1D and 1Y", followed)
	}
}
