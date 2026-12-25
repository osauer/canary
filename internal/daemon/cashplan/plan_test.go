// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"context"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// cash_like is cash plus cash equivalents, present only when both are.
func TestCashSweepStatusCashLike(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	in := testInput(map[string]float64{"USD": 20000, "EUR": 20000})
	in.Holdings["USD"] = []Holding{testBill(801, "USD", "us_tbill", 10, 60)}
	in.Unclassified["EUR"] = "1 bond"
	plan := PlanFor(policy, in, now)
	usd, eur := currencyOf(t, plan, "USD").Status, currencyOf(t, plan, "EUR").Status
	if usd.CashLike == nil || *usd.CashLike != 20000+9900 {
		t.Fatalf("USD cash_like = %v", usd.CashLike)
	}
	if eur.CashLike != nil || eur.Cash == nil {
		t.Fatalf("EUR cash_like without equivalents = %v", eur.CashLike)
	}
}

// The live settlement estimate never certifies itself (Known is always false
// in production), so a hold that waited for Known never held. A bill sale
// Canary's own journal shows inside the window, with the broker still
// reporting unsettled cash, holds new purchases: unverified evidence may
// hold, it may not release.
func TestCashSweepHoldsWhileABillSaleSettles(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	in := testInput(map[string]float64{"USD": 60000})
	row := in.Ledger["USD"]
	row.Settled = new(52000.0)
	in.Ledger["USD"] = row
	in.Settlement = Settlement{Reason: "the order journal has no verified settlement dates", EquivalentSales: map[string]float64{"USD": 8000}}
	st := currencyOf(t, PlanFor(policy, in, now), "USD").Status
	if st.State != rpc.CashSweepStateHold {
		t.Fatalf("a bill sale is settling and the sweep would buy again: %+v", st)
	}
	// The hold stops a purchase, never a redemption: cash short of keep_cash
	// even counting what is pending still redeems.
	short := testInput(map[string]float64{"USD": 3000})
	shortRow := short.Ledger["USD"]
	shortRow.Settled = new(2000.0)
	short.Ledger["USD"] = shortRow
	short.Settlement = in.Settlement
	if st := currencyOf(t, PlanFor(policy, short, now), "USD").Status; st.State == rpc.CashSweepStateHold && strings.Contains(st.Reason, "pending bill-sale") {
		t.Fatalf("the purchase hold stood in front of a redemption: %+v", st)
	}
	// Unsettled cash without a journaled bill sale (a stock sale, say) is no
	// liquidity top-up: the sweep invests settled free cash as before.
	in.Settlement.EquivalentSales = nil
	if st := currencyOf(t, PlanFor(policy, in, now), "USD").Status; st.State != rpc.CashSweepStateInvest {
		t.Fatalf("unsettled cash from no bill sale held the sweep: %+v", st)
	}
}

// Worked check B: NLV 1.2M with 1M cash: reserve 120,000 and orders up to
// 120,000 each (10% of NLV lifts the cap above 50,000).
func TestCashSweepWorkedCheckBookOf1_2M(t *testing.T) {
	plan := PlanFor(ownerSizedSweepPolicy(), sizedSweepInput(1200000, map[string]float64{"EUR": 1000000}), testNow())
	sz := plan.Status.Sizing
	if sz == nil || !near(sz.ReserveBase, 120000) || sz.ReserveBound != rpc.CashSweepReserveBoundPctNLV || !near(sz.MaxOrderBase, 120000) || sz.MaxOrderBound != rpc.CashSweepMaxOrderBoundPctNLV {
		t.Fatalf("sizing = %+v", sz)
	}
	eur := currencyOf(t, plan, "EUR")
	if eur.Side != rpc.CashSweepSideInvest || !near(eur.OrderAmount, 120000) || !eur.HeldToCap || !near(eur.Free, 880000) {
		t.Fatalf("EUR = %s %v %v free %v", eur.Side, eur.OrderAmount, eur.HeldToCap, eur.Free)
	}
}

// Rule 1: the reserve is the largest of its three terms, and the bound names
// which; rule 3: the cap is the larger of its two.
func TestCashSweepReserveAndCapBounds(t *testing.T) {
	for _, tc := range []struct {
		name               string
		nlv                float64
		planned            PlannedNeeds
		reserve            float64
		bound              string
		maxOrder           float64
		maxBound           string
		plannedKnown       bool
		plannedReasonEmpty bool
	}{
		{"floor above 10% of NLV", 50000, PlannedNeeds{}, 10000, rpc.CashSweepReserveBoundFloor, 50000, rpc.CashSweepMaxOrderBoundNotional, false, false},
		{"10% of NLV above floor", 400000, PlannedNeeds{}, 40000, rpc.CashSweepReserveBoundPctNLV, 50000, rpc.CashSweepMaxOrderBoundNotional, false, false},
		{"planned needs above both", 200000, PlannedNeeds{Known: true, Base: 30000}, 30000, rpc.CashSweepReserveBoundPlannedNeeds, 50000, rpc.CashSweepMaxOrderBoundNotional, true, true},
		{"planned needs below", 200000, PlannedNeeds{Known: true, Base: 1000}, 20000, rpc.CashSweepReserveBoundPctNLV, 50000, rpc.CashSweepMaxOrderBoundNotional, true, true},
		{"nonfinite planned needs add nothing", 200000, PlannedNeeds{Known: true, Base: math.Inf(1)}, 20000, rpc.CashSweepReserveBoundPctNLV, 50000, rpc.CashSweepMaxOrderBoundNotional, false, false},
		{"cap lifted by NLV", 600000, PlannedNeeds{}, 60000, rpc.CashSweepReserveBoundPctNLV, 60000, rpc.CashSweepMaxOrderBoundPctNLV, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := sizedSweepInput(tc.nlv, map[string]float64{"EUR": 1000})
			in.PlannedNeeds = tc.planned
			sz, reason := sizingFor(ownerSizedSweepPolicy().Cash.Sweep, in)
			if sz == nil || reason != "" || !near(sz.ReserveBase, tc.reserve) || sz.ReserveBound != tc.bound || !near(sz.MaxOrderBase, tc.maxOrder) || sz.MaxOrderBound != tc.maxBound ||
				sz.PlannedNeedsKnown != tc.plannedKnown || (sz.PlannedNeedsReason == "") != tc.plannedReasonEmpty {
				t.Fatalf("sizing = %+v (%s)", sz, reason)
			}
		})
	}
}

// Fail closed: a percentage term with no readable NLV holds every currency,
// with no sizing and no order; with both percentages 0 NLV is not needed
// (EUR cash 80,000 less the 10,000 floor is held to the 50,000 cap).
func TestCashSweepUnreadableNLVHolds(t *testing.T) {
	now := testNow()
	in := sizedSweepInput(200000, map[string]float64{"EUR": 80000})
	in.NLVBase = nil
	plan := PlanFor(ownerSizedSweepPolicy(), in, now)
	eur := currencyOf(t, plan, "EUR")
	if plan.Status.Sizing != nil || eur.Side != "" || eur.Status.State != rpc.CashSweepStateHold || !strings.Contains(eur.Status.Reason, "net liquidation value is unavailable") {
		t.Fatalf("unreadable NLV = %+v", eur.Status)
	}
	p := ownerSizedSweepPolicy()
	p.Cash.Sweep.ReservePctNLV, p.Cash.Sweep.MaxOrderPctNLV = new(0.0), new(0.0)
	plan = PlanFor(p, in, now)
	if eur = currencyOf(t, plan, "EUR"); plan.Status.Sizing == nil || eur.Side != rpc.CashSweepSideInvest || !near(eur.OrderAmount, 50000) {
		t.Fatalf("fixed-only sizing = %+v (%s)", plan.Status.Sizing, eur.Status.Reason)
	}
}

// The base reserve's shortfall is kept in the other currencies before they
// invest; unknown base cash holds their buys.
func TestCashSweepReserveShortfallCarriesToOtherCurrencies(t *testing.T) {
	now := testNow()
	// EUR 12,000 holds 12,000 of the 20,000 reserve; 8,000 EUR is kept in
	// USD (8,888.89 USD at 0.9) before USD invests, and the buy rounds down
	// to the 1,000 EUR grid (1,111.11 USD steps).
	plan := PlanFor(ownerSizedSweepPolicy(), sizedSweepInput(200000, map[string]float64{"EUR": 12000, "USD": 60000}), now)
	if plan.Status.Sizing == nil || !near(plan.Status.Sizing.ReserveShortfallBase, 8000) {
		t.Fatalf("sizing = %+v", plan.Status.Sizing)
	}
	usd := currencyOf(t, plan, "USD")
	carry, step := 8000/0.9, 1000/0.9
	if usd.Side != rpc.CashSweepSideInvest || usd.Status.ReserveHeld == nil || !near(*usd.Status.ReserveHeld, carry) || !near(usd.Free, 55000-carry) ||
		!near(usd.OrderAmount, math.Floor((55000-carry)/step)*step) {
		t.Fatalf("USD = %s %v (%s)", usd.Side, usd.OrderAmount, usd.Status.Reason)
	}
	// A shortfall the foreign surplus cannot clear above the minimum holds it.
	plan = PlanFor(ownerSizedSweepPolicy(), sizedSweepInput(200000, map[string]float64{"EUR": 0, "USD": 40000}), now)
	if usd = currencyOf(t, plan, "USD"); usd.Side != "" {
		t.Fatalf("USD invested past the reserve: %s", usd.Status.Reason)
	}
	// Base cash unknown: USD cannot show the reserve funded and holds.
	in := sizedSweepInput(200000, map[string]float64{"USD": 60000})
	usd = currencyOf(t, PlanFor(ownerSizedSweepPolicy(), in, now), "USD")
	if usd.Side != "" || !strings.Contains(usd.Status.Reason, "the reserve is held in EUR") {
		t.Fatalf("USD with unknown EUR cash = %+v", usd.Status)
	}
}

// The order grid: a buy rounds down to order_step_base and a redemption
// target rounds up; no step, or a nonfinite amount, leaves the amount alone.
func TestCashSweepOnStep(t *testing.T) {
	for _, tc := range []struct {
		name         string
		amount, step float64
		up           bool
		want         float64
	}{
		{"buy rounds down", 40500, 1000, false, 40000},
		{"redemption rounds up", 8200, 1000, true, 9000},
		{"on the grid down", 40000, 1000, false, 40000},
		{"on the grid up", 8000, 1000, true, 8000},
		{"zero step", 40500, 0, false, 40500},
		{"negative step", 8200, -1000, true, 8200},
		{"below one step", 600, 1000, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := onStep(tc.amount, tc.step, tc.up); !near(got, tc.want) {
				t.Fatalf("onStep(%v, %v, %v) = %v, want %v", tc.amount, tc.step, tc.up, got, tc.want)
			}
		})
	}
	if got := onStep(math.Inf(1), 1000, false); !math.IsInf(got, 1) {
		t.Fatalf("nonfinite amount = %v", got)
	}
}

// A small NLV move shifts the reserve and free cash but not the order: with
// NLV 200,000 and EUR cash 60,500 the reserve is 20,000, free 40,500 and the
// buy 40,000; at NLV 200,300 free is 40,470 and the buy is still 40,000.
func TestCashSweepOrderGridHoldsQuantityAcrossSmallNLVMoves(t *testing.T) {
	now := testNow()
	for _, tc := range []struct {
		nlv, reserve, free float64
	}{{200000, 20000, 40500}, {200300, 20030, 40470}} {
		plan := PlanFor(ownerSizedSweepPolicy(), sizedSweepInput(tc.nlv, map[string]float64{"EUR": 60500}), now)
		sz := plan.Status.Sizing
		if sz == nil || sz.OrderStepBase != 1000 || !near(sz.ReserveBase, tc.reserve) {
			t.Fatalf("NLV %v sizing = %+v", tc.nlv, sz)
		}
		eur := currencyOf(t, plan, "EUR")
		if eur.Side != rpc.CashSweepSideInvest || !near(eur.Free, tc.free) || !near(eur.OrderAmount, 40000) || eur.Quantity != 40000 {
			t.Fatalf("NLV %v: EUR = %s free %v amount %v qty %d (%s)", tc.nlv, eur.Side, eur.Free, eur.OrderAmount, eur.Quantity, eur.Status.Reason)
		}
	}
}

// The band at each edge: free cash exactly at min_tranche holds, one unit
// above invests; cash less commitments exactly at keep_cash holds, one unit
// below redeems, or holds when nothing is held to sell.
func TestCashSweepBandEdges(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	for _, tc := range []struct {
		name     string
		cash     float64
		held     bool
		state    string
		side     string
		quantity int
	}{
		{"free equals tranche", 6000, false, rpc.CashSweepStateHold, "", 0},
		{"free one above tranche", 6001, false, rpc.CashSweepStateInvest, rpc.CashSweepSideInvest, 1001},
		{"exactly keep_cash", 5000, true, rpc.CashSweepStateHold, "", 0},
		// A redemption sells the gap, never raised to the minimum.
		{"one below keep_cash", 4999, true, rpc.CashSweepStateRedeem, rpc.CashSweepSideRedeem, 1},
		{"below keep_cash, nothing held", 4999, false, rpc.CashSweepStateHold, "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput(map[string]float64{"USD": tc.cash})
			if tc.held {
				in.Holdings["USD"] = []Holding{testBill(801, "USD", "us_tbill", 10, 60)}
			}
			cp := currencyOf(t, PlanFor(policy, in, now), "USD")
			if cp.Status.State != tc.state || cp.Side != tc.side || cp.Quantity != tc.quantity {
				t.Fatalf("state %s side %q qty %d; want %s %q %d (%s)", cp.Status.State, cp.Side, cp.Quantity, tc.state, tc.side, tc.quantity, cp.Status.Reason)
			}
		})
	}
}

// Commitments and settlement: working buys and armed queued buys reduce free
// cash; unsettled sale proceeds lower cash to the settled figure; unsettled
// sales of cash equivalents count toward keep_cash so a redemption is not
// repeated before it settles.
func TestCashSweepCommitmentsAndSettlement(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	in := testInput(map[string]float64{"USD": 60000})
	in.Commitments.ByCurrency["USD"] = 2000
	in.Settlement.SaleProceeds["USD"] = 8000
	cp := currencyOf(t, PlanFor(policy, in, now), "USD")
	st := cp.Status
	if *st.TradeDateCash != 60000 || *st.SettledCash != 52000 || *st.Cash != 52000 || *st.Committed != 2000 || *st.Free != 45000 {
		t.Fatalf("figures = td %v settled %v cash %v committed %v free %v", *st.TradeDateCash, *st.SettledCash, *st.Cash, *st.Committed, *st.Free)
	}
	if cp.Side != rpc.CashSweepSideInvest || cp.Quantity != 45000 {
		t.Fatalf("invest = %s %d", cp.Side, cp.Quantity)
	}
	// Unsettled purchases raise settled above trade-date; cash is the lower.
	in = testInput(map[string]float64{"USD": 10000})
	in.Settlement.PurchaseCosts["USD"] = 3000
	if cp := currencyOf(t, PlanFor(policy, in, now), "USD"); *cp.Status.Cash != 10000 || *cp.Status.SettledCash != 13000 {
		t.Fatalf("cash %v settled %v", *cp.Status.Cash, *cp.Status.SettledCash)
	}
	// A redemption sold yesterday: settled cash is still low, but the
	// pending proceeds cover keep_cash, so nothing is sold again.
	in = testInput(map[string]float64{"USD": 6000})
	in.Settlement.SaleProceeds["USD"], in.Settlement.EquivalentSales["USD"] = 2000, 2000
	in.Holdings["USD"] = []Holding{testBill(801, "USD", "us_tbill", 10, 60)}
	if cp := currencyOf(t, PlanFor(policy, in, now), "USD"); cp.Status.State != rpc.CashSweepStateHold || *cp.Status.PendingRedemptions != 2000 {
		t.Fatalf("pending redemption re-sold: %+v", cp.Status)
	}
}

// The ladder: targets spread evenly from min to max days (O2); a tranche
// goes to the rung holding least face value, the shorter rung on a tie.
func TestCashSweepRungChoice(t *testing.T) {
	if got := rungTargets(28, 91, 4); !slices.Equal(got, []int{28, 49, 70, 91}) {
		t.Fatalf("USD targets = %v", got)
	}
	if got := rungTargets(28, 182, 4); !slices.Equal(got, []int{28, 79, 131, 182}) {
		t.Fatalf("EUR targets = %v", got)
	}
	if got := rungTargets(28, 91, 1); !slices.Equal(got, []int{91}) {
		t.Fatalf("one rung = %v", got)
	}
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	in := testInput(map[string]float64{"USD": 60000})
	in.Holdings["USD"] = []Holding{
		testBill(801, "USD", "us_tbill", 10, 30), // rung 1
		testBill(802, "USD", "us_tbill", 5, 68),  // rung 3
		testBill(803, "USD", "us_tbill", 5, 90),  // rung 4
		testBill(804, "USD", "us_tbill", 5, 400), // beyond 397 days: not a cash equivalent
	}
	cp := currencyOf(t, PlanFor(policy, in, now), "USD")
	if cp.Side != rpc.CashSweepSideInvest || cp.Rung != 2 || cp.TargetDays != 49 {
		t.Fatalf("rung %d target %d side %s", cp.Rung, cp.TargetDays, cp.Side)
	}
	faces := []float64{}
	for _, r := range cp.Status.Rungs {
		faces = append(faces, r.FaceValue)
	}
	if !slices.Equal(faces, []float64{10000, 0, 5000, 5000}) || *cp.Status.CashEquivalents != 20*1000*0.99 {
		t.Fatalf("rungs %v equivalents %v", faces, *cp.Status.CashEquivalents)
	}
	// Empty ladder: rung 1.
	empty := currencyOf(t, PlanFor(policy, testInput(map[string]float64{"USD": 60000}), now), "USD")
	if empty.Rung != 1 || empty.TargetDays != 28 {
		t.Fatalf("empty ladder rung %d", empty.Rung)
	}
}

// The order cap is compared in base currency at the ledger rate: an order
// above it is held to it, and a cap that holds one order below the smallest
// order holds the currency.
func TestCashSweepMaxOrderNotionalHold(t *testing.T) {
	now := testNow()
	in := testInput(map[string]float64{"USD": 60000})
	// 9,000 EUR at 0.9 EUR per USD is 10,000 USD.
	cp := currencyOf(t, PlanFor(testPolicy(rpc.CashSweepModeShadow, 9000), in, now), "USD")
	if cp.Side != rpc.CashSweepSideInvest || !cp.HeldToCap || cp.Quantity != 10000 {
		t.Fatalf("held order = %s %v %d", cp.Side, cp.HeldToCap, cp.Quantity)
	}
	// 810 EUR is 900 USD, under the 1,000 USD tranche: hold.
	cp = currencyOf(t, PlanFor(testPolicy(rpc.CashSweepModeShadow, 810), in, now), "USD")
	if cp.Status.State != rpc.CashSweepStateHold || cp.Side != "" || !strings.Contains(cp.Status.Reason, "below the smallest order") {
		t.Fatalf("capped below tranche = %+v", cp.Status)
	}
	// No number written: every currency reads needs_your_number with its
	// figures shown.
	plan := PlanFor(testPolicy(rpc.CashSweepModeShadow, 0), in, now)
	cp = currencyOf(t, plan, "USD")
	if cp.Status.State != rpc.CashSweepStateNeedsYourNumber || cp.Side != "" || cp.Status.Free == nil || !slices.Equal(plan.Status.NeedsYourNumber, []string{"max_order_notional"}) || plan.Status.MaxOrderNotionalBase != nil {
		t.Fatalf("no cap = %+v / %+v", cp.Status, plan.Status)
	}
}

// A currency without a vocabulary issuer keeps its cash as cash.
func TestCashSweepCHFHasNoInstrument(t *testing.T) {
	cp := currencyOf(t, PlanFor(testPolicy(rpc.CashSweepModeShadow, 1e9), testInput(map[string]float64{"CHF": 90000}), testNow()), "CHF")
	if cp.Status.State != rpc.CashSweepStateNoInstrument || cp.Side != "" || *cp.Status.Cash != 90000 {
		t.Fatalf("CHF = %+v", cp.Status)
	}
}

// The EUR fallback ETF acts only after a completed contract search found no
// bill line; Phase A never searches, so EUR plans bills, and a missing
// fallback symbol is named without holding the bills (O3).
func TestCashSweepEURFallbackOnlyAfterAnEmptySearch(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	in := testInput(map[string]float64{"EUR": 60000})
	cp := currencyOf(t, PlanFor(policy, in, now), "EUR")
	if cp.Instrument != "de_bubill" || !slices.Equal(cp.Status.NeedsYourNumber, []string{"etf_symbol", "etf_exchange"}) || cp.Status.State != rpc.CashSweepStateInvest {
		t.Fatalf("EUR default = %s %+v", cp.Instrument, cp.Status)
	}
	// Without a symbol an empty search leaves nothing usable: hold.
	in.BillSearch = map[string]BillSearch{"EUR": {Completed: true}}
	if cp := currencyOf(t, PlanFor(policy, in, now), "EUR"); cp.Status.State != rpc.CashSweepStateHold || cp.Side != "" {
		t.Fatalf("empty search without a symbol = %+v", cp.Status)
	}
	setSweepCcy(policy.Cash.Sweep, "EUR", func(c *policyfiles.SweepCurrency) { c.ETFSymbol, c.ETFExchange = "BBB", "IBIS" })
	for _, tc := range []struct {
		search     map[string]BillSearch
		instrument string
	}{
		{nil, "de_bubill"},
		{map[string]BillSearch{"EUR": {Completed: false}}, "de_bubill"},
		{map[string]BillSearch{"EUR": {Completed: true, Lines: 3}}, "de_bubill"},
		{map[string]BillSearch{"EUR": {Completed: true}}, "etf"},
	} {
		in.BillSearch = tc.search
		cp := currencyOf(t, PlanFor(policy, in, now), "EUR")
		if cp.Instrument != tc.instrument {
			t.Fatalf("search %+v chose %s, want %s", tc.search, cp.Instrument, tc.instrument)
		}
		if tc.instrument == "etf" {
			// The ETF is matched by contract id, which Canary does not
			// resolve: resolution leaves no row and says why.
			plan := PlanFor(policy, in, now)
			ResolveBills(context.Background(), &fakeBillSource{}, policy.Cash.Sweep, &plan, now)
			etf := currencyOf(t, plan, "EUR")
			if etf.Side != "" || etf.Status.State != rpc.CashSweepStateInstrumentUnresolved || !strings.Contains(etf.Status.Reason, "ETF") {
				t.Fatalf("ETF invest = %+v", etf.Status)
			}
		}
	}
	// An ETF declared as the only instrument without its symbol holds the
	// currency with needs_your_number.
	usdETF := testPolicy(rpc.CashSweepModeShadow, 1e9)
	setSweepCcy(usdETF.Cash.Sweep, "USD", func(c *policyfiles.SweepCurrency) { c.Instruments = []string{"etf"} })
	if cp := currencyOf(t, PlanFor(usdETF, testInput(map[string]float64{"USD": 60000}), now), "USD"); cp.Status.State != rpc.CashSweepStateNeedsYourNumber {
		t.Fatalf("ETF-only without symbol = %+v", cp.Status)
	}
}

// The unknown posture generates nothing and names why, in order: cash,
// settlement (or commitments), equivalents.
func TestCashSweepUnknownPostureGeneratesNothing(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	for _, tc := range []struct {
		name   string
		change func(*Input)
		state  string
	}{
		{"ledger unavailable", func(in *Input) { in.Ledger, in.LedgerReason = nil, "no ledger" }, rpc.CashSweepStateCashUnavailable},
		{"cash not observed", func(in *Input) { in.Ledger["USD"] = LedgerRow{TradeDate: 0, ExchangeRate: 0.9} }, rpc.CashSweepStateCashUnavailable},
		{"no exchange rate", func(in *Input) { in.Ledger["USD"] = LedgerRow{Observed: true, TradeDate: 60000} }, rpc.CashSweepStateCashUnavailable},
		{"journal gap", func(in *Input) { in.Settlement = Settlement{Reason: "gap"} }, rpc.CashSweepStateSettlementUnknown},
		{"fill unattributed", func(in *Input) { in.Settlement.Unknown[""] = "a conversion" }, rpc.CashSweepStateSettlementUnknown},
		{"orders unavailable", func(in *Input) { in.Commitments = Commitments{Reason: "no inventory"} }, rpc.CashSweepStateSettlementUnknown},
		{"bond unclassified", func(in *Input) { in.Unclassified["USD"] = "1 bond" }, rpc.CashSweepStateEquivalentsUnclassified},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput(map[string]float64{"USD": 60000})
			tc.change(&in)
			if tc.name == "ledger unavailable" {
				setSweepCcy(policy.Cash.Sweep, "USD", func(*policyfiles.SweepCurrency) {})
				defer func() { policy.Cash.Sweep.Currency = nil }()
			}
			plan := PlanFor(policy, in, now)
			cp := currencyOf(t, plan, "USD")
			if cp.Status.State != tc.state || cp.Side != "" || cp.Status.Reason == "" {
				t.Fatalf("state %s side %q reason %q", cp.Status.State, cp.Side, cp.Status.Reason)
			}
			if tc.state == rpc.CashSweepStateEquivalentsUnclassified && (cp.Status.Cash == nil || cp.Status.Free == nil) {
				t.Fatalf("figures dropped: %+v", cp.Status)
			}
		})
	}
}
