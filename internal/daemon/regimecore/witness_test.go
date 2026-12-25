// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/regime"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The regime summary says why the dark-witness warning flashes: the reading
// that is unavailable, and the co-sign beside it as weak, not as context.
func TestRegimeSummaryNamesTheDarkWitnessCause(t *testing.T) {
	r := coSignRedSnapshot()
	r.VIXTermStructure = rpc.RegimeVIXTerm{Status: rpc.RegimeStatusError}
	annotateCurrentRows(r)
	punch := BuildSummary(r).PunchLine
	if !strings.Contains(punch, "ETF credit proxy is weak") ||
		!strings.Contains(punch, "volatility term structure and dealer gamma are unavailable") || strings.Contains(punch, "Context") {
		t.Fatalf("punch line %q; want the unavailable term structure and the weak proxy named", punch)
	}
}

// annotateCurrentRows classifies the rows as a direct test caller does, with
// no policy pass, and stamps each row current, as the policy pass does for a
// row read on its cadence. A row without a currency is overdue.
func annotateCurrentRows(r *rpc.RegimeSnapshotResult) {
	AnnotateMetadata(r, nil)
	for _, meta := range []*rpc.RegimeIndicatorMeta{
		&r.VIXTermStructure.RegimeIndicatorMeta, &r.VolOfVol.RegimeIndicatorMeta,
		&r.HYGSPYDivergence.RegimeIndicatorMeta, &r.CreditSpreads.RegimeIndicatorMeta,
		&r.FundingStress.RegimeIndicatorMeta, &r.USDJPY.RegimeIndicatorMeta,
		&r.GammaZero.RegimeIndicatorMeta, &r.Breadth.RegimeIndicatorMeta,
	} {
		meta.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessFresh}
	}
}

// coSignRedSnapshot is a regime read in which only the HYG proxy is red: HYG
// below its 50-day average with SPY at its high, every other row calm.
func coSignRedSnapshot() *rpc.RegimeSnapshotResult {
	r := &rpc.RegimeSnapshotResult{AsOf: time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC)}
	r.VIXTermStructure = rpc.RegimeVIXTerm{Status: rpc.RegimeStatusOK, Ratio: new(0.85)}
	r.VolOfVol = rpc.RegimeVolOfVol{Status: rpc.RegimeStatusOK, Last: new(85.0)}
	r.HYGSPYDivergence = rpc.RegimeHYGSPYDivergence{
		Status: rpc.RegimeStatusOK, HYGPrice: new(78.0), HYG50DMA: new(80.0), SPYPrice: new(100.0), SPY52WHigh: new(100.0),
		// The band reads the settled closes.
		HYGClose: new(78.0), SPYClose: new(100.0), SPYClose52WHigh: new(100.0),
	}
	r.CreditSpreads = rpc.RegimeCreditSpreads{Status: rpc.RegimeStatusOK, HYOAS: new(3.0)}
	r.FundingStress = rpc.RegimeFundingStress{Status: rpc.RegimeStatusOK, SpreadBps: new(10.0)}
	r.USDJPY = rpc.RegimeUSDJPY{Status: rpc.RegimeStatusOK, WeeklyChange: new(0.0)}
	r.GammaZero = rpc.RegimeGammaZero{Status: rpc.RegimeStatusUnavailable}
	r.Breadth = rpc.RegimeBreadth{Status: rpc.RegimeStatusOK, Envelope: rpc.BreadthSPXResult{State: rpc.BreadthStateReady, PctAbove50DMA: 60}}
	return r
}

// The regime summary follows the vote: a co-sign red with no stress witness
// beside it is named as context, not as stressed and not as a dominant risk.
// Beside a standing witness it counts and is named with it.
func TestRegimeSummaryCallsACoSignRedContext(t *testing.T) {
	r := coSignRedSnapshot()
	annotateCurrentRows(r)
	summary := BuildSummary(r)
	if strings.Contains(summary.PunchLine, "stressed") ||
		!strings.HasSuffix(summary.PunchLine, "Context, not a stress reading on its own: ETF credit proxy.") ||
		len(summary.DominantRisks) != 0 {
		t.Fatalf("punch line %q, dominant risks %v; want the proxy named as context only", summary.PunchLine, summary.DominantRisks)
	}

	r = coSignRedSnapshot()
	r.VIXTermStructure.Ratio = new(1.06)
	annotateCurrentRows(r)
	r.VIXTermStructure.Eligibility = &rpc.RegimeEligibility{Eligible: true}
	r.HYGSPYDivergence.Eligibility = &rpc.RegimeEligibility{Eligible: true}
	summary = BuildSummary(r)
	if !strings.HasPrefix(summary.PunchLine, "volatility term structure and ETF credit proxy are stressed") ||
		strings.Contains(summary.PunchLine, "Context") ||
		!slices.Equal(summary.DominantRisks, []string{"volatility term structure", "ETF credit proxy"}) {
		t.Fatalf("punch line %q, dominant risks %v; want both named as stressed beside the standing witness", summary.PunchLine, summary.DominantRisks)
	}
}

// A widening of cash credit spreads opens a warning from a yellow row. The
// summary names it as widening, not as one more mixed reading.
func TestRegimeSummaryNamesTheCashWidening(t *testing.T) {
	r := coSignRedSnapshot()
	r.CreditSpreads.HYOAS, r.CreditSpreads.HY20DChange = new(3.6), new(0.62)
	annotateCurrentRows(r)
	r.CreditSpreads.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessFresh}
	if openers := regime.WarningOpeners(r); !slices.Contains(openers, rpc.RegimeWarningCashWidening) {
		t.Fatalf("the fixture's cash row does not open a warning: %v", openers)
	}
	summary := BuildSummary(r)
	if !strings.HasPrefix(summary.PunchLine, "cash credit spreads is widening; ") || strings.Contains(summary.PunchLine, "mixed") {
		t.Fatalf("punch line %q; want the cash row named as widening", summary.PunchLine)
	}
}

// The summary words a usable row by its served band and each co-sign by its
// own row: a red held by exit hysteresis reads stressed, not constructive,
// and the proxy red beside a cash red that may not confirm is context.
func TestRegimeSummaryReadsServedBandsRowByRow(t *testing.T) {
	r := coSignRedSnapshot()
	r.HYGSPYDivergence.HYGClose = new(81.0) // closed back above its average: calm
	r.VolOfVol.Last = new(116.0)
	annotateCurrentRows(r)
	r.VolOfVol.Band = "red" // held by exit hysteresis since a close at 121
	r.VolOfVol.Eligibility = &rpc.RegimeEligibility{Eligible: true}
	if got := BuildSummary(r).PunchLine; !strings.HasPrefix(got, "vol-of-vol is stressed; ") {
		t.Fatalf("punch line %q; want the held VVIX red named as stressed", got)
	}

	r = coSignRedSnapshot()
	r.CreditSpreads.HYOAS = new(5.8)
	annotateCurrentRows(r)
	r.CreditSpreads.Eligibility = &rpc.RegimeEligibility{Reasons: []string{"data_overdue"}}
	r.HYGSPYDivergence.Eligibility = &rpc.RegimeEligibility{Eligible: true}
	summary := BuildSummary(r)
	if !strings.HasPrefix(summary.PunchLine, "cash credit spreads is stressed; ") ||
		!strings.HasSuffix(summary.PunchLine, "Context, not a stress reading on its own: ETF credit proxy.") {
		t.Fatalf("punch line %q; want the cash row stressed and the proxy as context", summary.PunchLine)
	}
}

// The row notes read the one role list: each co-sign row carries the role
// sentence and no witness row does.
func TestRowNotesFollowTheRoleList(t *testing.T) {
	notes := map[string]string{
		rpc.RegimeIndicatorVIXTerm: vixTermNotes, rpc.RegimeIndicatorVolOfVol: volOfVolNotes,
		rpc.RegimeIndicatorHYGSPY: hygSpyNotes, rpc.RegimeIndicatorCredit: creditSpreadsNotes,
		rpc.RegimeIndicatorFunding: fundingStressNotes, rpc.RegimeIndicatorUSDJPY: usdJpyNotes,
		rpc.RegimeIndicatorGammaZero: GammaNotes(), rpc.RegimeIndicatorBreadth: BreadthRow(nil, context.DeadlineExceeded, time.Now).Notes,
	}
	coSigns := map[string]bool{rpc.RegimeIndicatorHYGSPY: true, rpc.RegimeIndicatorUSDJPY: true, rpc.RegimeIndicatorGammaZero: true, rpc.RegimeIndicatorBreadth: true}
	for indicator, text := range notes {
		if got := strings.Contains(text, "This row is a co-sign"); got != coSigns[indicator] {
			t.Errorf("%s notes carry the co-sign sentence: %v, want %v", indicator, got, coSigns[indicator])
		}
	}
}

// The gamma statement prints figures only, so why SPY and SPX keep separate
// levels is said in the row's notes.
func TestGammaNotesExplainTheSeparateLevels(t *testing.T) {
	if !strings.Contains(GammaNotes(), "price scales differ") {
		t.Fatal("the gamma row's notes no longer explain why SPY and SPX keep separate levels")
	}
}
