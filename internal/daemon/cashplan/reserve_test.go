// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestRuntimeCashPriorityOnlyReordersWithoutReserveOptIn(t *testing.T) {
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	if policy.Cash.Sweep.ReserveDesign() {
		t.Fatal("fixture already opted in")
	}
	in := testInput(map[string]float64{"USD": 60000, "EUR": 40000})
	baseline := PlanFor(policy, in, testNow())
	for _, priority := range []string{"usd_first", "balanced", "eur_first"} {
		in.OrderingPriority = &priority
		plan := PlanFor(policy, in, testNow())
		if policy.Cash.Sweep.ReserveDesign() || policy.Cash.Sweep.CurrencyPriority != "" || plan.Status.ReserveState != "" || plan.Status.ReserveCushionEUR != nil {
			t.Fatal("ordering opted into reserve design", priority)
		}
		if plan.Status.CurrencyPriority != priority || plan.Status.CurrencyPrioritySource != "runtime" {
			t.Fatal("source missing")
		}
		for _, original := range baseline.Currencies {
			current := currencyOf(t, plan, original.Status.Currency)
			current.Status.PriorityRank = original.Status.PriorityRank
			if !reflect.DeepEqual(current, original) {
				t.Fatalf("ordering changed financial plan for %s", priority)
			}
		}
	}
	priority := "eur_first"
	in.OrderingPriority = &priority
	if got := PlanFor(policy, in, testNow()).Currencies[0].Status.Currency; got != "EUR" {
		t.Fatal("ordering override unused", got)
	}
	policy.Cash.Sweep.CurrencyPriority = "usd_first"
	plan := PlanFor(policy, in, testNow())
	if plan.Status.ReserveState != "unavailable" || !strings.HasPrefix(plan.Status.ReserveReason, "reserve_calibration_required:") {
		t.Fatal("override bypassed opted-in reserve hold")
	}
}

func TestCashSweepRefuterMissingConfiguredNativeCashCannotDisappear(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeActive, 100000)
	policy.Cash.Sweep.CurrencyPriority = rpc.CashSweepPriorityEURFirst
	in := fundedInput(map[string]float64{"EUR": 50000})
	in.FundingEvidence = fundingFixture(now)
	in.FundingEvidence.FundingNative["USD"] = 0
	plan := PlanFor(policy, in, now)
	if got := currencyOf(t, plan, "EUR"); got.Side != "" {
		t.Fatalf("missing configured USD cash/floor silently omitted, EUR investment admitted: %+v", got.Status)
	}
}

func TestCashSweepRefuterEveryNativeReserveMustBeCertifiedAndFunded(t *testing.T) {
	for _, kind := range []string{"missing-settled", "unobserved", "working-order-deficit", "unknown-commitment", "nonfinite-settled", "pending-sale", "stale-ledger-scope"} {
		t.Run(kind, func(t *testing.T) {
			now := testNow()
			policy := testPolicy(rpc.CashSweepModeActive, 100000)
			policy.Cash.Sweep.CurrencyPriority = rpc.CashSweepPriorityEURFirst
			in := fundedInput(map[string]float64{"EUR": 50000, "USD": 50000})
			in.FundingEvidence = fundingFixture(now)
			row := in.Ledger["USD"]
			switch kind {
			case "missing-settled":
				row.Settled = nil
			case "unobserved":
				row.Observed = false
			case "working-order-deficit":
				in.Commitments.ByCurrency["USD"] = 45000
			case "unknown-commitment":
				in.Commitments.Unknown["USD"] = "synthetic unresolved order receipt"
			case "nonfinite-settled":
				row.Settled = new(math.NaN())
			case "pending-sale":
				row.TradeDate = 50000
				row.Settled = new(1000.)
				in.Settlement.EquivalentSales["USD"] = 49000
			case "stale-ledger-scope":
				in.LedgerReason = "synthetic stale or wrong-session cash authority"
			}
			in.Ledger["USD"] = row
			plan := PlanFor(policy, in, now)
			if got := currencyOf(t, plan, "EUR"); got.Side != "" {
				t.Fatalf("uncertified USD reserve permitted EUR spend (%s): %+v", kind, got.Status)
			}
		})
	}
}

func TestCashSweepPriorityProtectsNativeCashAndDefaultsUSDFirst(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 100000)
	policy.Cash.Sweep.ReserveCushionEUR = new(10000.)
	in := fundedInput(map[string]float64{"EUR": 50000, "USD": 50000})
	in.FundingEvidence = fundingFixture(now)
	plan := PlanFor(policy, in, now)
	if plan.Status.CurrencyPriority != rpc.CashSweepPriorityUSDFirst || plan.Currencies[0].Status.Currency != "USD" || !plan.Status.Shadow {
		t.Fatal(plan.Status)
	}
	usd := currencyOf(t, plan, "USD")
	if usd.Status.FundingNeed == nil || usd.Status.BufferAllocation == nil || usd.Status.EffectiveReserve == nil {
		t.Fatal("reserve missing")
	}
	if usd.Free != 50000-*usd.Status.EffectiveReserve || usd.Quantity > int(usd.Free) || usd.Status.KeepCash != 5000 {
		t.Fatal("native reserve relaxed or floor overwritten", usd)
	}
	// The aggregate cushion is one amount, not 10k per currency.
	eur := currencyOf(t, plan, "EUR")
	if *eur.Status.BufferAllocation+*usd.Status.BufferAllocation*.9 < 9999.99 || *eur.Status.BufferAllocation+*usd.Status.BufferAllocation*.9 > 10000.01 {
		t.Fatal("cushion duplicated")
	}
	for _, mode := range []string{rpc.CashSweepPriorityUSDFirst, rpc.CashSweepPriorityBalanced, rpc.CashSweepPriorityEURFirst} {
		policy.Cash.Sweep.CurrencyPriority = mode
		p := PlanFor(policy, in, now)
		want := "EUR" // largest native surplus in EUR-equivalent terms for Balanced
		if mode == rpc.CashSweepPriorityUSDFirst {
			want = "USD"
		}
		if p.Currencies[0].Status.Currency != want {
			t.Fatalf("%s first %s", mode, p.Currencies[0].Status.Currency)
		}
		for _, cp := range p.Currencies {
			if cp.Status.Currency != "EUR" && cp.Status.Currency != "USD" {
				t.Fatal("conversion manufactured")
			}
		}
	}
}

func TestCashSweepReserveOptInMissingEvidenceHoldsAndRetainsCashGap(t *testing.T) {
	policy := testPolicy(rpc.CashSweepModeActive, 100000)
	in := testInput(map[string]float64{"EUR": 50000, "USD": 50000})
	legacy := PlanFor(policy, in, testNow())
	if legacy.Status.ReserveState != "" || legacy.Currencies[0].Side == "" {
		t.Fatal("existing policy changed")
	}
	policy.Cash.Sweep.CurrencyPriority = rpc.CashSweepPriorityUSDFirst
	plan := PlanFor(policy, in, testNow())
	if plan.Status.ReserveState != "unavailable" || !strings.Contains(plan.Status.ReserveReason, "reserve_calibration_required") {
		t.Fatal(plan.Status)
	}
	for _, cp := range plan.Currencies {
		if cp.Side != "" || cp.Status.Free != nil {
			t.Fatal("unknown reserve authorized money", cp)
		}
	}
	in.Settlement.Known, in.Settlement.Reason = false, "intraday cash activity is incomplete"
	plan = PlanFor(policy, in, testNow())
	if plan.Currencies[0].Status.State != rpc.CashSweepStateSettlementUnknown {
		t.Fatal("reserve hid cash-coverage gap", plan.Status)
	}
	policy.Cash.Sweep.CurrencyPriority = "convert_eur_to_usd"
	if err := policyfiles.ValidateProtection(policy); err == nil || !strings.Contains(err.Error(), "currency_priority must be") {
		t.Fatalf("fourth mode accepted: %v", err)
	}
}

func TestCashSweepPriorityLiquidityRestorationFirst(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeActive, 100000)
	policy.Cash.Sweep.CurrencyPriority = rpc.CashSweepPriorityUSDFirst
	in := fundedInput(map[string]float64{"EUR": 1000, "USD": 50000})
	in.FundingEvidence = fundingFixture(now)
	in.Holdings["EUR"] = []Holding{testBill(801, "EUR", "de_bubill", 10, 60)}
	p := PlanFor(policy, in, now)
	if p.Currencies[0].Status.Currency != "EUR" || p.Currencies[0].Side != rpc.CashSweepSideRedeem {
		t.Fatal("USD preference displaced EUR funding", p.Status)
	}
}

func TestCashSweepInvestmentRequiresEveryNativeReserveActuallyFunded(t *testing.T) {
	now := testNow()
	p := testPolicy(rpc.CashSweepModeActive, 100000)
	p.Cash.Sweep.CurrencyPriority = rpc.CashSweepPriorityEURFirst
	in := fundedInput(map[string]float64{"EUR": 50000, "USD": 1000})
	in.FundingEvidence = fundingFixture(now)
	in.Holdings["USD"] = []Holding{testBill(801, "USD", "us_tbill", 40, 60)}
	plan := PlanFor(p, in, now)
	if plan.Status.ReserveState != "funding_hold" || !strings.Contains(plan.Status.ReserveReason, "USD cash reserve is not funded") {
		t.Fatal(plan.Status)
	}
	if currencyOf(t, plan, "EUR").Side != "" {
		t.Fatal("EUR spent an unfunded USD cushion")
	}
	if currencyOf(t, plan, "USD").Side != rpc.CashSweepSideRedeem {
		t.Fatal("funding top-up was blocked")
	}
	// A pending USD sale larger than the shortfall is still no settled funding.
	in.Settlement.EquivalentSales["USD"] = 30000
	plan = PlanFor(p, in, now)
	if currencyOf(t, plan, "EUR").Side != "" || plan.Status.ReserveState != "funding_hold" {
		t.Fatal("pending sale funded EUR sweep")
	}
	row := in.Ledger["USD"]
	row.TradeDate, row.Settled = 50000, new(50000.)
	in.Ledger["USD"] = row
	in.Settlement.EquivalentSales["USD"] = 0
	plan = PlanFor(p, in, now)
	if plan.Status.ReserveState != "ready" || currencyOf(t, plan, "EUR").Side != rpc.CashSweepSideInvest {
		t.Fatal("actual native funding did not clear hold", plan.Status)
	}
	in.Commitments.ByCurrency["USD"] = math.NaN()
	plan = PlanFor(p, in, now)
	if currencyOf(t, plan, "EUR").Side != "" || plan.Status.ReserveState != "funding_hold" {
		t.Fatal("nonfinite commitment funded aggregate cushion")
	}
	delete(in.Commitments.ByCurrency, "USD")
	// A complete journal estimate still cannot stand as broker cash authority.
	row.Settled = nil
	in.Ledger["USD"] = row
	plan = PlanFor(p, in, now)
	if currencyOf(t, plan, "EUR").Side != "" || plan.Status.ReserveState != "funding_hold" {
		t.Fatal("journal estimate funded aggregate cushion")
	}
}
