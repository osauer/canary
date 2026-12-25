// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammazero

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestGammaQualityRankableCombinedSPYSPX(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 2, 15, 0, 0, 0, time.UTC)
	combined := rankableCombinedGammaFixture(now.Add(-10 * time.Minute))

	annotateGammaQuality(combined, now)
	refreshGammaSummaries(combined)

	if got := combined.Quality.Rankability; got != rpc.GammaRankabilityRankable {
		t.Fatalf("rankability = %q, want rankable: %+v", got, combined.Quality)
	}
	row := rpc.RegimeGammaZero{Status: rpc.RegimeStatusOK, Envelope: rpc.GammaZeroSPXResult{Status: rpc.GammaZeroStatusReady, Result: combined}}
	if got := regimecore.BandForGamma(row); got != "red" {
		t.Fatalf("bandForGamma = %q, want red for rankable short-gamma fixture", got)
	}
}

func TestGammaQualityClosedSessionCachePredatingLastCompletedSessionBlocksRanking(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 3, 11, 55, 0, 0, time.UTC)

	combined := rankableCombinedGammaFixture(now.Add(-25 * time.Hour))

	annotateGammaQuality(combined, now)
	refreshGammaSummaries(combined)

	if got := combined.Quality.Rankability; got != rpc.GammaRankabilityBlocked {
		t.Fatalf("rankability = %q, want blocked for stale closed-session cache: %+v", got, combined.Quality)
	}
	row := rpc.RegimeGammaZero{Status: rpc.RegimeStatusOK, Envelope: rpc.GammaZeroSPXResult{Status: rpc.GammaZeroStatusReady, Result: combined}}
	if got := regimecore.BandForGamma(row); got != "" {
		t.Fatalf("bandForGamma = %q, want unranked for stale closed-session cache", got)
	}
}

func TestGammaQualityPartialFanoutIsContextOnly(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 6, 2, 15, 0, 0, 0, time.UTC)
	spx := rankableGammaFixture(rpc.GammaZeroScopeSPX, now.Add(-5*time.Minute))

	spx.CollectionDiagnostics = []rpc.GammaCollectionDiagnostic{
		{Underlying: "SPX", RequestedLegs: 578},
	}

	annotateGammaQuality(spx, now)

	if got := spx.Quality.Coverage.RequestedLegs; got != 578 {
		t.Fatalf("requested legs = %d, want 578 summed from collection diagnostics", got)
	}
	if got := spx.Quality.Coverage.FanoutCompletePct; got >= gammaContextFanoutPct {
		t.Fatalf("fanout complete = %.1f%%, want below the %.0f%% bar", got, gammaContextFanoutPct)
	}
	if got := spx.Quality.Rankability; got != rpc.GammaRankabilityContextOnly {
		t.Fatalf("rankability = %q, want context_only for a 34.6%% chain: %+v", got, spx.Quality)
	}
}

func rankableCombinedGammaFixture(asOf time.Time) *rpc.GammaZeroComputed {
	return hydrateGammaComputed(combineGammaResults(
		rankableGammaFixture(rpc.GammaZeroScopeSPY, asOf),
		rankableGammaFixture(rpc.GammaZeroScopeSPX, asOf),
	))
}

func rankableGammaFixture(scope string, asOf time.Time) *rpc.GammaZeroComputed {
	label := "SPY"
	spot := 750.0
	if scope == rpc.GammaZeroScopeSPX {
		label = "SPX"
		spot = 7500.0
	}
	return &rpc.GammaZeroComputed{
		Scope:                   scope,
		SpotUnderlying:          spot,
		GammaSign:               "negative",
		GammaTotalAbs:           4_000_000_000,
		GammaTotalAbsConvention: "sign-agnostic",
		TopConcentrationPct:     10,
		TopStrikes: []rpc.StrikeConcentration{{
			Underlying: label,
			Strike:     spot,
			Expiry:     "2026-06-02",
			Right:      "P",
			AbsGEX:     400_000_000,
			OI:         10_000,
		}},
		Expirations:    []string{"2026-06-02", "2026-06-05", "2026-06-19"},
		LegCount:       180,
		PricedLegCount: 200,
		DerivedIVLegs:  10,
		LegDiagnostics: &rpc.GammaLegDiagnostics{Total: rpc.GammaLegDiagnosticCounts{
			PricedLegs:               200,
			OpenInterestObservedLegs: 198,
			OpenInterestLegs:         180,
			GammaPositiveLegs:        200,
			AbsGEXLegs:               180,
		}},
		GammaSign0DTE: "negative",
		LegCount0DTE:  40,
		GammaSign1to7: "negative",
		LegCount1to7:  100,
		GammaSignTerm: "negative",
		LegCountTerm:  40,
		SkewFitQuality: map[string]rpc.SkewFitInfo{
			"20260602": {Points: 100, RSquared: 0.92},
			"20260605": {Points: 100, RSquared: 0.90},
			"20260619": {Points: 100, RSquared: 0.88},
		},
		Params: rpc.GammaZeroParams{
			ExpiryCount:    6,
			StrikeWidthPct: 0.10,
			SweepRangePct:  0.15,
			WorkerCount:    4,
		},
		Source: "test gamma fixture " + label,
		Method: gammaMethodToken,
		AsOf:   asOf,
	}
}
