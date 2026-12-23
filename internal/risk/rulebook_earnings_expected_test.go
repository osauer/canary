// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func expectedInput(sessionsUntilOpen int) EarningsInput {
	return EarningsInput{Source: "fetched", Reason: "transport_failure", Expected: &ExpectedEarnings{
		Around: etDate(2026, 7, 28), From: etDate(2026, 7, 14), To: etDate(2026, 8, 11), SessionsUntilOpen: new(sessionsUntilOpen),
	}}
}

// Without a published date an expected window puts each earnings rule at
// watch, says when, and says that the date is not announced.
func TestExpectedEarningsWindowWarns(t *testing.T) {
	pol := DefaultRulebookPolicy()
	in := concInputs()
	otm := optLeg("AAA", "C", 200, 5, 2, 20, 100)
	otm.Expiry = etDate(2026, 7, 24)
	short := optLeg("AAA", "C", 220, -1, 2, 20, 100)
	short.Expiry = etDate(2026, 7, 24)
	in.Names = []NameInput{withLegs(stockLine("AAA", 1000, 100), otm, short)}
	in.Earnings["AAA"] = expectedInput(0)
	ev := EvaluateRulebook(in, pol)
	for _, id := range []string{RuleCatalystCoverage, RuleOverwriteEarnings, RuleEarningsSizeFreeze, RuleEarningsPremiumFreeze} {
		row := rowByID(t, ev, id)
		if row.Status != RuleStatusWatch || len(row.Offenders) == 0 || !strings.Contains(row.Evidence, "expected but not published") ||
			!strings.Contains(row.Offenders[0].Note, "expected around Jul 28, between Jul 14 and Aug 11, from past reports; not announced") {
			t.Errorf("%s with the window open = %+v, want watch naming the window", id, row)
		}
	}

	// Rules 8 and 20 wait until the window is within the freeze sessions; an
	// option gone before the window opens is not rule 7's.
	early := short
	early.Expiry = etDate(2026, 7, 10)
	in.Names = []NameInput{withLegs(stockLine("AAA", 1000, 100), otm, early)}
	in.Earnings["AAA"] = expectedInput(pol.EarningsFreezeSessions + 1)
	ev = EvaluateRulebook(in, pol)
	for _, id := range []string{RuleOverwriteEarnings, RuleEarningsSizeFreeze, RuleEarningsPremiumFreeze} {
		if row := rowByID(t, ev, id); row.Status != RuleStatusUnknown || !strings.Contains(row.Offenders[0].Note, "expected around Jul 28") {
			t.Errorf("%s before the window = %+v, want unknown naming the window", id, row)
		}
	}
}

// Property: an expected window only ever turns an earnings rule from unknown
// to watch. It passes nothing, acts on nothing, and changes no other rule;
// above all it credits no hedge.
func TestExpectedEarningsWindowOnlyRaisesUnknownToWatch(t *testing.T) {
	rng := rand.New(rand.NewPCG(20261223, 149))
	earningsRules := []string{RuleCatalystCoverage, RuleOverwriteEarnings, RuleEarningsSizeFreeze, RuleEarningsPremiumFreeze}
	raised := 0
	for iter := range 3000 {
		pol := DefaultRulebookPolicy()
		in := concInputs()
		without := map[string]EarningsInput{}
		with := map[string]EarningsInput{}
		in.Names = nil
		for i := range 1 + rng.IntN(3) {
			sym := fmt.Sprintf("N%d", i)
			n := stockLine(sym, float64(10+rng.IntN(1500)), 50)
			for range rng.IntN(4) {
				leg := optLeg(sym, []string{"C", "P"}[rng.IntN(2)], float64(30+rng.IntN(60)), float64(rng.IntN(9)-4), float64(1+rng.IntN(5)), 5+rng.IntN(90), 50)
				if leg.Quantity != 0 {
					n.Legs = append(n.Legs, leg)
				}
			}
			in.Names = append(in.Names, n)
			e := EarningsInput{Source: "fetched", Reason: "transport_failure"}
			switch rng.IntN(3) {
			case 0: // a kept date gone stale
				e = EarningsInput{Known: true, Stale: true, Date: etDate(2026, 7, 9), SessionsUntil: new(2), Source: "fetched", Reason: "retained_last_good"}
			case 1: // a fresh date; the window must not be read beside it
				e = EarningsInput{Known: true, Date: etDate(2026, 7, 9), SessionsUntil: new(rng.IntN(9)), Source: "fetched"}
			}
			without[sym] = e
			from := etDate(2026, 7, 1).AddDate(0, 0, rng.IntN(40))
			e.Expected = &ExpectedEarnings{Around: from.AddDate(0, 0, 14), From: from, To: from.AddDate(0, 0, 28),
				SessionsUntilOpen: new(rng.IntN(8)), Overdue: rng.IntN(5) == 0, Irregular: rng.IntN(2) == 0}
			with[sym] = e
		}
		in.Earnings = without
		before := EvaluateRulebook(in, pol)
		in.Earnings = with
		after := EvaluateRulebook(in, pol)
		for i, row := range after.Rows {
			was := before.Rows[i]
			if !slices.Contains(earningsRules, row.ID) {
				if !reflect.DeepEqual(was, row) {
					t.Fatalf("iter %d: rule %s changed with an estimate:\n%+v\n%+v", iter, row.ID, was, row)
				}
				continue
			}
			if row.Status != was.Status {
				if was.Status != RuleStatusUnknown || row.Status != RuleStatusWatch {
					t.Fatalf("iter %d: rule %s went from %s to %s on an estimate", iter, row.ID, was.Status, row.Status)
				}
				raised++
			}
		}
	}
	if raised == 0 {
		t.Fatal("no scenario raised a rule, so nothing was tested")
	}
}
