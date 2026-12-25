// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package leveling

import (
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/cashinterest"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// testPolicy is the table at the values policy ensure writes, enabled.
func testPolicy() *policyfiles.CurrencyLeveling {
	p := policyfiles.DefaultProtection().Cash.Leveling
	p.Enabled = true
	return p
}

// testRate is a currency measured on both sides through 2026-10-05.
func testRate(loan, cash float64) cashinterest.MeasuredRate {
	return cashinterest.MeasuredRate{Loan: new(loan), Cash: new(cash), LoanThrough: "2026-10-05", CashThrough: "2026-10-05"}
}

// testRates are the illustrative rates of every synthetic currency.
func testRates() map[string]cashinterest.MeasuredRate {
	return map[string]cashinterest.MeasuredRate{
		"EUR": testRate(0.034, 0.014), "USD": testRate(0.051, 0.033), "CHF": testRate(0.015, 0),
		"AUD": testRate(0.056, 0.036), "GBP": testRate(0.055, 0.035), "JPY": testRate(0.016, 0),
	}
}

// rateToBase is each synthetic currency's ledger rate (EUR per unit).
var rateToBase = map[string]float64{"EUR": 1, "USD": 1 / 1.17, "CHF": 1.07, "AUD": 0.565, "GBP": 1.15, "JPY": 0.0058}

// testBook is a ledger of the given trade-date cash per currency.
func testBook(cash map[string]float64) Input {
	in := Input{BaseCurrency: "EUR", Working: map[string]bool{}, OrderCapBase: 50000, Ledger: map[string]cashplan.LedgerRow{},
		Rates: testRates(), RatesThrough: "2026-10-05"}
	for ccy, v := range cash {
		in.Ledger[ccy] = cashplan.LedgerRow{Observed: true, TradeDate: v, ExchangeRate: rateToBase[ccy]}
	}
	// The commission minimum is valued at the ledger's USD rate.
	if _, ok := in.Ledger["USD"]; !ok {
		in.Ledger["USD"] = cashplan.LedgerRow{Observed: true, TradeDate: 0, ExchangeRate: rateToBase["USD"]}
	}
	return in
}

// testInput is a ledger with USD and EUR cash.
func testInput(usd, eur float64) Input {
	return testBook(map[string]float64{"USD": usd, "EUR": eur})
}

func statusOf(t *testing.T, plan Plan, ccy string) rpc.TradeProposalCurrencyLevelingCurrency {
	t.Helper()
	for _, c := range plan.Status.Currencies {
		if c.Currency == ccy {
			return c
		}
	}
	t.Fatalf("no %s verdict in %+v", ccy, plan.Status.Currencies)
	return rpc.TradeProposalCurrencyLevelingCurrency{}
}

// bundleFor is the loan's bundle, or nil.
func bundleFor(plan Plan, ccy string) *Bundle {
	for i := range plan.Bundles {
		if plan.Bundles[i].Currency == ccy {
			return &plan.Bundles[i]
		}
	}
	return nil
}

// legsOf summarises a bundle as payer:action:pair for comparison.
func legsOf(b *Bundle) []string {
	if b == nil {
		return nil
	}
	var out []string
	for _, leg := range b.Legs {
		out = append(out, leg.Block.FundingCurrency+":"+leg.Action+":"+leg.Block.Pair)
	}
	return out
}

// bandHolds checks a bundle never lands its loan above the cushion,
// even with every conversion filling at the far edge of its price bound, and
// that no conversion's own target passes the cushion.
func bandHolds(t *testing.T, b *Bundle, slipBP float64) {
	t.Helper()
	cash, far := b.Legs[0].Block.Cash, 0.0
	for _, leg := range b.Legs {
		x := leg.Block
		q := float64(leg.Quantity)
		received := q
		if leg.Action == rpc.OrderActionSell {
			received = q * x.PlanningPrice * (1 + slipBP/10000)
		}
		if x.Cash+received > x.Target+1e-6 {
			t.Fatalf("leg %d: a fill at the bound brings %s to %.2f, above its share %.2f", x.Leg, x.Currency, x.Cash+received, x.Target)
		}
		if x.Target > x.CushionBase/x.ExchangeRate+1e-6 {
			t.Fatalf("leg %d: target %.2f passes the cushion", x.Leg, x.Target)
		}
		spent := q * x.PlanningPrice * (1 + slipBP/10000)
		if leg.Action == rpc.OrderActionSell {
			spent = q
		}
		if spent > x.Allotment+1e-6 {
			t.Fatalf("leg %d: spends up to %.2f %s, more than its allotment %.2f", x.Leg, spent, x.FundingCurrency, x.Allotment)
		}
		far += received
	}
	if cushion := b.Legs[0].Block.CushionBase / b.Legs[0].Block.ExchangeRate; cash+far > cushion+1e-6 {
		t.Fatalf("the bundle can bring %s to %.2f, above the cushion %.2f", b.Currency, cash+far, cushion)
	}
}
