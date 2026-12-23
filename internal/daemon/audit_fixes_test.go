// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestReduceRefusesOrCapsSharesCoveringShortCalls(t *testing.T) {
	pos := &rpc.PositionsResult{
		Stocks: []rpc.PositionView{
			{Symbol: "AAPL", SecType: "STK", ConID: 1001, Quantity: 100, Currency: "USD"},
			{Symbol: "MSFT", SecType: "STK", ConID: 1002, Quantity: 250, Currency: "USD"},
		},
		Options: []rpc.PositionView{
			{Symbol: "AAPL", SecType: "OPT", ConID: 2001, Right: "C", Expiry: "20270115", Multiplier: 100, Quantity: -1, Currency: "USD"},
			{Symbol: "MSFT", SecType: "OPT", ConID: 2002, Right: "C", Expiry: "20270115", Multiplier: 100, Quantity: -1, Currency: "USD"},
		},
	}
	if _, blockers := reduceTargetRow(pos, 1001, "AAPL"); len(blockers) == 0 || blockers[0].Code != previewUncoveredShortCode {
		t.Fatalf("fully covered stock blockers = %+v, want %s", blockers, previewUncoveredShortCode)
	}
	row, blockers := reduceTargetRow(pos, 1002, "MSFT")
	if len(blockers) != 0 {
		t.Fatalf("partially covered stock blockers = %+v, want none", blockers)
	}
	if row.Quantity != 150 {
		t.Fatalf("partially covered stock free quantity = %v, want 150 (holding 100 back for short call)", row.Quantity)
	}
}

func TestUncoveredShortBlockerRefusesSecondSaleBesideRestingOrder(t *testing.T) {
	pos := deltaTestPositions()
	pos.Stocks = []rpc.PositionView{{Symbol: "SYNB", SecType: rpc.SecTypeStock, ConID: deltaTestStock, Currency: "EUR", Quantity: 100, Multiplier: 1}}
	pos.Options = []rpc.PositionView{{Symbol: "SYNB", SecType: rpc.SecTypeOption, ConID: deltaTestShortCalls, Currency: "EUR", Quantity: -1, Multiplier: 100, Expiry: "20261218", Strike: 75, Right: "C"}}
	draft := deltaTestStockDraft(rpc.OrderActionSell, 100)
	blocker := uncoveredShortBlocker(pos, deltaTestScope, draft, workingSales(map[int]float64{deltaTestStock: 100}))
	if blocker == nil || blocker.Code != previewUncoveredShortCode {
		t.Fatalf("second marketable sale beside resting order blocker = %+v, want %s", blocker, previewUncoveredShortCode)
	}
}

func TestTrailNotionalReferencePriceDoesNotUnderstateBelowQuote(t *testing.T) {
	trail := &rpc.OrderTrailSpec{InitialStopPrice: 0.01}
	quote := rpc.OrderQuoteSnapshot{Last: new(500.0)}
	got := trailNotionalReferencePrice(rpc.OrderActionBuy, trail, quote)
	if got != 500.0 {
		t.Fatalf("trailNotionalReferencePrice = %v, want 500.0", got)
	}
}

func TestOutsideHoursRefusalAllowsNonUSDStockOnSMART(t *testing.T) {
	night := &Server{testSeams: serverTestSeams{orderStockPhaseAt: func(time.Time) (marketcal.Phase, bool) { return marketcal.PhaseOvernight, true }}}
	eurStock := rpc.ContractParams{Symbol: "SAP", SecType: "STK", Exchange: "SMART", Currency: "EUR"}
	if err := night.outsideHoursRefusal(eurStock, rpc.OrderTypeLMT, true, time.Unix(1, 0)); err != nil {
		t.Fatalf("EUR stock on SMART refused during US night: %v", err)
	}
}

func TestMandateNetSpreadLossesFallsBackToCostWhenUnmarked(t *testing.T) {
	longRow := rpc.PositionView{
		Symbol: "AAPL", SecType: "OPT", ConID: 3001, Right: "C", Strike: 100, Expiry: "20270115",
		Multiplier: 100, Quantity: 2, Currency: "USD", AvgCost: 500, MarketValueBase: new(0.0),
	}
	shortRow := rpc.PositionView{
		Symbol: "AAPL", SecType: "OPT", ConID: 3002, Right: "C", Strike: 110, Expiry: "20270115",
		Multiplier: 100, Quantity: -2, Currency: "USD", AvgCost: 200, MarketValueBase: new(0.0),
	}
	legs := []mandate.Leg{
		{ID: mandateLegID(longRow), Underlying: "AAPL", Kind: mandate.KindOption, Right: "C", Quantity: 2, LossPerUnitBase: 500},
		{ID: mandateLegID(shortRow), Underlying: "AAPL", Kind: mandate.KindOption, Right: "C", Quantity: -2},
	}
	mandateNetSpreadLosses(legs, []rpc.PositionView{longRow, shortRow}, "USD")
	if math.Abs(legs[0].LossPerUnitBase-300) > 1e-6 {
		t.Fatalf("unmarked debit spread LossPerUnitBase = %v, want 300 (net cost per contract)", legs[0].LossPerUnitBase)
	}
}
