// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"math"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/dailybars"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// averageRun is the current run of closes on one side of their n-close
// average, each close against the average that includes it and on the row's
// own rule (at or above reads above). Nil when the bars do not reach back to
// the close that started the run, so a since date is never a guess.
func averageRun(bars []ibkrlib.HistoricalBar, n int) *rpc.RegimeAverageRun {
	side := func(i int) string {
		if bars[i].Close >= dailybars.AverageClose(bars[:i+1], n) {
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
	since, through := HistoryBarSessionDate(bars[start]), HistoryBarSessionDate(bars[last])
	if since == "" || through == "" {
		return nil
	}
	return &rpc.RegimeAverageRun{Side: want, Since: since, Sessions: last - start + 1, Through: through}
}

const vixTermNotes = "VIX (30-day implied vol) divided by VIX3M (3-month implied vol). Spec thresholds: <0.92 green (healthy contango), 0.92-1.00 yellow (flattening), >1.00 red (backwardation — acute stress pricing). Signal requires sustained inversion over 2-3 sessions, not a single Fed-day spike. Confirmation gate: a red may confirm stress only after 2 consecutive NY trading sessions of inversion (or ratio >= 1.05 day one) on a fresh same-session tick; earlier or stale reds are provisional and warn only. In session VIX3M comes from the gateway; outside Cboe's publication window the served VIX3M is Cboe's official dated close, and comparing it against the gateway's own reading (vix3m_cross_check) is what makes a stuck or lapsed index subscription visible — an uncorroborated or contradicted leg reads overdue, never not_due. On official non-trading dates the VIX day-change fields are pinned to the official daily closes of the last two completed sessions (vix_change_basis names them); frozen weekend prints and reset prev-close anchors never serve as day-change inputs."

// officialVIX3MClose is Cboe's latest published VIX3M daily close. problem
// carries why there is none, for the caller to log — this value crosses a
// goroutine boundary, and every other Reader callback is invoked from the
// fetcher's own goroutine.
type officialVIX3MClose struct {
	value   float64
	date    time.Time
	ok      bool
	problem string
}

// fetchOfficialVIX3MClose reads Cboe's published VIX3M series. Failure is not
// an error for the caller: the row still has the gateway leg, and the missing
// corroboration is reported through the cross-check verdict instead.
func fetchOfficialVIX3MClose(ctx context.Context, deps *Reader) officialVIX3MClose {
	if deps == nil || deps.vix3mSeries == nil {
		return officialVIX3MClose{problem: "no Cboe official VIX3M series fetcher configured"}
	}
	cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	points, err := deps.vix3mSeries(cctx)
	if err != nil {
		return officialVIX3MClose{problem: "Cboe official VIX3M close unavailable: " + err.Error()}
	}
	latest, ok := latestSeriesPoint(points)
	if !ok || latest.Value <= 0 {
		return officialVIX3MClose{problem: "Cboe official VIX3M file carried no usable observation"}
	}
	return officialVIX3MClose{value: latest.Value, date: latest.Date, ok: true}
}

// resolveVIX3MOffWindow settles the served VIX3M leg once dissemination has
// stopped, and records what the two independent sources establish about it.
//
// The broker keeps answering off-window whatever the value's real age: in
// frozen mode it re-sends its last known print on request, and an index carries
// no trade timestamp to date it with. So a lapsed entitlement or a stale
// contract id looks exactly like a healthy quiet market. Cboe's close is dated,
// which makes it both the better leg and the only way to catch a broker leg
// that has stopped tracking the index.
//
// Cboe publishes after the session, so between the close and publication the
// official file still holds the previous session. There the broker leg stands
// in — bounded to exactly one session, since a file more than one session
// behind is a lapsed source, not a slow one.
//
// The row's status is deliberately untouched here: an official close is
// end-of-day evidence and must never reach the confirmable freshness a live
// same-session tick earns. The caller lands every off-window row on stale.
func resolveVIX3MOffWindow(row *rpc.RegimeVIXTerm, official officialVIX3MClose, now time.Time) {
	if row == nil {
		return
	}
	lastStart, lastEnd, ok := vix3mLastDisseminationWindow(now)
	if !ok {
		// Outside embedded calendar coverage there is no window to date a
		// close against; the cadence classifier already reads overdue.
		return
	}
	if official.ok {
		row.VIX3MOfficial = new(official.value)
		row.VIX3MOfficialDate = official.date.Format("2006-01-02")
	}
	lastSession := lastStart.Format("2006-01-02")
	switch {
	case official.ok && row.VIX3MOfficialDate == lastSession:
		gateway := row.VIX3M
		row.VIX3MGatewayLast = gateway
		row.VIX3M = new(official.value)
		row.VIX3MSource = rpc.VIX3MSourceOfficial
		row.VIX3MQuality = &rpc.Quality{
			AsOf:           lastEnd,
			FreshnessClass: rpc.FreshnessDerived,
			Confidence:     rpc.ConfidenceFirm,
			Source:         "Cboe official VIX3M close " + lastSession,
		}
		switch {
		case gateway == nil:
			row.VIX3MCrossCheck = rpc.VIX3MCrossCheckOfficialOnly
		case math.Abs(*gateway-official.value) <= vix3mCrossSourceTolerance:
			row.VIX3MCrossCheck = rpc.VIX3MCrossCheckAgree
		default:
			row.VIX3MCrossCheck = rpc.VIX3MCrossCheckDisagree
		}
	case official.ok && row.VIX3MOfficialDate == previousVIX3MSessionDate(lastStart):
		row.VIX3MCrossCheck = rpc.VIX3MCrossCheckPendingPublication
	default:
		row.VIX3MCrossCheck = rpc.VIX3MCrossCheckUnverified
	}
}

// previousVIX3MSessionDate is the session one publication window before the one
// starting at lastStart. Reading the calendar a second before that start makes
// the session before it the "last completed" one.
func previousVIX3MSessionDate(lastStart time.Time) string {
	start, _, ok := vix3mLastDisseminationWindow(lastStart.Add(-time.Second))
	if !ok {
		return ""
	}
	return start.Format("2006-01-02")
}

// CarryVIXTerm repairs a VIX term row that lost only its VIX3M leg
// to a fetch timeout. Blanking the row over one missed poll of a thin index
// costs the whole vol cluster, and the missed poll says nothing about the live
// VIX leg beside it.
//
// Two bounds, one per side of the publication window. Outside it VIX3M cannot
// have changed, so the previous print is still the newest value that exists,
// bounded to the most recently completed window — anything older is a dead
// subscription rather than a slow one. Inside it a missed poll is a failed
// refresh, so the carry holds only while the print is from this window and
// still inside the agreed tolerance, and the row is stale, not not_due: it
// bands and stays visible but can never confirm.
//
// Off-window this is the third tier, reached only when Cboe has not published
// the last completed window either — exactly the evening gap the official close
// cannot cover. A carried leg is still uncorroborated, so it keeps whatever
// cross-check verdict this snapshot's official evidence produced.
func CarryVIXTerm(res, prev *rpc.RegimeSnapshotResult, now time.Time) bool {
	if res == nil || prev == nil {
		return false
	}
	row := &res.VIXTermStructure
	if row.Status != rpc.RegimeStatusError || row.VIX == nil || row.VIX3M != nil {
		return false
	}
	carried := prev.VIXTermStructure
	if carried.VIX3M == nil || *carried.VIX3M <= 0 || carried.VIX3MQuality == nil {
		return false
	}
	if VIX3MDisseminating(marketcal.NYTime(now)) {
		candidate := *row
		candidate.VIX3M = carried.VIX3M
		candidate.VIX3MQuality = carried.VIX3MQuality
		candidate.VIX3MAnchorVIX = carried.VIX3MAnchorVIX
		if !vix3mCarryWithinTolerance(candidate, marketcal.NYTime(now)) {
			return false
		}
	} else {
		start, _, ok := vix3mLastDisseminationWindow(now)
		if !ok || carried.VIX3MQuality.AsOf.Before(start) {
			return false
		}
	}
	quality := *carried.VIX3MQuality
	quality.Source += " · carried, no tick within budget"
	ratio := *row.VIX / *carried.VIX3M
	row.VIX3M = carried.VIX3M
	row.VIX3MQuality = &quality
	row.VIX3MSource = rpc.VIX3MSourceGateway
	row.VIX3MAnchorVIX = carried.VIX3MAnchorVIX
	row.Ratio = &ratio
	row.DataType = rpc.MarketDataFrozen
	row.Status = rpc.RegimeStatusStale
	row.ErrorMessage = ""
	return true
}

func readVIXTerm(ctx context.Context, deps *Reader) rpc.RegimeVIXTerm {
	out := rpc.RegimeVIXTerm{Notes: vixTermNotes}
	now := deps.now()

	// Cboe publishes closes, so its file only settles the leg once dissemination
	// has stopped; fetching it in session would be pure traffic and would log an
	// unreachable source nothing was going to read. One evaluation of the window
	// drives both the fetch and the resolution, so a snapshot spanning the
	// boundary cannot decide the two halves differently. The read is plain HTTP
	// with no bearing on the gateway legs, so it runs alongside them rather than
	// after: serialising it would add its budget to a row that already spends 13s.
	// The goroutine touches no other dep and does not log — a background failure
	// is reported once, by this fetcher, after the join.
	offWindow := !VIX3MDisseminating(marketcal.NYTime(now))
	officialCh := make(chan officialVIX3MClose, 1)
	if offWindow {
		go func() { officialCh <- fetchOfficialVIX3MClose(ctx, deps) }()
	}

	// VIX itself usually delivers a live mark (tick 37) even off-hours.
	// VIX3M is a thinner CBOE index whose calculation only updates with
	// active SPX option flow; pre-open it routinely emits no live ticks
	// at all and the snapshot helper falls back to the previous
	// regular-session close (tick 9) so the ratio still ranks. The
	// data-type field then reports "prev_close", whatever the feed, so
	// the row is ranked and shown as an old value, never as a live one.
	vixQ := boundedSnapshot(ctx, deps, "VIX", 5*time.Second)
	// VIX day-change anchor. Trading dates: populate as soon as tick 9
	// lands alongside a live print — independent of whether VIX3M
	// arrives, and ahead of the no-tick early return, so the dashboard
	// header stays useful when the ratio leg fails. Closed dates: pin to
	// official closes (see the closed-date pinning block above) — the
	// frozen print and the tick-9 anchor may each have reset
	// independently since the last session.
	if state, reason, _ := rpc.TapeSessionFor(now); state == rpc.TapeSessionClosedDate {
		if pin, ok := closedDateTapePin(ctx, deps, "VIX", now, reason); ok {
			out.VIXPrevClose = new(pin.prev)
			chg := (pin.last - pin.prev) / pin.prev * 100
			out.VIXChangePct = &chg
			out.VIXChangeBasis = pin.basis
		} else {
			out.FieldsMissing = append(out.FieldsMissing, "vix_day_change")
		}
	} else if vixQ.DataType == rpc.MarketDataPrevClose {
		// The price is the anchor itself: there is no change to state.
		out.FieldsMissing = append(out.FieldsMissing, "vix_day_change")
	} else if vixQ.Price > 0 && vixQ.PrevClose > 0 {
		out.VIXPrevClose = new(vixQ.PrevClose)
		chg := (vixQ.Price - vixQ.PrevClose) / vixQ.PrevClose * 100
		out.VIXChangePct = &chg
	}
	if vixQ.Price <= 0 {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "VIX: no spot tick"
		return out
	}
	// 8 s budget (vs 5 s for VIX) because VIX3M is a much thinner
	// CBOE index: off-hours the gateway sometimes takes longer than
	// the VIX leg to push the close tick, and 5 s reliably lost it on
	// cold-frozen-mode calls even with a warm contract cache. 8 s
	// matches the SPY 52w-high budget for the same reason.
	vix3mQ := boundedSnapshot(ctx, deps, "VIX3M", 8*time.Second)
	if vix3mQ.Price > 0 {
		out.VIX3M = new(vix3mQ.Price)
		out.VIX3MQuality = vix3mTickQuality(vix3mQ.ObservedAt, deps.now(), vix3mQ.DataType)
		out.VIX3MSource = rpc.VIX3MSourceGateway
	}
	if offWindow {
		official := <-officialCh
		if official.problem != "" {
			warnDeps(deps, "regime: %s", official.problem)
		}
		resolveVIX3MOffWindow(&out, official, now)
	}

	out.VIX = new(vixQ.Price)
	out.VIXQuality = firmTickQuality(vixQ.ObservedAt, deps.now(), vixQ.DataType, "VIX tick")
	if out.VIX3M == nil {
		// One arm of the pair is enough to be informative, but the
		// ratio cannot be computed; surface VIX alone with an
		// error_message so the consumer knows the ratio is missing.
		out.DataType = vixQ.DataType
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "VIX3M: no tick within budget (thin CBOE index, common off-hours)"
		if offWindow {
			out.ErrorMessage += " and no Cboe official close for the last completed session"
		}
		return out
	}
	// Anchor the pair only when both legs are live gateway observations: a
	// frozen leg, or an official close standing in for one, was observed when
	// this VIX print did not exist, so it anchors nothing.
	if out.VIX3MSource == rpc.VIX3MSourceGateway &&
		rpc.IsLiveDataType(vix3mQ.DataType) && rpc.IsLiveDataType(vixQ.DataType) {
		out.VIX3MAnchorVIX = new(vixQ.Price)
	}

	r := vixQ.Price / *out.VIX3M
	out.Ratio = &r
	if out.VIX3MSource == rpc.VIX3MSourceOfficial {
		// An end-of-day close is frozen evidence by construction, whatever
		// mode the gateway happened to report for its own leg.
		out.DataType = rpc.MarketDataFrozen
		out.Status = rpc.RegimeStatusStale
		return out
	}
	// The ratio is only as fresh as the staler leg. Both must be live
	// to call the whole row "live".
	out.DataType = vixQ.DataType
	if !rpc.IsLiveDataType(vix3mQ.DataType) {
		out.DataType = vix3mQ.DataType
	}
	if rpc.IsLiveDataType(out.DataType) {
		out.Status = rpc.RegimeStatusOK
	} else {
		out.Status = rpc.RegimeStatusStale
	}
	return out
}

const volOfVolNotes = "VVIX (Cboe VIX-of-VIX) from Cboe's official daily VVIX time series. Bands (vvix_daily_v3): green below 90, or at 90-120 without upward motion; yellow when at or above 90 AND risen at least 3% over the last 5 sessions (amber is a transition, not a resting zone — VVIX's structural floor sits near 85-90, and the v1 static band was amber on 47% of calm days in a 10-year replay); red at or above 120 regardless of trend, held until a close below 115. A missing 5-session change holds yellow at level rather than softening the warning. This is an evidence-balance input, not a volatility forecast; use with VIX term structure because both live in the equity-vol cluster and can disagree. Confirmation gate: a red is at 120 or more on its first session, the gate's day-one depth, so it is eligible at once on a current official close; a red held between 115 and 120 keeps that eligibility."

func readVolOfVol(ctx context.Context, deps *Reader) rpc.RegimeVolOfVol {
	out := rpc.RegimeVolOfVol{
		Symbol: "VVIX",
		Notes:  volOfVolNotes,
		Source: "Cboe official VVIX daily time series",
	}
	if deps == nil || deps.vvixSeries == nil {
		out.Status = rpc.RegimeStatusUnavailable
		out.ErrorMessage = "VVIX: no official series fetcher configured"
		return out
	}
	cctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	points, err := deps.vvixSeries(cctx)
	cancel()
	if err != nil {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "VVIX: " + err.Error()
		return out
	}
	latest, ok := latestSeriesPoint(points)
	if !ok || latest.Value <= 0 {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "VVIX: no usable observation"
		return out
	}
	out.Last = new(latest.Value)
	out.AsOfDate = latest.Date.Format("2006-01-02")
	out.ValueQuality = officialDailyQuality(latest.Date, "Cboe VVIX daily close")
	if lagged, ok := LaggedSeriesPoint(points, 20); ok && lagged.Value > 0 {
		chg := (latest.Value - lagged.Value) / lagged.Value * 100
		out.Change20D = &chg
	}
	if lagged, ok := LaggedSeriesPoint(points, 5); ok && lagged.Value > 0 {
		chg := (latest.Value - lagged.Value) / lagged.Value * 100
		out.Change5D = &chg
	}
	out.Range52W = range52WFromSeries(points, latest.Value, deps.now())
	out.Status = statusForOfficialDaily(latest.Date, deps.now())
	return out
}

var hygSpyNotes = "HYG (high-yield corporate bond ETF) vs SPY context. Spec thresholds: green when HYG is above its 50-day SMA; yellow when HYG breaks below its 50-day SMA; red when HYG is below its 50-day SMA while SPY remains within 3% of its 52-week high. Use the row's streak.sessions to distinguish an early one-session divergence from a sustained 5+ session credit downtrend. Observation window 2-4 weeks; single-day moves are noise. Confirmation gate: a red is eligible only when HYG is at least 0.25% below the 50DMA for 2 sessions (or 1.0% below day one); the band is judged on settled daily closes only: HYG's latest settled close (hyg_close) against the mean of the 50 settled closes to it, and SPY's close of the same session (spy_close) against its highest high over the 252 settled sessions to it (spy_close_52w_high); a bar of a session not yet settled is never read, by the regime gate's own rule. hyg_price, spy_price and spy_52w_high are the live quotes, shown and never banded. When the live HYG spot is unavailable the row is marked stale. On official non-trading dates the SPY day-change fields are pinned to the official daily closes of the last two completed sessions (spy_change_basis names them), so a closed-date header shows the last completed session's true change, never a drifted weekend anchor. Exit rule: once red, the row stays red until HYG closes at or above its 50-day average, even after SPY falls more than 3% from its high (red_held says so; streak.since is the session the red began). The 50-day average and the close are the mandate regime gate's credit reading's, on the same settled bars; the gate reads above only when strictly above and flips only after two closes agree, so its since date can trail hyg_50dma_run.since by a session." + roleNote(rpc.RegimeIndicatorHYGSPY)

// HYGLookbackDays is the calendar-day window passed to the HMDS
// history fetch. The 50-day SMA needs only the newest 50 bars; the
// window is a full year so the same fetch also anchors the 52-week
// range context. Exactly 365: formatHistoricalDuration maps anything
// larger to a years-unit request ("2 Y"), a heavier HMDS shape than
// the "365 D" the SPY 52w-high fallback already relies on. Widened
// from 90 in the range-context change.
const HYGLookbackDays = 365

func readHYGSPY(ctx context.Context, deps *Reader) rpc.RegimeHYGSPYDivergence {
	out := rpc.RegimeHYGSPYDivergence{Notes: hygSpyNotes}
	now := deps.now()

	hygQ := boundedSnapshot(ctx, deps, "HYG", 5*time.Second)
	hyg := hygQ.Price
	hygSpotMissing := hyg <= 0
	if !hygSpotMissing {
		out.HYGPrice = new(hyg)
		out.HYGDataType = hygQ.DataType
		out.HYGQuality = firmTickQuality(hygQ.ObservedAt, deps.now(), hygQ.DataType, "HYG tick (ARCA)")
	}

	// SPY: pull spot + 52-week high in one combined subscribe so tick
	// 165 (Misc Stats) has time to land. Either field may still come
	// back zero — the predicate inside snapshotWith52WHigh returns
	// partial results on timeout so a cold-start gateway still
	// surfaces what it had. 8s budget (vs 5s for plain snapshots)
	// because the Misc-Stats tick reliably arrives later than the
	// price triple in observed traces.
	spyQ := boundedSnapshotWith52WHigh(ctx, deps, "SPY", 8*time.Second)
	spy, spyPrev, spy52 := spyQ.Price, spyQ.PrevClose, spyQ.Week52High
	if spy > 0 {
		out.SPYPrice = new(spy)
		out.SPYQuality = firmTickQuality(spyQ.ObservedAt, deps.now(), spyQ.DataType, "SPY tick")
	}
	// SPY day-change anchor. Trading dates: the same tick-9 close the
	// subscribe captures alongside the price triple, so the dashboard
	// header carries "SPY 530.42 +1.20 (+0.23%)" without a separate
	// quote call. Closed dates: pin to official closes (see the
	// closed-date pinning block above) — a closed-date header once showed
	// SPY +0.00% beside VIX +12.19% after the SPY anchor rolled forward
	// alone.
	if state, reason, _ := rpc.TapeSessionFor(now); state == rpc.TapeSessionClosedDate {
		if pin, ok := closedDateTapePin(ctx, deps, "SPY", now, reason); ok {
			out.SPYPrevClose = new(pin.prev)
			diff := pin.last - pin.prev
			out.SPYChange = &diff
			pct := diff / pin.prev * 100
			out.SPYChangePct = &pct
			out.SPYChangeBasis = pin.basis
		} else {
			out.FieldsMissing = append(out.FieldsMissing, "spy_day_change")
		}
	} else if spyQ.DataType == rpc.MarketDataPrevClose {
		// The price is the anchor itself: there is no change to state.
		out.FieldsMissing = append(out.FieldsMissing, "spy_day_change")
	} else if spy > 0 && spyPrev > 0 {
		out.SPYPrevClose = new(spyPrev)
		diff := spy - spyPrev
		out.SPYChange = &diff
		pct := diff / spyPrev * 100
		out.SPYChangePct = &pct
	}
	// SPY's settled daily bars: the red condition's close and 52-week high,
	// and the 52-week high's fallback when tick 165 is absent. Request 400
	// calendar days (broker duration 2 Y) to cover 252 observations.
	sctx, scancel := context.WithTimeout(ctx, 20*time.Second)
	spyBars, spyErr := settledHistoryOf(sctx, deps, "SPY", 400)
	scancel()
	if spy52 > 0 {
		out.SPY52WHigh = new(spy52)
		out.SPY52WHighQuality = firmTickQuality(spyQ.ObservedAt, deps.now(), spyQ.DataType, "SPY tick 165 (Misc Stats)")
	} else {
		// Frozen-mode fallback: in MarketDataType=2 the gateway sends
		// the price triple as one static snapshot then goes silent —
		// tick 165 (Misc Stats) never arrives, no matter the budget.
		// Take max(High) over the newest 252 settled daily bars fetched
		// above instead, so the indicator stays 3-state at all hours.
		// The live tick stays primary; this branch runs only when the
		// gateway supplied no value.
		switch {
		case spyErr != nil:
			warnDeps(deps, "regime: SPY 52w high history fetch failed: %v", spyErr)
		case len(spyBars) < 252:
			warnDeps(deps, "regime: SPY 52w high insufficient bars: got %d, want ~252", len(spyBars))
		default:
			hi := dailybars.HighestHigh(spyBars, 252)
			if hi > 0 {
				out.SPY52WHigh = new(hi)
				out.SPY52WHighQuality = DerivedQuality(historyBarAsOf(spyBars[len(spyBars)-1], time.Time{}), "SPY 252-session max(High) fallback")
				if !historyCurrent(spyBars, now) {
					out.FieldsMissing = append(out.FieldsMissing, "spy_history_stale")
				}
			}
		}
	}

	// 50-day SMA on HYG. HYGLookbackDays explains the calendar-day
	// window it is drawn from.
	hctx, hcancel := context.WithTimeout(ctx, 20*time.Second)
	bars, err := settledHistoryOf(hctx, deps, "HYG", HYGLookbackDays)
	hcancel()
	switch {
	case err != nil:
		warnDeps(deps, "regime: HYG 50DMA history fetch failed: %v", err)
	case len(bars) < 50:
		warnDeps(deps, "regime: HYG 50DMA insufficient bars: got %d, need 50", len(bars))
	default:
		sma := dailybars.AverageClose(bars, 50)
		if sma > 0 {
			out.HYG50DMA = new(sma)
			out.HYG50DMAQuality = DerivedQuality(historyBarAsOf(bars[len(bars)-1], now), "HYG 50-bar SMA")
			out.HYG50DMARun = averageRun(bars, 50)
		}
	}

	// Outside the regular US equity session the served HYG price is the
	// latest official daily close, never a thin pre/post-market print —
	// a thin print once classified a credit red off a 7 bps
	// pre-open wobble. The settled close is the newest cadence-fresh
	// observation off-hours, so a row with a spot tick stays status ok.
	// The close also keeps the row bandable when the spot tick is missing
	// at any hour; that degraded path is marked stale below. The band
	// itself reads only the settled closes below, never this price. SPY
	// keeps its tick: on trading dates the SPY day-change tape fields must
	// keep reflecting the live tape (closed dates pin those fields to
	// official closes above).
	if (out.HYGPrice == nil || !usEquityRTHOpen(now)) && len(bars) > 0 {
		if c := bars[len(bars)-1].Close; c > 0 {
			out.HYGPrice = new(c)
			out.HYGDataType = "close"
			qualityLabel := "HYG latest official daily close (off-hours banding input)"
			if hygSpotMissing {
				qualityLabel = "HYG latest official daily close (spot-miss banding input)"
				out.FieldsMissing = append(out.FieldsMissing, "hyg_spot_tick")
				// Off-RTH a subscribe delivering no tick is the expected thin
				// tape, recorded in FieldsMissing/quality; warning is reserved
				// for the RTH case, where a dead HYG spot is a real feed fault.
				if usEquityRTHOpen(now) {
					warnDeps(deps, "regime: HYG spot subscribe delivered no tick; latest official close is serving as banding input")
				}
			}
			out.HYGQuality = DerivedQuality(historyBarAsOf(bars[len(bars)-1], now), qualityLabel)
		}
	}

	// The band is judged on settled closes only: HYG's latest settled close
	// against the average of the 50 settled closes to it, and SPY's close of
	// the same session against its 252-session high. The live quotes above are shown,
	// never banded.
	if len(bars) > 0 && bars[len(bars)-1].Close > 0 {
		last := bars[len(bars)-1]
		out.HYGClose, out.CloseSession = new(last.Close), HistoryBarSessionDate(last)
		if out.HYG50DMA != nil {
			pct := (last.Close - *out.HYG50DMA) / *out.HYG50DMA * 100
			out.HYGVs50DMAPct = &pct
		}
		out.HYGRange52W = range52WFromBars(bars, last.Close, now)
		// The range folds the close into its low, so a close at or under the
		// year's lowest close lands exactly on 0.
		out.HYGAt52WLow = out.HYGRange52W != nil && out.HYGRange52W.Pos == 0
	}
	if spyErr == nil && len(spyBars) >= 252 && out.CloseSession != "" {
		last := spyBars[len(spyBars)-1]
		if HistoryBarSessionDate(last) == out.CloseSession && last.Close > 0 {
			out.SPYClose = new(last.Close)
			if hi := dailybars.HighestHigh(spyBars, 252); hi > 0 {
				out.SPYClose52WHigh = new(hi)
			}
		}
	}
	if out.HYG50DMA != nil && !historyCurrent(spyBars, now) && !slices.Contains(out.FieldsMissing, "spy_history_stale") {
		out.FieldsMissing = append(out.FieldsMissing, "spy_history_stale")
	}

	if out.HYGPrice == nil || out.SPYPrice == nil {
		out.Status = rpc.RegimeStatusError
		out.ErrorMessage = "HYG or SPY spot missing"
		return out
	}
	out.Status = rpc.RegimeStatusOK
	if hygSpotMissing || (out.HYGDataType != "close" && !rpc.IsLiveDataType(hygQ.DataType)) {
		out.Status = rpc.RegimeStatusStale
	}
	if spyQ.DataType == rpc.MarketDataPrevClose {
		out.Status = rpc.RegimeStatusStale
	}
	if out.HYG50DMA != nil && !historyCurrent(bars, now) {
		out.Status = rpc.RegimeStatusStale
		out.FieldsMissing = append(out.FieldsMissing, "hyg_history_stale")
	}
	for _, missing := range out.FieldsMissing {
		if missing == "spy_history_stale" {
			out.Status = rpc.RegimeStatusStale
		}
	}
	// Advisory sub-field annotations — the row's primary measurements
	// landed, but a renderer may want to dim "52w-high" or "50DMA"
	// cells that didn't.
	if out.SPY52WHigh == nil {
		out.FieldsMissing = append(out.FieldsMissing, "spy_52w_high")
	}
	if out.HYG50DMA == nil {
		out.FieldsMissing = append(out.FieldsMissing, "hyg_50dma")
	}
	return out
}
