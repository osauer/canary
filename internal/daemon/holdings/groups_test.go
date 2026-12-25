// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"slices"
	"testing"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A dual-listed share held in two currencies is one group: its base value adds
// both rows, each at its own rate.
func TestGroupAddsBothListingsInBaseCurrency(t *testing.T) {
	stocks := []rpc.PositionView{
		{Symbol: "SYNX", SecType: "STK", Currency: "EUR", Quantity: 10, Mark: 100, MarketValue: 1000},
		{Symbol: "SYNX", SecType: "STK", Currency: "USD", Quantity: 10, Mark: 100, MarketValue: 1000},
	}
	FillFXRates(stocks, map[string]broker.CurrencyLedger{"USD": {ExchangeRate: 0.9}}, "EUR")
	FillBaseValues(stocks, "EUR")
	if v := stocks[1].MarketValueBase; v == nil || *v != 900 {
		t.Fatalf("USD row in base currency = %v, want 900", ptrValue(v))
	}
	groups := GroupByUnderlying(stocks, nil, "EUR", new(19000.0))
	if len(groups) != 1 {
		t.Fatalf("%d groups, want 1", len(groups))
	}
	g := groups[0]
	if g.GroupMarketValueBase == nil || *g.GroupMarketValueBase != 1900 || g.GroupMarketValuePctNLV == nil || *g.GroupMarketValuePctNLV != 10 {
		t.Fatalf("group value %v, share of the account %v; want 1900 and 10%%", ptrValue(g.GroupMarketValueBase), ptrValue(g.GroupMarketValuePctNLV))
	}
}

// One row without a rate leaves the group's base value unknown and the group
// named as unmeasured; the part that is known would read as the whole.
func TestARowWithoutARateLeavesTheTotalUnknown(t *testing.T) {
	stocks := []rpc.PositionView{
		{Symbol: "SYNX", SecType: "STK", Currency: "EUR", Quantity: 10, Mark: 100, MarketValue: 1000},
		{Symbol: "SYNX", SecType: "STK", Currency: "USD", Quantity: 10, Mark: 100, MarketValue: 1000},
		{Symbol: "SYNY", SecType: "STK", Currency: "EUR", Quantity: 1, Mark: 50, MarketValue: 50},
	}
	groups := GroupByUnderlying(stocks, nil, "EUR", nil)
	p := Totals(stocks, nil, "EUR")
	AddBaseContext(p, groups, "EUR", nil)
	if groups[0].Underlying != "SYNX" || groups[0].GroupMarketValueBase != nil {
		t.Fatalf("group = %+v, want no base value", groups[0])
	}
	if p.DollarDeltaBase != nil {
		t.Fatalf("book delta in base currency = %v, want unknown", *p.DollarDeltaBase)
	}
	if len(p.ExposureBase) != 1 || p.ExposureBase[0].Underlying != "SYNY" || !slices.Equal(p.ExposureUnmeasured, []string{"SYNX"}) {
		t.Fatalf("exposure %+v, unmeasured %v", p.ExposureBase, p.ExposureUnmeasured)
	}
}
