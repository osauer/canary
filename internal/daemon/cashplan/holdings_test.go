// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A held BOND row is a cash equivalent when the bonds section classifies it
// as a vocabulary bill of its own currency; a coupon bond or another
// country's bill is not; an unresolved row makes its currency unclassified.
func TestCashSweepClassifiesHeldBills(t *testing.T) {
	now := testNow()
	day := bondline.Day(now)
	bucket := &policyfiles.CashSweep{Enabled: true}
	pos := &rpc.PositionsResult{
		Stocks: []rpc.PositionView{
			{Symbol: "SYNTHB", SecType: "BOND", ConID: 901, Currency: "USD", Quantity: 5, MarketValue: 4950},
			{Symbol: "SYNTHN", SecType: "BOND", ConID: 902, Currency: "USD", Quantity: 3, MarketValue: 3000},
			{Symbol: "SYNTHD", SecType: "BOND", ConID: 903, Currency: "EUR", Quantity: 20, MarketValue: 19800},
			{Symbol: "SYNTHG", SecType: "BOND", ConID: 905, Currency: "EUR", Quantity: 1, MarketValue: 990},
			{Symbol: "SYNTHU", SecType: "BOND", ConID: 904, Currency: "CAD", Quantity: 1000, MarketValue: 990},
		},
		Bonds: []rpc.PositionBond{
			{ConID: 901, Currency: "USD", Class: rpc.BondClassBill, CUSIP: synthCUSIP35, Maturity: day.AddDate(0, 0, 35).Format(time.DateOnly)},
			{ConID: 902, Currency: "USD", Class: rpc.BondClassBond, CUSIP: "91282CZZ7", Maturity: day.AddDate(0, 0, 200).Format(time.DateOnly)},
			{ConID: 903, Currency: "EUR", Class: rpc.BondClassBill, ISIN: synthDEBill, Maturity: day.AddDate(0, 0, 100).Format(time.DateOnly)},
			{ConID: 905, Currency: "EUR", Class: rpc.BondClassBill, ISIN: synthGBBill, Maturity: day.AddDate(0, 0, 50).Format(time.DateOnly)},
			{ConID: 904, Currency: "CAD", Class: rpc.BondClassUnresolved, Reason: "contract details unavailable"},
		},
	}
	holdings, unclassified := classify(bucket, pos)
	if len(holdings["USD"]) != 1 || holdings["USD"][0].Instrument != policyfiles.SweepUSTBill || holdings["USD"][0].FaceValue != 5000 ||
		bondline.DaysLeft(day, holdings["USD"][0].Maturity) != 35 {
		t.Fatalf("USD holdings = %+v", holdings["USD"])
	}
	if len(holdings["EUR"]) != 1 || holdings["EUR"][0].Instrument != policyfiles.SweepDEBubill || holdings["EUR"][0].FaceValue != 20000 {
		t.Fatalf("EUR holdings = %+v", holdings["EUR"])
	}
	if len(unclassified) != 1 || unclassified["CAD"] == "" {
		t.Fatalf("unclassified = %v", unclassified)
	}
	// The classified bills feed the rungs and the redemption; the unresolved
	// CAD row stops only CAD.
	in := testInput(map[string]float64{"USD": 3000, "EUR": 20000, "CAD": 20000})
	in.Holdings, in.Unclassified = holdings, unclassified
	plan := PlanFor(testPolicy(rpc.CashSweepModeShadow, 1e9), in, now)
	if usd := currencyOf(t, plan, "USD"); usd.Side != rpc.CashSweepSideRedeem || usd.Holding.Row.ConID != 901 {
		t.Fatalf("USD = %+v", usd.Status)
	}
	if cad := currencyOf(t, plan, "CAD"); cad.Status.State != rpc.CashSweepStateEquivalentsUnclassified {
		t.Fatalf("CAD = %+v", cad.Status)
	}
}

// Phase A classifies nothing: a bond or bill holding, or a holding carrying
// the declared ETF's symbol, makes that currency unclassified; the symbol
// only ever blocks.
func TestCashSweepClassifyPhaseA(t *testing.T) {
	bucket := &policyfiles.CashSweep{Enabled: true, Currency: map[string]policyfiles.SweepCurrency{}}
	eur := policyfiles.DefaultSweepCurrency("EUR")
	eur.ETFSymbol, eur.ETFExchange = "BBB", "IBIS"
	bucket.Currency["EUR"] = eur
	pos := &rpc.PositionsResult{Stocks: []rpc.PositionView{
		{Symbol: "AAA", SecType: "STOCK", Currency: "USD", Quantity: 100},
		{Symbol: "CCC", SecType: "BOND", Currency: "USD", Quantity: 10},
		{Symbol: "BBB", SecType: "STOCK", Currency: "EUR", Quantity: 50},
		{Symbol: "BBB", SecType: "STOCK", Currency: "USD", Quantity: 50},
	}}
	holdings, unclassified := classify(bucket, pos)
	if holdings != nil || unclassified["USD"] == "" || unclassified["EUR"] == "" || len(unclassified) != 2 {
		t.Fatalf("holdings %v unclassified %v", holdings, unclassified)
	}
	// No ETF declared: an ordinary stock is not a cash equivalent and blocks
	// nothing.
	_, unclassified = classify(&policyfiles.CashSweep{Enabled: true}, &rpc.PositionsResult{Stocks: []rpc.PositionView{{Symbol: "BBB", SecType: "STOCK", Currency: "EUR", Quantity: 50}}})
	if len(unclassified) != 0 {
		t.Fatalf("unclassified = %v", unclassified)
	}
	// A bond without a currency blocks every currency.
	_, unclassified = classify(bucket, &rpc.PositionsResult{Stocks: []rpc.PositionView{{Symbol: "CCC", SecType: "BOND", Quantity: 1}}})
	in := testInput(map[string]float64{"USD": 60000, "CAD": 60000})
	in.Unclassified = unclassified
	for _, cp := range PlanFor(testPolicy(rpc.CashSweepModeShadow, 1e9), in, testNow()).Currencies {
		if cp.Status.State != rpc.CashSweepStateEquivalentsUnclassified {
			t.Fatalf("%s = %s", cp.Status.Currency, cp.Status.State)
		}
	}
}
