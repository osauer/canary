// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import (
	"math"
	"strings"
	"testing"
)

// Hedge credit by expiry: a counted
// long option offsets stock and the short options that expire no later than
// it, never a short option that expires later. Once the long has expired the
// later short stands alone, so its loss is not netted away today.
//
// Books are synthetic as in concentration_test.go: NLV 100,000, FX 1, one
// issuer at 100.

// datedInputs is concInputs with an earnings date every option here outlives,
// so expiry against the sold options alone decides what a long one offsets.
func datedInputs() RuleInputs {
	in := concInputs()
	for _, sym := range []string{"AAA", "SYNA"} {
		in.Earnings[sym] = knownEarnings(2026, 7, 20)
	}
	return in
}

// calendarPuts is ten bought 100 puts expiring in longDTE days against ten
// sold 100 puts expiring in shortDTE days.
func calendarPuts(longDTE, shortDTE int) NameInput {
	return optionsOnly("AAA", optLeg("AAA", "P", 100, 10, 3, longDTE, 100), optLeg("AAA", "P", 100, -10, 8, shortDTE, 100))
}

func TestALongPutDoesNotOffsetAShortPutThatExpiresLater(t *testing.T) {
	pol := DefaultRulebookPolicy()
	in := datedInputs()
	in.Names = []NameInput{calendarPuts(30, 365)}
	x := issuerOf(t, in, pol, "AAA")
	// At zero the sold puts lose 100,000 less the 8,000 taken in; the bought
	// puts' 97,000 gain is gone with them eleven months earlier.
	if x.WorstCaseLossBase != 92000 || x.WorstCaseLossPct != 92 {
		t.Fatalf("30-day long put against a 365-day short put: worst case %v (%v%% of NLV), want 92000 (92%%)", x.WorstCaseLossBase, x.WorstCaseLossPct)
	}
	long := legNamed(t, x, "AAA 20260806 P")
	if long.Hedge != IssuerHedgeCredited || !strings.Contains(long.Note, "expires before") {
		t.Fatalf("the long put's line does not say what it no longer offsets: %+v", long)
	}
	ev := EvaluateRulebook(in, pol)
	if row := rowByID(t, ev, RuleSingleNameExposure); row.Status != RuleStatusAct || row.Observed == nil || *row.Observed != 92 {
		t.Fatalf("rule 1 = %s %v, want act at 92%%", row.Status, row.Observed)
	}
}

// The other way round, and on one expiry, the long covers the short as it
// always did.
func TestALongPutStillOffsetsAShortPutThatExpiresNoLater(t *testing.T) {
	pol := DefaultRulebookPolicy()
	for _, tc := range []struct {
		name            string
		longDTE, shortD int
	}{{"long expires later", 365, 30}, {"same expiry", 60, 60}} {
		in := datedInputs()
		in.Names = []NameInput{calendarPuts(tc.longDTE, tc.shortD)}
		if x := issuerOf(t, in, pol, "AAA"); x.WorstCaseLossBase != 0 {
			t.Fatalf("%s: worst case %v, want 0 (the put spread nets to a credit at every price)", tc.name, x.WorstCaseLossBase)
		}
	}
}

// The married put's credit on stock does not depend on any expiry but its
// own: a short put that outlives it is counted in full beside it.
func TestALongPutStillOffsetsStockBesideALaterShortPut(t *testing.T) {
	pol := DefaultRulebookPolicy()
	in := datedInputs()
	in.Names = []NameInput{withLegs(stockLine("AAA", 500, 100), optLeg("AAA", "P", 100, 5, 3, 30, 100), optLeg("AAA", "P", 80, -5, 4, 365, 100))}
	x := issuerOf(t, in, pol, "AAA")
	// At zero: stock −50,000, covered by the bought puts' 48,500; the sold
	// 80 puts lose 40,000 less the 2,000 taken in.
	if x.WorstCaseLossBase != 39500 {
		t.Fatalf("stock, a 30-day put and a 365-day short put: worst case %v, want 39500", x.WorstCaseLossBase)
	}
	// With more bought puts than the stock needs, the surplus does not reach
	// the later short put.
	in.Names = []NameInput{withLegs(stockLine("AAA", 500, 100), optLeg("AAA", "P", 100, 10, 3, 30, 100), optLeg("AAA", "P", 80, -5, 4, 365, 100))}
	x = issuerOf(t, in, pol, "AAA")
	if x.WorstCaseLossBase != 38000 {
		t.Fatalf("surplus 30-day puts beside a 365-day short put: worst case %v, want 38000 (the short put alone)", x.WorstCaseLossBase)
	}
}

// Upside: a bought call that expires first leaves the later sold call
// uncovered as the price rises.
func TestALongCallDoesNotCapAShortCallThatExpiresLater(t *testing.T) {
	pol := DefaultRulebookPolicy()
	in := datedInputs()
	in.Names = []NameInput{optionsOnly("AAA", optLeg("AAA", "C", 110, 5, 2, 30, 100), optLeg("AAA", "C", 100, -5, 9, 365, 100))}
	if x := issuerOf(t, in, pol, "AAA"); !x.Unbounded {
		t.Fatalf("a 365-day short call under a 30-day long call reads as capped: %+v", x)
	}
	in.Names = []NameInput{optionsOnly("AAA", optLeg("AAA", "C", 110, 5, 2, 365, 100), optLeg("AAA", "C", 100, -5, 9, 30, 100))}
	if x := issuerOf(t, in, pol, "AAA"); x.Unbounded {
		t.Fatalf("a 30-day short call under a 365-day long call reads as unbounded: %+v", x)
	}
}

// The trim is planned on the same arithmetic: applied to the book, it brings
// rule 1's own figure to the watch band, and LossAfter prices a smaller
// order the same way.
func TestIssuerTrimOnACalendarReachesTheWatchBand(t *testing.T) {
	pol := DefaultRulebookPolicy()
	in := datedInputs()
	in.Names = []NameInput{calendarPuts(30, 365)}
	plan, ok := PlanIssuerTrim(in, pol, "AAA")
	if !ok || plan.Stock || plan.Held != -10 || !plan.Reachable || plan.LossBeforeBase != 92000 {
		t.Fatalf("calendar plan = %+v, want sold puts bought back from a loss of 92000", plan)
	}
	after := func(buyBack float64) float64 {
		book := datedInputs()
		long, short := optLeg("AAA", "P", 100, 10, 3, 30, 100), optLeg("AAA", "P", 100, -10+buyBack, 8, 365, 100)
		book.Names = []NameInput{optionsOnly("AAA", long, short)}
		return issuerOf(t, book, pol, "AAA").WorstCaseLossBase
	}
	got := after(plan.Quantity)
	if got > plan.TargetBase+1e-6 || math.Abs(got-plan.LossAfterBase) > 1e-6 {
		t.Fatalf("after buying back %v: rule 1 reads %v, the plan said %v against a target of %v", plan.Quantity, got, plan.LossAfterBase, plan.TargetBase)
	}
	if plan.Quantity > 1 && after(plan.Quantity-1) <= plan.TargetBase {
		t.Fatalf("buying back %v was planned where %v already meets the target", plan.Quantity, plan.Quantity-1)
	}
	if got, want := plan.LossAfter(3), after(3); math.Abs(got-want) > 1e-6 {
		t.Fatalf("LossAfter(3) = %v, rule 1 on that book reads %v", got, want)
	}
}

// netByExpiry's closed form against the allocation it stands for, carried
// out one payment at a time on random amounts: shorts latest first take what
// the longs that outlive them hold, the longs' remainder pays free losses,
// free gains pay whatever is left.
func TestNetByExpiryMatchesAStepwiseAllocation(t *testing.T) {
	expiries := []string{"", "20260801", "20260901", "20270101"}
	seed := uint64(7)
	next := func(n int) int {
		seed = seed*6364136223846793005 + 1442695040888963407
		return int(seed>>33) % n
	}
	for range 5000 {
		var shorts, longs []expiryAmount
		for range next(4) {
			shorts = append(shorts, expiryAmount{float64(next(50)), expiries[next(len(expiries))]})
		}
		for range next(4) {
			longs = append(longs, expiryAmount{float64(next(50)), expiries[next(len(expiries))]})
		}
		freeGain, freeLoss := float64(next(40)), float64(next(40))

		left := make([]float64, len(longs))
		for i, g := range longs {
			left[i] = g.amount
		}
		unpaid := 0.0
		for _, when := range []string{"", "20270101", "20260901", "20260801"} { // unknown first, then latest first
			for _, short := range shorts {
				if short.expiry != when {
					continue
				}
				need := short.amount
				for i, g := range longs {
					if LongOptionOffsets(g.expiry, short.expiry) {
						take := math.Min(need, left[i])
						left[i] -= take
						need -= take
					}
				}
				unpaid += need
			}
		}
		spare := 0.0
		for _, v := range left {
			spare += v
		}
		want := math.Max(0, unpaid+math.Max(0, freeLoss-spare)-freeGain)
		if got := netByExpiry(freeGain, freeLoss, shorts, longs); math.Abs(got-want) > 1e-9 {
			t.Fatalf("shorts %v longs %v free +%v −%v: netByExpiry %v, paid out step by step %v", shorts, longs, freeGain, freeLoss, got, want)
		}
	}
}

// The trim on random calendars against every whole size tried in turn.
func TestIssuerTrimByExpiryMatchesEverySizeTried(t *testing.T) {
	pol := DefaultRulebookPolicy()
	seed := uint64(11)
	next := func(n int) int {
		seed = seed*6364136223846793005 + 1442695040888963407
		return int(seed>>33) % n
	}
	dtes := []int{30, 90, 365}
	planned := 0
	for range 400 {
		legs := []LegInput{}
		for range 1 + next(3) {
			right := []string{"P", "C"}[next(2)]
			legs = append(legs, optLeg("AAA", right, float64(80+10*next(5)), float64(1+next(12)), float64(1+next(9)), dtes[next(3)], 100))
			legs = append(legs, optLeg("AAA", right, float64(80+10*next(5)), -float64(1+next(12)), float64(1+next(9)), dtes[next(3)], 100))
		}
		in := datedInputs()
		in.Names = []NameInput{withLegs(stockLine("AAA", float64(100*next(4)), 100), legs...)}
		c := newRuleContext(in, pol)
		e, _ := c.issuerFor("AAA")
		plan, ok := PlanIssuerTrim(in, pol, "AAA")
		if !ok || !e.byExpiry {
			continue
		}
		planned++
		unit := math.Abs(plan.Held)
		best, bestLoss, largestMeeting := 0.0, math.Inf(1), -1.0
		for n := 0.0; n <= unit; n++ {
			l := plan.LossAfter(unit - n)
			if l < bestLoss-1e-9 || (math.Abs(l-bestLoss) <= 1e-9 && n > best) {
				best, bestLoss = n, l
			}
			if l <= plan.TargetBase+1e-9 {
				largestMeeting = n
			}
		}
		kept := unit - plan.Quantity
		switch {
		case largestMeeting >= 0 && (!plan.Reachable || kept != largestMeeting):
			t.Fatalf("legs %+v: plan keeps %v (reachable %t), the largest size meeting the target is %v", legs, kept, plan.Reachable, largestMeeting)
		case largestMeeting < 0 && (plan.Reachable || math.Abs(plan.LossAfterBase-bestLoss) > 1e-6):
			t.Fatalf("legs %+v: plan keeps %v at a loss of %v (reachable %t), the smallest loss is %v at %v", legs, kept, plan.LossAfterBase, plan.Reachable, bestLoss, best)
		}
	}
	if planned < 20 {
		t.Fatalf("only %d random calendars reached a trim; the comparison proves little", planned)
	}
}

// The worst case is read on a grid of prices. Under the expiry rule the grid
// also holds each option's break-even, and no price between two grid points
// loses more than the worse of them: checked on random calendars against a
// fine sweep from zero to three times the price.
func TestExpiryRuleWorstCaseSitsOnTheGrid(t *testing.T) {
	pol := DefaultRulebookPolicy()
	seed := uint64(23)
	next := func(n int) int {
		seed = seed*6364136223846793005 + 1442695040888963407
		return int(seed>>33) % n
	}
	dtes := []int{30, 90, 365}
	checked := 0
	for range 300 {
		legs := []LegInput{}
		for range 1 + next(3) {
			right := []string{"P", "C"}[next(2)]
			legs = append(legs, optLeg("AAA", right, float64(80+10*next(5)), float64(1+next(12)), float64(1+next(9)), dtes[next(3)], 100))
			legs = append(legs, optLeg("AAA", right, float64(80+10*next(5)), -float64(1+next(12)), float64(1+next(9)), dtes[next(3)], 100))
		}
		in := datedInputs()
		in.Names = []NameInput{withLegs(stockLine("AAA", float64(100*(next(7)-3)), 100), legs...)}
		e, _ := newRuleContext(in, pol).issuerFor("AAA")
		if !e.byExpiry || !e.measured {
			continue
		}
		checked++
		grid := e.grid(pol.TakeoverGapPct)
		top := grid[len(grid)-1]
		onGrid := 0.0
		for _, m := range grid {
			onGrid = math.Max(onGrid, -e.pnlAt(m))
		}
		for m := 0.0; m <= top; m += 0.0005 {
			if l := -e.pnlAt(m); l > onGrid+1e-6 {
				t.Fatalf("legs %+v: at %.4f the loss is %v, the grid's worst is %v (grid %v)", legs, m, l, onGrid, grid)
			}
		}
	}
	if checked < 50 {
		t.Fatalf("only %d random calendars checked", checked)
	}
}

// The stock-add sizing reads the same netting. Four sold puts that outlive
// four bought puts hold the issuer over rule 1's watch level by themselves,
// so no share is added and the refusal names rule 1; with bought puts that
// last as long, the spread nets to a credit and shares are added.
func TestStockAddIsSizedOnTheExpiryRule(t *testing.T) {
	in := stockAddFixture()
	in.Policy.MaxUnderlyingStockPctNLV = new(60.)
	in.Rulebook.SingleNameWatchPct, in.Rulebook.SingleNameActPct = 30, 40
	in.FreeCash, in.OrderCapBase = 50000, 50000
	legs := func(longDTE int) []LegInput {
		return []LegInput{optLeg("SYNA", "P", 100, 4, 3, longDTE, 100), optLeg("SYNA", "P", 100, -4, 8, 365, 100)}
	}
	rule1 := func(longDTE, shares int) float64 {
		book := datedInputs()
		book.Names = []NameInput{withLegs(stockLine("SYNA", float64(shares), 100), legs(longDTE)...)}
		if shares == 0 {
			book.Names = []NameInput{optionsOnly("SYNA", legs(longDTE)...)}
		}
		return issuerOf(t, book, in.Rulebook, "SYNA").WorstCaseLossPct
	}

	in.Rules.Earnings = datedInputs().Earnings
	in.Rules.Names = []NameInput{{Symbol: "SYNA", ExposureBaseComplete: true, Legs: legs(365)}}
	covered := SizeStockAdd(in)
	if covered.Quantity == 0 {
		t.Fatalf("no add beside a spread that nets to a credit: %+v", covered.Blockers)
	}
	if at := rule1(365, covered.Quantity); at >= 30 {
		t.Fatalf("beside the covered spread %d shares leave rule 1 at %v%%, at or over its watch level", covered.Quantity, at)
	}

	in.Rules.Names = []NameInput{{Symbol: "SYNA", ExposureBaseComplete: true, Legs: legs(30)}}
	calendar := SizeStockAdd(in)
	if calendar.Quantity != 0 || len(calendar.Blockers) == 0 || !strings.Contains(calendar.Blockers[0].Message, "36.8% of NLV") {
		t.Fatalf("beside sold puts that stand alone at %v%% of NLV the add is sized %d shares (blockers %+v); want none", rule1(30, 0), calendar.Quantity, calendar.Blockers)
	}
	if got := rule1(30, 0); got != 36.8 {
		t.Fatalf("the calendar alone reads %v%% on rule 1, want 36.8", got)
	}
}
