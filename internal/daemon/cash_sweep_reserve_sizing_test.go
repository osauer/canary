// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The reserve and order sizing: reserve = the largest of reserve_floor_base,
// reserve_pct_nlv of NLV and the planned needs, held in the base currency; a
// buy is at least min_order_notional and at most the larger of
// max_order_notional and max_order_pct_nlv of NLV; a redemption is never held
// to the minimum; every number comes from the file.

// ownerSizedSweepPolicy writes the owner's numbers: floor 10,000, 10% of
// NLV, orders 20,000 to max(50,000, 10% of NLV) on a 1,000 grid, keep_cash
// 5,000.
func ownerSizedSweepPolicy() policyfiles.Protection {
	p := cashSweepTestPolicy(rpc.CashSweepModeActive, 50000)
	b := p.Cash.Sweep
	b.ReserveFloorBase, b.ReservePctNLV = new(10000.0), new(10.0)
	b.MinOrderNotional, b.MaxOrderPctNLV = new(20000.0), new(10.0)
	b.BillsExemptFromTradingMaxNotional = new(true)
	b.OrderStepBase = new(1000.0)
	for ccy, c := range b.Currency {
		c.MinTranche = nil
		b.Currency[ccy] = c
	}
	return p
}

func sizedSweepInput(nlv float64, cash map[string]float64) cashplan.Input {
	in := cashSweepTestInput(cash)
	in.NLVBase = new(nlv)
	in.PlannedNeeds = cashplan.PlannedNeeds{Reason: cashplan.PlannedNeedsUnavailable}
	return in
}

func near(a, b float64) bool { return math.Abs(a-b) < 1e-6 }

// Worked check A: NLV 200,000 EUR, EUR cash 60,000, USD cash 6,000. The
// reserve is 20,000 EUR (10% of NLV); EUR invests one order of 40,000
// (60,000 − 20,000, under the 50,000 cap); USD's free cash of 1,000 USD is
// below 20,000 base, so USD stays cash.
func TestCashSweepWorkedCheckBookOf200k(t *testing.T) {
	now := cashSweepTestNow()
	plan := cashplan.PlanFor(ownerSizedSweepPolicy(), sizedSweepInput(200000, map[string]float64{"EUR": 60000, "USD": 6000}), now)
	sz := plan.Status.Sizing
	if sz == nil || !near(sz.ReserveBase, 20000) || sz.ReserveBound != rpc.CashSweepReserveBoundPctNLV || !near(sz.ReservePctNLVBase, 20000) ||
		sz.MinOrderBase != 20000 || sz.MaxOrderBase != 50000 || sz.MaxOrderBound != rpc.CashSweepMaxOrderBoundNotional || sz.PlannedNeedsKnown ||
		sz.PlannedNeedsReason == "" || sz.ReserveShortfallBase != 0 || !sz.TradingMaxNotionalExempt || sz.BaseCurrency != "EUR" {
		t.Fatalf("sizing = %+v", sz)
	}
	eur := cashSweepCurrencyOf(t, plan, "EUR")
	if eur.Side != rpc.CashSweepSideInvest || !near(eur.OrderAmount, 40000) || eur.HeldToCap || eur.Status.ReserveHeld == nil || !near(*eur.Status.ReserveHeld, 15000) || eur.Status.KeepCash != 5000 {
		t.Fatalf("EUR = %s %v %v (%s)", eur.Side, eur.OrderAmount, eur.HeldToCap, eur.Status.Reason)
	}
	usd := cashSweepCurrencyOf(t, plan, "USD")
	if usd.Side != "" || usd.Status.State != rpc.CashSweepStateHold || !strings.Contains(usd.Status.Reason, "smallest order") || !near(usd.Free, 1000) {
		t.Fatalf("USD = %+v", usd.Status)
	}
	if plan.Status.MaxOrderNotionalBase == nil || *plan.Status.MaxOrderNotionalBase != 50000 || plan.Status.MinOrderNotionalBase != 20000 {
		t.Fatalf("status caps = %v %v", plan.Status.MaxOrderNotionalBase, plan.Status.MinOrderNotionalBase)
	}
	eur.Bill = &rpc.TradeProposalCashSweepBill{Instrument: policyfiles.SweepDEBubill, ConID: 77, SecType: "BILL", Maturity: "2026-12-30", QuantityUnit: rpc.BondQuantityUnitFace1000, PriceConvention: rpc.BondPriceConventionPer100}
	eur.Units = 40 // bonds of 1,000 EUR face
	row := cashSweepRow(ownerSizedSweepPolicy(), rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, eur)
	s := row.CashSweep
	if s.Sizing == nil || !near(s.Sizing.ReserveBase, 20000) || s.Sizing.ReserveBound != rpc.CashSweepReserveBoundPctNLV || s.MaxOrderNotionalBase != 50000 ||
		s.MinOrderNotionalBase != 20000 || !near(s.ReserveHeld, 15000) {
		t.Fatalf("row block = %+v / %+v", s, s.Sizing)
	}
	if !slices.ContainsFunc(row.Details, func(d string) bool {
		return strings.Contains(d, "kept as cash: 20000 EUR (10% of NLV 200000 EUR), held in EUR; orders from 20000 EUR to 50000 EUR (max_order_notional)")
	}) {
		t.Fatalf("details = %q", row.Details)
	}
	if terms := cashSweepOrderTerms(row); terms == nil || terms.TradingCapExemptUpToBase != 50000 {
		t.Fatalf("order terms = %+v", terms)
	}
}

// Rule 5: a missing number holds the sweep at needs_your_number naming the
// key; no compiled value stands in.
func TestCashSweepMissingNumberHoldsNamingTheKey(t *testing.T) {
	now := cashSweepTestNow()
	in := sizedSweepInput(200000, map[string]float64{"EUR": 60000})
	for _, key := range []string{"max_order_notional", "max_order_pct_nlv", "min_order_notional", "reserve_floor_base", "reserve_pct_nlv", "order_step_base"} {
		t.Run(key, func(t *testing.T) {
			p := ownerSizedSweepPolicy()
			b := p.Cash.Sweep
			switch key {
			case "max_order_notional":
				b.MaxOrderNotional = 0
			case "max_order_pct_nlv":
				b.MaxOrderPctNLV = nil
			case "min_order_notional":
				b.MinOrderNotional = nil
			case "reserve_floor_base":
				b.ReserveFloorBase = nil
			case "reserve_pct_nlv":
				b.ReservePctNLV = nil
			case "order_step_base":
				b.OrderStepBase = nil
			}
			plan := cashplan.PlanFor(p, in, now)
			eur := cashSweepCurrencyOf(t, plan, "EUR")
			if eur.Side != "" || eur.Status.State != rpc.CashSweepStateNeedsYourNumber || !strings.Contains(eur.Status.Reason, key) ||
				!slices.Equal(plan.Status.NeedsYourNumber, []string{key}) || plan.Status.Sizing != nil {
				t.Fatalf("missing %s: %+v / %v", key, eur.Status, plan.Status.NeedsYourNumber)
			}
		})
	}
	t.Run("keep_cash", func(t *testing.T) {
		p := ownerSizedSweepPolicy()
		eurTable := p.Cash.Sweep.Currency["EUR"]
		eurTable.KeepCash = nil
		p.Cash.Sweep.Currency["EUR"] = eurTable
		eur := cashSweepCurrencyOf(t, cashplan.PlanFor(p, in, now), "EUR")
		if eur.Side != "" || eur.Status.State != rpc.CashSweepStateNeedsYourNumber || !strings.Contains(eur.Status.Reason, "keep_cash") || !slices.Contains(eur.Status.NeedsYourNumber, "keep_cash") {
			t.Fatalf("missing keep_cash: %+v", eur.Status)
		}
		// The bucket's keep_cash serves every currency without its own.
		p.Cash.Sweep.KeepCash = new(7000.0)
		eur = cashSweepCurrencyOf(t, cashplan.PlanFor(p, in, now), "EUR")
		if eur.Side != rpc.CashSweepSideInvest || eur.Status.KeepCash != 7000 {
			t.Fatalf("bucket keep_cash: %+v", eur.Status)
		}
	})
	t.Run("parse keeps absent numbers absent", func(t *testing.T) {
		p, _, err := policyfiles.ParseProtection([]byte(cashSweepPolicyHead + "[cash.sweep]\nenabled = true\nmax_order_notional = 10000\n[cash.sweep.currency.EUR]\nfallback = \"none\"\n"))
		if err != nil {
			t.Fatal(err)
		}
		b := p.Cash.Sweep
		if _, ok := b.KeepCashFor("EUR"); ok || b.MinOrderNotional != nil || b.Currency["EUR"].MinTranche != nil ||
			!slices.Equal(b.MissingNumbers(), []string{"max_order_pct_nlv", "min_order_notional", "reserve_floor_base", "reserve_pct_nlv", "order_step_base", "no_buy_while_borrowed"}) || b.BillsExempt() || b.HoldsBuysWhileBorrowed() {
			t.Fatalf("absent numbers read as values: %+v", b)
		}
	})
}

// Rule 2: a redemption restoring the reserve is never held to the minimum:
// EUR cash 12,000 against a 20,000 reserve sells the 8,000 gap.
func TestCashSweepRedemptionBelowMinimumRestoresReserve(t *testing.T) {
	in := sizedSweepInput(200000, map[string]float64{"EUR": 12000})
	in.Holdings["EUR"] = eurRedeemInput(50000).Holdings["EUR"]
	eur := cashSweepCurrencyOf(t, cashplan.PlanFor(ownerSizedSweepPolicy(), in, cashSweepTestNow()), "EUR")
	if eur.Side != rpc.CashSweepSideRedeem || !near(eur.Gap, 8000) || !near(eur.OrderAmount, 8000) || eur.Quantity != int(math.Ceil(8000/995.0)) ||
		!strings.Contains(eur.Status.Reason, "below the reserve") {
		t.Fatalf("EUR = %s gap %v amount %v qty %d (%s)", eur.Side, eur.Gap, eur.OrderAmount, eur.Quantity, eur.Status.Reason)
	}
	prop, preview := sweepFeePreview(30000, 8000, 10)
	prop.CashSweep.Side, prop.CashSweep.MinOrderNotionalBase, prop.CashSweep.MinTranche, prop.CashSweep.RedemptionTarget = rpc.CashSweepSideRedeem, 20000, 0, 8000
	preview.Draft.Quantity, preview.Draft.LimitPrice = 8000, 100
	if got := cashSweepEconomicsBlockers(prop, preview); hasTradingBlocker(got, "cash_sweep_below_minimum_tranche") {
		t.Fatalf("a reserve redemption was held to the minimum: %v", got)
	}
}

// Rule 4: the exemption boundary. Only a same-currency sweep bill order
// within the sweep's cap in force passes the order cap in force, here scaled
// with the book: 5% of NLV 240,000 EUR is 12,000 EUR.
func TestCashSweepTradingCapExemptionBoundary(t *testing.T) {
	cfg := risk.EvaluateOrderLimits(testOrderLimitsTable(10000), "EUR", risk.OrderLimitsNLV{Base: 240000, AsOf: time.Now()}, nil, "")
	if cfg.CapBase != 12000 || cfg.CapBound != risk.OrderCapBoundPctNLV {
		t.Fatalf("cap in force = %v (%s), want 12000 bound by pct of NLV", cfg.CapBase, cfg.CapBound)
	}
	bill := func(ccy, secType, instrument string, cap float64) rpc.OrderDraft {
		return rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: 30, Contract: rpc.ContractParams{ConID: 9, SecType: secType, Currency: ccy},
			Bond: &rpc.OrderBondTerms{Instrument: instrument, QuantityUnit: rpc.BondQuantityUnitFace1000, FacePerUnit: 1000, PriceConvention: rpc.BondPriceConventionPer100, TradingCapExemptUpToBase: cap,
				// A sweep bill buy carries its bill's maturity (cashSweepOrderTerms).
				Maturity: "2027-03-15"}}
	}
	open := rpc.OrderPositionImpact{Before: 0, After: 30, Effect: rpc.OrderPositionEffectOpen}
	sell := bill("EUR", "BILL", policyfiles.SweepDEBubill, 50000)
	sell.Action = rpc.OrderActionSell
	stock := rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: 300, Contract: rpc.ContractParams{Symbol: "AAA", SecType: "STK", Currency: "EUR"}}
	etf := bill("EUR", "ETF", policyfiles.SweepETF, 50000)
	etf.Contract.SecType = "STK"
	conversion := bill("EUR", "CASH", policyfiles.SweepDEBubill, 50000)
	for _, tc := range []struct {
		name     string
		draft    rpc.OrderDraft
		position rpc.OrderPositionImpact
		notional float64
		pass     bool
	}{
		{"bill buy within the sweep cap", bill("EUR", "BILL", policyfiles.SweepDEBubill, 50000), open, 30000, true},
		{"bond-typed bill buy within the cap", bill("EUR", "BOND", policyfiles.SweepFRBTF, 50000), open, 50000, true},
		{"bill redemption within the cap", sell, rpc.OrderPositionImpact{Before: 50, After: 20, Effect: rpc.OrderPositionEffectReduce}, 30000, true},
		{"bill buy over the sweep cap", bill("EUR", "BILL", policyfiles.SweepDEBubill, 50000), open, 50001, false},
		{"bill buy without the policy exemption", bill("EUR", "BILL", policyfiles.SweepDEBubill, 0), open, 30000, false},
		{"unreadable NLV leaves no cap", bill("EUR", "BILL", policyfiles.SweepDEBubill, math.NaN()), open, 30000, false},
		{"bill of another currency", bill("EUR", "BILL", policyfiles.SweepUSTBill, 50000), open, 30000, false},
		{"conversion", conversion, open, 30000, false},
		{"stock", stock, open, 30000, false},
		{"ETF", etf, open, 30000, false},
		{"buy that does not open", bill("EUR", "BILL", policyfiles.SweepDEBubill, 50000), rpc.OrderPositionImpact{Before: -10, After: 20, Effect: rpc.OrderPositionEffectFlip}, 30000, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := validateOrderRiskAuthority(cfg, tc.draft, tc.position, protectiveExitTestNotional(tc.notional), "EUR", protectiveExitInventory{Current: true}, bookdelta.Evidence{})
			if tc.pass && err != nil {
				t.Fatalf("refused: %v", err)
			}
			if !tc.pass && (err == nil || !strings.Contains(err.Error(), "order cap in force 12,000 EUR") && !strings.Contains(err.Error(), "bond order")) {
				t.Fatalf("admitted or wrong refusal: %v", err)
			}
		})
	}
	// Below the cap in force nothing needs the exemption: 11,000 EUR passes
	// the scaled cap though it is above the 10,000 floor.
	if err := validateOrderRiskAuthority(cfg, stock, open, protectiveExitTestNotional(11000), "EUR", protectiveExitInventory{}, bookdelta.Evidence{}); err != nil {
		t.Fatalf("stock buy within the scaled cap: %v", err)
	}
}

// The order terms carry the exemption only when the policy writes it.
func TestCashSweepOrderTermsCarryTheExemptionOnlyWhenWritten(t *testing.T) {
	row := rpc.TradeProposal{Bucket: rpc.TradeProposalBucketCashSweep, Contract: rpc.ContractParams{SecType: "BILL", Currency: "EUR"},
		CashSweep: &rpc.TradeProposalCashSweep{Instrument: policyfiles.SweepDEBubill, Currency: "EUR", MaxOrderNotionalBase: 50000, Sizing: &rpc.CashSweepSizing{TradingMaxNotionalExempt: true}}}
	if terms := cashSweepOrderTerms(row); terms == nil || terms.TradingCapExemptUpToBase != 50000 {
		t.Fatalf("exempt terms = %+v", terms)
	}
	row.CashSweep.Sizing.TradingMaxNotionalExempt = false
	if terms := cashSweepOrderTerms(row); terms == nil || terms.TradingCapExemptUpToBase != 0 {
		t.Fatalf("unexempt terms = %+v", terms)
	}
	row.CashSweep.Sizing = nil
	if terms := cashSweepOrderTerms(row); terms == nil || terms.TradingCapExemptUpToBase != 0 {
		t.Fatalf("no sizing terms = %+v", terms)
	}
}

// canary policy status names what an enabled sweep still needs; an absent or
// disabled sweep asks for nothing.
func TestCashSweepPolicyStatusNeedsYourNumber(t *testing.T) {
	if got := cashSweepNeedsYourNumber(nil); got != nil {
		t.Fatalf("absent sweep asks for %v", got)
	}
	if got := cashSweepNeedsYourNumber(&policyfiles.CashSweep{}); got != nil {
		t.Fatalf("disabled sweep asks for %v", got)
	}
	got := strings.Join(cashSweepNeedsYourNumber(&policyfiles.CashSweep{Enabled: true, Mode: "active"}), "\n")
	for _, want := range []string{"max_order_notional", "reserve_pct_nlv", "keep_cash", "EUR fallback ETF needs etf_symbol, etf_exchange", "bills still plan", "tax_reviewed_at"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q in:\n%s", want, got)
		}
	}
	eur := policyfiles.DefaultSweepCurrency("EUR")
	eur.ETFSymbol, eur.ETFExchange = "BBB", "IBIS"
	written := &policyfiles.CashSweep{Enabled: true, MaxOrderNotional: 1, TaxReviewedAt: "2026-09-30", Currency: map[string]policyfiles.SweepCurrency{"EUR": eur},
		MaxOrderPctNLV: new(10.0), MinOrderNotional: new(1.0), ReserveFloorBase: new(0.0), ReservePctNLV: new(10.0), OrderStepBase: new(1000.0), KeepCash: new(5000.0), NoBuyWhileBorrowed: new(true)}
	if got := cashSweepNeedsYourNumber(written); got != nil {
		t.Fatalf("a complete sweep asks for %v", got)
	}
}
