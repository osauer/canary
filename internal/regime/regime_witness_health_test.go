// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regime

import (
	"slices"
	"testing"

	"github.com/osauer/canary/v4/internal/rpc"
)

func coSignsRed(r *rpc.RegimeSnapshotResult) {
	red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
	red(&r.USDJPY.RegimeIndicatorMeta, true)
	red(&r.GammaZero.RegimeIndicatorMeta, true)
	red(&r.Breadth.RegimeIndicatorMeta, true)
}

// regimeWitnessUnavailable is the opener of a warning that a dark stress
// witness raises beside a weak co-sign (rpc.RegimeWarningWitnessUnavailable).
const regimeWitnessUnavailable = "witness_unavailable"

func coSignsYellow(r *rpc.RegimeSnapshotResult) {
	r.HYGSPYDivergence.Band, r.Breadth.Band, r.USDJPY.Band = "yellow", "yellow", "yellow"
}

func termRowLost(r *rpc.RegimeSnapshotResult) {
	// VIX3M without a tick: the row errors and its last band is held green.
	r.VIXTermStructure.Status = rpc.RegimeStatusError
	r.VIXTermStructure.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessOverdue}
	r.VIXTermStructure.Ratio = nil
}

// A dark stress witness beside a weak co-sign reads early_warning, which
// keeps the rule that unknown cash evidence never softens a live warning.
// The headline is
// the Watch headline for a signal that warns without confirming, the tone is
// watch, and the opener names the unavailable witness. A witness on its own
// typed not-due schedule is not dark, a healthy panel with co-signs red stays
// quiet, and a dark witness with every co-sign green changes nothing.
func TestRegimeDarkWitnessBesideAWeakCoSignIsAnEarlyWarning(t *testing.T) {
	const watch = "Watch: one unconfirmed stress signal"
	for _, tc := range []struct {
		name         string
		shape        func(r *rpc.RegimeSnapshotResult)
		stage, label string
		tone         string
		opener       bool
	}{
		{"term row lost, VVIX green; proxy, breadth and yen yellow; SPY -1.4%", func(r *rpc.RegimeSnapshotResult) {
			termRowLost(r)
			coSignsYellow(r)
			r.HYGSPYDivergence.SPYChangePct = new(-1.4)
		}, rpc.LifecycleEarlyWarning, watch, rpc.RegimeToneWatch, true},
		{"term row lost; proxy, breadth and yen red; SPY -1.4%", func(r *rpc.RegimeSnapshotResult) {
			termRowLost(r)
			red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
			red(&r.Breadth.RegimeIndicatorMeta, true)
			red(&r.USDJPY.RegimeIndicatorMeta, true)
			r.HYGSPYDivergence.SPYChangePct = new(-1.4)
		}, rpc.LifecycleEarlyWarning, watch, rpc.RegimeToneWatch, true},
		{"cash credit unavailable; proxy red", func(r *rpc.RegimeSnapshotResult) {
			red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
			r.CreditSpreads = rpc.RegimeCreditSpreads{Status: rpc.RegimeStatusUnavailable}
		}, rpc.LifecycleEarlyWarning, watch, rpc.RegimeToneWatch, true},
		{"funding overdue; breadth yellow", func(r *rpc.RegimeSnapshotResult) {
			r.Breadth.Band = "yellow"
			r.FundingStress.Status = rpc.RegimeStatusStale
			r.FundingStress.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessOverdue}
		}, rpc.LifecycleEarlyWarning, watch, rpc.RegimeToneWatch, true},
		{"VVIX unavailable; proxy red on a strong rebound", func(r *rpc.RegimeSnapshotResult) {
			red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
			r.VolOfVol = rpc.RegimeVolOfVol{Status: rpc.RegimeStatusUnavailable}
			r.HYGSPYDivergence.SPYChangePct, r.VIXTermStructure.VIXChangePct = new(1.6), new(-11.0)
		}, rpc.LifecycleEarlyWarning, watch, rpc.RegimeToneWatch, true},
		{"control: every witness current and green, four co-signs red", coSignsRed, rpc.LifecycleQuiet, "Normal regime", rpc.RegimeToneNormal, false},
		{"control: term row lost, every co-sign green", termRowLost, rpc.LifecycleQuiet, "Normal regime", rpc.RegimeToneDataQuality, false},
		{"control: term row on its typed not-due schedule after the close; proxy red", func(r *rpc.RegimeSnapshotResult) {
			red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
			r.VIXTermStructure.Status = rpc.RegimeStatusStale
			r.VIXTermStructure.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue}
			r.VolOfVol.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue}
		}, rpc.LifecycleQuiet, "Normal regime", rpc.RegimeToneNormal, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := calmRegime()
			tc.shape(r)
			posture := regimePosture(r)
			if posture.Stage != tc.stage || posture.Label != tc.label || posture.Tone != tc.tone {
				t.Fatalf("stage %s, headline %q, tone %s (readiness %s); want %s, %q, %s",
					posture.Stage, posture.Label, posture.Tone, posture.Readiness, tc.stage, tc.label, tc.tone)
			}
			if got := slices.Contains(WarningOpeners(r), regimeWitnessUnavailable); got != tc.opener {
				t.Fatalf("openers %v; want %s listed: %v", WarningOpeners(r), regimeWitnessUnavailable, tc.opener)
			}
		})
	}
}

// Two defective clusters still blank the read: the existing floor of the
// required-input gate (RegimeCurrencyBlankFloor) decides, and the headline
// says data incomplete. The rulebook's stage latch then holds.
func TestRegimeTwoDarkClustersStillBlankTheRead(t *testing.T) {
	r := calmRegime()
	termRowLost(r)
	r.CreditSpreads = rpc.RegimeCreditSpreads{Status: rpc.RegimeStatusUnavailable}
	red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
	if posture := regimePosture(r); posture.Stage != rpc.LifecycleDataQuality || posture.Label != "Market state undefined — data incomplete" {
		t.Fatalf("stage %s, headline %q; want data_quality under the data-incomplete headline", posture.Stage, posture.Label)
	}
}

// A witness row that was eligible in its window keeps standing through its
// own not-due window: a confirmed stress resting on a term inversion does not
// drop at the close and come back at the open. Overdue, stale or failed
// evidence still drops it.
func TestRegimeWitnessStaysEligibleThroughItsNotDueWindow(t *testing.T) {
	eligible := func(indicator, class string, latched bool) bool {
		got := rpc.EvaluateRegimeEligibility(rpc.RegimeEligibilityInput{
			Indicator: indicator, Band: "red", Depth: new(1.06), StreakSessions: 2,
			Fresh: false, FreshnessClass: class, Latched: latched,
		})
		return got != nil && got.Eligible
	}
	if !eligible(rpc.RegimeIndicatorVIXTerm, rpc.RegimeFreshnessNotDue, true) {
		t.Error("a latched term inversion on its not-due schedule lost its eligibility")
	}
	if eligible(rpc.RegimeIndicatorVIXTerm, rpc.RegimeFreshnessNotDue, false) {
		t.Error("a term inversion that was never eligible became eligible off its window")
	}
	for _, class := range []string{rpc.RegimeFreshnessOverdue, rpc.RegimeFreshnessStale, rpc.RegimeFreshnessPending} {
		if eligible(rpc.RegimeIndicatorVIXTerm, class, true) {
			t.Errorf("a latched term inversion stayed eligible while %s", class)
		}
	}
	// A co-sign keeps its latch the same way: gamma before
	// the day's first compute is not due, and that gap must not drop a
	// confirmed stress. Whether it confirms still depends on a standing
	// witness beside it.
	if !eligible(rpc.RegimeIndicatorGammaZero, rpc.RegimeFreshnessNotDue, true) {
		t.Error("a latched gamma red on its not-due schedule lost its eligibility")
	}
	if eligible(rpc.RegimeIndicatorGammaZero, rpc.RegimeFreshnessNotDue, false) || eligible(rpc.RegimeIndicatorGammaZero, rpc.RegimeFreshnessOverdue, true) || eligible(rpc.RegimeIndicatorGammaZero, rpc.RegimeFreshnessPending, true) {
		t.Error("a gamma red that was never eligible, or is overdue or pending, became eligible")
	}
}

// An eligible witness red stands. The session's SPY and VIX moves do not
// decide whether it does: one tick must not turn every co-sign beside a held
// VVIX red from context into confirmation and back.
func TestRegimeEligibleWitnessStandsWhateverTheTape(t *testing.T) {
	stage := func(spy float64) (string, int) {
		r := calmRegime()
		red(&r.VolOfVol.RegimeIndicatorMeta, true)
		r.VolOfVol.Last = new(116.0)
		red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
		red(&r.Breadth.RegimeIndicatorMeta, true)
		red(&r.USDJPY.RegimeIndicatorMeta, true)
		r.HYGSPYDivergence.SPYChangePct = new(spy)
		return regimeVote(r).Stage, BuildClusterBands(r).EligibleRedCount()
	}
	for _, spy := range []float64{0, -0.99, -1.0} {
		if got, reds := stage(spy); got != rpc.LifecycleConfirmedStress || reds != 4 {
			t.Errorf("held VVIX red, eligible, with three eligible co-signs and SPY %+.2f%%: stage %s with %d eligible reds; want confirmed_stress with 4", spy, got, reds)
		}
	}
}

// The widening opener is the cash row's: it opens while that row is current,
// whatever the proxy row beside it in the cluster can or cannot serve.
func TestRegimeCashWideningIsJudgedByTheCashRow(t *testing.T) {
	r := calmRegime()
	r.CreditSpreads.Band, r.CreditSpreads.HY20DChange = "yellow", new(0.7)
	r.HYGSPYDivergence.RegimeIndicatorMeta = rpc.RegimeIndicatorMeta{}
	r.HYGSPYDivergence.Status = rpc.RegimeStatusUnavailable
	if got := regimeVote(r); got.Stage != rpc.LifecycleEarlyWarning {
		t.Fatalf("cash widening with the proxy row unavailable: stage %s (readiness %s), want early_warning", got.Stage, got.Readiness)
	}
}

// When the tape confirms stress and every red is a co-sign, the read says
// what confirmed it: the tape. The co-signs stay context and the severity is
// the tape arm's own.
func TestRegimeTapeConfirmationNamesTheTape(t *testing.T) {
	r := calmRegime()
	coSignsRed(r)
	r.HYGSPYDivergence.SPYChangePct = new(-4.5)
	got := regimeVote(r)
	if got.Stage != rpc.LifecycleConfirmedStress || got.Severity != "act" || !slices.Equal(got.ConfirmedBy, []string{"tape"}) || len(got.Suppressed) != 4 {
		t.Fatalf("stage %s, severity %s, confirmed_by %v, suppressed %v; want confirmed_stress at act, confirmed by the tape, four co-signs suppressed",
			got.Stage, got.Severity, got.ConfirmedBy, got.Suppressed)
	}

	// A witness that confirms is still named by its cluster.
	r = calmRegime()
	red(&r.VIXTermStructure.RegimeIndicatorMeta, true)
	red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
	if got := regimeVote(r); !slices.Equal(got.ConfirmedBy, []string{"vol", "credit"}) {
		t.Fatalf("confirmed_by %v, want the clusters that confirm", got.ConfirmedBy)
	}
}

// A confirmed stress rests on co-signs only beside a witness that stands on
// evidence that is current or on its valid schedule. After the close the
// term inversion stands latched on its not-due schedule, which is scheduled
// evidence: with VVIX unavailable beside it the stress holds, at watch while
// the vol cluster is impaired. With the term row overdue instead it does not
// hold, and a stress stage is never moved below the confirmed bucket: the
// read is data incomplete and the rulebook's latch holds.
func TestRegimeConfirmedStressDoesNotRestOnCoSignsWhenItsWitnessIsBroken(t *testing.T) {
	r := calmRegime()
	red(&r.VIXTermStructure.RegimeIndicatorMeta, true)
	r.VIXTermStructure.Eligibility.Latched = true
	r.VIXTermStructure.Status = rpc.RegimeStatusStale
	r.VIXTermStructure.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue}
	r.VolOfVol = rpc.RegimeVolOfVol{Status: rpc.RegimeStatusUnavailable}
	red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
	red(&r.Breadth.RegimeIndicatorMeta, true)
	if got := regimeVote(r); got.Stage != rpc.LifecycleConfirmedStress || got.Severity != "watch" {
		t.Fatalf("stage %s at %s (readiness %s, governors %+v), want confirmed_stress at watch", got.Stage, got.Severity, got.Readiness, got.Governors)
	}

	r.VIXTermStructure.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessOverdue}
	if got := regimeVote(r); got.Stage != rpc.LifecycleDataQuality {
		t.Fatalf("with the term row overdue: stage %s, want data_quality", got.Stage)
	}
}

// The dark-witness test reads the row-level parts of the input verdict: a
// witness row that cannot fill a field it needs to band, or a current-typed
// row older than its cluster's age bound, is dark although its class says
// fresh.
func TestRegimeDarkWitnessReadsTheRowsOwnDefects(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(r *rpc.RegimeSnapshotResult)
	}{
		{"term row without VIX3M, band unranked", func(r *rpc.RegimeSnapshotResult) {
			r.VIXTermStructure.Band, r.VIXTermStructure.Ratio = "", nil
			r.VIXTermStructure.FieldsMissing = []string{"vix3m"}
		}},
		{"funding typed fresh, eight days old", func(r *rpc.RegimeSnapshotResult) {
			r.FundingStress.AsOf = &rpc.RegimeAsOfSummary{Time: r.AsOf.AddDate(0, 0, -8)}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := calmRegime()
			tc.shape(r)
			red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
			if got := regimeVote(r); got.Stage != rpc.LifecycleEarlyWarning || !slices.Contains(WarningOpeners(r), regimeWitnessUnavailable) {
				t.Fatalf("stage %s (readiness %s), openers %v; want early_warning opened by the unavailable witness", got.Stage, got.Readiness, WarningOpeners(r))
			}
		})
	}
}

// A witness is judged by its own row. A cluster-mate's outage does not mute a
// current witness red: the cash red stands with the proxy row unavailable,
// and VVIX at 125 stands with the term row in error.
func TestRegimeWitnessIsJudgedByItsOwnRow(t *testing.T) {
	proxyLost := func(r *rpc.RegimeSnapshotResult) {
		r.HYGSPYDivergence = rpc.RegimeHYGSPYDivergence{Status: rpc.RegimeStatusUnavailable}
	}
	cashRed := func(r *rpc.RegimeSnapshotResult) {
		red(&r.CreditSpreads.RegimeIndicatorMeta, true)
		r.CreditSpreads.HYOAS = new(5.8)
	}
	for _, tc := range []struct {
		name   string
		shape  func(r *rpc.RegimeSnapshotResult)
		stage  string
		opener string
	}{
		{"cash red, proxy row unavailable", func(r *rpc.RegimeSnapshotResult) {
			cashRed(r)
			proxyLost(r)
		}, rpc.LifecycleEarlyWarning, rpc.RegimeWarningEligibleRed},
		{"term row in error, VVIX 125", func(r *rpc.RegimeSnapshotResult) {
			termRowLost(r)
			red(&r.VolOfVol.RegimeIndicatorMeta, true)
			r.VolOfVol.Last = new(125.0)
		}, rpc.LifecycleEarlyWarning, rpc.RegimeWarningEligibleRed},
		{"term row in error, VVIX 125, proxy and breadth red", func(r *rpc.RegimeSnapshotResult) {
			termRowLost(r)
			red(&r.VolOfVol.RegimeIndicatorMeta, true)
			r.VolOfVol.Last = new(125.0)
			red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
			red(&r.Breadth.RegimeIndicatorMeta, true)
		}, rpc.LifecycleConfirmedStress, rpc.RegimeWarningEligibleRed},
		{"cash red and funding red, proxy row unavailable", func(r *rpc.RegimeSnapshotResult) {
			cashRed(r)
			red(&r.FundingStress.RegimeIndicatorMeta, true)
			proxyLost(r)
		}, rpc.LifecycleConfirmedStress, rpc.RegimeWarningEligibleRed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := calmRegime()
			tc.shape(r)
			got := regimeVote(r)
			if got.Stage != tc.stage || !slices.Contains(WarningOpeners(r), tc.opener) {
				t.Fatalf("stage %s (readiness %s, confirmed_by %v), openers %v; want %s opened by %s",
					got.Stage, got.Readiness, got.ConfirmedBy, WarningOpeners(r), tc.stage, tc.opener)
			}
		})
	}
}

// Panic is a fall on a current tape. With SPY down 4.5% on a prior session's
// print, three eligible reds are confirmed stress, confirmed by those
// clusters at the act grade; on a print dated today they are panic.
func TestRegimePanicNeedsACurrentTape(t *testing.T) {
	shape := func(current bool) *rpc.RegimeSnapshotResult {
		r := calmRegime()
		red(&r.VIXTermStructure.RegimeIndicatorMeta, true)
		red(&r.FundingStress.RegimeIndicatorMeta, true)
		red(&r.Breadth.RegimeIndicatorMeta, true)
		r.HYGSPYDivergence.SPYChangePct = new(-4.5)
		// The proxy row the SPY print rides on is stale, an input defect, so
		// the stage must survive on current evidence. The print itself is
		// judged by its own currency.
		r.HYGSPYDivergence.Status = rpc.RegimeStatusStale
		r.HYGSPYDivergence.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessStale}
		if !current {
			r.HYGSPYDivergence.SPYQuality.AsOf = r.AsOf.AddDate(0, 0, -1) // a prior session's print
		}
		return r
	}
	got := regimeVote(shape(false))
	if got.Stage != rpc.LifecycleConfirmedStress || got.Severity != "act" || !slices.Equal(got.ConfirmedBy, []string{"vol", "funding", "breadth"}) {
		t.Fatalf("tape not current: stage %s, severity %s, confirmed_by %v; want confirmed_stress at act, confirmed by vol, funding and breadth",
			got.Stage, got.Severity, got.ConfirmedBy)
	}

	if got := regimeVote(shape(true)); got.Stage != rpc.LifecyclePanic {
		t.Fatalf("tape current: stage %s, want panic", got.Stage)
	}
}
