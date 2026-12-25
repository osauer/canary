// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package leveling

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/cashinterest"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestCurrencyLevelingCommitmentsAndWorkingOrders(t *testing.T) {
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	working := func(o ibkrlib.OrderLifecycleEvent) ibkrlib.OrderLifecycleEvent {
		o.Type, o.Status, o.Account = ibkrlib.OrderLifecycleEventOpenOrder, "Submitted", nonEmptyString(o.Account, scope.Account)
		return o
	}
	orders := []ibkrlib.OrderLifecycleEvent{
		working(ibkrlib.OrderLifecycleEvent{SecType: "BILL", Currency: "EUR", Action: "BUY", OrderType: "LMT", LimitPrice: 99.5, TotalQuantity: 10000, Remaining: 10000, Multiplier: 0}),
		working(ibkrlib.OrderLifecycleEvent{SecType: "STK", Currency: "USD", Action: "BUY", OrderType: "MKT", TotalQuantity: 10, Remaining: 10}),
		working(ibkrlib.OrderLifecycleEvent{SecType: "CASH", Symbol: "GBP", Currency: "USD", Action: "SELL", OrderType: "LMT", LimitPrice: 1.3, TotalQuantity: 1000, Remaining: 1000}),
		working(ibkrlib.OrderLifecycleEvent{SecType: "CASH", Symbol: "EUR", Currency: "CHF", Action: "BUY", TotalQuantity: 1000, Remaining: 1000, Account: "U9999999"}),
	}
	committed, unknown := cashplan.PrincipalCommitted(orders, nil, scope)
	if committed["EUR"] != 0 || unknown["EUR"] == "" || unknown["USD"] == "" || committed["GBP"] != 0 || unknown["GBP"] != "" {
		t.Fatalf("committed %+v unknown %+v", committed, unknown)
	}
	w := WorkingFrom(orders, scope)
	if !w["GBP"] || !w["USD"] || w["CHF"] || w["EUR"] {
		t.Fatalf("working = %+v", w)
	}
	// The planner leaves what working buys hold in the funding currency, and
	// the cushion it keeps.
	in := testInput(-20000, 60000)
	in.Committed = map[string]float64{"EUR": 48000}
	b := bundleFor(PlanFor(testPolicy(), in), "USD")
	if b == nil || !b.Legs[0].Block.FundingShort || b.Legs[0].Block.Spent > 11750 || b.Legs[0].Block.FundingCommitted != 48000 || b.Legs[0].Block.Allotment > 11750+1e-6 {
		t.Fatalf("plan beside a working bill buy = %+v", b)
	}
	in.CommittedUnknown = map[string]string{"EUR": "a working buy in EUR has no price bound"}
	if b := bundleFor(PlanFor(testPolicy(), in), "USD"); b != nil {
		t.Fatalf("plan with unknown EUR commitments = %v", legsOf(b))
	}
}

// An ordinary rate move keeps the quantity, so the row, its revision and a
// review in progress stay put.
func TestCurrencyLevelingQuantityIsStableAcrossRateMoves(t *testing.T) {
	quantity := func(in Input) int {
		t.Helper()
		b := bundleFor(PlanFor(testPolicy(), in), "USD")
		if b == nil {
			t.Fatal("no USD bundle")
		}
		return b.Legs[0].Quantity
	}
	first := quantity(testInput(-20000, 60000))
	key := Identity("USD", "EUR.USD", rpc.OrderActionSell)
	moved := testInput(-20000, 60000)
	moved.Ledger["USD"] = cashplan.LedgerRow{Observed: true, TradeDate: -20000, ExchangeRate: 1 / 1.1730}
	moved.Previous = map[string]int{key: first}
	if second := quantity(moved); second != first {
		t.Fatalf("quantity moved from %d to %d on a 30-pip move", first, second)
	}
	// A move that takes the old quantity out of the safe band re-plans.
	far := testInput(-20000, 60000)
	far.Ledger["USD"] = cashplan.LedgerRow{Observed: true, TradeDate: -20000, ExchangeRate: 1 / 1.2000}
	far.Previous = map[string]int{key: first}
	if third := quantity(far); third == first {
		t.Fatalf("quantity %d kept although it leaves the band at 1.20", third)
	}
}

func TestCurrencyLevelingNeverConvertsBeyondTheCushion(t *testing.T) {
	for _, usd := range []float64{-12000, -20000, -40000, -55000} {
		plan := PlanFor(testPolicy(), testInput(usd, 500000))
		b := bundleFor(plan, "USD")
		if b == nil {
			t.Fatalf("USD %.0f: %+v, want a conversion", usd, statusOf(t, plan, "USD"))
		}
		bandHolds(t, b, 2)
	}
}

func TestCurrencyLevelingTriggerBand(t *testing.T) {
	// −11,000 USD is −9,402 EUR: inside the 10,000 EUR band.
	plan := PlanFor(testPolicy(), testInput(-11000, 60000))
	if c := statusOf(t, plan, "USD"); c.State != rpc.CurrencyLevelingStateInBand || bundleFor(plan, "USD") != nil || !strings.Contains(c.Reason, "within the 10,000 EUR band") {
		t.Fatalf("USD = %+v, want in_band", c)
	}
}

func TestCurrencyLevelingDeliberateCarry(t *testing.T) {
	p := testPolicy()
	p.Currency = map[string]policyfiles.LevelingCurrency{"USD": {DeliberateCarry: true}}
	plan := PlanFor(p, testInput(-20000, 60000))
	if c := statusOf(t, plan, "USD"); c.State != rpc.CurrencyLevelingStateDeliberateCarry || len(plan.Bundles) != 0 {
		t.Fatalf("USD = %+v, want deliberate_carry and no conversion", c)
	}
	// A carried currency never pays either.
	p.Currency = map[string]policyfiles.LevelingCurrency{"EUR": {DeliberateCarry: true}}
	plan = PlanFor(p, testInput(-20000, 60000))
	if c := statusOf(t, plan, "USD"); c.State != rpc.CurrencyLevelingStateHold || len(plan.Bundles) != 0 || !strings.Contains(c.Reason, "never borrows") {
		t.Fatalf("USD with EUR carried = %+v, want hold: nothing may pay", c)
	}
}

func TestCurrencyLevelingUnknownInputsHold(t *testing.T) {
	in := testInput(-20000, 60000)
	in.Ledger["USD"] = cashplan.LedgerRow{Observed: false, ExchangeRate: 1 / 1.17}
	if c := statusOf(t, PlanFor(testPolicy(), in), "USD"); c.State != rpc.CurrencyLevelingStateCashUnavailable {
		t.Fatalf("USD = %+v, want cash_unavailable", c)
	}
	for name, edit := range map[string]func(*Input){
		"payer cash unknown": func(in *Input) {
			in.Ledger["EUR"] = cashplan.LedgerRow{Observed: false, ExchangeRate: 1}
		},
		"stale ledger": func(in *Input) { in.LedgerReason = "the ledger predates a confirmed fill" },
		"no order cap": func(in *Input) {
			in.OrderCapBase, in.OrderCapReason = 0, "[order_limits] is incomplete"
		},
		"no rates": func(in *Input) {
			in.Rates, in.RatesReason = nil, "the broker's daily statements are unavailable"
		},
		"loan rate unknown":  func(in *Input) { delete(in.Rates, "USD") },
		"payer rate unknown": func(in *Input) { delete(in.Rates, "EUR") },
		"commitments": func(in *Input) {
			in.CommittedUnknown = map[string]string{"": "a working buy carries no currency"}
		},
		"no USD rate": func(in *Input) {
			*in = testBook(map[string]float64{"GBP": -12000, "EUR": 60000})
			delete(in.Ledger, "USD")
		},
	} {
		in := testInput(-20000, 60000)
		edit(&in)
		plan := PlanFor(testPolicy(), in)
		if len(plan.Bundles) != 0 {
			t.Fatalf("%s: planned %v, want a hold", name, legsOf(&plan.Bundles[0]))
		}
	}
	in = testInput(-20000, 60000)
	in.OrderCapBase, in.OrderCapReason = 0, "[order_limits] is incomplete"
	if c := statusOf(t, PlanFor(testPolicy(), in), "USD"); !strings.Contains(c.Reason, "order cap in force is unavailable") {
		t.Fatalf("USD without an order cap = %+v", c)
	}
	in = testInput(-20000, 60000)
	delete(in.Rates, "USD")
	if c := statusOf(t, PlanFor(testPolicy(), in), "USD"); !strings.Contains(c.Reason, "not in the broker's statements yet") {
		t.Fatalf("USD without a loan rate = %+v", c)
	}
}

// A side the statements never showed stands in from the currency's other
// side, in the safe direction: a loan costs at least what its cash earns.
func TestCurrencyLevelingRateStandIns(t *testing.T) {
	in := testInput(-20000, 60000)
	in.Rates["USD"] = cashinterest.MeasuredRate{Cash: new(0.033), CashThrough: "2026-10-05"}
	plan := PlanFor(testPolicy(), in)
	c := statusOf(t, plan, "USD")
	if c.LoanRate == nil || *c.LoanRate != 0.033 || !c.LoanRateBound || bundleFor(plan, "USD") == nil {
		t.Fatalf("USD = %+v, want its cash rate standing in as the loan's floor and a conversion", c)
	}
	in = testInput(-20000, 60000)
	in.Rates["EUR"] = cashinterest.MeasuredRate{Loan: new(0.034), LoanThrough: "2026-05-20"}
	plan = PlanFor(testPolicy(), in)
	if c := statusOf(t, plan, "EUR"); c.CashRate == nil || *c.CashRate != 0.034 || !c.CashRateBound || c.CashRateThrough != "2026-05-20" {
		t.Fatalf("EUR = %+v, want its loan rate standing in as its cash's ceiling", c)
	}
}

func TestCurrencyLevelingWorkingConversionHolds(t *testing.T) {
	in := testInput(-20000, 60000)
	in.Working = map[string]bool{"USD": true}
	plan := PlanFor(testPolicy(), in)
	if c := statusOf(t, plan, "USD"); len(plan.Bundles) != 0 || !strings.Contains(c.Reason, "already working") {
		t.Fatalf("USD = %+v, want hold while a conversion works", c)
	}
	in.Working = map[string]bool{"EUR": true}
	plan = PlanFor(testPolicy(), in)
	if c := statusOf(t, plan, "EUR"); len(plan.Bundles) != 0 || !strings.Contains(c.Reason, "in motion") {
		t.Fatalf("EUR = %+v, want it not paying while a conversion in it works", c)
	}
	in.Working, in.WorkingReason = nil, "the broker's complete open-order list is unavailable"
	if plan := PlanFor(testPolicy(), in); len(plan.Bundles) != 0 {
		t.Fatalf("planned %v without the open-order list", legsOf(&plan.Bundles[0]))
	}
}

// Never sell a currency that earns more than the loan costs, and never a
// conversion that does not pay back within the window.
func TestCurrencyLevelingRatesDecide(t *testing.T) {
	// A borrowed EUR (3.4%) beside USD cash earning 3.6%: no conversion.
	in := testInput(30000, -15000)
	in.Rates["USD"] = testRate(0.056, 0.036)
	plan := PlanFor(testPolicy(), in)
	if c := statusOf(t, plan, "EUR"); len(plan.Bundles) != 0 || !strings.Contains(c.Reason, "never sells a currency that earns more than the loan costs") {
		t.Fatalf("EUR = %+v, want hold: USD earns more than the loan costs", c)
	}
	// USD at 3.3% against the 3.4% loan: allowed, but too thin to pay back.
	plan = PlanFor(testPolicy(), testInput(30000, -15000))
	if c := statusOf(t, plan, "EUR"); len(plan.Bundles) != 0 || !strings.Contains(c.Reason, "pays for itself within 30 days") {
		t.Fatalf("EUR = %+v, want hold: nothing pays back", c)
	}
	// A longer window lets the same spread pay back.
	p := testPolicy()
	p.PaybackDays = new(365)
	in = testInput(30000, -15000)
	in.Rates["USD"] = testRate(0.051, 0.030)
	if plan := PlanFor(p, in); bundleFor(plan, "EUR") == nil {
		t.Fatalf("EUR at a 365-day window = %+v, want a conversion", statusOf(t, plan, "EUR"))
	}
}

// Four currencies, two loans: the dearer loan takes the cheapest cash first,
// splitting when the cheapest cannot cover it alone; the cheaper loan holds
// when what is left would not pay back, and a currency that earns more than
// it costs never repays it.
func TestCurrencyLevelingTwoLoansFourCurrencies(t *testing.T) {
	plan := PlanFor(testPolicy(), testBook(map[string]float64{"EUR": 30000, "CHF": 8000, "AUD": 15000, "USD": -30000, "JPY": -2000000}))
	usd := bundleFor(plan, "USD")
	if got, want := legsOf(usd), []string{"CHF:BUY:USD.CHF", "EUR:SELL:EUR.USD"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("USD legs = %v, want %v", got, want)
	}
	bandHolds(t, usd, 2)
	// CHF gives all but its cushion: 8,000 × 1.07 − 250 = 8,310 EUR.
	if v := usd.Legs[0].Block.ValueBase; v < 8250 || v > 8330 {
		t.Fatalf("CHF leg = %.0f EUR, want about 8,310", v)
	}
	for i, leg := range usd.Legs {
		if leg.Block.Leg != i+1 || leg.Block.Legs != 2 {
			t.Fatalf("leg %d numbered %d of %d", i, leg.Block.Leg, leg.Block.Legs)
		}
	}
	if bundleFor(plan, "JPY") != nil {
		t.Fatalf("JPY repaid by %v, want hold", legsOf(bundleFor(plan, "JPY")))
	}
	if c := statusOf(t, plan, "JPY"); !strings.Contains(c.Reason, "pays for itself within 30 days") {
		t.Fatalf("JPY = %+v, want hold: EUR at 1.4%% against 1.6%% does not pay back", c)
	}
	if c := statusOf(t, plan, "CHF"); c.State != rpc.CurrencyLevelingStatePays {
		t.Fatalf("CHF = %+v, want pays", c)
	}
	if c := statusOf(t, plan, "AUD"); c.State == rpc.CurrencyLevelingStatePays || c.PaysBase != 0 {
		t.Fatalf("AUD = %+v, want it unused: cheaper cash covers the USD loan and it earns more than JPY costs", c)
	}
}

// A borrowed base currency is repaid from foreign cash, cheapest first; a
// currency too close to the loan rate to pay back is left out, and the loan
// is repaid as far as the rest allows.
func TestCurrencyLevelingBorrowedBase(t *testing.T) {
	plan := PlanFor(testPolicy(), testBook(map[string]float64{"EUR": -15000, "USD": 40000, "CHF": 12000}))
	b := bundleFor(plan, "EUR")
	if got := legsOf(b); strings.Join(got, ",") != "CHF:BUY:EUR.CHF" {
		t.Fatalf("EUR legs = %v, want BUY EUR.CHF from CHF only", got)
	}
	if !b.Legs[0].Block.FundingShort {
		t.Fatalf("EUR leg = %+v, want funding short: USD is too thin to pay back", b.Legs[0].Block)
	}
	bandHolds(t, b, 2)
}

// No single currency covers the loan, together they do: one bundle of three.
func TestCurrencyLevelingSplitsAcrossThree(t *testing.T) {
	plan := PlanFor(testPolicy(), testBook(map[string]float64{"EUR": 9000, "CHF": 9000, "GBP": 9000, "USD": -25000}))
	b := bundleFor(plan, "USD")
	if got, want := legsOf(b), []string{"CHF:BUY:USD.CHF", "EUR:SELL:EUR.USD", "GBP:SELL:GBP.USD"}; strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("USD legs = %v, want %v", got, want)
	}
	if b.Legs[0].Block.FundingShort {
		t.Fatal("the three together cover the loan")
	}
	bandHolds(t, b, 2)
}

// One payer is preferred when splitting would not repay its extra
// commission within the window.
func TestCurrencyLevelingSplitsOnlyWhenItPays(t *testing.T) {
	// 1,250 CHF (about 1,090 EUR spendable) at 0% beside ample EUR at 1.4%:
	// the extra commission outweighs the saving, so EUR pays alone.
	plan := PlanFor(testPolicy(), testBook(map[string]float64{"EUR": 60000, "CHF": 1250, "USD": -20000}))
	if got := legsOf(bundleFor(plan, "USD")); strings.Join(got, ",") != "EUR:SELL:EUR.USD" {
		t.Fatalf("USD legs = %v, want EUR alone", got)
	}
	// 6,000 CHF at 0%: the split saves more than the extra commission.
	plan = PlanFor(testPolicy(), testBook(map[string]float64{"EUR": 60000, "CHF": 6000, "USD": -20000}))
	if got := legsOf(bundleFor(plan, "USD")); strings.Join(got, ",") != "CHF:BUY:USD.CHF,EUR:SELL:EUR.USD" {
		t.Fatalf("USD legs = %v, want CHF then EUR", got)
	}
}

// Loans rank by what each unit costs: with too little cash for both, the
// dearer loan is repaid, not the larger one.
func TestCurrencyLevelingDearerLoanFirst(t *testing.T) {
	// 10,000 CHF is about 10,450 EUR to spend, less than the GBP loan alone.
	in := testBook(map[string]float64{"CHF": 10000, "USD": -60000, "GBP": -12000})
	in.OrderCapBase = 100000
	plan := PlanFor(testPolicy(), in)
	if bundleFor(plan, "GBP") == nil || bundleFor(plan, "USD") != nil {
		t.Fatalf("bundles = GBP %v, USD %v; want GBP (5.5%%) repaid and USD (5.1%%) waiting", legsOf(bundleFor(plan, "GBP")), legsOf(bundleFor(plan, "USD")))
	}
	if c := statusOf(t, plan, "USD"); !strings.Contains(c.Reason, "never borrows") {
		t.Fatalf("USD = %+v, want hold: the CHF went to GBP", c)
	}
}

// What one loan takes is deducted before the next: allotments from a shared
// payer never add up to more than it may spend.
func TestCurrencyLevelingSharedPayerIsNeverOverdrawn(t *testing.T) {
	for _, eur := range []float64{60000, 28000} {
		in := testBook(map[string]float64{"EUR": eur, "USD": -20000, "GBP": -10000})
		plan := PlanFor(testPolicy(), in)
		allotted := 0.0
		for _, b := range plan.Bundles {
			for _, leg := range b.Legs {
				if leg.Block.FundingCurrency == "EUR" {
					allotted += leg.Block.Allotment
				}
			}
			bandHolds(t, &b, 2)
		}
		if allotted > eur-250+1e-6 {
			t.Fatalf("EUR %.0f: allotments %.2f, more than the %.2f it may spend", eur, allotted, eur-250)
		}
		if len(plan.Bundles) == 0 {
			t.Fatalf("EUR %.0f: nothing planned", eur)
		}
	}
}

// One loan's conversions together are held to the order cap in force.
func TestCurrencyLevelingBundleHeldToTheCap(t *testing.T) {
	for _, book := range []map[string]float64{
		{"USD": -90000, "EUR": 500000},
		{"USD": -90000, "EUR": 30000, "CHF": 40000},
	} {
		plan := PlanFor(testPolicy(), testBook(book))
		b := bundleFor(plan, "USD")
		if b == nil {
			t.Fatalf("%v: no bundle: %+v", book, statusOf(t, plan, "USD"))
		}
		total := 0.0
		for _, leg := range b.Legs {
			total += leg.Block.ValueBase
			if !leg.Block.HeldToCap {
				t.Fatalf("%v: leg %+v not marked held to the cap", book, leg.Block)
			}
		}
		if total > 50000+1e-6 {
			t.Fatalf("%v: the bundle converts %.2f EUR, more than the 50,000 cap", book, total)
		}
	}
}

// The quantity of a conversion stays put across a small rate move.
func TestCurrencyLevelingKeepsThePreviousQuantity(t *testing.T) {
	in := testInput(-20000, 60000)
	in.Previous = map[string]int{Identity("USD", "EUR.USD", rpc.OrderActionSell): 17200}
	b := bundleFor(PlanFor(testPolicy(), in), "USD")
	if b == nil || b.Legs[0].Quantity != 17200 {
		t.Fatalf("quantity = %v, want the previous 17,200 kept inside the band", b)
	}
}

// A pair the broker cannot name removes that payer for the loan.
func TestCurrencyLevelingUnpairedPayer(t *testing.T) {
	in := testBook(map[string]float64{"EUR": 60000, "CHF": 6000, "USD": -20000})
	in.Unpaired = map[string]string{"USD.CHF": "no security definition"}
	if got := legsOf(bundleFor(PlanFor(testPolicy(), in), "USD")); strings.Join(got, ",") != "EUR:SELL:EUR.USD" {
		t.Fatalf("USD legs = %v, want EUR alone without USD.CHF", got)
	}
	in = testBook(map[string]float64{"CHF": 60000, "USD": -20000})
	in.Unpaired = map[string]string{"USD.CHF": "no security definition"}
	plan := PlanFor(testPolicy(), in)
	if c := statusOf(t, plan, "USD"); len(plan.Bundles) != 0 || !strings.Contains(c.Reason, "USD.CHF contract cannot be resolved") {
		t.Fatalf("USD = %+v, want hold naming the unresolved pair", c)
	}
}

func TestCurrencyLevelingNeedsEveryNumber(t *testing.T) {
	for _, edit := range []func(*policyfiles.CurrencyLeveling){
		func(p *policyfiles.CurrencyLeveling) { p.CushionBase = nil },
		func(p *policyfiles.CurrencyLeveling) { p.PaybackDays = nil },
	} {
		p := testPolicy()
		edit(p)
		plan := PlanFor(p, testInput(-20000, 60000))
		if c := statusOf(t, plan, "USD"); len(plan.Bundles) != 0 || !strings.Contains(c.Reason, "needs your number:") {
			t.Fatalf("USD = %+v, want needs your number", c)
		}
	}
}
