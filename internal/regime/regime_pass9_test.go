// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regime

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// threeWitnessesRed is VVIX 130, funding at 75 bp and HY OAS at 5.5, each an
// eligible red on its real, still pending_backtest threshold set, with SPY
// flat and no term inversion.
func threeWitnessesRed(r *rpc.RegimeSnapshotResult) {
	for _, row := range []struct {
		meta      *rpc.RegimeIndicatorMeta
		indicator string
	}{
		{&r.VolOfVol.RegimeIndicatorMeta, rpc.RegimeIndicatorVolOfVol},
		{&r.FundingStress.RegimeIndicatorMeta, rpc.RegimeIndicatorFunding},
		{&r.CreditSpreads.RegimeIndicatorMeta, rpc.RegimeIndicatorCredit},
	} {
		red(row.meta, true)
		row.meta.Thresholds = rpc.RegimeThresholdsFor(row.indicator)
	}
	r.VolOfVol.Last = new(130.0)
	r.FundingStress.SpreadBps = new(75.0)
	r.CreditSpreads.HYOAS = new(5.5)
}

// Three stress witness clusters eligible red and standing read confirmed
// stress at act on a flat market, exempt from the severity governor's watch
// cap, also on their valid schedules after the close. Two witness clusters
// with a co-sign keep today's rules, and a dark witness row does not stand.
func TestRegimeThreeStandingWitnessesReadAct(t *testing.T) {
	scheduled := func(r *rpc.RegimeSnapshotResult) {
		for _, meta := range []*rpc.RegimeIndicatorMeta{&r.VolOfVol.RegimeIndicatorMeta, &r.FundingStress.RegimeIndicatorMeta, &r.CreditSpreads.RegimeIndicatorMeta} {
			meta.Eligibility.Latched = true
			meta.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue}
		}
		r.VIXTermStructure.Status = rpc.RegimeStatusStale
		r.VIXTermStructure.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue}
		r.VIXTermStructure.VIX3MCrossCheck = rpc.VIX3MCrossCheckAgree
		r.VIXTermStructure.VIXQuality = &rpc.Quality{AsOf: r.AsOf, FreshnessClass: rpc.FreshnessFrozen}
	}
	for _, tc := range []struct {
		name     string
		shape    func(r *rpc.RegimeSnapshotResult)
		severity string
	}{
		{"three witnesses current", threeWitnessesRed, "act"},
		{"three witnesses after the close, on their schedules", func(r *rpc.RegimeSnapshotResult) {
			threeWitnessesRed(r)
			scheduled(r)
		}, "act"},
		{"three witnesses on a Saturday, on their schedules", func(r *rpc.RegimeSnapshotResult) {
			threeWitnessesRed(r)
			scheduled(r)
			r.TapeSessionState = rpc.TapeSessionClosedDate
		}, "act"},
		{"two witnesses and a co-sign", func(r *rpc.RegimeSnapshotResult) {
			threeWitnessesRed(r)
			r.CreditSpreads.Band, r.CreditSpreads.Eligibility, r.CreditSpreads.HYOAS = "green", nil, new(3.0)
			red(&r.Breadth.RegimeIndicatorMeta, true)
			r.Breadth.Thresholds = rpc.RegimeThresholdsFor(rpc.RegimeIndicatorBreadth)
		}, "watch"},
		{"one of the three witness rows dark", func(r *rpc.RegimeSnapshotResult) {
			threeWitnessesRed(r)
			r.FundingStress.Status = rpc.RegimeStatusStale
			r.FundingStress.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessOverdue}
		}, "watch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := calmRegime()
			tc.shape(r)
			got := regimeVote(r)
			if got.Stage != rpc.LifecycleConfirmedStress || got.Severity != tc.severity {
				t.Fatalf("stage %s at %s (governors %+v); want confirmed_stress at %s", got.Stage, got.Severity, got.Governors, tc.severity)
			}
		})
	}
}
