// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashinterest"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/leveling"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Synthetic books for every leveling test (none of it is an account's): EUR
// base, illustrative rates (EUR.USD 1.17), an order cap in force of 50,000
// EUR, and illustrative interest rates as the broker's statements would show
// them (loan / cash): EUR 3.4 / 1.4, USD 5.1 / 3.3, CHF 1.5 / 0.0, AUD
// 5.6 / 3.6, GBP 5.5 / 3.5, JPY 1.6 / 0.0.

// levelingPolicy is the table at the values policy ensure writes, enabled.
func levelingPolicy() *policyfiles.CurrencyLeveling {
	p := policyfiles.DefaultProtection().Cash.Leveling
	p.Enabled = true
	return p
}

// levelingRate is a currency measured on both sides through 2026-10-05.
func levelingRate(loan, cash float64) cashinterest.MeasuredRate {
	return cashinterest.MeasuredRate{Loan: new(loan), Cash: new(cash), LoanThrough: "2026-10-05", CashThrough: "2026-10-05"}
}

// levelingRates are the illustrative rates of every synthetic currency.
func levelingRates() map[string]cashinterest.MeasuredRate {
	return map[string]cashinterest.MeasuredRate{
		"EUR": levelingRate(0.034, 0.014), "USD": levelingRate(0.051, 0.033), "CHF": levelingRate(0.015, 0),
		"AUD": levelingRate(0.056, 0.036), "GBP": levelingRate(0.055, 0.035), "JPY": levelingRate(0.016, 0),
	}
}

// levelingRateToBase is each synthetic currency's ledger rate (EUR per unit).
var levelingRateToBase = map[string]float64{"EUR": 1, "USD": 1 / 1.17, "CHF": 1.07, "AUD": 0.565, "GBP": 1.15, "JPY": 0.0058}

// levelingBook is a ledger of the given trade-date cash per currency.
func levelingBook(cash map[string]float64) leveling.Input {
	in := leveling.Input{BaseCurrency: "EUR", Working: map[string]bool{}, OrderCapBase: 50000, Ledger: map[string]cashplan.LedgerRow{},
		Rates: levelingRates(), RatesThrough: "2026-10-05"}
	for ccy, v := range cash {
		in.Ledger[ccy] = cashplan.LedgerRow{Observed: true, TradeDate: v, ExchangeRate: levelingRateToBase[ccy]}
	}
	// The commission minimum is valued at the ledger's USD rate.
	if _, ok := in.Ledger["USD"]; !ok {
		in.Ledger["USD"] = cashplan.LedgerRow{Observed: true, TradeDate: 0, ExchangeRate: levelingRateToBase["USD"]}
	}
	return in
}

// levelingInput is a ledger with USD and EUR cash.
func levelingInput(usd, eur float64) leveling.Input {
	return levelingBook(map[string]float64{"USD": usd, "EUR": eur})
}

func levelingStatus(t *testing.T, plan leveling.Plan, ccy string) rpc.TradeProposalCurrencyLevelingCurrency {
	t.Helper()
	for _, c := range plan.Status.Currencies {
		if c.Currency == ccy {
			return c
		}
	}
	t.Fatalf("no %s verdict in %+v", ccy, plan.Status.Currencies)
	return rpc.TradeProposalCurrencyLevelingCurrency{}
}

// levelingBundleFor is the loan's bundle, or nil.
func levelingBundleFor(plan leveling.Plan, ccy string) *leveling.Bundle {
	for i := range plan.Bundles {
		if plan.Bundles[i].Currency == ccy {
			return &plan.Bundles[i]
		}
	}
	return nil
}

// levelingResolved gives every leg its pair's contract id, as the engine
// resolves it after planning.
func levelingResolved(b leveling.Bundle) leveling.Bundle {
	b.Legs = append([]leveling.Leg(nil), b.Legs...)
	for i := range b.Legs {
		b.Legs[i].Contract.ConID, b.Legs[i].Contract.MinTick = 12087792+i, 0.00005
	}
	return b
}

// levelingLegs summarises a bundle as payer:action:pair for comparison.
func levelingLegs(b *leveling.Bundle) []string {
	if b == nil {
		return nil
	}
	var out []string
	for _, leg := range b.Legs {
		out = append(out, leg.Block.FundingCurrency+":"+leg.Action+":"+leg.Block.Pair)
	}
	return out
}

// levelingBandHolds checks a bundle never lands its loan above the cushion,
// even with every conversion filling at the far edge of its price bound, and
// that no conversion's own target passes the cushion.
func levelingBandHolds(t *testing.T, b *leveling.Bundle, slipBP float64) {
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

func TestCurrencyLevelingWorkedExample(t *testing.T) {
	plan := leveling.PlanFor(levelingPolicy(), levelingInput(-20000, 60000))
	st := plan.Status
	if st.BalanceSource != rpc.CurrencyLevelingBalanceTradeDate || st.OrderCapBase == nil || *st.OrderCapBase != 50000 ||
		st.RatesSource != rpc.CurrencyLevelingRatesBrokerStatements || st.PaybackDays == nil || *st.PaybackDays != 30 {
		t.Fatalf("status = %+v, want trade-date cash, the order cap in force, statement rates and 30 days", st)
	}
	usd := levelingStatus(t, plan, "USD")
	if usd.State != rpc.CurrencyLevelingStateConvert || usd.Role != rpc.CurrencyLevelingRoleLoan || usd.LoanRate == nil || *usd.LoanRate != 0.051 {
		t.Fatalf("USD = %+v, want a loan to convert at 5.1%%", usd)
	}
	bundle := levelingBundleFor(plan, "USD")
	if got := levelingLegs(bundle); len(got) != 1 || got[0] != "EUR:SELL:EUR.USD" {
		t.Fatalf("legs = %v, want one SELL EUR.USD from EUR", got)
	}
	leg := bundle.Legs[0]
	b := leg.Block
	if leg.Contract.SecType != "CASH" || leg.Contract.Exchange != "IDEALPRO" || b.Leg != 1 || b.Legs != 1 {
		t.Fatalf("conversion = %+v %+v, want CASH on IDEALPRO, 1 of 1", leg.Contract, b)
	}
	// The band: at least 20,000 USD at 1.17 × (1 − 2 bp), 17,098 EUR; at
	// most 20,000 + 292.50 (250 EUR) USD at 1.17 × (1 + 2 bp), 17,340 EUR.
	// The row takes the middle.
	if leg.Quantity != 17219 {
		t.Fatalf("quantity = %d EUR, want 17219", leg.Quantity)
	}
	// A single conversion's share of the target is the whole band: it may
	// bring USD to the cushion, 250 EUR = 292.50 USD, never above.
	if math.Abs(b.Target-292.5) > 1e-6 {
		t.Fatalf("target %.4f, want 292.50: the whole cushion for a single conversion", b.Target)
	}
	levelingBandHolds(t, bundle, 2)
	if b.LoanRate != 0.051 || b.FundingRate != 0.014 || b.PaybackDays != 30 || b.SavingBase <= b.CostBase {
		t.Fatalf("economics = %+v, want 5.1%% against 1.4%% paying back within 30 days", b)
	}
	if eur := levelingStatus(t, plan, "EUR"); eur.State != rpc.CurrencyLevelingStatePays || eur.Role != rpc.CurrencyLevelingRolePayer || eur.PaysBase <= 0 {
		t.Fatalf("EUR = %+v, want it to pay", eur)
	}
	resolved := levelingResolved(*bundle)
	row := currencyLevelingRow(policyfiles.Protection{Cash: policyfiles.CashManagement{Leveling: levelingPolicy()}}, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{},
		time.Date(2026, 10, 5, 19, 28, 0, 0, time.UTC), plan.Status, resolved, resolved.Legs[0])
	if want := "Convert 17,219 EUR into about 20,146 USD: USD cash is −20,000 USD, a margin loan beyond the 10,000 EUR band; this brings it to about +146 USD"; row.Reason != want {
		t.Fatalf("reason = %q\nwant      %q", row.Reason, want)
	}
	if row.Shadow || len(row.Blockers) != 0 || !row.AutomaticEligible() || row.CurrencyLeveling == nil || row.Contract.LocalSymbol != "EUR.USD" || row.Contract.ConID != 12087792 {
		t.Fatalf("row = %+v, want an unblocked conversion on the pair's exact contract", row)
	}
	if _, ok := currencyLevelingReduceException(row); !ok {
		t.Fatalf("row = %+v, want it inside the reduce-only exception", row)
	}
	if blockers := currencyLevelingSingleApprovalBlockers(row); len(blockers) != 0 {
		t.Fatalf("a single conversion is approved on its own; got %+v", blockers)
	}
	// The key binds the contract: another contract id is another row.
	if currencyLevelingKey("USD", "EUR.USD", rpc.OrderActionSell, 12087792) == currencyLevelingKey("USD", "EUR.USD", rpc.OrderActionSell, 1) {
		t.Fatal("the key does not bind the pair's contract id")
	}
}
