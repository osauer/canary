// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimequality

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/gammazero"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// OfGamma describes a zero-gamma result as of now; false means there is
// nothing to say about it.
func OfGamma(env rpc.GammaZeroSPXResult) (rpc.DataQualityHealth, bool) {
	return ofGammaAt(env, time.Now())
}

func ofGammaAt(env rpc.GammaZeroSPXResult, now time.Time) (rpc.DataQualityHealth, bool) {
	quality, ok := gammaStatusQualityClassified(env)
	if ok {
		quality.CadenceState = regimecore.GammaOperationalCadence(&env, now)
	}
	return quality, ok
}

func gammaStatusQualityClassified(env rpc.GammaZeroSPXResult) (rpc.DataQualityHealth, bool) {
	switch env.Status {
	case rpc.GammaZeroStatusReady:
		if env.Result == nil {
			return rpc.DataQualityHealth{
				Surface:         "gamma",
				Status:          "partial",
				Summary:         "partial: gamma ready envelope missing result",
				PartialClusters: []string{"gamma"},
				AsOf:            gammaEnvelopeAsOf(env),
			}, true
		}
	case rpc.GammaZeroStatusComputing:
		summary := "partial: gamma computing"
		return rpc.DataQualityHealth{
			Surface:         "gamma",
			Status:          "partial",
			Summary:         summary,
			PartialClusters: []string{"gamma"},
			AsOf:            gammaEnvelopeAsOf(env),
		}, true
	case rpc.GammaZeroStatusCold:
		summary := "partial: gamma cold"
		if env.ColdReason != "" {
			summary = "partial: " + env.ColdReason
		}
		return rpc.DataQualityHealth{
			Surface:         "gamma",
			Status:          "partial",
			Summary:         summary,
			PartialClusters: []string{"gamma"},
			AsOf:            gammaEnvelopeAsOf(env),
		}, true
	case rpc.GammaZeroStatusError:
		summary := "partial: gamma error"
		if strings.TrimSpace(env.Error) != "" {
			summary = "partial: gamma error: " + strings.TrimSpace(env.Error)
		}
		return rpc.DataQualityHealth{
			Surface:         "gamma",
			Status:          "partial",
			Summary:         summary,
			PartialClusters: []string{"gamma"},
			AsOf:            gammaEnvelopeAsOf(env),
		}, true
	default:
		return rpc.DataQualityHealth{}, false
	}
	if gammaSPXCanonicalRankable(env.Result) && gammaOnlySPYUnavailable(env.Result) {
		return rpc.DataQualityHealth{}, false
	}
	if !gammaResultDegraded(env.Result) {
		return rpc.DataQualityHealth{}, false
	}
	rankability := ""
	if env.Result != nil && env.Result.Quality != nil {
		rankability = env.Result.Quality.Rankability
	}
	status := "degraded"
	summary := "degraded: gamma not rankable"
	if rankability != "" {
		summary = "degraded: gamma " + rankability
	}
	if rankability == rpc.GammaRankabilityBlocked || rankability == rpc.GammaRankabilityUnavailable {
		status = "partial"
	}
	if reason := gammaStatusRankabilityReason(env.Result); reason != "" {
		summary += " (" + reason + ")"
	} else if gammaHasSPYUnavailable(env.Result) {
		summary = "degraded: SPY excluded"
	} else if gammaHasSPXUnavailable(env.Result) {
		summary = "degraded: SPX excluded"
	} else if gammaHasSPXCacheFallback(env.Result) {
		summary = "degraded: SPX cache fallback"
	} else if gammaHasOIMissing(env.Result) {
		switch gammaOIMissingSummaryClass(env.Result, env.Result.AsOf) {
		case "spx":
			summary = "degraded: partial SPX option OI (unexpected: SPX OI should be session-stable)"
		case "rth":
			summary = "degraded: partial option OI (unexpected: sampled during RTH)"
		case "spy_off_hours":
			summary = "degraded: partial SPY option OI (expected: sampled outside RTH)"
		default:
			summary = "degraded: partial option OI"
		}
	}
	return rpc.DataQualityHealth{
		Surface:          "gamma",
		Status:           status,
		Summary:          summary,
		DegradedClusters: []string{"gamma"},
		AsOf:             env.Result.AsOf,
	}, true
}

func gammaStatusRankabilityReason(c *rpc.GammaZeroComputed) string {
	if c == nil || c.Quality == nil {
		return ""
	}
	reason := strings.TrimSpace(c.Quality.RankabilityReason)
	if !strings.EqualFold(reason, "spx_coverage: SPX slice is not rankable") {
		return reason
	}
	spx, ok := c.Quality.ByUnderlying["SPX"]
	if !ok {
		return reason
	}
	if gammazero.QualityHasBlocker(&spx, "derived_iv_share") || gammazero.QualityHasBlocker(&spx, "model_source") {
		if spx.Coverage.DerivedIVPct > 0 {
			return "spx_coverage: SPX model source blocked: " + formatStatusPct(spx.Coverage.DerivedIVPct) + " of priced legs used derived IV"
		}
		return "spx_coverage: SPX model source blocked"
	}
	if spx.RankabilityReason != "" {
		return "spx_coverage: SPX " + spx.RankabilityReason
	}
	return reason
}

func formatStatusPct(v float64) string {
	return strings.TrimRight(strings.TrimRight(fmt.Sprintf("%.1f%%", v), "0"), ".")
}

func gammaEnvelopeAsOf(env rpc.GammaZeroSPXResult) time.Time {
	if env.Result != nil && !env.Result.AsOf.IsZero() {
		return env.Result.AsOf
	}
	if env.StartedAt != nil {
		return *env.StartedAt
	}
	return time.Time{}
}

func gammaResultDegraded(c *rpc.GammaZeroComputed) bool {
	if c == nil {
		return false
	}
	if c.Quality == nil {
		return true
	}
	switch c.Quality.Rankability {
	case rpc.GammaRankabilityRankable:
		return false
	case rpc.GammaRankabilityContextOnly:
		return false
	default:
		return true
	}
}

func gammaSPXCanonicalRankable(c *rpc.GammaZeroComputed) bool {
	return c != nil &&
		c.Scope == rpc.GammaZeroScopeSPX &&
		c.Quality != nil &&
		c.Quality.Rankability == rpc.GammaRankabilityRankable
}

func gammaOnlySPYUnavailable(c *rpc.GammaZeroComputed) bool {
	if c == nil {
		return false
	}
	seenSPYUnavailable := false
	for _, rawCode := range gammazero.WarningCodes(c) {
		code := strings.ToLower(strings.TrimSpace(rawCode))
		if code == "" || code == "no_crossing_in_window" || code == "strike_budget_capped" {
			continue
		}
		if strings.HasPrefix(code, "spy_unavailable:") {
			seenSPYUnavailable = true
			continue
		}
		return false
	}
	return seenSPYUnavailable
}

func gammaHasSPYUnavailable(c *rpc.GammaZeroComputed) bool {
	if c == nil {
		return false
	}
	for _, w := range c.WarningDetails {
		if strings.HasPrefix(w.Code, "spy_unavailable:") {
			return true
		}
	}
	for _, sub := range c.PerIndex {
		if gammaHasSPYUnavailable(sub) {
			return true
		}
	}
	return false
}

func gammaHasSPXUnavailable(c *rpc.GammaZeroComputed) bool {
	if c == nil {
		return false
	}
	for _, w := range c.WarningDetails {
		if strings.HasPrefix(w.Code, "spx_unavailable:") {
			return true
		}
	}
	for _, sub := range c.PerIndex {
		if gammaHasSPXUnavailable(sub) {
			return true
		}
	}
	return false
}

func gammaHasSPXCacheFallback(c *rpc.GammaZeroComputed) bool {
	if c == nil {
		return false
	}
	for _, w := range c.WarningDetails {
		if strings.HasPrefix(w.Code, "spx_cache_fallback") {
			return true
		}
	}
	for _, sub := range c.PerIndex {
		if gammaHasSPXCacheFallback(sub) {
			return true
		}
	}
	return false
}

func gammaHasOIMissing(c *rpc.GammaZeroComputed) bool {
	if c == nil {
		return false
	}
	for _, w := range c.WarningDetails {
		if w.Code == "oi_missing" {
			return true
		}
	}
	for _, sub := range c.PerIndex {
		if gammaHasOIMissing(sub) {
			return true
		}
	}
	return false
}

func gammaOIMissingSummaryClass(c *rpc.GammaZeroComputed, inheritedAsOf time.Time) string {
	if c == nil {
		return ""
	}
	asOf := inheritedAsOf
	if !c.AsOf.IsZero() {
		asOf = c.AsOf
	}
	for _, w := range c.WarningDetails {
		if w.Code == "oi_missing" {
			if asOf.IsZero() {
				asOf = time.Now()
			}
			scope := strings.ToUpper(strings.TrimSpace(w.Scope))
			if scope == "" {
				scope = strings.ToUpper(gammazero.UnderlyingLabel(c))
			}
			if scope == "SPX" {
				return "spx"
			}
			if marketcal.USOptionsOpen(asOf) {
				return "rth"
			}
			if scope == "SPY" {
				return "spy_off_hours"
			}
			return "unknown"
		}
	}
	best := ""
	for _, sub := range c.PerIndex {
		switch got := gammaOIMissingSummaryClass(sub, asOf); got {
		case "spx":
			return got
		case "rth":
			best = got
		case "spy_off_hours":
			if best == "" {
				best = got
			}
		case "unknown":
			if best == "" {
				best = got
			}
		}
	}
	return best
}
