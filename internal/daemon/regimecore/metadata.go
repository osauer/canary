// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	regimeFreshnessDelayed     = "delayed"
	FreshnessDailyClose        = "daily_close"
	regimeFreshnessCached      = "cached"
	regimeFreshnessUnavailable = "unavailable"
	regimeFreshnessComputing   = "computing"
)

// AnnotateMetadata attaches the interpretation layer to each row. The
// band comes from the policy pass (populateStreaks): post-hysteresis, with
// freshness and confirmation eligibility computed once daemon-side. When a
// policy entry is absent (direct test callers), the raw classifier output is
// used — no hysteresis, no eligibility.
func AnnotateMetadata(r *rpc.RegimeSnapshotResult, policies map[string]RowPolicy) {
	if r == nil {
		return
	}
	now := r.AsOf
	if now.IsZero() {
		now = time.Now()
	}
	band := func(key, raw string) string {
		if p, ok := policies[key]; ok {
			return bandOrUnranked(p.Band)
		}
		return bandOrUnranked(raw)
	}
	reason := func(key, raw, text string) string {
		p, ok := policies[key]
		if ok && p.Held {
			// The band is memory, not measurement. Say so on the row itself:
			// a consumer reading band beside an error status must not take
			// the band for a current reading.
			if p.HeldAt.IsZero() {
				return text + " · held from the last measured reading; banding input unavailable"
			}
			return text + " · held from the last measured reading (" +
				p.HeldAt.UTC().Format("2006-01-02 15:04Z") + "); banding input unavailable"
		}
		if !ok || p.Band != "red" || raw == "red" {
			return text
		}
		if p.Freshness != nil && p.Freshness.Class == rpc.RegimeFreshnessOverdue {
			return text + " · prior-session band shown for awareness"
		}
		return text + " · hysteresis holding red"
	}
	policy := func(key string) (*rpc.RegimeEligibility, *rpc.RegimeFreshness) {
		p, ok := policies[key]
		if !ok {
			return nil, nil
		}
		return p.Eligibility, p.Freshness
	}

	vixRaw := BandForVIX(r.VIXTermStructure)
	vixElig, vixFresh := policy(StreakKeyVIXTerm)
	r.VIXTermStructure.RegimeIndicatorMeta = rpc.RegimeIndicatorMeta{
		Band:        band(StreakKeyVIXTerm, vixRaw),
		BandReason:  reason(StreakKeyVIXTerm, vixRaw, vixBandReason(r.VIXTermStructure)),
		Thresholds:  rpc.RegimeThresholdsFor(rpc.RegimeIndicatorVIXTerm),
		AsOf:        GatewayAsOf(now, r.VIXTermStructure.Status, r.VIXTermStructure.DataType, "Cboe VIX and VIX3M via IBKR index market data", r.VIXTermStructure.VIXQuality, r.VIXTermStructure.VIX3MQuality),
		Eligibility: vixElig,
		Freshness:   vixFresh,
	}
	vvixRaw := BandForVolOfVol(r.VolOfVol)
	vvixElig, vvixFresh := policy(streakKeyVolOfVol)
	r.VolOfVol.RegimeIndicatorMeta = rpc.RegimeIndicatorMeta{
		Band:        band(streakKeyVolOfVol, vvixRaw),
		BandReason:  reason(streakKeyVolOfVol, vvixRaw, volOfVolBandReason(r.VolOfVol)),
		Thresholds:  rpc.RegimeThresholdsFor(rpc.RegimeIndicatorVolOfVol),
		AsOf:        officialRowAsOf(now, r.VolOfVol.AsOfDate, "Cboe official VVIX daily close", r.VolOfVol.Status),
		Eligibility: vvixElig,
		Freshness:   vvixFresh,
	}
	hygRaw := BandForHYGSPY(r.HYGSPYDivergence)
	hygElig, hygFresh := policy(StreakKeyHYGSPY)
	r.HYGSPYDivergence.RegimeIndicatorMeta = rpc.RegimeIndicatorMeta{
		Band:        band(StreakKeyHYGSPY, hygRaw),
		BandReason:  reason(StreakKeyHYGSPY, hygRaw, hygSPYBandReason(r.HYGSPYDivergence)),
		Thresholds:  rpc.RegimeThresholdsFor(rpc.RegimeIndicatorHYGSPY),
		AsOf:        HYGSPYRowAsOf(now, r.HYGSPYDivergence),
		Eligibility: hygElig,
		Freshness:   hygFresh,
	}
	if policies[StreakKeyHYGSPY].ExitHeld {
		r.HYGSPYDivergence.RedHeld = true
		if base, ok := strings.CutSuffix(r.HYGSPYDivergence.BandReason, " · hysteresis holding red"); ok {
			if hygRaw == "yellow" {
				base += "; SPY no longer near highs"
			}
			r.HYGSPYDivergence.BandReason = base
		}
	}
	// What the short reading leaves out rides on the reason: the average's
	// clock, SPY against its high and, while held, why the red began.
	if ctx := rpc.HYGSPYContext(r.HYGSPYDivergence); ctx != "" && r.HYGSPYDivergence.HYGPrice != nil {
		r.HYGSPYDivergence.BandReason += " · " + ctx
	}
	oasRaw := BandForCreditSpreads(r.CreditSpreads)
	oasElig, oasFresh := policy(StreakKeyCredit)
	r.CreditSpreads.RegimeIndicatorMeta = rpc.RegimeIndicatorMeta{
		Band:        band(StreakKeyCredit, oasRaw),
		BandReason:  reason(StreakKeyCredit, oasRaw, creditSpreadBandReason(r.CreditSpreads)),
		Thresholds:  rpc.RegimeThresholdsFor(rpc.RegimeIndicatorCredit),
		AsOf:        officialRowAsOf(now, r.CreditSpreads.AsOfDate, "FRED/St. Louis Fed official ICE BofA OAS series", r.CreditSpreads.Status),
		Eligibility: oasElig,
		Freshness:   oasFresh,
	}
	fundRaw := BandForFundingStress(r.FundingStress)
	fundElig, fundFresh := policy(StreakKeyFunding)
	r.FundingStress.RegimeIndicatorMeta = rpc.RegimeIndicatorMeta{
		Band:        band(StreakKeyFunding, fundRaw),
		BandReason:  reason(StreakKeyFunding, fundRaw, fundingBandReason(r.FundingStress)),
		Thresholds:  rpc.RegimeThresholdsFor(rpc.RegimeIndicatorFunding),
		AsOf:        officialRowAsOf(now, r.FundingStress.AsOfDate, "Federal Reserve CP DDP plus U.S. Treasury Daily Treasury Bill Rates", r.FundingStress.Status),
		Eligibility: fundElig,
		Freshness:   fundFresh,
	}
	fxRaw := BandForUSDJPY(r.USDJPY)
	fxElig, fxFresh := policy(streakKeyUSDJPY)
	r.USDJPY.RegimeIndicatorMeta = rpc.RegimeIndicatorMeta{
		Band:        band(streakKeyUSDJPY, fxRaw),
		BandReason:  reason(streakKeyUSDJPY, fxRaw, usdJPYBandReason(r.USDJPY)),
		Thresholds:  rpc.RegimeThresholdsFor(rpc.RegimeIndicatorUSDJPY),
		AsOf:        GatewayAsOf(now, r.USDJPY.Status, r.USDJPY.DataType, "IBKR CASH/IDEALPRO USD.JPY plus HMDS midpoint bars", r.USDJPY.LastQuality, r.USDJPY.Close7DAgoQuality),
		Eligibility: fxElig,
		Freshness:   fxFresh,
	}
	gammaRaw := BandForGamma(r.GammaZero)
	gammaElig, gammaFresh := policy(StreakKeyGammaZero)
	r.GammaZero.RegimeIndicatorMeta = rpc.RegimeIndicatorMeta{
		Band:        band(StreakKeyGammaZero, gammaRaw),
		BandReason:  reason(StreakKeyGammaZero, gammaRaw, gammaBandReason(r.GammaZero)),
		Thresholds:  rpc.RegimeThresholdsFor(rpc.RegimeIndicatorGammaZero),
		AsOf:        gammaAsOf(now, r.GammaZero),
		Eligibility: gammaElig,
		Freshness:   gammaFresh,
	}
	breadthRaw := BandForBreadth(r.Breadth)
	breadthElig, breadthFresh := policy(StreakKeyBreadth)
	r.Breadth.RegimeIndicatorMeta = rpc.RegimeIndicatorMeta{
		Band:        band(StreakKeyBreadth, breadthRaw),
		BandReason:  reason(StreakKeyBreadth, breadthRaw, breadthBandReason(r.Breadth)),
		Thresholds:  rpc.RegimeThresholdsFor(rpc.RegimeIndicatorBreadth),
		AsOf:        breadthAsOf(now, r.Breadth),
		Eligibility: breadthElig,
		Freshness:   breadthFresh,
	}
}

func bandOrUnranked(band string) string {
	if band == "" {
		return "unranked"
	}
	return band
}

func vixBandReason(r rpc.RegimeVIXTerm) string {
	if r.Status != rpc.RegimeStatusOK && r.Status != rpc.RegimeStatusStale {
		return shortMetaReason(r.ErrorMessage, "VIX/VIX3M tick missing")
	}
	switch BandForVIX(r) {
	case "green":
		return "<0.92 contango"
	case "yellow":
		return "0.92-1.00 flattening"
	case "red":
		return ">=1.00 backwardation"
	default:
		return "ratio unavailable"
	}
}

func volOfVolBandReason(r rpc.RegimeVolOfVol) string {
	if r.Status != rpc.RegimeStatusOK && r.Status != rpc.RegimeStatusStale {
		return shortMetaReason(r.ErrorMessage, "Cboe VVIX file unavailable")
	}
	switch BandForVolOfVol(r) {
	case "green":
		if r.Last != nil && *r.Last >= 90 {
			return ">=90 but not rising"
		}
		return "<90 vol-of-vol"
	case "yellow":
		if r.Change5D == nil {
			return ">=90, 5-session rise unknown"
		}
		return ">=90 and rising"
	case "red":
		return ">=120 vol-of-vol shock"
	default:
		return "VVIX unavailable"
	}
}

func hygSPYBandReason(r rpc.RegimeHYGSPYDivergence) string {
	if r.Status != rpc.RegimeStatusOK && r.Status != rpc.RegimeStatusStale {
		return shortMetaReason(r.ErrorMessage, "credit proxy tick missing")
	}
	switch BandForHYGSPY(r) {
	case "green":
		return "HYG >= 50dma"
	case "yellow":
		return "HYG < 50dma"
	case "red":
		return "HYG < 50dma; SPY near highs"
	default:
		if r.HYG50DMA == nil {
			return "50dma missing; cannot band"
		}
		return "SPY 52w-high context missing"
	}
}

func creditSpreadBandReason(r rpc.RegimeCreditSpreads) string {
	if r.Status != rpc.RegimeStatusOK && r.Status != rpc.RegimeStatusStale {
		return shortMetaReason(r.ErrorMessage, "FRED OAS series unavailable")
	}
	switch BandForCreditSpreads(r) {
	case "green":
		return "HY OAS <4.0"
	case "yellow":
		return "HY OAS elevated/widening"
	case "red":
		return "HY OAS stress"
	default:
		return "HY OAS missing"
	}
}

func fundingBandReason(r rpc.RegimeFundingStress) string {
	if r.Status != rpc.RegimeStatusOK && r.Status != rpc.RegimeStatusStale {
		return shortMetaReason(r.ErrorMessage, "official funding series unavailable")
	}
	switch BandForFundingStress(r) {
	case "green":
		if r.SpreadBps != nil && *r.SpreadBps >= 25 {
			return ">=25bp but not widening"
		}
		return "<25bp"
	case "yellow":
		if r.Change5Bps == nil {
			return ">=25bp, 5-publication rise unknown"
		}
		return ">=25bp and widening"
	case "red":
		return ">=75bp funding stress"
	default:
		return "spread unavailable"
	}
}

func usdJPYBandReason(r rpc.RegimeUSDJPY) string {
	if r.Status != rpc.RegimeStatusOK && r.Status != rpc.RegimeStatusStale {
		return shortMetaReason(r.ErrorMessage, "check IDEALPRO entitlement")
	}
	switch BandForUSDJPY(r) {
	case "green":
		return "<1% weekly"
	case "yellow":
		return "yen strengthening 1-2%"
	case "red":
		return "yen strengthening >=2%"
	default:
		return "weekly_change_pct missing"
	}
}

func gammaBandReason(r rpc.RegimeGammaZero) string {
	if r.Status == rpc.RegimeStatusComputing {
		return "first call of the NY session; re-poll for result"
	}
	if r.Status == rpc.RegimeStatusUnavailable {
		return "no cached gamma snapshot"
	}
	if r.Status == rpc.RegimeStatusError {
		return shortMetaReason(r.Envelope.Error, "gamma compute failed")
	}
	c := r.Envelope.Result
	if c == nil {
		return "envelope missing payload"
	}
	if c.Quality == nil {
		return "quality missing; gamma is unranked"
	}
	if c.Quality.Rankability != rpc.GammaRankabilityRankable {
		if c.Quality.RankabilityReason != "" {
			return c.Quality.Rankability + ": " + c.Quality.RankabilityReason
		}
		return c.Quality.Rankability
	}
	if c.Scope == rpc.GammaZeroScopeCombined && len(c.PerIndex) > 0 {
		switch BandForGamma(r) {
		case "green":
			return "dealer gamma stabilizing"
		case "red":
			return "dealer gamma amplifying"
		case "yellow":
			return "mixed dealer-gamma read"
		default:
			return "no usable dealer-gamma profile"
		}
	}
	if c.ZeroGamma != nil && c.GapPct != nil {
		switch BandForGamma(r) {
		case "green":
			return "positive modeled gamma; more than 2% from nearest crossing"
		case "yellow":
			return "spot within +/-2% of gamma-zero"
		case "red":
			return "negative modeled gamma; more than 2% from nearest crossing"
		}
	}
	switch rpc.GammaComputedRegime(c) {
	case "long_gamma":
		return "modeled long-gamma; conditional damping"
	case "short_gamma":
		return "modeled short-gamma; conditional amplification"
	case "transition_gamma":
		return "signed gamma balances at spot; gross option gamma remains"
	default:
		return "sweep produced no signed profile"
	}
}

func breadthBandReason(r rpc.RegimeBreadth) string {
	if r.Status == rpc.RegimeStatusComputing {
		return "cold-start refresh in progress"
	}
	if r.Status != rpc.RegimeStatusOK && r.Status != rpc.RegimeStatusStale {
		return "breadth engine offline"
	}
	switch BandForBreadth(r) {
	case "green":
		return ">55% (50d)"
	case "yellow":
		return "40-55% (50d)"
	case "red":
		return "<40% (50d)"
	default:
		return "breadth snapshot unavailable"
	}
}

func shortMetaReason(s, fallback string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return fallback
	}
	if len(s) <= 96 {
		return s
	}
	return s[:93] + "..."
}

// GatewayAsOf labels a broker-fed row from its status and market-data type.
// The time is the first dated leg's, or now.
func GatewayAsOf(now time.Time, status, dataType, source string, qs ...*rpc.Quality) *rpc.RegimeAsOfSummary {
	source = ifEmpty(source, qualitySource(qs...))
	switch status {
	case rpc.RegimeStatusUnavailable, rpc.RegimeStatusError:
		return unavailableAsOf(source)
	case rpc.RegimeStatusComputing:
		return computingAsOf(source)
	}

	at := qualityTime(now, qs...)
	label := "live"
	freshness := rpc.FreshnessLive
	switch dataType {
	case rpc.MarketDataDelayed, rpc.MarketDataDelayedFrozen:
		label = "15m delayed"
		freshness = regimeFreshnessDelayed
	case rpc.MarketDataFrozen:
		label = "frozen"
		freshness = rpc.FreshnessFrozen
	case rpc.MarketDataPrevClose:
		label = "previous close"
		freshness = rpc.FreshnessFrozen
	case rpc.MarketDataLive, "":
		if status == rpc.RegimeStatusStale {
			label = "stale"
			freshness = rpc.FreshnessFrozen
		}
	default:
		label = dataType
		freshness = dataType
	}
	return asOfSummary(label, freshness, source, at, "", now)
}

func officialRowAsOf(now time.Time, dateText, source, status string) *rpc.RegimeAsOfSummary {
	if status == rpc.RegimeStatusUnavailable || status == rpc.RegimeStatusError {
		return unavailableAsOf(source)
	}
	date, ok := parseRegimeDate(dateText)
	if !ok {
		if status == rpc.RegimeStatusComputing {
			return computingAsOf(source)
		}
		return unavailableAsOf(source)
	}
	ageDays := calendarAgeDays(date, now)
	label := "close today"
	if ageDays == 1 {
		label = "close D-1"
	} else if ageDays > 1 {
		label = fmt.Sprintf("%dd old", ageDays)
	}
	return asOfSummary(label, FreshnessDailyClose, source, date, date.Format("2006-01-02"), now)
}

func gammaAsOf(now time.Time, r rpc.RegimeGammaZero) *rpc.RegimeAsOfSummary {
	switch r.Status {
	case rpc.RegimeStatusComputing:
		return computingAsOf("SPY+SPX dealer gamma cache")
	case rpc.RegimeStatusUnavailable, rpc.RegimeStatusError:
		return unavailableAsOf("SPY+SPX dealer gamma cache")
	}
	if r.Envelope.Result == nil || r.Envelope.Result.AsOf.IsZero() {
		return unavailableAsOf("SPY+SPX dealer gamma cache")
	}
	return cachedAsOf(now, r.Envelope.Result.AsOf, "SPY+SPX dealer gamma cache")
}

func breadthAsOf(now time.Time, r rpc.RegimeBreadth) *rpc.RegimeAsOfSummary {
	source := ifEmpty(r.Envelope.Source, "SPX constituent breadth cache")
	if r.Envelope.Method != "" {
		source += " (" + r.Envelope.Method + ")"
	}
	switch r.Status {
	case rpc.RegimeStatusComputing:
		return computingAsOf(source)
	case rpc.RegimeStatusUnavailable, rpc.RegimeStatusError:
		return unavailableAsOf(source)
	}
	if r.Envelope.AsOf.IsZero() {
		return unavailableAsOf(source)
	}
	return cachedAsOf(now, r.Envelope.AsOf, source)
}

func cachedAsOf(now, at time.Time, source string) *rpc.RegimeAsOfSummary {
	label := "cached " + at.In(now.Location()).Format("15:04")
	if days := calendarAgeDays(at, now); days > 0 {
		label = fmt.Sprintf("%dd old", days)
	}
	return asOfSummary(label, regimeFreshnessCached, source, at, "", now)
}

func unavailableAsOf(source string) *rpc.RegimeAsOfSummary {
	return &rpc.RegimeAsOfSummary{
		Label:     "unavailable",
		Freshness: regimeFreshnessUnavailable,
		Source:    source,
	}
}

func computingAsOf(source string) *rpc.RegimeAsOfSummary {
	return &rpc.RegimeAsOfSummary{
		Label:     "computing",
		Freshness: regimeFreshnessComputing,
		Source:    source,
	}
}

func asOfSummary(label, freshness, source string, at time.Time, date string, now time.Time) *rpc.RegimeAsOfSummary {
	out := &rpc.RegimeAsOfSummary{
		Label:     label,
		Time:      at,
		Date:      date,
		Freshness: freshness,
		Source:    source,
	}
	if !at.IsZero() && !now.IsZero() && now.After(at) {
		out.AgeSeconds = int64(now.Sub(at).Seconds())
	}
	return out
}

func qualityTime(fallback time.Time, qs ...*rpc.Quality) time.Time {
	for _, q := range qs {
		if q != nil && !q.AsOf.IsZero() {
			return q.AsOf
		}
	}
	return fallback
}

func qualitySource(qs ...*rpc.Quality) string {
	for _, q := range qs {
		if q != nil && q.Source != "" {
			return q.Source
		}
	}
	return ""
}

func parseRegimeDate(s string) (time.Time, bool) {
	if strings.TrimSpace(s) == "" {
		return time.Time{}, false
	}
	t, err := time.Parse("2006-01-02", strings.TrimSpace(s))
	return t, err == nil
}

func calendarAgeDays(at, now time.Time) int {
	if at.IsZero() || now.IsZero() {
		return 0
	}
	loc := now.Location()
	a := at.In(loc)
	n := now.In(loc)
	ad := time.Date(a.Year(), a.Month(), a.Day(), 0, 0, 0, 0, loc)
	nd := time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc)
	days := int(nd.Sub(ad).Hours() / 24)
	if days < 0 {
		return 0
	}
	return days
}
