// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quoterow

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The bare-symbol fallback re-routes a stock the classifier may know better;
// it cannot help an index or future, a definition verdict, or an inactive
// name, and re-asking there only draws a second code 200.
func TestQuoteHistoryRetriesBySymbolOnlyWhereTheClassifierCanHelp(t *testing.T) {
	transport := errors.New("historical rate limit: context deadline exceeded")
	for _, tc := range []struct {
		secType string
		err     error
		want    bool
	}{
		{"STK", transport, true},
		{"", transport, true},
		{"IND", transport, false},
		{"FUT", transport, false},
		{"STK", fmt.Errorf("unresolved: %w", ibkr.ErrContractNoDefinition), false},
		{"STK", ibkr.ErrSymbolInactive, false},
	} {
		if got := retriesBySymbol(tc.secType, tc.err); got != tc.want {
			t.Errorf("quoteHistoryRetriesBySymbol(%q, %v) = %t, want %t", tc.secType, tc.err, got, tc.want)
		}
	}
}

// After the close IBKR's close tick on a US cash index is that day's own
// close, so the index read +0.00 against itself (VIX 18.39, 0.00%). Its
// regular close and the close before it come from the daily bars, as an
// ETF's do.
func TestCashIndexAfterTheCloseCarriesItsSessionChange(t *testing.T) {
	last, sameDay := 7676.61, 7676.77
	closedAt := time.Date(2026, 10, 27, 5, 0, 0, 0, time.UTC)
	q := &rpc.Quote{Symbol: "SPX", Contract: rpc.ContractParams{Symbol: "SPX", SecType: "IND", Exchange: "CBOE", Currency: "USD"},
		Last: &last, PrevClose: &sameDay, AsOf: closedAt}

	market, ok := BarsMarket(q, "", false)
	if !ok || market != marketcal.MarketUSEquity {
		t.Fatalf("a closed US cash index needs the US equity daily bars, got %q %v", market, ok)
	}
	FillFromBars(q, market, []ibkrlib.HistoricalBar{
		{Date: "20261023", Close: 7600}, {Date: "20261026", Close: 7676.61},
	})
	Decorate(q, "")
	if q.RegularClose == nil || *q.RegularClose != 7676.61 || q.PriorRegularClose == nil || *q.PriorRegularClose != 7600 {
		t.Fatalf("regular close %v, prior %v; want 7676.61 after 7600", q.RegularClose, q.PriorRegularClose)
	}
	if q.RegularChange == nil || *q.RegularChange < 76.6 || *q.RegularChange > 76.62 {
		t.Fatalf("regular change %v, want +76.61 against the prior session", q.RegularChange)
	}
	if want := time.Date(2026, 10, 26, 20, 0, 0, 0, time.UTC); !q.RegularCloseAt.Equal(want) {
		t.Fatalf("regular close at %v, want the session's close %v", q.RegularCloseAt, want)
	}
}

func TestCashIndexHistoryOnlyWhenTheUSMarketIsClosed(t *testing.T) {
	index := rpc.ContractParams{Symbol: "SPX", SecType: "IND", Exchange: "CBOE", Currency: "USD"}
	last := 7676.61
	open := &rpc.Quote{Contract: index, Last: &last, AsOf: time.Date(2026, 10, 26, 15, 0, 0, 0, time.UTC)}
	if _, ok := BarsMarket(open, "", false); ok {
		t.Fatal("an open session's index quote is current; no daily bars")
	}
	closed := &rpc.Quote{Contract: index, Last: &last, AsOf: time.Date(2026, 10, 27, 5, 0, 0, 0, time.UTC)}
	known := 7676.61
	closed.RegularClose = &known
	if _, ok := BarsMarket(closed, "", false); ok {
		t.Fatal("a regular close already supplied is not read again")
	}
	foreign := &rpc.Quote{Contract: rpc.ContractParams{Symbol: "DAX", SecType: "IND", Exchange: "EUREX", Currency: "EUR"}, Last: &last, AsOf: closed.AsOf}
	if _, ok := BarsMarket(foreign, "", false); ok {
		t.Fatal("a non-USD index has no US equity close")
	}
}

// A quote's history fallback reads the contract the quote named, by its contract
// id: the fill quote and the display know the listing only that way, and with no
// id the read would look the stock up on SMART, which IBKR refuses for SEHK and SGX.
func TestQuoteHistoryKeepsTheQuotesContractID(t *testing.T) {
	c := historicalContract(&rpc.Quote{Symbol: "700", Contract: rpc.ContractParams{ConID: 900700, Symbol: "700", SecType: "STK", Exchange: "SMART", Currency: "HKD"}})
	if c.ConID != 900700 {
		t.Fatalf("history contract = %+v, want the quote's contract id", c)
	}
}
