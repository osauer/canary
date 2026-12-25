// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	FREDSeriesHYOAS = "BAMLH0A0HYM2"
	FREDSeriesIGOAS = "BAMLC0A0CM"
)

var officialSeriesBudget = 12 * time.Second
var treasurySeriesBudget = 30 * time.Second

const creditSpreadsNotes = "Cash credit spreads from official ICE BofA OAS series via FRED/St. Louis Fed: high-yield OAS (BAMLH0A0HYM2) and investment-grade corporate OAS (BAMLC0A0CM). Units are percentage points. Default heuristic bands use HY OAS: <4.0 green, 4.0-5.5 yellow, >5.5 red; a 20-observation HY OAS widening of >0.50 pp is mixed and >1.00 pp is stressed. This complements HYG/SPY: HYG is faster intraday, OAS is the official cash-credit close. Confirmation gate: the red levels are already deep, so a fresh red confirms after 1 session. This row is a stress witness: a current row opens an early warning by itself from its yellow widening step, before it is red; a yellow from the level alone does not."

func readCreditSpreads(ctx context.Context, deps *Reader) rpc.RegimeCreditSpreads {
	out := rpc.RegimeCreditSpreads{
		Notes:  creditSpreadsNotes,
		Source: "FRED/St. Louis Fed official ICE BofA OAS series",
	}
	if deps == nil || deps.officialSeries == nil {
		out.Status = rpc.RegimeStatusUnavailable
		out.ErrorMessage = "credit spreads: no official series fetcher configured"
		return out
	}
	hyPoints, hyErr, igPoints, igErr := readSeriesPair(ctx, deps, FREDSeriesHYOAS, FREDSeriesIGOAS, officialSeriesBudget, officialSeriesBudget)
	if hyErr != nil || igErr != nil {
		out.Status = rpc.RegimeStatusError
		switch {
		case hyErr != nil && igErr != nil:
			out.ErrorMessage = "HY OAS: " + hyErr.Error() + "; IG OAS: " + igErr.Error()
		case hyErr != nil:
			out.ErrorMessage = "HY OAS: " + hyErr.Error()
		default:
			out.ErrorMessage = "IG OAS: " + igErr.Error()
		}
		return out
	}
	now := deps.now()
	hy, hyOK := latestSeriesPoint(hyPoints)
	ig, igOK := latestSeriesPoint(igPoints)
	if !hyOK {
		out.FieldsMissing = append(out.FieldsMissing, "hy_oas")
	}
	if !igOK {
		out.FieldsMissing = append(out.FieldsMissing, "ig_oas")
	}
	if !hyOK && !igOK {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "credit spreads: no usable FRED observations"
		return out
	}
	if hyOK {
		out.HYOAS = new(hy.Value)
		out.HYOASQuality = officialDailyQuality(hy.Date, "FRED "+FREDSeriesHYOAS+" HY OAS")
		out.AsOfDate = hy.Date.Format("2006-01-02")
		if lagged, ok := LaggedSeriesPoint(hyPoints, 20); ok {
			chg := hy.Value - lagged.Value
			out.HY20DChange = &chg
		}
	}
	if igOK {
		out.IGOAS = new(ig.Value)
		out.IGOASQuality = officialDailyQuality(ig.Date, "FRED "+FREDSeriesIGOAS+" IG OAS")
		if out.AsOfDate == "" || ig.Date.Before(hy.Date) {
			out.AsOfDate = ig.Date.Format("2006-01-02")
		}
	}
	if hyOK && igOK {
		spread := hy.Value - ig.Value
		out.HYIGSpread = &spread
		out.SpreadQuality = officialDailyQuality(minTime(hy.Date, ig.Date), "HY OAS minus IG OAS")
	}
	if hyOK && igOK && hy.Date.Format("2006-01-02") != ig.Date.Format("2006-01-02") {
		out.FieldsMissing = append(out.FieldsMissing, "series_date_mismatch")
	}
	if out.HYOAS == nil {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "credit spreads: HY OAS missing; cannot band"
		return out
	}
	out.Status = statusForOfficialDaily(hy.Date, now)
	return out
}

func readSeriesPair(ctx context.Context, deps *Reader, leftID, rightID string, leftBudget, rightBudget time.Duration) ([]SeriesPoint, error, []SeriesPoint, error) {
	type result struct {
		id     string
		points []SeriesPoint
		err    error
	}
	ch := make(chan result, 2)
	fetchOne := func(seriesID string, budget time.Duration) {
		cctx, cancel := context.WithTimeout(ctx, budget)
		points, err := deps.officialSeries(cctx, seriesID)
		cancel()
		ch <- result{id: seriesID, points: points, err: err}
	}
	go fetchOne(leftID, leftBudget)
	go fetchOne(rightID, rightBudget)

	var leftPoints, rightPoints []SeriesPoint
	var leftErr, rightErr error
	for range 2 {
		select {
		case got := <-ch:
			if got.id == leftID {
				leftPoints, leftErr = got.points, got.err
			} else {
				rightPoints, rightErr = got.points, got.err
			}
		case <-ctx.Done():
			if leftErr == nil && leftPoints == nil {
				leftErr = ctx.Err()
			}
			if rightErr == nil && rightPoints == nil {
				rightErr = ctx.Err()
			}
			return leftPoints, leftErr, rightPoints, rightErr
		}
	}
	return leftPoints, leftErr, rightPoints, rightErr
}

const fundingStressNotes = "Funding stress proxy from the OFR FSI source set: 90-day AA financial commercial paper rate minus 13-week Treasury bill bank-discount rate. The commercial-paper leg comes from the Federal Reserve Commercial Paper Data Download Program; the bill leg comes from U.S. Treasury Daily Treasury Bill Rates. Units are basis points. Bands (funding_cp_tbill_v2): green below 25 bp, or at 25-75 bp without a rise; yellow when at or above 25 bp AND up at least 10 bp over the last five CP publications (amber is a transition, not a resting zone — the calm-level range spans rate regimes, and the v1 static band was amber on 26.6% of calm days in an 11-year replay); red at or above 75 bp regardless of trend. A missing five-publication change holds yellow at level rather than softening the warning. This is a slow daily funding/liquidity check that confirms rather than leads equity-driven stress. Confirmation gate: the 75 bp red level is the depth gate; a fresh red confirms after 1 session."

func readFundingStress(ctx context.Context, deps *Reader) rpc.RegimeFundingStress {
	out := rpc.RegimeFundingStress{
		Notes:  fundingStressNotes,
		Source: "Federal Reserve Commercial Paper DDP + U.S. Treasury Daily Treasury Bill Rates",
	}
	if deps == nil || deps.officialSeries == nil {
		out.Status = rpc.RegimeStatusUnavailable
		out.ErrorMessage = "funding stress: no official funding series fetcher configured"
		return out
	}
	cpPoints, cpErr, tbPoints, tbErr := readSeriesPair(ctx, deps, FREDSeriesCP3M, FREDSeriesTBill3M, officialSeriesBudget, treasurySeriesBudget)
	if cpErr != nil || tbErr != nil {
		out.Status = rpc.RegimeStatusError
		switch {
		case cpErr != nil && tbErr != nil:
			out.ErrorMessage = "CP 3M: " + cpErr.Error() + "; T-bill 3M: " + tbErr.Error()
		case cpErr != nil:
			out.ErrorMessage = "CP 3M: " + cpErr.Error()
		default:
			out.ErrorMessage = "T-bill 3M: " + tbErr.Error()
		}
		return out
	}
	now := deps.now()
	cp, cpOK := latestSeriesPoint(cpPoints)
	tb, tbOK := latestSeriesPointAtOrBefore(tbPoints, cp.Date, 3)
	if !cpOK {
		out.FieldsMissing = append(out.FieldsMissing, "cp_3m_rate")
	}
	if !tbOK {
		out.FieldsMissing = append(out.FieldsMissing, "tbill_3m_rate")
	}
	if !cpOK || !tbOK {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "funding stress: CP or T-bill observation missing; cannot compute spread"
		return out
	}
	out.CP3M = new(cp.Value)
	out.TBill3M = new(tb.Value)
	spread := (cp.Value - tb.Value) * 100
	out.SpreadBps = &spread
	// Spread five CP publications back, on the sparse leg's own dates with
	// the newest bill print at or before each one — the same join the
	// funding_cp_tbill_v2 calibration replay used.
	if cp5, ok := LaggedSeriesPoint(cpPoints, 5); ok {
		if bill5, ok := latestSeriesPointAtOrBefore(tbPoints, cp5.Date, 3); ok {
			prior := (cp5.Value - bill5.Value) * 100
			rise := spread - prior
			out.Change5Bps = &rise
		}
	}
	asOf := minTime(cp.Date, tb.Date)
	out.AsOfDate = asOf.Format("2006-01-02")
	out.CP3MQuality = officialDailyQuality(cp.Date, "Federal Reserve Commercial Paper DDP RIFSPPFAAD90_N.B")
	out.TBill3MQuality = officialDailyQuality(tb.Date, "U.S. Treasury Daily Treasury Bill Rates 13-week bank discount")
	out.SpreadQuality = officialDailyQuality(asOf, "90-day AA financial CP minus 13-week Treasury bill")
	if cp.Date.Format("2006-01-02") != tb.Date.Format("2006-01-02") {
		out.FieldsMissing = append(out.FieldsMissing, "series_date_mismatch")
	}
	out.Status = statusForOfficialDaily(asOf, now)
	return out
}

var usdJpyNotes = "USD/JPY exchange rate. Spec thresholds: stable or <1% weekly move (green); 1-2% weekly yen strength i.e. USD/JPY falling (yellow); >2% in 3 days or >3% in a week (red). Speed of move matters more than absolute level; August 2024 carry unwind played out in 3 sessions. Daemon returns last + close 7 trading days ago so the consumer can compute weekly_change_pct themselves. Source: IBKR CASH/IDEALPRO FX (Symbol=USD, Currency=JPY, SecType=CASH) — routed via the dotted-pair classifier. If the gateway has no live/frozen FX tick, the row falls back to the latest HMDS MIDPOINT daily close and reports Status=stale; it is unavailable only when both the tick and midpoint history are unusable. Confirmation gate: speed is the depth — a fresh >= 2% weekly yen move is eligible after 1 session." + roleNote(rpc.RegimeIndicatorUSDJPY)

// usdjpyLookbackDays is the calendar-day window passed to the HMDS
// history fetch. The weekly-change math needs only 8 bars; a full year
// also anchors the 52-week range context. Exactly 365 — see
// HYGLookbackDays for the duration-unit knee.
const usdjpyLookbackDays = 365

func readUSDJPY(ctx context.Context, deps *Reader) rpc.RegimeUSDJPY {
	out := rpc.RegimeUSDJPY{
		Symbol: "USD.JPY",
		Notes:  usdJpyNotes,
	}
	now := deps.now()

	// The snapshot seam subscribes "USD.JPY" by symbol, which
	// pkg/ibkr.classifySymbol routes to CASH/IDEALPRO/JPY (see commit
	// 6ac583c). A 0 result here means
	// either the gateway has no FX entitlement for this account or there
	// is no frozen tick to fall back on. Do not fabricate a live value;
	// if HMDS can provide daily MIDPOINT history below, rank from that as
	// stale daily context instead.
	fx := boundedSnapshot(ctx, deps, "USD.JPY", 5*time.Second)
	last, dt := fx.Price, fx.DataType

	// Latest and 7-trading-days-ago close. FX history uses MIDPOINT bars
	// (defaultHistoricalWhat for CASH). See usdjpyLookbackDays for
	// the calendar-day window's size.
	hctx, hcancel := context.WithTimeout(ctx, 20*time.Second)
	bars, err := deps.history(hctx, "USD.JPY", usdjpyLookbackDays)
	hcancel()
	var latestHistoryClose float64
	var latestHistoryQuality *rpc.Quality
	switch {
	case err != nil:
		warnDeps(deps, "regime: USD.JPY history fetch failed: %v", err)
	case len(bars) < 8:
		warnDeps(deps, "regime: USD.JPY history insufficient bars: got %d, need 8", len(bars))
	default:
		latest := bars[len(bars)-1]
		if latest.Close > 0 {
			latestHistoryClose = latest.Close
			latestHistoryQuality = DerivedQuality(historyBarAsOf(latest, now), "USD.JPY latest MIDPOINT daily close fallback")
		}
		// bars are oldest-first; pick the close from 7 trading days
		// before the most recent close.
		idx := len(bars) - 8
		if idx >= 0 {
			c7 := bars[idx].Close
			if c7 > 0 {
				out.Close7DAgo = new(c7)
				out.Close7DAgoQuality = DerivedQuality(historyBarAsOf(bars[idx], now), "USD.JPY MIDPOINT bar t-7")
			}
		}
	}

	if last > 0 {
		out.Last = new(last)
		out.LastQuality = firmTickQuality(fx.ObservedAt, deps.now(), dt, "USD.JPY CASH tick (IDEALPRO)")
		out.DataType = dt
	} else if latestHistoryClose > 0 {
		out.Last = new(latestHistoryClose)
		out.LastQuality = latestHistoryQuality
		out.DataType = freshnessDailyClose
	} else {
		out.Status = rpc.RegimeStatusUnavailable
		out.ErrorMessage = "USD.JPY: gateway delivered no FX tick and HMDS midpoint fallback was unavailable"
		return out
	}

	if out.Close7DAgo != nil && out.Last != nil {
		chg := (*out.Last - *out.Close7DAgo) / *out.Close7DAgo * 100
		out.WeeklyChange = &chg
	}
	if out.Last != nil {
		out.Range52W = range52WFromBars(bars, *out.Last, now)
	}

	if last > 0 && rpc.IsLiveDataType(dt) {
		out.Status = rpc.RegimeStatusOK
	} else {
		out.Status = rpc.RegimeStatusStale
	}
	if out.Close7DAgo == nil {
		out.FieldsMissing = append(out.FieldsMissing, "close_7d_ago")
	}
	if out.WeeklyChange == nil {
		out.FieldsMissing = append(out.FieldsMissing, "weekly_change_pct")
	}
	return out
}

// GammaNotes is what the gamma row says of its measure.
func GammaNotes() string {
	return "Combined SPY+SPX dealer gamma context. SPY and SPX are reported as separate per-index γ-zero readings because their price scales differ; the combined top level intentionally has no spot, zero_gamma, gap_pct, or gamma_sign. Regime thresholds are applied to each per_index entry: spot >2% above γ-zero is green/stabilizing, within ±2% is yellow/transition, and >2% below γ-zero is red/amplifying; when no crossing exists, a wholly long-γ sweep is green and a wholly short-γ sweep is red. The combined row uses per-index agreement and exposure weighting: both green => green, both red => red, a mixed book is red when the dominant/equal gamma exposure is red and yellow otherwise, no usable per-index profile => unranked. Methodology v3 (`bs-gamma-profile-v3-stickymoneyness-0dte-split`): BS gamma profile over 6 nearest non-0DTE-post-settlement expirations × the nearest 80 listed strikes per expiry inside the ±10% candidate window. The sweep reprices each leg's IV at the scenario-spot's moneyness via a per-expiry quadratic skew curve fitted at snapshot time — sticky-moneyness rather than sticky-IV. Curves that fail to fit fall back to sticky-IV for that expiry only and appear in `warning_details`. Each per-index envelope carries 0DTE, 1-7 DTE, and term γ-zero buckets because 0DTE flow can mask weekly/monthly positioning. Disclosure: the signed γ-zero applies the SqueezeMetrics-2017 \"dealers long calls, short puts\" convention, which the literature has materially deprecated since 2022 (SqueezeMetrics DDOI, SpotGamma TRACE, Glassnode taker-flow GEX). Treat the signed level as a regime hint; the dealer-hedging magnitude (`gamma_total_abs`, convention `sign-agnostic`) is a sign-convention agnostic gross gamma concentration read and is the more robust surface when customer-flow asymmetry is uncertain (e.g. covered-call ETF supply, autocallable hedging). When the gateway's model-computation engine is idle, the compute falls back to Black-Scholes Newton-Raphson on each option's bid/ask mid or prior-session close to back-solve IV; legs using the fallback are counted in derived_iv_legs. First regime call of an NY trading day auto-kicks the heavy compute; subsequent calls return the cached result. The envelope's summary, per_index, gamma_total_abs, and top_strikes are the primary agent/tooling surface. Confirmation gate: gamma is eligible only from a compute made during the current NY trading date with the gamma-weighted SPY/SPX gap at least 0.5% below gamma-zero (a wholly short-gamma profile is day-one eligible); a prior-date cache serves status=stale, stays visible, and is context only." + roleNote(rpc.RegimeIndicatorGammaZero)
}

// ----------------------------------------------------------------------------
// Helpers shared across the per-indicator fetchers.

func officialDailyQuality(date time.Time, source string) *rpc.Quality {
	return &rpc.Quality{
		AsOf:           date,
		FreshnessClass: rpc.FreshnessDerived,
		Confidence:     rpc.ConfidenceFirm,
		Source:         source,
	}
}

func statusForOfficialDaily(date time.Time, now time.Time) string {
	if date.IsZero() {
		return rpc.RegimeStatusError
	}
	if seriesObservationAge(date, now) > 7*24*time.Hour {
		return rpc.RegimeStatusStale
	}
	return rpc.RegimeStatusOK
}

func minTime(a, b time.Time) time.Time {
	if a.IsZero() {
		return b
	}
	if b.IsZero() || a.Before(b) {
		return a
	}
	return b
}

// ModelledQuality builds a Quality for a value produced by a model
// (currently only the gamma compute's zero-flip estimate). The Source
// field carries the method token so consumers can deep-link to the
// methodology disclosure without re-reading the spec doc.
func ModelledQuality(at time.Time, method string) *rpc.Quality {
	return &rpc.Quality{
		AsOf:           at,
		FreshnessClass: rpc.FreshnessModelled,
		Confidence:     rpc.ConfidenceProxy,
		Source:         method,
	}
}
