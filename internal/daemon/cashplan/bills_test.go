// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The sweep buys the listed bill that earns most over the cash it replaces;
// the rung only breaks ties, and with no bill above the cash the currency
// holds and lists nothing.
func TestCashSweepBuysTheBestNetBillOrHolds(t *testing.T) {
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	withRate := func(rate float64) Input {
		in := testInput(map[string]float64{"USD": 60000})
		row := in.Ledger["USD"]
		row.Interest = &rpc.CashInterestRates{Credit: *interestSide(rate)}
		in.Ledger["USD"] = row
		return in
	}
	// Rung 1 targets 28 days, so the 35-day bill is nearest; the 60-day bill
	// is priced at 99.0, a 1% discount over 60 days, and earns most.
	src := usBillSource(testNow())
	src.quotes[7102] = bondline.QuoteForTest(99.0)
	_, got := planAndResolve(t, policy, withRate(0.01), src)
	usd := got["USD"]
	if usd.Side != rpc.CashSweepSideInvest || usd.Bill == nil || usd.Bill.CUSIP != synthCUSIP60 || !strings.Contains(usd.Status.Reason, "more than the cash") {
		t.Fatalf("picked %+v (%s), want the best net bill %s", usd.Bill, usd.Status.Reason, synthCUSIP60)
	}
	// At a 20% cash rate no bill beats the cash: hold, no bill, no row.
	src = usBillSource(testNow())
	_, got = planAndResolve(t, policy, withRate(0.20), src)
	usd = got["USD"]
	if usd.Side != "" || usd.Bill != nil || usd.Status.State != rpc.CashSweepStateHold || !strings.Contains(usd.Status.Reason, "earns more than the cash") {
		t.Fatalf("a sweep worse than cash was planned: side %q bill %+v (%s)", usd.Side, usd.Bill, usd.Status.Reason)
	}
	// No cash rate: the estimate is unavailable and the nearest rung stands.
	src = usBillSource(testNow())
	_, got = planAndResolve(t, policy, testInput(map[string]float64{"USD": 60000}), src)
	if usd = got["USD"]; usd.Bill == nil || usd.Bill.CUSIP != synthCUSIP35 {
		t.Fatalf("without a cash rate the rung order was lost: %+v", usd.Bill)
	}
}

var eurLotRules = ibkrlib.BondOrderRules{MinTick: 0.0001, MinSize: 2, SizeIncrement: 2}

var eurLot5Rules = ibkrlib.BondOrderRules{MinTick: 0.0001, MinSize: 5, SizeIncrement: 5}

// An invest order is whole order units on the line's grid, priced at the
// higher of par and the quote so neither its face nor its cost passes the
// planned amount; a redemption rounds up onto the grid within the position.
func TestCashSweepSizingOnTheBillsGrid(t *testing.T) {
	us, eur := bondline.ConventionOf(policyfiles.SweepUSTBill), bondline.ConventionOf(policyfiles.SweepDEBubill)
	for _, tc := range []struct {
		name   string
		amount float64
		conv   bondline.Convention
		rules  ibkrlib.BondOrderRules
		price  float64
		want   int
	}{
		{"USD below par", 55000, us, usBillRules, 99.6, 55},
		{"USD above par", 55000, us, usBillRules, 100.5, 54},
		{"USD odd amount", 55999.99, us, usBillRules, 99.6, 55},
		{"EUR on the step", 55500, eur, eurLotRules, 99.8, 54},
		{"EUR above par", 56000, eur, eurLotRules, 100.2, 54},
	} {
		got, reason := investUnits(tc.amount, tc.conv, tc.rules, tc.price, "USD")
		cost := float64(got) * tc.conv.FacePerUnit * tc.price / 100
		if got != tc.want || reason != "" || float64(got)*tc.conv.FacePerUnit > tc.amount || cost > tc.amount || tc.rules.CheckQuantity(got) != nil {
			t.Errorf("%s: units %d (%q), want %d", tc.name, got, reason, tc.want)
		}
	}
	if units, reason := investUnits(1500, eur, eurLotRules, 99.8, "EUR"); units != 0 || !strings.Contains(reason, "minimum order of 2 × face_1000 (2000 EUR of face)") {
		t.Fatalf("below the minimum = %d %q", units, reason)
	}
	if units, _ := investUnits(55000, us, ibkrlib.BondOrderRules{}, 99.6, "USD"); units != 0 {
		t.Fatal("sized without a grid")
	}
	for _, tc := range []struct {
		want, held int
		rules      ibkrlib.BondOrderRules
		units      int
	}{
		{3, 10, eurLotRules, 4},
		{1, 10, eurLotRules, 2},
		{20, 10, eurLotRules, 10},
		{3, 10, usBillRules, 3},
		{20, 10, usBillRules, 10},
		{3, 3, eurLotRules, 2},
		{1, 1, eurLotRules, 0},
		{6, 8, eurLot5Rules, 5},
		{1, 0, usBillRules, 0},
	} {
		if got, reason := redeemUnits(tc.want, tc.held, tc.rules); got != tc.units || (got == 0) != (reason != "") {
			t.Errorf("redeem %d of %d = %d (%q), want %d", tc.want, tc.held, got, reason, tc.units)
		}
	}
}

func TestCashSweepUSMaturityFallbackRefusesUnverifiedEvidence(t *testing.T) {
	now := testNow()
	for _, tc := range []struct {
		name   string
		change func(*fakeBillSource)
	}{
		{"contradictory maturity", func(s *fakeBillSource) {
			s.byID[synthCUSIP35][0].Maturity = marketcal.UTCDay(now).AddDate(0, 0, 36).Format("20060102")
		}},
		{"malformed maturity", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].Maturity = "2026-11" }},
		{"malformed broker issue", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].IssueDate = "2026-11" }},
		{"future broker issue", func(s *fakeBillSource) {
			s.byID[synthCUSIP35][0].IssueDate = marketcal.UTCDay(now).AddDate(0, 0, 1).Format("20060102")
		}},
		{"broker issue on maturity", func(s *fakeBillSource) {
			s.byID[synthCUSIP35][0].IssueDate = marketcal.UTCDay(now).AddDate(0, 0, 35).Format("20060102")
		}},
		{"broker issue after maturity", func(s *fakeBillSource) {
			s.byID[synthCUSIP35][0].IssueDate = marketcal.UTCDay(now).AddDate(0, 0, 36).Format("20060102")
		}},
		{"conflicting raw CUSIP", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].CUSIPField = synthCUSIP60 }},
		{"conflicting US ISIN", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].SecIDs["ISIN"] = "US912797ZY61" }},
		{"contradictory same contract line", func(s *fakeBillSource) {
			line := s.byID[synthCUSIP35][0]
			line.Maturity = marketcal.UTCDay(now).AddDate(0, 0, 36).Format("20060102")
			s.byID[synthCUSIP35] = append(s.byID[synthCUSIP35], line)
		}},
		{"contradictory same contract currency", func(s *fakeBillSource) {
			line := s.byID[synthCUSIP35][0]
			line.Currency = "EUR"
			s.byID[synthCUSIP35] = append(s.byID[synthCUSIP35], line)
		}},
		{"wrong CUSIP", func(s *fakeBillSource) {
			s.byID[synthCUSIP35][0].SecIDs["CUSIP"], s.byID[synthCUSIP35][0].CUSIPField = synthCUSIP60, synthCUSIP60
		}},
		{"missing CUSIP", func(s *fakeBillSource) {
			delete(s.byID[synthCUSIP35][0].SecIDs, "CUSIP")
			s.byID[synthCUSIP35][0].CUSIPField = ""
		}},
		{"wrong security type", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].SecType = "BOND" }},
		{"missing security type", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].SecType = "" }},
		{"wrong currency", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].Currency = "EUR" }},
		{"nonzero coupon", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].Coupon = 1 }},
		{"nonfinite coupon", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].Coupon = math.NaN() }},
		{"missing grid", func(s *fakeBillSource) { s.byID[synthCUSIP35][0].MinSize = 0 }},
		{"stale public source", func(s *fakeBillSource) { s.at = now.Add(-bondsource.ReceiptMaxAge - time.Nanosecond) }},
		{"undated public source", func(s *fakeBillSource) { s.at = time.Time{} }},
		{"future public receipt", func(s *fakeBillSource) { s.at = now.Add(time.Second) }},
		{"unissued bill", func(s *fakeBillSource) {
			s.bills[0].IssueDate = marketcal.UTCDay(now).AddDate(0, 0, 1).Format(time.DateOnly)
		}},
		{"before maturity window", func(s *fakeBillSource) {
			s.bills[0].MaturityDate = marketcal.UTCDay(now).AddDate(0, 0, 27).Format(time.DateOnly)
		}},
		{"after maturity window", func(s *fakeBillSource) {
			s.bills[0].MaturityDate = marketcal.UTCDay(now).AddDate(0, 0, 92).Format(time.DateOnly)
		}},
		{"invalid public CUSIP", func(s *fakeBillSource) { s.bills[0].CUSIP = "912797ZZ0" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := usBillSource(now)
			src.bills = src.bills[1:2]
			src.byID[synthCUSIP35][0].Maturity = ""
			tc.change(src)
			policy := testPolicy(rpc.CashSweepModeActive, 1e9)
			_, got := planAndResolve(t, policy, testInput(map[string]float64{"USD": 60000}), src)
			usd := got["USD"]
			if usd.Side != "" || usd.Bill != nil || usd.Status.Bill != nil || usd.Status.State != rpc.CashSweepStateInstrumentUnresolved && usd.Status.State != rpc.CashSweepStateUniverseUnavailable {
				t.Fatalf("unverified evidence produced a row: %+v / %+v", usd.Status, usd.Bill)
			}
		})
	}
}

func TestCashSweepUSMaturityAllowsIssuedReopeningAndMatchingChannels(t *testing.T) {
	now := testNow()
	src := usBillSource(now)
	src.bills = src.bills[1:2]
	line := &src.byID[synthCUSIP35][0]
	line.Maturity = ""
	// A reopening date differs from the public list's earliest issue, but
	// is already issued and before maturity. Neither date is rewritten.
	line.IssueDate = marketcal.UTCDay(now).Format("20060102")
	line.SecIDs["ISIN"] = "US912797ZZ37"
	line.CUSIPField = "US912797ZZ37"
	line.Symbol = "non-identifier display text"
	matching := *line
	matching.Maturity = marketcal.UTCDay(now).AddDate(0, 0, 35).Format("20060102")
	src.byID[synthCUSIP35] = append(src.byID[synthCUSIP35], matching)
	_, got := planAndResolve(t, testPolicy(rpc.CashSweepModeActive, 1e9), testInput(map[string]float64{"USD": 60000}), src)
	if b := got["USD"].Bill; b == nil || b.MaturitySource != rpc.CashSweepMaturitySourceBrokerTreasuryDirect {
		t.Fatalf("matching reopening refused or broker match hidden: %+v", got["USD"].Status)
	}
	if src.byID[synthCUSIP35][0].Maturity != "" || src.byID[synthCUSIP35][0].IssueDate != marketcal.UTCDay(now).Format("20060102") {
		t.Fatal("public verification changed the raw broker dates")
	}
}

// Each candidate passed over says why, in the order they were tried, and what
// the evidence ends on decides the state: a bill that only the order size
// rules out leaves the cash as it is, anything else leaves the instrument
// unresolved.
func TestCashSweepExplainsEveryBillPassedOver(t *testing.T) {
	now := testNow()
	policy := testPolicy(rpc.CashSweepModeShadow, 1e9)
	resolve := func(edit func(*fakeBillSource, *CurrencyPlan)) CurrencyPlan {
		t.Helper()
		plan := PlanFor(policy, testInput(map[string]float64{"USD": 60000}), now)
		src := usBillSource(now)
		src.quoteErr = map[int]error{}
		for i := range plan.Currencies {
			if plan.Currencies[i].Status.Currency == "USD" {
				cp := &plan.Currencies[i]
				edit(src, cp)
				resolveCurrency(t.Context(), src, policy.Cash.Sweep.ForCurrency("USD"), cp, plan.FeeRates, now)
				return *cp
			}
		}
		t.Fatal("no USD plan")
		return CurrencyPlan{}
	}
	unquoted := resolve(func(src *fakeBillSource, _ *CurrencyPlan) {
		for conID := range src.quotes {
			src.quoteErr[conID] = bondline.ErrLookupPending
		}
	})
	if unquoted.Status.State != rpc.CashSweepStateInstrumentUnresolved || unquoted.Side != "" || unquoted.Bill != nil || len(unquoted.Status.Evidence) == 0 {
		t.Fatalf("no quote: %+v", unquoted.Status)
	}
	for _, line := range unquoted.Status.Evidence {
		if !strings.Contains(line, ": quote ") {
			t.Fatalf("evidence %q does not name the quote", line)
		}
	}
	tooSmall := resolve(func(_ *fakeBillSource, cp *CurrencyPlan) { cp.OrderAmount = 500 })
	if tooSmall.Status.State != rpc.CashSweepStateHold || tooSmall.Side != "" || !strings.Contains(tooSmall.Status.Reason, "buys less than") || !strings.HasSuffix(tooSmall.Status.Reason, ", so nothing is swept") {
		t.Fatalf("order below one bill: %+v", tooSmall.Status)
	}
	bought := resolve(func(src *fakeBillSource, _ *CurrencyPlan) {
		src.quoteErr[7101] = bondline.ErrLookupPending
	})
	if bought.Status.State != rpc.CashSweepStateInvest || bought.Bill == nil || bought.Units <= 0 || bought.Status.Evidence != nil {
		t.Fatalf("a later rung that confirms is bought, without evidence: %+v", bought.Status)
	}
}
