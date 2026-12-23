// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const (
	fredSeriesHYOAS = "BAMLH0A0HYM2"
	fredSeriesIGOAS = "BAMLC0A0CM"
)

var regimeOfficialSeriesBudget = 12 * time.Second
var regimeTreasurySeriesBudget = 30 * time.Second

const creditSpreadsNotes = "Cash credit spreads from official ICE BofA OAS series via FRED/St. Louis Fed: high-yield OAS (BAMLH0A0HYM2) and investment-grade corporate OAS (BAMLC0A0CM). Units are percentage points. Default heuristic bands use HY OAS: <4.0 green, 4.0-5.5 yellow, >5.5 red; a 20-observation HY OAS widening of >0.50 pp is mixed and >1.00 pp is stressed. This complements HYG/SPY: HYG is faster intraday, OAS is the official cash-credit close. Confirmation gate: the red levels are already deep, so a fresh red confirms after 1 session. This row is a stress witness: a current row opens an early warning by itself from its yellow widening step, before it is red; a yellow from the level alone does not."

func fetchRegimeCreditSpreads(ctx context.Context, deps *regimeDeps) rpc.RegimeCreditSpreads {
	out := rpc.RegimeCreditSpreads{
		Notes:  creditSpreadsNotes,
		Source: "FRED/St. Louis Fed official ICE BofA OAS series",
	}
	if deps == nil || deps.officialSeries == nil {
		out.Status = rpc.RegimeStatusUnavailable
		out.ErrorMessage = "credit spreads: no official series fetcher configured"
		return out
	}
	hyPoints, hyErr, igPoints, igErr := fetchRegimeSeriesPair(ctx, deps, fredSeriesHYOAS, fredSeriesIGOAS, regimeOfficialSeriesBudget, regimeOfficialSeriesBudget)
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
	now := time.Now()
	hy, hyOK := regimecore.LatestSeriesPoint(hyPoints)
	ig, igOK := regimecore.LatestSeriesPoint(igPoints)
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
		out.HYOASQuality = officialDailyQuality(hy.Date, "FRED "+fredSeriesHYOAS+" HY OAS")
		out.AsOfDate = hy.Date.Format("2006-01-02")
		if lagged, ok := regimecore.LaggedSeriesPoint(hyPoints, 20); ok {
			chg := hy.Value - lagged.Value
			out.HY20DChange = &chg
		}
	}
	if igOK {
		out.IGOAS = new(ig.Value)
		out.IGOASQuality = officialDailyQuality(ig.Date, "FRED "+fredSeriesIGOAS+" IG OAS")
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

func fetchRegimeSeriesPair(ctx context.Context, deps *regimeDeps, leftID, rightID string, leftBudget, rightBudget time.Duration) ([]regimecore.SeriesPoint, error, []regimecore.SeriesPoint, error) {
	type result struct {
		id     string
		points []regimecore.SeriesPoint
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

	var leftPoints, rightPoints []regimecore.SeriesPoint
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

func fetchRegimeFundingStress(ctx context.Context, deps *regimeDeps) rpc.RegimeFundingStress {
	out := rpc.RegimeFundingStress{
		Notes:  fundingStressNotes,
		Source: "Federal Reserve Commercial Paper DDP + U.S. Treasury Daily Treasury Bill Rates",
	}
	if deps == nil || deps.officialSeries == nil {
		out.Status = rpc.RegimeStatusUnavailable
		out.ErrorMessage = "funding stress: no official funding series fetcher configured"
		return out
	}
	cpPoints, cpErr, tbPoints, tbErr := fetchRegimeSeriesPair(ctx, deps, regimecore.FREDSeriesCP3M, regimecore.FREDSeriesTBill3M, regimeOfficialSeriesBudget, regimeTreasurySeriesBudget)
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
	now := regimeNow(deps)
	cp, cpOK := regimecore.LatestSeriesPoint(cpPoints)
	tb, tbOK := regimecore.LatestSeriesPointAtOrBefore(tbPoints, cp.Date, 3)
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
	if cp5, ok := regimecore.LaggedSeriesPoint(cpPoints, 5); ok {
		if bill5, ok := regimecore.LatestSeriesPointAtOrBefore(tbPoints, cp5.Date, 3); ok {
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

var usdJpyNotes = "USD/JPY exchange rate. Spec thresholds: stable or <1% weekly move (green); 1-2% weekly yen strength i.e. USD/JPY falling (yellow); >2% in 3 days or >3% in a week (red). Speed of move matters more than absolute level; August 2024 carry unwind played out in 3 sessions. Daemon returns last + close 7 trading days ago so the consumer can compute weekly_change_pct themselves. Source: IBKR CASH/IDEALPRO FX (Symbol=USD, Currency=JPY, SecType=CASH) — routed via the dotted-pair classifier. If the gateway has no live/frozen FX tick, the row falls back to the latest HMDS MIDPOINT daily close and reports Status=stale; it is unavailable only when both the tick and midpoint history are unusable. Confirmation gate: speed is the depth — a fresh >= 2% weekly yen move is eligible after 1 session." + regimeRoleNote(rpc.RegimeIndicatorUSDJPY)

// USDJPYLookbackDays is the calendar-day window passed to the HMDS
// history fetch. The weekly-change math needs only 8 bars; a full year
// also anchors the 52-week range context. Exactly 365 — see
// HYGLookbackDays for the duration-unit knee.
const USDJPYLookbackDays = 365

func fetchRegimeUSDJPY(ctx context.Context, deps *regimeDeps) rpc.RegimeUSDJPY {
	out := rpc.RegimeUSDJPY{
		Symbol: "USD.JPY",
		Notes:  usdJpyNotes,
	}
	now := regimeNow(deps)

	// The snapshot seam subscribes "USD.JPY" by symbol, which
	// pkg/ibkr.classifySymbol routes to CASH/IDEALPRO/JPY (see commit
	// 6ac583c). A 0 result here means
	// either the gateway has no FX entitlement for this account or there
	// is no frozen tick to fall back on. Do not fabricate a live value;
	// if HMDS can provide daily MIDPOINT history below, rank from that as
	// stale daily context instead.
	fx := boundedSnapshot(ctx, deps, "USD.JPY", 5*time.Second)
	last, dt := fx.price, fx.dataType

	// Latest and 7-trading-days-ago close. FX history uses MIDPOINT bars
	// (defaultHistoricalWhat for CASH). See USDJPYLookbackDays for
	// the calendar-day window's size.
	hctx, hcancel := context.WithTimeout(ctx, 20*time.Second)
	bars, err := deps.history(hctx, "USD.JPY", USDJPYLookbackDays)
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
			latestHistoryQuality = derivedQuality(regimecore.HistoryBarAsOf(latest, now), "USD.JPY latest MIDPOINT daily close fallback")
		}
		// bars are oldest-first; pick the close from 7 trading days
		// before the most recent close.
		idx := len(bars) - 8
		if idx >= 0 {
			c7 := bars[idx].Close
			if c7 > 0 {
				out.Close7DAgo = new(c7)
				out.Close7DAgoQuality = derivedQuality(regimecore.HistoryBarAsOf(bars[idx], now), "USD.JPY MIDPOINT bar t-7")
			}
		}
	}

	if last > 0 {
		out.Last = new(last)
		out.LastQuality = regimecore.FirmTickQuality(fx.observedAt, regimeNow(deps), dt, "USD.JPY CASH tick (IDEALPRO)")
		out.DataType = dt
	} else if latestHistoryClose > 0 {
		out.Last = new(latestHistoryClose)
		out.LastQuality = latestHistoryQuality
		out.DataType = regimecore.FreshnessDailyClose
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
		out.Range52W = regimecore.Range52WFromBars(bars, *out.Last, now)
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

var gammaNotes = "Combined SPY+SPX dealer gamma context. SPY and SPX are reported as separate per-index γ-zero readings because their price scales differ; the combined top level intentionally has no spot, zero_gamma, gap_pct, or gamma_sign. Regime thresholds are applied to each per_index entry: spot >2% above γ-zero is green/stabilizing, within ±2% is yellow/transition, and >2% below γ-zero is red/amplifying; when no crossing exists, a wholly long-γ sweep is green and a wholly short-γ sweep is red. The combined row uses per-index agreement and exposure weighting: both green => green, both red => red, a mixed book is red when the dominant/equal gamma exposure is red and yellow otherwise, no usable per-index profile => unranked. Methodology v3 (`bs-gamma-profile-v3-stickymoneyness-0dte-split`): BS gamma profile over 6 nearest non-0DTE-post-settlement expirations × the nearest 80 listed strikes per expiry inside the ±10% candidate window. The sweep reprices each leg's IV at the scenario-spot's moneyness via a per-expiry quadratic skew curve fitted at snapshot time — sticky-moneyness rather than sticky-IV. Curves that fail to fit fall back to sticky-IV for that expiry only and appear in `warning_details`. Each per-index envelope carries 0DTE, 1-7 DTE, and term γ-zero buckets because 0DTE flow can mask weekly/monthly positioning. Disclosure: the signed γ-zero applies the SqueezeMetrics-2017 \"dealers long calls, short puts\" convention, which the literature has materially deprecated since 2022 (SqueezeMetrics DDOI, SpotGamma TRACE, Glassnode taker-flow GEX). Treat the signed level as a regime hint; the dealer-hedging magnitude (`gamma_total_abs`, convention `sign-agnostic`) is a sign-convention agnostic gross gamma concentration read and is the more robust surface when customer-flow asymmetry is uncertain (e.g. covered-call ETF supply, autocallable hedging). When the gateway's model-computation engine is idle, the compute falls back to Black-Scholes Newton-Raphson on each option's bid/ask mid or prior-session close to back-solve IV; legs using the fallback are counted in derived_iv_legs. First regime call of an NY trading day auto-kicks the heavy compute; subsequent calls return the cached result. The envelope's summary, per_index, gamma_total_abs, and top_strikes are the primary agent/tooling surface. Confirmation gate: gamma is eligible only from a compute made during the current NY trading date with the gamma-weighted SPY/SPX gap at least 0.5% below gamma-zero (a wholly short-gamma profile is day-one eligible); a prior-date cache serves status=stale, stays visible, and is context only." + regimeRoleNote(rpc.RegimeIndicatorGammaZero)

func fetchRegimeGamma(ctx context.Context, s *Server) rpc.RegimeGammaZero {
	out := rpc.RegimeGammaZero{Notes: gammaNotes}
	// Reuse the existing handler: daemon startup normally prewarms the cache,
	// and kickOrJoin owns any needed RTH refresh. WaitMs=0 returns the served
	// last-good immediately while a 15-minute soft-TTL refresh runs behind it;
	// without a last-good it returns the current cold/computing state.
	envelope, err := s.handleGammaZeroSPX(ctx, &rpc.Request{
		Method: rpc.MethodGammaZeroSPX,
		Params: json.RawMessage(`{}`),
	})
	if err != nil {
		out.Status = rpc.RegimeStatusError
		out.Envelope = rpc.GammaZeroSPXResult{Status: rpc.GammaZeroStatusError, Error: err.Error()}
		return out
	}
	out.Envelope = *envelope
	switch envelope.Status {
	case rpc.GammaZeroStatusReady:
		out.Status = rpc.RegimeStatusOK
		// Cadence-relative staleness: gamma is intraday-capable during
		// option RTH and its inputs roll at the open (the cached profile
		// still contains the prior day's now-expired 0DTE exposure), so a
		// compute from a prior NY TRADING DATE is overdue — status stale,
		// band still visible for awareness, never confirmation-eligible.
		// A Friday-evening compute read on Saturday stays fresh: no newer
		// observation can exist until Monday. This closes the path where a
		// 22:19-prior-evening cache confirmed "contemporaneous" stress.
		if envelope.Result != nil && !envelope.Result.AsOf.IsZero() &&
			regimecore.NYTradingSessionKey(regimecore.NYTime(envelope.Result.AsOf)) != regimecore.NYTradingSessionKey(regimecore.NYDateNow()) {
			out.Status = rpc.RegimeStatusStale
		}
		if envelope.Result != nil {
			// Both scalars derive from the same compute, so AsOf is the
			// compute's completion timestamp. ZeroGamma is modelled (the
			// BS sweep's interpolation); GammaTotalAbs is the firmer
			// sign-agnostic notional aggregated from OI+IV observations
			// — still an estimate because per-leg coverage varies.
			//
			// When DerivedIVLegs == PricedLegCount, every IV in the compute came
			// from the BS-IV Newton-Raphson fallback against option quote
			// mids or prior-session closes. The Source string disclosure
			// surfaces that to the --explain reader without making the
			// fallback look like a live model tick.
			source := envelope.Result.Method
			if r := envelope.Result; r.DerivedIVLegs > 0 && r.DerivedIVLegs == r.PricedLegCount {
				source = r.Method + " · BS-IV from option quote/close fallback"
			}
			out.ZeroGammaQuality = modelledQuality(gammaInputAsOf(envelope.Result), source)
			out.GammaTotalAbsQuality = derivedQuality(envelope.Result.AsOf, "BS-sweep |Γ|·OI·spot²")
			if envelope.Result.Scope != rpc.GammaZeroScopeCombined {
				out.HorizonAgreement = classifyHorizonAgreement(envelope.Result)
			}
		}
	case rpc.GammaZeroStatusComputing:
		out.Status = rpc.RegimeStatusComputing
	case rpc.GammaZeroStatusCold:
		// Cold means no usable last-good exists and no compute is in flight.
		// Automatic refresh is deliberately not due off-hours, so map it to
		// Unavailable just as breadth maps its own cold state below.
		out.Status = rpc.RegimeStatusUnavailable
	case rpc.GammaZeroStatusError:
		out.Status = rpc.RegimeStatusError
	default:
		out.Status = rpc.RegimeStatusError
	}
	return out
}

var breadthNotes = "S&P 500 constituent breadth, method constituent-fanout-50/200dma+nh-v3: 50- and 200-session SMA participation plus latest close versus the preceding 252 closes. Each measurement discloses its own coverage. Missing history is unavailable, not zero. Refresh follows the equity close plus a 35-minute settle pad. Existing 50-DMA bands are >55 green, 40–55 yellow, <40 red; eligibility requires <=38% for two sessions or <=30% on day one. Secondary breadth adds context without changing policy." + regimeRoleNote(rpc.RegimeIndicatorBreadth)

func fetchRegimeBreadth(ctx context.Context, s *Server) rpc.RegimeBreadth {
	out := rpc.RegimeBreadth{Notes: breadthNotes}
	envelope, err := s.handleBreadthSPX(ctx, &rpc.Request{
		Method: rpc.MethodBreadthSPX,
		Params: json.RawMessage(`{}`),
	})
	if err != nil {
		out.Status = rpc.RegimeStatusError
		return out
	}
	out.Envelope = *envelope

	// State on the envelope is the single source of truth — replaces
	// the pre-v0.27.3 side-channel that called s.breadth.IsRefreshing()
	// separately and tried to disambiguate (value==0 AND history==[])
	// heuristically. A warm refresh keeps the last good snapshot ranked
	// as ready and exposes progress through envelope.Refreshing.
	switch envelope.State {
	case rpc.BreadthStateComputing:
		out.Status = rpc.RegimeStatusComputing
		return out
	case rpc.BreadthStateCold:
		out.Status = rpc.RegimeStatusUnavailable
		return out
	}
	// "ready" and "degraded" both carry a populated envelope — degraded
	// means the engine serves its last-good snapshot while below-coverage
	// refreshes keep retrying, which is a freshness question, not a
	// missing-data one. The session check below stamps it stale when the
	// snapshot is genuinely behind.

	// The value is computed (not a live gateway tick). derivedQuality
	// is the right shelf — it tags FreshnessClass=derived,
	// Confidence=estimate so renderers don't mistake this for a
	// firm-tick reading.
	out.ValueQuality = derivedQuality(envelope.AsOf, envelope.Method)
	// Echo the five sub-fields onto the regime row so a consumer
	// doesn't have to dig into the nested envelope for the standard
	// breadth view that informs the band.
	out.PctAbove50DMA = envelope.PctAbove50DMA
	out.PctAbove200DMA = envelope.PctAbove200DMA
	out.NewHighsToday = envelope.NewHighsToday
	out.NewLowsToday = envelope.NewLowsToday
	out.NetNewHighsPct = envelope.NetNewHighsPct
	out.Status = rpc.RegimeStatusOK
	// Staleness is session-based. A Friday close remains current
	// through the weekend and until Monday's post-close refresh window;
	// the wall-clock AsOf is only a fallback for older envelopes that
	// predate SessionKey on the wire.
	if breadthEnvelopeStale(envelope, time.Now()) {
		out.Status = rpc.RegimeStatusStale
	}
	return out
}

func breadthEnvelopeStale(envelope *rpc.BreadthSPXResult, now time.Time) bool {
	if envelope == nil {
		return true
	}
	if envelope.SessionKey != "" {
		return envelope.SessionKey != spx.CompletedSessionKey(now)
	}
	return now.Sub(envelope.AsOf) > 30*time.Hour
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
	if regimecore.SeriesObservationAge(date, now) > 7*24*time.Hour {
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

// warnDeps is the per-deps log shim. Production deps wire logWarnf to
// the daemon logger; tests inject a capture closure; nil is a no-op
// for the rare caller that doesn't care.
func warnDeps(d *regimeDeps, format string, args ...any) {
	if d == nil || d.logWarnf == nil {
		return
	}
	// An input the broker refuses is named in the publication
	// (regimecore.GapWarnings), not logged as a fault on every refresh.
	for _, arg := range args {
		if err, ok := arg.(error); ok && brokerRefusal(err) != nil {
			return
		}
	}
	d.logWarnf(format, args...)
}

// regimeDependencyWarnf is the production logWarnf. A regime input that fails
// while the gateway outage owner holds an incident (transport loss, pending
// dial, backend-link loss and its restore settle) is that outage's symptom:
// it logs at debug through logGatewayDependency and warns otherwise: 3 of 4
// regime dependency warnings once landed within 10 s of a backend-link loss
// the connector had already announced. Dependents of an owned outage log
// through the owner.
func (s *Server) regimeDependencyWarnf(format string, args ...any) {
	if s.logGatewayDependency(fmt.Sprintf(format, args...)) || s.logger == nil {
		return
	}
	s.logger.Warnf(format, args...)
}

// derivedQuality builds a Quality for a value computed from historical
// bars (e.g. a 50-day SMA or a 252-bar max). The freshness class is
// "derived" because the value reflects the most recent close anchoring
// the bar fetch, not a live tick; confidence is "estimate" — a fallback
// when a firm tick was unavailable or always-derived by methodology.
func derivedQuality(at time.Time, source string) *rpc.Quality {
	return &rpc.Quality{
		AsOf:           at,
		FreshnessClass: rpc.FreshnessDerived,
		Confidence:     rpc.ConfidenceEstimate,
		Source:         source,
	}
}

// modelledQuality builds a Quality for a value produced by a model
// (currently only the gamma compute's zero-flip estimate). The Source
// field carries the method token so consumers can deep-link to the
// methodology disclosure without re-reading the spec doc.
func modelledQuality(at time.Time, method string) *rpc.Quality {
	return &rpc.Quality{
		AsOf:           at,
		FreshnessClass: rpc.FreshnessModelled,
		Confidence:     rpc.ConfidenceProxy,
		Source:         method,
	}
}

// regimeSettledHistory is sym's daily bars with any bar of a session not yet
// settled left out (settledBars, the regime gate's rule).
func regimeSettledHistory(ctx context.Context, deps *regimeDeps, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
	if deps.settledHistory != nil {
		return deps.settledHistory(ctx, sym, days)
	}
	bars, err := deps.history(ctx, sym, days)
	now := regimeNow(deps)
	return settledBarsAt(bars, now, now), err
}

// averageClose returns the simple average of the last N daily closes
// from a bars slice (oldest-first). Returns 0 if the slice has
// fewer than N rows so the caller can distinguish "computed" from
// "insufficient data."
func averageClose(bars []ibkrlib.HistoricalBar, n int) float64 {
	if len(bars) < n {
		return 0
	}
	sum := 0.0
	tail := bars[len(bars)-n:]
	for _, b := range tail {
		sum += b.Close
	}
	return sum / float64(n)
}

// averageRun is the current run of closes on one side of their n-close
// average, each close against the average that includes it and on the row's
// own rule (at or above reads above). Nil when the bars do not reach back to
// the close that started the run, so a since date is never a guess.
func averageRun(bars []ibkrlib.HistoricalBar, n int) *rpc.RegimeAverageRun {
	side := func(i int) string {
		if bars[i].Close >= averageClose(bars[:i+1], n) {
			return "above"
		}
		return "below"
	}
	last := len(bars) - 1
	if last < n {
		return nil
	}
	want := side(last)
	start := last
	for start > n-1 && side(start-1) == want {
		start--
	}
	if start == n-1 {
		return nil
	}
	since, through := regimecore.HistoryBarSessionDate(bars[start]), regimecore.HistoryBarSessionDate(bars[last])
	if since == "" || through == "" {
		return nil
	}
	return &rpc.RegimeAverageRun{Side: want, Since: since, Sessions: last - start + 1, Through: through}
}

// maxHigh returns the largest High over the last N daily bars
// (oldest-first). If the slice has fewer than N rows the whole slice
// is scanned — partial data is still useful for the 52w-high fallback
// where the indicator needs a best-effort upper bound. Returns 0 only
// on an empty slice.
func maxHigh(bars []ibkrlib.HistoricalBar, n int) float64 {
	if len(bars) == 0 {
		return 0
	}
	tail := bars
	if len(bars) > n {
		tail = bars[len(bars)-n:]
	}
	hi := 0.0
	for _, b := range tail {
		if b.High > hi {
			hi = b.High
		}
	}
	return hi
}

// classifyHorizonAgreement compares the gamma compute's three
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
func classifyHorizonAgreement(c *rpc.GammaZeroComputed) string {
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
