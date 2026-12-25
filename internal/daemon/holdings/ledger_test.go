// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"context"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A foreign currency whose rate is missing or reads 1 is looked up. One that
// cannot be found is left without a rate: a rate of 1 would value it as base
// currency.
func TestLedgerRepairNeverKeepsAPlaceholderRate(t *testing.T) {
	ledger := map[string]broker.CurrencyLedger{
		"EUR":   {ExchangeRate: 1},
		"usd ":  {ExchangeRate: 1, NetLiquidationByCurrency: 500},
		"CHF":   {ExchangeRate: 0},
		"GBP":   {ExchangeRate: 1.15},
		"KRW":   {ExchangeRate: 1},
		"  \t ": {ExchangeRate: 3},
	}
	var mu sync.Mutex
	var asked []string
	got := RepairLedgerWith(t.Context(), ledger, "eur", time.Second, func(_ context.Context, base, ccy string, _ time.Duration) (float64, bool) {
		mu.Lock()
		asked = append(asked, base+"/"+ccy)
		mu.Unlock()
		rate, ok := map[string]float64{"USD": 0.9, "CHF": -1}[ccy]
		return rate, ok
	})
	slices.Sort(asked)
	if want := []string{"EUR/CHF", "EUR/KRW", "EUR/USD"}; !slices.Equal(asked, want) {
		t.Fatalf("asked for %v, want %v", asked, want)
	}
	for ccy, want := range map[string]float64{"EUR": 1, "USD": 0.9, "CHF": 0, "GBP": 1.15, "KRW": 0} {
		if row, ok := got[ccy]; !ok || row.ExchangeRate != want {
			t.Errorf("%s rate = %v (present %t), want %v", ccy, row.ExchangeRate, ok, want)
		}
	}
	if len(got) != 5 || got["USD"].NetLiquidationByCurrency != 500 {
		t.Errorf("ledger rows changed: %+v", got)
	}
	if ledger["usd "].ExchangeRate != 1 {
		t.Error("the broker's own ledger was written to")
	}
}

// Without a base currency nothing says which rates are placeholders.
func TestLedgerRepairNeedsABaseCurrency(t *testing.T) {
	got := RepairLedgerWith(t.Context(), map[string]broker.CurrencyLedger{"USD": {ExchangeRate: 1}}, "", time.Second, func(context.Context, string, string, time.Duration) (float64, bool) {
		t.Error("a rate was looked up")
		return 0, false
	})
	if got["USD"].ExchangeRate != 1 {
		t.Fatalf("ledger = %+v", got)
	}
}

// The fresher ledger wins, the other fills its gaps, and a held currency still
// without a rate is named.
func TestLedgersMergeAndNameTheGaps(t *testing.T) {
	merged := MergeLedgers(
		map[string]broker.CurrencyLedger{"usd": {ExchangeRate: 0.9}},
		map[string]broker.CurrencyLedger{"USD": {ExchangeRate: 0.5}, "CHF": {ExchangeRate: 1.05}, "KRW": {}},
	)
	if merged["USD"].ExchangeRate != 0.9 || merged["CHF"].ExchangeRate != 1.05 || len(merged) != 3 {
		t.Fatalf("merged = %+v", merged)
	}
	stocks := []rpc.PositionView{{Currency: "EUR"}, {Currency: "USD"}, {Currency: "krw"}, {Currency: "SEK"}, {}}
	options := []rpc.PositionView{{Currency: "SEK"}, {Currency: "CHF"}}
	if got := MissingRates(stocks, options, merged, "EUR"); !slices.Equal(got, []string{"KRW", "SEK"}) {
		t.Fatalf("missing = %v, want KRW and SEK", got)
	}
}
