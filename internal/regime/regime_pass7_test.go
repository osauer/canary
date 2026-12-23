// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regime

import (
	"slices"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// The blanking floor counts the clusters whose stress witness is dark, not a
// co-sign cluster's outage, while a dark witness warns beside a current weak
// co-sign: one dark witness and an overdue co-sign row are the early
// warning, two dark witnesses are data incomplete.
func TestRegimeBlankFloorCountsDarkWitnessesBesideTheWarning(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape func(r *rpc.RegimeSnapshotResult)
		want  string
	}{
		{"term row lost; proxy yellow; breadth overdue", func(r *rpc.RegimeSnapshotResult) {
			termRowLost(r)
			r.HYGSPYDivergence.Band = "yellow"
			r.Breadth.Status = rpc.RegimeStatusStale
			r.Breadth.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessOverdue}
		}, rpc.LifecycleEarlyWarning},
		{"term row lost; proxy yellow; gamma overdue at yellow", func(r *rpc.RegimeSnapshotResult) {
			termRowLost(r)
			r.HYGSPYDivergence.Band = "yellow"
			r.GammaZero.Band, r.GammaZero.Status = "yellow", rpc.RegimeStatusStale
			r.GammaZero.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessOverdue}
		}, rpc.LifecycleEarlyWarning},
		{"term row and funding lost; proxy yellow", func(r *rpc.RegimeSnapshotResult) {
			termRowLost(r)
			r.FundingStress = rpc.RegimeFundingStress{Status: rpc.RegimeStatusError}
			r.HYGSPYDivergence.Band = "yellow"
		}, rpc.LifecycleDataQuality},
		{"term row lost; only an overdue co-sign is weak", func(r *rpc.RegimeSnapshotResult) {
			termRowLost(r)
			r.GammaZero.Band, r.GammaZero.Status = "yellow", rpc.RegimeStatusStale
			r.GammaZero.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessOverdue}
			r.Breadth.Status = rpc.RegimeStatusStale
			r.Breadth.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessOverdue}
		}, rpc.LifecycleDataQuality},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := calmRegime()
			tc.shape(r)
			if got := regimeVote(r); got.Stage != tc.want {
				t.Fatalf("stage %s (readiness %s), openers %v; want %s", got.Stage, got.Readiness, WarningOpeners(r), tc.want)
			}
			// The opener the stress read words is open exactly when the
			// stage is the warning it names.
			if open := slices.Contains(WarningOpeners(r), regimeWitnessUnavailable); open != (tc.want == rpc.LifecycleEarlyWarning) {
				t.Fatalf("openers %v with stage %s", WarningOpeners(r), tc.want)
			}
		})
	}
}

// A crash day is judged by the SPY print's own currency, not by the row
// beside it, and a stress stage that cannot survive an input defect falls to
// the highest stage its current evidence proves.
func TestRegimeCrashDayIsNotDataIncompleteBecauseANeighbourIsDown(t *testing.T) {
	proxyStale := func(r *rpc.RegimeSnapshotResult) {
		r.HYGSPYDivergence.Status = rpc.RegimeStatusStale
		r.HYGSPYDivergence.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessStale}
	}
	vvix140 := func(r *rpc.RegimeSnapshotResult) {
		red(&r.VolOfVol.RegimeIndicatorMeta, true)
		r.VolOfVol.Last = new(140.0)
	}
	for _, tc := range []struct {
		name  string
		shape func(r *rpc.RegimeSnapshotResult)
		want  []string
	}{
		{"SPY -7.5% current, HYG row stale", proxyStale, []string{rpc.LifecyclePanic}},
		{"SPY -7.5% current, cash row unavailable", func(r *rpc.RegimeSnapshotResult) {
			r.CreditSpreads = rpc.RegimeCreditSpreads{Status: rpc.RegimeStatusUnavailable}
		}, []string{rpc.LifecyclePanic}},
		{"SPY -7.5% current, HYG row stale, VVIX 140", func(r *rpc.RegimeSnapshotResult) {
			proxyStale(r)
			vvix140(r)
		}, []string{rpc.LifecyclePanic}},
		{"SPY print not current, HYG row stale, VVIX 140", func(r *rpc.RegimeSnapshotResult) {
			proxyStale(r)
			vvix140(r)
			r.HYGSPYDivergence.SPYQuality.AsOf = r.AsOf.AddDate(0, 0, -1) // yesterday's print
		}, []string{rpc.LifecycleEarlyWarning, rpc.LifecycleConfirmedStress}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := calmRegime()
			r.HYGSPYDivergence.SPYChangePct = new(-7.5)
			tc.shape(r)
			if got := regimeVote(r); !slices.Contains(tc.want, got.Stage) {
				t.Fatalf("stage %s (severity %s, readiness %s); want one of %v", got.Stage, got.Severity, got.Readiness, tc.want)
			}
		})
	}
}

// Inside a dark-witness read a co-sign red is the named cause: its standing
// says weak with the served sentence, once, and not context.
func TestRegimeCoSignRedBesideADarkWitnessStandsAsWeak(t *testing.T) {
	r := calmRegime()
	termRowLost(r)
	red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
	for _, s := range RowStandings(r) {
		if s.Indicator == rpc.RegimeIndicatorHYGSPY && (s.Red != "weak" || s.Note == "" || s.Note == rpc.RegimeContextNote) {
			t.Fatalf("proxy standing %+v; want weak with its own sentence", s)
		}
	}
	// Outside that state the context sentence stays.
	r = calmRegime()
	red(&r.HYGSPYDivergence.RegimeIndicatorMeta, true)
	for _, s := range RowStandings(r) {
		if s.Indicator == rpc.RegimeIndicatorHYGSPY && (s.Red != rpc.RegimeRedContext || s.Note != rpc.RegimeContextNote) {
			t.Fatalf("proxy standing %+v; want context", s)
		}
	}
}
