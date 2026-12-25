// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"math"
	"testing"

	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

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
		{ID: LegID(longRow), Underlying: "AAPL", Kind: mandate.KindOption, Right: "C", Quantity: 2, LossPerUnitBase: 500},
		{ID: LegID(shortRow), Underlying: "AAPL", Kind: mandate.KindOption, Right: "C", Quantity: -2},
	}
	netSpreadLosses(legs, []rpc.PositionView{longRow, shortRow}, "USD")
	if math.Abs(legs[0].LossPerUnitBase-300) > 1e-6 {
		t.Fatalf("unmarked debit spread LossPerUnitBase = %v, want 300 (net cost per contract)", legs[0].LossPerUnitBase)
	}
}

// A stop that covers the whole future bounds its loss at the stop's
// distance, at contract value per point: a buy stop 100 points above two
// short contracts loses 100 × 5 × 2 × 0.9 = 900, which replaces the 5,400
// index-move figure.
func TestMandateHeldIndexFutureStopCountsPerPoint(t *testing.T) {
	pos := mandateReductionBook(mandateReductionFuture(750001, -2, 6000))
	legs, _, fxNow, reasons := Legs(pos, "EUR", mandateTestNow)
	if len(reasons) > 0 || len(legs) != 1 {
		t.Fatalf("legs %v reasons %v", legs, reasons)
	}
	armed, note := ApplyStops(legs, pos, "EUR", map[string][]ArmedStop{"con:750001": {{StopPrice: 6100, Quantity: 2}}}, "")
	if note != "" || len(armed) != 1 || !armed[0].StopArmed || math.Abs(armed[0].LossPerUnitBase-450) > 1e-9 {
		t.Fatalf("armed = %+v (%q), want 450 a contract and armed", armed, note)
	}
	m, why := mandate.MeasureLoss(mandate.Input{BaseCurrency: "EUR", Capital: mandate.Capital{Known: true, Room: 1, BudgetBase: 1000000}, Policy: mandate.Policy{MaxLossPct: 30}, Legs: armed, FXNow: fxNow})
	if len(why) > 0 || m == nil || math.Abs(m.IndexHedgeBase-900) > 1e-9 || math.Abs(m.TotalBase-900) > 1e-9 {
		t.Fatalf("measure = %+v (%v), want 900 to the stop", m, why)
	}
	unstopped, _ := mandate.MeasureLoss(mandate.Input{BaseCurrency: "EUR", Capital: mandate.Capital{Known: true, Room: 1, BudgetBase: 1000000}, Policy: mandate.Policy{MaxLossPct: 30}, Legs: legs, FXNow: fxNow})
	if unstopped == nil || math.Abs(unstopped.IndexHedgeBase-5400) > 1e-9 {
		t.Fatalf("without a stop = %+v, want the 5,400 index-move loss", unstopped)
	}
}

// An option row without a volatility is priced at the one its own mark
// implies, tagged so the evaluator can tell.
func TestMandateFallbackIVInvertsTheMark(t *testing.T) {
	const years, spot, strike = 0.25, 100.0, 105.0
	price := mandate.OptionPrice(true, spot, strike, years, 0.42)
	leg := mandate.Leg{Kind: mandate.KindOption, Right: "C", Spot: spot, Strike: strike, TimeToExpiryYears: years}
	row := rpc.PositionView{Mark: price, PriceAt: mandateTestNow}
	fallbackIV(&leg, row)
	if leg.IV == nil || math.Abs(*leg.IV-0.42) > 1e-3 || leg.IVSource != mandate.IVSourceMark || !leg.IVAsOf.Equal(mandateTestNow) {
		t.Fatalf("leg = %+v, want IV 0.42 from the mark", leg)
	}

	live := 0.3
	held := mandate.Leg{Kind: mandate.KindOption, Right: "C", Spot: spot, Strike: strike, TimeToExpiryYears: years, IV: &live}
	fallbackIV(&held, row)
	if *held.IV != 0.3 || held.IVSource != "" {
		t.Fatalf("a row's own volatility is kept: %+v", held)
	}

	intrinsic := mandate.Leg{Kind: mandate.KindOption, Right: "C", Spot: 120, Strike: strike, TimeToExpiryYears: years}
	fallbackIV(&intrinsic, rpc.PositionView{Mark: 15})
	if intrinsic.IV != nil {
		t.Fatalf("a mark at intrinsic implies no volatility: %+v", intrinsic)
	}
}

// The mandate's loss measure counts a bought option at what it is worth
// today, what the line can still lose. The price paid above that is a loss
// already taken: it sits in the drawdown that shrank the loss room, so
// counting it here counted it twice. The Rulebook's premium at risk keeps
// the higher of the two, and a row without a value falls back to the price
// paid, since a worthless line and an unmarked one read alike.
func TestMandateLossCountsAnOptionAtTodaysValue(t *testing.T) {
	t.Parallel()
	losing := mandateReductionCall("SYNA", 9101, 10, 150, 100, 2, "20270115") // worth 2,000 EUR
	losing.AvgCost = 5 * 100                                                  // paid 5,000 EUR
	var leg mandate.Leg
	optionLoss(&leg, losing, "EUR")
	if leg.LossUnknown != "" || math.Abs(leg.LossPerUnitBase-200) > 1e-9 {
		t.Fatalf("a losing call counts %.2f EUR a contract (%q), want its value of 200", leg.LossPerUnitBase, leg.LossUnknown)
	}
	if paid, _, ok, _ := risk.PremiumAtRiskLeg(PremiumInput(losing, "EUR")); !ok || math.Abs(paid-5000) > 1e-9 {
		t.Fatalf("the Rulebook's premium at risk reads %.0f, want the 5,000 EUR paid", paid)
	}
	unmarked, zero := losing, 0.0
	unmarked.Mark, unmarked.MarketValue, unmarked.MarketValueBase = 0, 0, &zero
	leg = mandate.Leg{}
	optionLoss(&leg, unmarked, "EUR")
	if leg.LossUnknown != "" || math.Abs(leg.LossPerUnitBase-500) > 1e-9 {
		t.Fatalf("a row without a value counts %.2f EUR a contract (%q), want the 500 paid", leg.LossPerUnitBase, leg.LossUnknown)
	}
}
