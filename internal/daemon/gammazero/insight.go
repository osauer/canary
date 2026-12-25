// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammazero

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/rpc"
)

type gammaDeltaIV struct{ delta, iv float64 }

func gammaOptionSkews(legs []legData, spot float64) []rpc.OptionSkew {
	groups := map[string][]legData{}
	for _, l := range legs {
		groups[gammaSkewKey(l)] = append(groups[gammaSkewKey(l)], l)
	}
	keys := make([]string, 0, len(groups))
	for k := range groups {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	out := make([]rpc.OptionSkew, 0, len(keys))
	for _, key := range keys {
		group := groups[key]
		first := group[0]
		row := rpc.OptionSkew{TradingClass: first.tradingClass, Expiry: first.expiryYMD, DTE: first.dte * 365, Status: "unavailable"}
		var puts, calls []gammaDeltaIV
		for _, l := range group {
			if l.ivSource != gammaIVSourceModelTick && l.ivSource != gammaIVSourceLiveMid {
				continue
			}
			if spot <= 0 || l.strike <= 0 || l.dte <= 0 || l.iv <= 0 || math.IsNaN(l.iv) || math.IsInf(l.iv, 0) {
				continue
			}
			// Match observed OTM IVs using BS spot delta with the same zero
			// rate/dividend approximation as the scenario model.
			d1 := (math.Log(spot/l.strike) + 0.5*l.iv*l.iv*l.dte) / (l.iv * math.Sqrt(l.dte))
			if l.isCall && l.strike >= spot {
				calls = append(calls, gammaDeltaIV{gammastore.NormCDF(d1), l.iv})
			}
			if !l.isCall && l.strike <= spot {
				puts = append(puts, gammaDeltaIV{gammastore.NormCDF(-d1), l.iv})
			}
		}
		row.PutIV, row.PutDeltaBracket = gammaIVAtDelta(puts, 0.25)
		row.CallIV, row.CallDeltaBracket = gammaIVAtDelta(calls, 0.25)
		switch {
		case row.PutIV == nil && row.CallIV == nil:
			row.Reason = "both_25_delta_brackets_missing"
		case row.PutIV == nil:
			row.Reason = "put_25_delta_bracket_missing"
		case row.CallIV == nil:
			row.Reason = "call_25_delta_bracket_missing"
		default:
			row.Status = "available"
			row.SkewVolPoints = new((*row.PutIV - *row.CallIV) * 100)
		}
		out = append(out, row)
	}
	return out
}

func gammaIVAtDelta(points []gammaDeltaIV, target float64) (*float64, []float64) {
	slices.SortFunc(points, func(a, b gammaDeltaIV) int {
		if a.delta < b.delta {
			return -1
		}
		if a.delta > b.delta {
			return 1
		}
		return 0
	})
	for i, p := range points {
		if p.delta == target {
			return new(p.iv), []float64{target, target}
		}
		if i == 0 || p.delta < target {
			continue
		}
		prev := points[i-1]
		if prev.delta < target && p.delta > target {
			iv := prev.iv + (p.iv-prev.iv)*(target-prev.delta)/(p.delta-prev.delta)
			return &iv, []float64{prev.delta, p.delta}
		}
	}
	return nil, nil
}

// BuildInsight derives the reader-facing reading of one index's result: its
// regime, horizons and option skew. Nil for a result it cannot read.
func BuildInsight(c *rpc.GammaZeroComputed) *rpc.GammaInsight {
	if c == nil || c.Scope == rpc.GammaZeroScopeCombined || c.SpotUnderlying <= 0 {
		return nil
	}
	underlying := strings.ToUpper(c.Scope)
	if underlying != "SPX" && underlying != "SPY" {
		return nil
	}
	i := &rpc.GammaInsight{
		Underlying: underlying, Regime: rpc.GammaComputedRegime(c),
		AsOf: c.AsOf, SpotAt: c.SpotAt, DataType: c.DataType, Method: c.Method, Rankability: rpc.GammaRankabilityUnavailable,
		PositioningAssumption: "OI model: calls positive, puts negative; gross gamma measures sampled convexity, not observed dealer hedges.",
		DirectionalInference:  "Bullish/bearish positioning is unknown: open interest does not identify owners, trade direction or intraday 0DTE inventory.",
		SkewInterpretation:    "25-delta skew unavailable: no fully bracketed 7–60 day expiry with eligible observed IV on both sides.",
		HorizonAgreement:      HorizonAgreement(c),
	}
	if c.Quality != nil {
		i.Rankability, i.RankabilityReason = c.Quality.Rankability, c.Quality.RankabilityReason
	}
	i.Provenance = fmt.Sprintf("%s feed; computed %s; %s. OI sign assumption: calls positive, puts negative.", c.DataType, c.AsOf.UTC().Format("2006-01-02 15:04 UTC"), i.Rankability)
	if !c.SpotAt.IsZero() {
		i.Provenance += " Spot observed " + c.SpotAt.UTC().Format("2006-01-02 15:04 UTC") + "."
	}
	switch i.Regime {
	case "long_gamma":
		i.Interpretation = "Modeled hedging would dampen moves in either direction."
	case "short_gamma":
		i.Interpretation = "Modeled hedging would amplify moves in either direction."
	case "transition_gamma":
		i.Interpretation = "Modeled gamma is near a sign transition; the response to moves is less stable."
		if c.ZeroGamma == nil && c.ProfileMetrics != nil && c.ProfileMetrics.GEXAtSpot == 0 {
			i.Interpretation = "Signed gamma balances at spot; gross option exposure remains."
		}
	default:
		i.Interpretation = "The local gamma response is unavailable."
	}
	if c.ProfileMetrics != nil && len(c.ProfileMetrics.Crossings) > 1 {
		i.Interpretation += fmt.Sprintf(" %d crossings detected; the displayed level is nearest spot.", len(c.ProfileMetrics.Crossings))
	}
	for _, b := range []struct {
		name    string
		zero    *float64
		sign    string
		metrics *rpc.GammaProfileMetrics
	}{
		{"0dte", c.ZeroGamma0DTE, c.GammaSign0DTE, c.ProfileMetrics0DTE},
		{"1to7", c.ZeroGamma1to7, c.GammaSign1to7, c.ProfileMetrics1to7},
		{"term", c.ZeroGammaTerm, c.GammaSignTerm, c.ProfileMetricsTerm},
	} {
		h := rpc.GammaHorizonInsight{Horizon: b.name, Regime: rpc.GammaMeasuredRegime(c.SpotUnderlying, b.zero, b.sign, b.metrics)}
		if h.Regime == "" {
			h.Regime = "unavailable"
		}
		if b.metrics != nil {
			h.GEXAtSpot = new(b.metrics.GEXAtSpot)
			if c.GammaTotalAbs > 0 {
				h.GrossSharePct = new(b.metrics.GrossGEXAtSpot / c.GammaTotalAbs * 100)
			}
		}
		i.Horizons = append(i.Horizons, h)
	}
	var horizonWords []string
	for _, h := range i.Horizons {
		label := h.Horizon + ": " + strings.ReplaceAll(h.Regime, "_", " ")
		if h.GrossSharePct != nil {
			label += fmt.Sprintf(" (%.0f%% gross)", *h.GrossSharePct)
		}
		horizonWords = append(horizonWords, label)
	}
	i.HorizonInterpretation = strings.Join(horizonWords, "; ") + "."
	for _, s := range c.OptionSkews {
		if s.Status != "available" || s.SkewVolPoints == nil || s.DTE < 7 || s.DTE > 60 {
			continue
		}
		if i.SelectedSkew == nil || math.Abs(s.DTE-30) < math.Abs(i.SelectedSkew.DTE-30) {
			i.SelectedSkew = new(s)
		}
	}
	if s := i.SelectedSkew; s != nil {
		premium := "equal put/call volatility pricing"
		if *s.SkewVolPoints > 0 {
			premium = "richer downside protection"
		}
		if *s.SkewVolPoints < 0 {
			premium = "richer upside exposure"
		}
		i.SkewInterpretation = fmt.Sprintf("%s %s (%.1f days): 25-delta put minus call IV %+.2f vol points — %s. This is option pricing, not a directional forecast.", s.TradingClass, s.Expiry, s.DTE, *s.SkewVolPoints, premium)
	}
	return i
}

// HorizonAgreement compares the gamma compute's three
// horizon-bucketed regimes (0DTE, 1-7, term) and names how they relate.
// A bucket's regime comes from rpc.GammaMeasuredRegime: the sign of gamma
// exposure at spot when the bucket carries profile metrics, otherwise its
// zero-gamma gap or, when no crossing exists, its one-sided GammaSign.
// Returns one of the documented HorizonAgreement strings — see
// rpc.RegimeGammaZero.HorizonAgreement for the meanings.
//
// v3 split semantics — three buckets instead of v2's two:
//
//	"all_long"             every bucket is long-gamma
//	"all_short"            every bucket is short-gamma
//	"all_transition"       every bucket reads transition (within ±2% of
//	                       its γ-zero)
//	"diverge:0dte_vs_term" 0DTE and term read different regimes
//	                       (highest-information case — short-fuse flow
//	                       disagrees with monthly positioning)
//	"agree:partial_long"   only two buckets are usable and they agree
//	                       (likewise _short and _transition)
//	"diverge:partial"      some mixed pattern across the three buckets
//	                       that isn't the 0DTE-vs-term split — e.g.
//	                       1-7 alone disagrees, or only two buckets
//	                       are usable and they disagree
//	"0dte_only"            only the 0DTE bucket has a usable regime
//	"1to7_only"            only the 1-7 bucket has a usable regime
//	"term_only"            only the term bucket has a usable regime
//	""                     no bucket has a usable regime
func HorizonAgreement(c *rpc.GammaZeroComputed) string {
	if c == nil || c.SpotUnderlying <= 0 {
		return ""
	}
	buckets := []struct {
		name   string
		regime string
	}{
		{"0dte", rpc.GammaMeasuredRegime(c.SpotUnderlying, c.ZeroGamma0DTE, c.GammaSign0DTE, c.ProfileMetrics0DTE)},
		{"1to7", rpc.GammaMeasuredRegime(c.SpotUnderlying, c.ZeroGamma1to7, c.GammaSign1to7, c.ProfileMetrics1to7)},
		{"term", rpc.GammaMeasuredRegime(c.SpotUnderlying, c.ZeroGammaTerm, c.GammaSignTerm, c.ProfileMetricsTerm)},
	}
	var usable []struct {
		name   string
		regime string
	}
	for _, b := range buckets {
		if b.regime != "" {
			usable = append(usable, b)
		}
	}
	switch len(usable) {
	case 0:
		return ""
	case 1:
		return usable[0].name + "_only"
	}
	first := usable[0].regime
	allSame := true
	for _, b := range usable[1:] {
		if b.regime != first {
			allSame = false
			break
		}
	}
	if allSame && len(usable) == 3 {
		return "all_" + strings.TrimSuffix(first, "_gamma")
	}
	if buckets[0].regime != "" && buckets[2].regime != "" && buckets[0].regime != buckets[2].regime {
		return "diverge:0dte_vs_term"
	}
	if !allSame {
		return "diverge:partial"
	}
	return "agree:partial_" + strings.TrimSuffix(first, "_gamma")
}
