// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regime

import (
	"testing"

	"github.com/osauer/canary/v4/internal/rpc"
)

// The HYG proxy is a co-sign: alone, its red reads yellow in the cluster
// count whatever the cash row beside it shows short of red. A cash red is a
// witness red and keeps the cluster red.
func TestCreditProxyRedCountsOnlyBesideAWitness(t *testing.T) {
	credit := func(shape func(cs *rpc.RegimeCreditSpreads)) string {
		r := calmRegime()
		red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
		shape(&r.CreditSpreads)
		return BuildClusterBands(r).Confirmed[rpc.RegimeClusterCredit]
	}
	for name, shape := range map[string]func(cs *rpc.RegimeCreditSpreads){
		"a fresh green cash read": func(*rpc.RegimeCreditSpreads) {},
		"no cash read":            func(cs *rpc.RegimeCreditSpreads) { *cs = rpc.RegimeCreditSpreads{} },
		"a stale cash read": func(cs *rpc.RegimeCreditSpreads) {
			cs.Status, cs.Freshness = rpc.RegimeStatusStale, &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessStale}
		},
		"cash widening 0.6 points": func(cs *rpc.RegimeCreditSpreads) { cs.Band, cs.HY20DChange = "yellow", new(0.6) },
	} {
		if got := credit(shape); got != "yellow" {
			t.Errorf("proxy red beside %s: credit cluster = %q, want yellow", name, got)
		}
	}
	if got := credit(func(cs *rpc.RegimeCreditSpreads) { red(&cs.RegimeIndicatorMeta, true) }); got != "red" {
		t.Errorf("a red cash read is a witness: credit cluster = %q, want red", got)
	}
}

// Co-signs do not corroborate each other. The HYG proxy, 2.6% below its
// 50DMA for 21 sessions, and a 19-session breadth red once read confirmed
// stress together with VIX at 15.5 and HY OAS at 3.10%. Both count
// once a witness stands.
func TestCoSignRedsCountOnlyBesideAWitness(t *testing.T) {
	r := calmRegime()
	red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
	red(&r.Breadth.RegimeIndicatorMeta, true)
	cb := BuildClusterBands(r)
	if cb.Confirmed[rpc.RegimeClusterCredit] != "yellow" || cb.Confirmed[rpc.RegimeClusterBreadth] != "yellow" || cb.EligibleRedCount() != 0 {
		t.Fatalf("credit %q, breadth %q, %d eligible reds; want two yellows and none", cb.Confirmed[rpc.RegimeClusterCredit], cb.Confirmed[rpc.RegimeClusterBreadth], cb.EligibleRedCount())
	}
	if stage := regimeVote(r).Stage; stage != rpc.LifecycleQuiet {
		t.Fatalf("two co-sign reds read %q, want quiet", stage)
	}

	red(&r.VIXTermStructure.RegimeIndicatorMeta, true)
	if got := BuildClusterBands(r).EligibleRedCount(); got != 3 {
		t.Fatalf("eligible reds = %d, want 3 once the term inversion stands", got)
	}
}

// A witness red that is not eligible does not stand, and a co-sign cannot
// rescue it: the co-sign would then be confirming the very witness it leans
// on. An eligible witness red stands with no further condition.
func TestWitnessRedThatMayNotConfirmIsNotRescuedByACoSign(t *testing.T) {
	r := calmRegime()
	red(&r.VolOfVol.RegimeIndicatorMeta, false)
	red(&r.Breadth.RegimeIndicatorMeta, true)
	cb := BuildClusterBands(r)
	if cb.Confirmed[rpc.RegimeClusterEquityVol] != "red" || cb.Confirmed[rpc.RegimeClusterBreadth] != "yellow" || cb.EligibleRedCount() != 0 {
		t.Fatalf("vol %q, breadth %q, %d eligible reds; want a red that does not confirm, a yellow, and none",
			cb.Confirmed[rpc.RegimeClusterEquityVol], cb.Confirmed[rpc.RegimeClusterBreadth], cb.EligibleRedCount())
	}

	red(&r.FundingStress.RegimeIndicatorMeta, true)
	if got := BuildClusterBands(r).EligibleRedCount(); got != 2 {
		t.Fatalf("eligible reds = %d, want funding and breadth once funding stands", got)
	}

	red(&r.VolOfVol.RegimeIndicatorMeta, true)
	r.FundingStress.Band, r.FundingStress.Eligibility = "green", nil
	if cb := BuildClusterBands(r); cb.EligibleRedCount() != 2 {
		t.Fatalf("an eligible VVIX red with breadth red: %d eligible reds, want 2", cb.EligibleRedCount())
	}
}
