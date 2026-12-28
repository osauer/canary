// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "time"

// RegimeIndicatorStatus is the high-level availability/freshness state
// for one row of the regime snapshot. Renderers branch on it; it says
// nothing about the row's green/yellow/red band, which the daemon serves
// in RegimeIndicatorMeta.Band. Specific values:
//
//   - "ok"          — the indicator carries a real, fresh measurement
//   - "stale"       — measurement returned but the gateway labeled it
//     delayed/frozen; renderer should dim
//   - "computing"   — a heavy compute is in-flight with no usable served
//     value yet; the daemon normally prewarms gamma after startup
//   - "unavailable" — IBKR doesn't carry the feed on this account; the
//     notes field explains why and what to do
//   - "error"       — fetch failed; error_message carries the reason.
const (
	RegimeStatusOK          = "ok"
	RegimeStatusStale       = "stale"
	RegimeStatusComputing   = "computing"
	RegimeStatusUnavailable = "unavailable"
	RegimeStatusError       = "error"
)

// Quality is the provenance + freshness envelope for one scalar regime
// field. Attached as a sibling pointer to each value pointer; nil
// Quality means "no provenance recorded" (legacy/migration only). The
// envelope is purely additive to the row-level Status/DataType —
// renderers prefer Quality when present.
//
// FreshnessClass values:
//   - "live"     — gateway live tick observed at AsOf
//   - "frozen"   — gateway frozen/delayed tick (typically last
//     regular-session close) at AsOf
//   - "derived"  — computed from historical bars (e.g.
//     max(High) over 252 daily bars)
//   - "modelled" — computed from a model with documented caveats (the
//     gamma sweep's perfiliev-bs-sweep-v1)
//
// Confidence values:
//   - "firm"     — direct gateway measurement
//   - "estimate" — derived from historical bars
//   - "proxy"    — modelled with methodology disclosure (caller's
//     Method/warning_details document the assumptions).
type Quality struct {
	AsOf           time.Time `json:"as_of"`
	FreshnessClass string    `json:"freshness_class"`
	Confidence     string    `json:"confidence"`
	// Source is a one-line human-readable provenance description, e.g.
	// "VIX tick", "SPY 252d max(High) fallback", "perfiliev-bs-sweep-v1".
	// Surfaced by --explain; renderers can ignore it for the compact
	// in-row annotation.
	Source string `json:"source,omitempty"`
}

// Quality vocabulary separates observation provenance from confidence; these
// values are descriptive and do not independently establish authority.
const (
	FreshnessLive     = "live"
	FreshnessFrozen   = "frozen"
	FreshnessDerived  = "derived"
	FreshnessModelled = "modelled"

	ConfidenceFirm     = "firm"
	ConfidenceEstimate = "estimate"
	ConfidenceProxy    = "proxy"
)

// StreakInfo tells a consumer how many consecutive trading sessions
// an indicator has been in its current band. Closes the wire-shape
// gap with the spec's repeated "sustained 2-3 days, not single
// spikes" language — a single snapshot can't distinguish day 1 of a
// stress regime from day 5, but the streak counter makes that
// difference visible inline ("yellow · day 3").
//
// Band classification IS done daemon-side for streak purposes (a small
// violation of the "daemon doesn't derive bands" principle the spec
// states for the wire surface — but necessary for streak persistence).
// The bands used here mirror the spec's default cutoffs verbatim; a
// renderer that wants to apply a different threshold can still ignore
// Band and compute its own coloring from the row's raw measurement.
//
// Since is the YYYY-MM-DD NY-tz session key for when the current
// streak began. Sessions ≥ 1; the first session in a band is day 1.
// Indicator unavailable/computing/error states freeze the counter
// rather than reset it — a stale data point shouldn't end a streak.
type StreakInfo struct {
	Band     string `json:"band"`
	Sessions int    `json:"sessions"`
	Since    string `json:"since"`
}

// RegimeIndicatorMeta is the compact interpretation/provenance layer shared
// by every regime row. The fields are embedded into each indicator's JSON so
// agents do not have to derive bands, thresholds, or freshness from prose.
type RegimeIndicatorMeta struct {
	Band       string             `json:"band,omitempty"`
	BandReason string             `json:"band_reason,omitempty"`
	Thresholds *RegimeThresholds  `json:"thresholds,omitempty"`
	AsOf       *RegimeAsOfSummary `json:"as_of,omitempty"`
	// Freshness is the cadence-relative freshness verdict for the row's
	// banding input: "fresh" when no newer observation should exist under
	// the indicator's native cadence, "not_due" when the source's native
	// publication window has not opened yet, and "overdue" otherwise.
	// Neither not-due nor overdue evidence can make a red confirmation-
	// eligible. MaxAgeSeconds documents the
	// served staleness policy so renderers never hardcode a twin.
	Freshness *RegimeFreshness `json:"freshness,omitempty"`
	// Eligibility says whether a red band may CONFIRM stress (depth +
	// persistence + freshness gates) or is provisional. A provisional red is
	// visible and can warn only while the required input set is usable; broken
	// or overdue inputs produce lifecycle=data_quality. Nil on non-red rows.
	Eligibility *RegimeEligibility `json:"eligibility,omitempty"`
}

// RegimeFreshness is the cadence-relative freshness verdict plus the served
// staleness policy for one regime row. No wall-clock age field by design —
// ages tick every poll and would churn fingerprints and SSE hashes; clients
// derive age from the row's as_of.
type RegimeFreshness struct {
	Class         string `json:"class"`
	MaxAgeSeconds int64  `json:"max_age_seconds,omitempty"`
	// NextDueAt is a producer-verified publication boundary for a scheduled
	// VVIX close or dealer gamma reading (RegimeScheduledUntil). It never
	// makes the observation confirmation-eligible.
	NextDueAt *time.Time `json:"next_due_at,omitempty"`
}

// RegimeScheduledUntil is when a scheduled reading stops being the newest its
// source's calendar allows. Where the producer stamped it, it bounds the
// reading instead of the cluster's age (RegimeSourceMaxAgeSeconds): a VVIX
// close holds until the next one is due, and a dealer gamma reading holds
// until the next options session has had its chance to produce a newer one,
// so a long weekend does not expire it and a missed session does. ok is false
// for every other row and class, and without a stamp; the age bound then
// decides.
func RegimeScheduledUntil(indicator string, f *RegimeFreshness) (due time.Time, ok bool) {
	if f == nil || f.NextDueAt == nil {
		return time.Time{}, false
	}
	switch indicator {
	case RegimeIndicatorVolOfVol:
		ok = f.Class == RegimeFreshnessNotDue
	case RegimeIndicatorGammaZero:
		ok = f.Class == RegimeFreshnessNotDue || f.Class == RegimeFreshnessPending
	}
	if !ok {
		return time.Time{}, false
	}
	return *f.NextDueAt, true
}

// Regime freshness values compare a row with its native publication cadence.
// Only fresh is confirmation-eligible; the rest are context or defect
// (docs/internals/regime-dashboard.md, "How inputs report currency").
//
//   - fresh    — a current observation under the row's own cadence.
//   - not_due  — the source's publication window is closed, so no newer
//     observation can exist yet.
//   - pending  — the current period's refresh is in flight, evidenced by a
//     typed marker, inside a bounded window anchored to the period start.
//   - stale    — a known value older than its window, or a due refresh that
//     failed, inside an explicit tolerance.
//   - overdue  — a newer observation should exist and no bounded excuse
//     applies; also the fail-closed class for missing or untyped evidence.
const (
	RegimeFreshnessFresh   = "fresh"
	RegimeFreshnessNotDue  = "not_due"
	RegimeFreshnessPending = "pending"
	RegimeFreshnessStale   = "stale"
	RegimeFreshnessOverdue = "overdue"
)

// RegimeRowCurrent reports whether a row's band is a current rating. A live
// row is. A row stale only because its data type is frozen is current when
// its cadence class is not_due: the venue is shut or the next publication is
// not due, so the reading is the newest its own schedule allows (Friday's
// close on a Saturday). Inside the row's window a frozen reading is a failed
// refresh and stays not current. Every surface asks this one question.
//
// RegimeIndicatorCurrent is the question surfaces ask: it adds the age bound
// of the row's cluster, so a reading older than Canary serves is never a
// current rating, whatever its schedule says.
func RegimeRowCurrent(status, freshnessClass string) bool {
	switch status {
	case RegimeStatusOK:
		return true
	case RegimeStatusStale:
		return freshnessClass == RegimeFreshnessNotDue
	default:
		return false
	}
}

// RegimeIndicatorCurrent reports whether one indicator's band in r is a
// current rating: RegimeRowCurrent, and the reading inside its cluster's age
// bound. Without the bound a shut venue's last bar read as current however
// old it was, while its own cluster was already overdue.
func RegimeIndicatorCurrent(r *RegimeSnapshotResult, indicator string) bool {
	if r == nil {
		return false
	}
	for _, row := range regimeRows(r) {
		if row.indicator != indicator {
			continue
		}
		class := ""
		if row.freshness != nil {
			class = row.freshness.Class
		}
		return RegimeRowCurrent(row.status, class) && regimeRowWithinMaxAge(*r, row)
	}
	return false
}

// RegimeEligibilityInputUnavailable is the reason on a held red band whose
// banding input went dark after it had confirmed. Latched records that it
// had; Eligible stays false, because a held band never confirms.
const RegimeEligibilityInputUnavailable = "input_unavailable"

// The governor record of a stage blanked to data_quality because an input
// outage hid a confirmation. Its From is the stage the blank replaced, which
// the rulebook still honours as a floor: the blank only ever tightens.
const (
	RegimeGovernorStageBlanked            = "stage_blanked"
	RegimeGovernorOutageHidesConfirmation = "outage_hides_confirmation"
)

// RegimeEligibility is the confirmation-eligibility verdict for a red row.
// Eligible reds may confirm stress (count toward confirmed_stress/panic,
// rescue other clusters, appear in confirmed_by); provisional reds stay
// visible and drive early_warning only. Latched reports that eligibility is
// held by the streak-lifetime latch even though the measurement wobbled back
// inside the minimum depth. Reasons name the failed gates when not eligible:
// "depth_below_min", "streak_N_of_M", "data_not_due", "data_overdue".
type RegimeEligibility struct {
	Eligible bool     `json:"eligible"`
	Latched  bool     `json:"latched,omitempty"`
	Reasons  []string `json:"reasons,omitempty"`
}

// RegimeThresholds names the heuristic threshold set used to classify an
// indicator. The string bands are intentionally compact and heterogeneous:
// each row has different units, so a label plus per-band text is friendlier
// than forcing everything into one numeric schema.
type RegimeThresholds struct {
	Label  string `json:"label,omitempty"`
	Green  string `json:"green,omitempty"`
	Yellow string `json:"yellow,omitempty"`
	Red    string `json:"red,omitempty"`
	// Trip is the compact display form of Red: the trigger a gauge face
	// prints beside its reading ("trips <40% (50d)"). It restates Red's own
	// threshold in fewer words and never introduces a second number — the
	// two are authored together at the single call site that owns this
	// indicator's bands, so a renderer never has to parse Red or invent a
	// cutoff of its own.
	Trip            string `json:"trip,omitempty"`
	Heuristic       bool   `json:"heuristic,omitempty"`
	PendingBacktest bool   `json:"pending_backtest,omitempty"`
}

// RegimeAsOfSummary is the row-level freshness badge rendered in the CLI and
// exposed in JSON/MCP. Label is the user-facing compact form ("live",
// "15m delayed", "close D-1", "cached 11:42", "2d old", "unavailable").
// Time is present when a real timestamp exists; Date is present for official
// daily files whose observation date is more meaningful than midnight UTC.
type RegimeAsOfSummary struct {
	Label      string    `json:"label"`
	Time       time.Time `json:"time,omitzero"`
	Date       string    `json:"date,omitempty"`
	Freshness  string    `json:"freshness,omitempty"`
	Source     string    `json:"source,omitempty"`
	AgeSeconds int64     `json:"age_seconds,omitempty"`
}

// RegimeVIXTerm is Indicator 1: VIX/VIX3M ratio. Watch for sustained
// inversion (ratio > 1.0) over 2-3 sessions, not a single spike.
//
// FieldsMissing is an advisory list of pointer-typed fields above
// (e.g. "vix3m", "ratio") that did NOT land within the fetch budget
// even though the row's primary measurement succeeded. Absent when
// nothing is missing. Use it to dim a sub-cell without re-classifying
// the whole row as "error".
type RegimeVIXTerm struct {
	RegimeIndicatorMeta
	Status        string   `json:"status"`
	VIX           *float64 `json:"vix"`
	VIX3M         *float64 `json:"vix3m"`
	Ratio         *float64 `json:"ratio"` // VIX / VIX3M
	DataType      string   `json:"data_type,omitempty"`
	Notes         string   `json:"notes,omitempty"`
	ErrorMessage  string   `json:"error_message,omitempty"`
	FieldsMissing []string `json:"fields_missing,omitempty"`
	// VIX previous regular-session close and the day's percent change.
	// Trading dates: tick 9 alongside the price tick — pre-open this is
	// typically the only useful daily anchor since VIX itself doesn't
	// trade. Official non-trading dates: pinned to the official daily
	// closes of the last two completed sessions, because the gateway's
	// tick-9 anchor and last print can each reset independently while
	// the market is closed. Both value fields nil when no anchor was
	// resolvable.
	VIXPrevClose *float64 `json:"vix_prev_close,omitempty"`
	VIXChangePct *float64 `json:"vix_change_pct,omitempty"` // (vix − prev_close) / prev_close × 100
	// VIXChangeBasis is the day-change provenance on closed dates. Empty on
	// trading dates (live print vs tick-9 close).
	VIXChangeBasis string `json:"vix_change_basis,omitempty"`
	// Per-scalar provenance. Each *Quality is nil when the corresponding
	// value pointer is nil; otherwise the daemon populates it at the
	// fetch site so renderers can show "firm live", "frozen", or
	// "estimate · 18s" without re-deriving from DataType.
	VIXQuality   *Quality `json:"vix_quality,omitempty"`
	VIX3MQuality *Quality `json:"vix3m_quality,omitempty"`
	// Cboe's published VIX3M daily close, read independently of the broker,
	// and what comparing it against the broker leg established. VIX3MSource
	// names which of the two observations the served VIX3M came from. The
	// broker keeps answering with a value off-window whatever its real
	// vintage; only a dated official close can settle that, so these fields
	// are what an off-window age bound and a stuck-subscription check read.
	// VIX3MGatewayLast retains the broker's own reading when the official close
	// supersedes it, so a disagreement carries both numbers rather than an
	// unevidenced claim.
	VIX3MSource       string   `json:"vix3m_source,omitempty"`
	VIX3MGatewayLast  *float64 `json:"vix3m_gateway_last,omitempty"`
	VIX3MOfficial     *float64 `json:"vix3m_official,omitempty"`
	VIX3MOfficialDate string   `json:"vix3m_official_date,omitempty"`
	VIX3MCrossCheck   string   `json:"vix3m_cross_check,omitempty"`
	// VIX3MAnchorVIX is the VIX print observed together with the served VIX3M
	// leg, and travels with it when the leg is carried across a missed poll.
	// Without the anchor, "how far has VIX moved since this VIX3M was
	// observed" is unanswerable after the first carry, and the in-session
	// carry tolerance degrades to a bare timer. Nil unless both legs were
	// observed live together.
	VIX3MAnchorVIX *float64 `json:"vix3m_anchor_vix,omitempty"`
	// Streak counts how many consecutive sessions this row's value has
	// been in its current band. Persisted across daemon restarts in daemon.db.
	// Nil when the band can't
	// be determined (computing / unavailable / error) — the streak
	// freezes rather than resets.
	Streak *StreakInfo `json:"streak,omitempty"`
}

// Provenance of the served VIX3M leg.
const (
	VIX3MSourceGateway  = "gateway"
	VIX3MSourceOfficial = "cboe_official_close"
)

// VIX3M cross-source verdicts. In frozen mode the broker re-sends its last
// known value on request, so arrival time says nothing about a value's age and
// an index carries no trade timestamp. Cboe's dated close is therefore the only
// thing that establishes an off-window leg's vintage, and these name what that
// comparison found:
//
//   - agree: both sources described the last completed publication window and
//     matched.
//   - official_only: Cboe covered that window and the broker produced no VIX3M
//     at all, so the official close IS the leg and nothing was compared.
//   - pending_publication: Cboe has not published the last completed window's
//     close yet — it lands after the session ends. The broker leg stands in,
//     bounded to one session.
//   - disagree: both described the same window and differed. The broker leg is
//     not the close it claims to be: a stuck subscription, a lapsed market-data
//     entitlement, or a contract id that no longer resolves to VIX3M.
//   - unverified: no usable official close within one session of the last
//     completed window, so nothing corroborates the broker leg.
const (
	VIX3MCrossCheckAgree              = "agree"
	VIX3MCrossCheckOfficialOnly       = "official_only"
	VIX3MCrossCheckPendingPublication = "pending_publication"
	VIX3MCrossCheckDisagree           = "disagree"
	VIX3MCrossCheckUnverified         = "unverified"
)

// VIX3MCrossCheckVouches reports whether the verdict established the served
// off-window leg's vintage. Only a vouched leg may read not_due, because
// not_due exempts a row from every age bound; everything else fails closed.
func VIX3MCrossCheckVouches(verdict string) bool {
	switch verdict {
	case VIX3MCrossCheckAgree, VIX3MCrossCheckOfficialOnly, VIX3MCrossCheckPendingPublication:
		return true
	default:
		return false
	}
}

// RegimeHYGSPYDivergence is Indicator 2: HYG vs SPY context. The
// daemon bands it on settled closes (HYGClose against HYG50DMA, SPYClose
// against 97% of SPYClose52WHigh) and serves the live quotes for information.
//
// FieldsMissing carries optional sub-fields ("spy_52w_high",
// "hyg_50dma") that didn't land — both are best-effort and don't
// downgrade the row's primary status, though without HYG50DMA the row
// carries no band.
type RegimeHYGSPYDivergence struct {
	RegimeIndicatorMeta
	Status     string   `json:"status"`
	HYGPrice   *float64 `json:"hyg_price"`
	HYG50DMA   *float64 `json:"hyg_50dma"` // 50-day SMA of HYG daily close
	SPYPrice   *float64 `json:"spy_price"`
	SPY52WHigh *float64 `json:"spy_52w_high"`
	// HYGClose and SPYClose are the latest settled daily closes, both of
	// session CloseSession, and SPYClose52WHigh SPY's highest high over the
	// 252 settled sessions to it. The band, its entry and its exit are
	// judged on these alone: HYGClose against HYG50DMA, SPYClose against 97% of
	// SPYClose52WHigh. HYGPrice, SPYPrice and SPY52WHigh are the live
	// quotes, shown for information.
	HYGClose        *float64 `json:"hyg_close,omitempty"`
	SPYClose        *float64 `json:"spy_close,omitempty"`
	SPYClose52WHigh *float64 `json:"spy_close_52w_high,omitempty"`
	CloseSession    string   `json:"close_session,omitempty"`
	// SPY previous regular-session close plus the day's dollar and
	// percent change. Trading dates: tick 9, emitted automatically
	// alongside the price triple. Official non-trading dates: pinned to
	// the official daily closes of the last two completed sessions,
	// because the gateway's tick-9 anchor and last print can each reset
	// independently while the market is closed. All three nil when no
	// anchor was resolvable.
	SPYPrevClose *float64 `json:"spy_prev_close,omitempty"`
	SPYChange    *float64 `json:"spy_change,omitempty"`     // last − prev_close (dollars)
	SPYChangePct *float64 `json:"spy_change_pct,omitempty"` // (last − prev_close) / prev_close × 100
	// SPYChangeBasis is the day-change provenance on closed dates. Empty on
	// trading dates (live print vs tick-9 close).
	SPYChangeBasis string          `json:"spy_change_basis,omitempty"`
	HYGDataType    string          `json:"hyg_data_type,omitempty"`
	HYGRange52W    *RegimeRange52W `json:"hyg_range_52w,omitempty"`
	HYGAt52WLow    bool            `json:"hyg_at_52w_low,omitempty"` // HYGRange52W.Pos is 0; display context, never banded
	// HYGVs50DMAPct is HYGClose's distance from HYG50DMA in percent,
	// (close − average) / average × 100, negative below. Display context.
	HYGVs50DMAPct *float64 `json:"hyg_vs_50dma_pct,omitempty"`
	// HYG50DMARun is how long HYG has closed on one side of its 50-day
	// average, on the same daily closes the average is taken from. Display
	// context, never banded.
	HYG50DMARun *RegimeAverageRun `json:"hyg_50dma_run,omitempty"`
	// RedHeld is set while the row is red only by its exit rule: the red
	// condition (SPY within 3% of its 52-week high) no longer holds, and
	// the band stays red until HYG closes at or above its 50-day average.
	// Streak.Since is the session the red began.
	RedHeld       bool     `json:"red_held,omitempty"`
	Notes         string   `json:"notes,omitempty"`
	ErrorMessage  string   `json:"error_message,omitempty"`
	FieldsMissing []string `json:"fields_missing,omitempty"`
	// Per-scalar provenance. SPY52WHigh has two paths (live tick 165 vs
	// history fallback); the Quality field is what the renderer reads to
	// distinguish firm-tick from derived-fallback.
	HYGQuality        *Quality `json:"hyg_quality,omitempty"`
	HYG50DMAQuality   *Quality `json:"hyg_50dma_quality,omitempty"`
	SPYQuality        *Quality `json:"spy_quality,omitempty"`
	SPY52WHighQuality *Quality `json:"spy_52w_high_quality,omitempty"`
	// Streak counts consecutive sessions in the current band. See
	// RegimeVIXTerm.Streak for the semantics.
	Streak *StreakInfo `json:"streak,omitempty"`
}

// RegimeRange52W situates an indicator's latest reading inside its trailing
// 52-week low-high range. Pos is 0 at the low and 100 at the high. It is
// display context only — bands and gates never read it — and is omitted when
// the available history does not actually span the year it claims.
type RegimeRange52W struct {
	Low  float64 `json:"low"`
	High float64 `json:"high"`
	Pos  float64 `json:"pos"`
}

// RegimeAverageRun is the current run of daily closes on one side of their
// moving average, each close compared with the average that includes it.
type RegimeAverageRun struct {
	// Side is "above" (the close at or above its average) or "below".
	Side string `json:"side"`
	// Since is the session of the run's first close: the close that last
	// crossed the average.
	Since string `json:"since"`
	// Sessions counts the run's closes, Since and Through included.
	Sessions int `json:"sessions"`
	// Through is the session of the latest close read, the last close in
	// the average.
	Through string `json:"through"`
}

// RegimeVolOfVol is the VVIX vol-of-vol row. It uses Cboe's official
// daily VVIX time series rather than a retail-gateway quote, because
// VVIX is itself an index calculation and end-of-day source quality is
// better than pretending there is a continuously tradable instrument.
type RegimeVolOfVol struct {
	RegimeIndicatorMeta
	Status       string          `json:"status"`
	Symbol       string          `json:"symbol,omitempty"` // "VVIX"
	Last         *float64        `json:"last"`
	Change20D    *float64        `json:"change_20d_pct,omitempty"` // (last − t-20) / t-20 × 100
	Change5D     *float64        `json:"change_5d_pct,omitempty"`  // (last − t-5) / t-5 × 100; vvix_daily_v3 amber input
	AsOfDate     string          `json:"as_of_date,omitempty"`     // YYYY-MM-DD observation date
	Range52W     *RegimeRange52W `json:"range_52w,omitempty"`
	Source       string          `json:"source,omitempty"`
	Notes        string          `json:"notes,omitempty"`
	ErrorMessage string          `json:"error_message,omitempty"`
	ValueQuality *Quality        `json:"value_quality,omitempty"`
	Streak       *StreakInfo     `json:"streak,omitempty"`
}

// RegimeCreditSpreads is the official cash-credit companion to the HYG
// ETF proxy. Values are ICE BofA option-adjusted spread series retrieved
// via FRED/St. Louis Fed. Units are percentage points; e.g. 4.25 means
// 425 bp.
type RegimeCreditSpreads struct {
	RegimeIndicatorMeta
	Status        string      `json:"status"`
	HYOAS         *float64    `json:"hy_oas"`
	IGOAS         *float64    `json:"ig_oas"`
	HYIGSpread    *float64    `json:"hy_ig_spread,omitempty"`
	HY20DChange   *float64    `json:"hy_oas_20d_change,omitempty"` // percentage points
	AsOfDate      string      `json:"as_of_date,omitempty"`
	Source        string      `json:"source,omitempty"`
	Notes         string      `json:"notes,omitempty"`
	ErrorMessage  string      `json:"error_message,omitempty"`
	FieldsMissing []string    `json:"fields_missing,omitempty"`
	HYOASQuality  *Quality    `json:"hy_oas_quality,omitempty"`
	IGOASQuality  *Quality    `json:"ig_oas_quality,omitempty"`
	SpreadQuality *Quality    `json:"spread_quality,omitempty"`
	Streak        *StreakInfo `json:"streak,omitempty"`
}

// RegimeFundingStress is the OFR-style U.S. funding spread row:
// 90-day AA financial commercial paper rate (Federal Reserve Commercial
// Paper Data Download Program) minus the 13-week Treasury bill rate (U.S.
// Treasury Daily Treasury Bill Rates). Units are basis points.
type RegimeFundingStress struct {
	RegimeIndicatorMeta
	Status         string      `json:"status"`
	CP3M           *float64    `json:"cp_3m_rate"`
	TBill3M        *float64    `json:"tbill_3m_rate"`
	SpreadBps      *float64    `json:"spread_bps"`
	Change5Bps     *float64    `json:"change_5obs_bps,omitempty"` // spread now minus five CP publications back; funding_cp_tbill_v2 amber input
	AsOfDate       string      `json:"as_of_date,omitempty"`
	Source         string      `json:"source,omitempty"`
	Notes          string      `json:"notes,omitempty"`
	ErrorMessage   string      `json:"error_message,omitempty"`
	FieldsMissing  []string    `json:"fields_missing,omitempty"`
	CP3MQuality    *Quality    `json:"cp_3m_quality,omitempty"`
	TBill3MQuality *Quality    `json:"tbill_3m_quality,omitempty"`
	SpreadQuality  *Quality    `json:"spread_quality,omitempty"`
	Streak         *StreakInfo `json:"streak,omitempty"`
}

// RegimeUSDJPY is the FX-carry stress row: USD/JPY exchange rate. Spec measures
// "weekly move" — daemon surfaces last, the close 7 trading days ago and
// WeeklyChange between them. Source is FX-pair routing (CASH/IDEALPRO).
type RegimeUSDJPY struct {
	RegimeIndicatorMeta
	Status        string          `json:"status"`
	Symbol        string          `json:"symbol"` // "USD.JPY" canonical form
	Last          *float64        `json:"last"`
	Close7DAgo    *float64        `json:"close_7d_ago"`      // close from 7 trading days ago
	WeeklyChange  *float64        `json:"weekly_change_pct"` // (last − close_7d_ago) / close_7d_ago × 100
	Range52W      *RegimeRange52W `json:"range_52w,omitempty"`
	DataType      string          `json:"data_type,omitempty"`
	Notes         string          `json:"notes,omitempty"`
	ErrorMessage  string          `json:"error_message,omitempty"`
	FieldsMissing []string        `json:"fields_missing,omitempty"`
	// Per-scalar provenance. Last is firm-live (or firm-frozen);
	// Close7DAgo is always estimate-derived (MIDPOINT historical bar).
	LastQuality       *Quality `json:"last_quality,omitempty"`
	Close7DAgoQuality *Quality `json:"close_7d_ago_quality,omitempty"`
	// Streak counts consecutive sessions in the current band. See
	// RegimeVIXTerm.Streak for the semantics.
	Streak *StreakInfo `json:"streak,omitempty"`
}

// RegimeGammaZero is the existing gamma.zero_spx
// envelope embedded inline. Auto-kicked by regime.snapshot on first
// call of an NY trading day; subsequent calls return the cached
// result. Method token + warning_details carry methodology disclosures.
type RegimeGammaZero struct {
	RegimeIndicatorMeta
	Status        string             `json:"status"`
	Envelope      GammaZeroSPXResult `json:"envelope"`
	Notes         string             `json:"notes,omitempty"`
	FieldsMissing []string           `json:"fields_missing,omitempty"`
	// Per-scalar provenance for the two values the renderer prints:
	// ZeroGamma is proxy-modelled (carries the perfiliev-bs-sweep
	// methodology); GammaTotalAbs is estimate-derived (sign-agnostic
	// notional summed over observed OI+IV).
	ZeroGammaQuality     *Quality `json:"zero_gamma_quality,omitempty"`
	GammaTotalAbsQuality *Quality `json:"gamma_total_abs_quality,omitempty"`
	// HorizonAgreement names how a single-underlying envelope's three
	// horizon-bucketed γ-zero readings (0DTE, 1-7, term) relate. Empty
	// for combined SPY+SPX results, where horizon buckets live under
	// per_index.SPY / per_index.SPX. One of:
	//
	//   - "all_long"             every usable bucket is long-γ
	//   - "all_short"            every usable bucket is short-γ
	//   - "all_transition"       every usable bucket is within ±2% of
	//                            its γ-zero
	//   - "diverge:0dte_vs_term"  0DTE and term buckets disagree
	//                            (highest-information case — short-fuse
	//                            flow disagrees with monthly positioning)
	//   - "agree:partial_long/short/transition" — two covered buckets agree
	//   - "diverge:partial"       other mixed cases (1-7 alone disagrees,
	//                            only two usable buckets disagree, etc.)
	//   - "0dte_only" / "1to7_only" / "term_only" — only one bucket is
	//                            usable
	//   - ""                     no bucket has a usable signal
	//
	// The renderer annotates the row whenever the value starts with
	// "diverge:" or ends in "_only" — those are the cases where the
	// combined headline doesn't tell the full story.
	HorizonAgreement string `json:"horizon_agreement,omitempty"`
	// Streak counts consecutive sessions in the current band. See
	// RegimeVIXTerm.Streak for the semantics.
	Streak *StreakInfo `json:"streak,omitempty"`
}

// RegimeBreadth is Indicator 5: the existing breadth.spx envelope
// embedded inline. The daemon's local 50-DMA engine computes S5FI from
// constituent daily closes (see BreadthSPXResult.Method). Before the
// first IBKR-paced fan-out has persisted a snapshot the row reads
// Status="computing" (a refresh in flight) or "unavailable" (cold); after
// that it reads "ok" from the persisted cache, or "stale" when the cached
// session is not the latest completed one.
type RegimeBreadth struct {
	RegimeIndicatorMeta
	Status        string           `json:"status"`
	Envelope      BreadthSPXResult `json:"envelope"`
	Notes         string           `json:"notes,omitempty"`
	FieldsMissing []string         `json:"fields_missing,omitempty"`
	// PctAbove50DMA / PctAbove200DMA / NewHighsToday / NewLowsToday /
	// NetNewHighsPct are surfaced directly on the regime row so a
	// consumer doesn't have to dig into Envelope for the four-number
	// breadth view that informs the band. Echoed from Envelope; same
	// values, same units.
	PctAbove50DMA  float64  `json:"pct_above_50dma,omitempty"`
	PctAbove200DMA *float64 `json:"pct_above_200dma,omitempty"`
	NewHighsToday  *int     `json:"new_highs_today,omitempty"`
	NewLowsToday   *int     `json:"new_lows_today,omitempty"`
	NetNewHighsPct *float64 `json:"net_new_highs_pct,omitempty"`
	// Per-scalar provenance for the breadth percentage. firm-live or
	// firm-frozen when ranked, depending on the envelope's DataType;
	// nil during cold start or when the engine refused to persist
	// because constituent coverage fell below the safety threshold.
	ValueQuality *Quality `json:"value_quality,omitempty"`
	// Streak counts consecutive sessions in the current band. See
	// RegimeVIXTerm.Streak for the semantics.
	Streak *StreakInfo `json:"streak,omitempty"`
}

// StressSnapshotParams is the input for MethodStressSnapshot. RegimeMonitor
// adds the compact regime monitor read in the same composition, so a reader
// that shows both never pairs a stress verdict with a different regime read.
type StressSnapshotParams struct {
	RegimeMonitor bool `json:"regime_monitor,omitempty"`
}

// StressSnapshotResult is the daemon's portfolio Stress assessment. The
// daemon composes it, so every reader shows the installed daemon's verdict
// rather than the one compiled into the reader.
type StressSnapshotResult struct {
	Stress        StressResult         `json:"stress"`
	RegimeMonitor *RegimeMonitorResult `json:"regime_monitor,omitempty"`
}

// RegimeSnapshotParams is the input for MethodRegimeSnapshot. Empty
// body means "fetch all regime indicators with default parameters." A
// future caller could trim to a subset, but v1 always returns all
// rows — partial responses are surfaced via per-indicator Status.
type RegimeSnapshotParams struct{}

// RegimeSnapshotResult is the wire payload for the CLI regime view, the
// MCP regime tool and the daemon's Stress composition. One JSON
// envelope, all rows. Each row carries:
//   - raw measurements plus compact band/as-of metadata for agents
//   - a notes field embedding the full methodology prose for
//     explain-mode consumers
//   - a structured Status the renderer branches on for UI state
//
// Compatibility note for renderers: the daemon never returns nil for
// any indicator field — empty / unavailable indicators surface
// Status="unavailable" with populated Notes. Numerical fields are
// pointers so "not arrived yet" vs "exactly zero" stays
// distinguishable.
type RegimeSnapshotResult struct {
	AsOf time.Time `json:"as_of"`
	// AuthorityHealth describes how the daemon obtained this response. It is
	// response/cache metadata, not classified market evidence: semantic regime
	// fingerprints must ignore it. Nil preserves compatibility with older
	// daemons; the Phase 1 authority populates it on every served last-good
	// snapshot. Cold authorities fail with CodeRegimeUnavailable instead of
	// manufacturing an empty or partial RegimeSnapshotResult.
	AuthorityHealth *RegimeAuthorityHealth `json:"authority_health,omitempty"`
	// RowStandings says, per row, its role and what its red is worth in the
	// cluster combination. Response-only, like AuthorityHealth: the daemon
	// stamps it on every served snapshot with its own rules and never
	// persists it, so a reader compiled at another version shows the
	// daemon's verdict and a retained snapshot keeps its shape.
	RowStandings []RegimeRowStanding `json:"row_standings,omitempty"`
	// TapeSessionState classifies the official US cash-equity calendar date
	// this snapshot was taken on (TapeSessionFor). On a closed date
	// (weekend/holiday) the direct SPY/VIX day-change prints are frozen
	// last-session values — the anchors can even reset independently while
	// closed — so they carry evidence but cannot enter or hold tape-driven
	// lifecycle stages. Empty means outside embedded calendar coverage:
	// tape terms keep full effect (fail-open). Excluded from the regime
	// fingerprint projection so weekday/weekend tickover alone never
	// re-fires alerts.
	TapeSessionState  string                 `json:"tape_session_state,omitempty"`
	TapeSessionReason string                 `json:"tape_session_reason,omitempty"`
	TapeNextOpen      *time.Time             `json:"tape_next_open,omitempty"`
	Fingerprint       Fingerprint            `json:"fingerprint"`
	Lifecycle         LifecycleState         `json:"lifecycle,omitzero"`
	Summary           RegimeSummary          `json:"summary"`
	Posture           RegimePosture          `json:"posture,omitzero"`
	VIXTermStructure  RegimeVIXTerm          `json:"vix_term_structure"`
	VolOfVol          RegimeVolOfVol         `json:"vol_of_vol"`
	HYGSPYDivergence  RegimeHYGSPYDivergence `json:"hyg_spy_divergence"`
	CreditSpreads     RegimeCreditSpreads    `json:"credit_spreads"`
	FundingStress     RegimeFundingStress    `json:"funding_stress"`
	USDJPY            RegimeUSDJPY           `json:"usd_jpy"`
	GammaZero         RegimeGammaZero        `json:"gamma_zero"`
	Breadth           RegimeBreadth          `json:"breadth"`
	// Composite carries the daemon-side rollup the CLI shows above the
	// indicator rows (verdict + ranked/unranked counts), so MCP consumers
	// don't have to recompute it from per-row Status fields. Populated on
	// every response.
	Composite RegimeComposite `json:"composite"`
	// WarningDetails carries structured, row-scoped data-quality issues
	// that affected this snapshot but did not make the whole RPC fail.
	// Agent surfaces should prefer these over parsing ErrorMessage strings:
	// each warning states what happened, what it changes in the composite,
	// and the next useful action.
	WarningDetails []RegimeWarning `json:"warning_details,omitempty"`
	// DataQuality carries the same high-level data-quality summary used by
	// status.health: degraded gamma and stale regime clusters. It is coarser
	// than WarningDetails by design, so humans and agents can decide whether
	// to interpret the regime read carefully without walking every row.
	DataQuality []DataQualityHealth `json:"data_quality,omitempty"`
	// SourceHealth is the orchestration-facing freshness/readiness summary
	// for each broad-market source cluster. It avoids timestamp-sensitive
	// alert churn: fingerprints hash the classified status, not age.
	SourceHealth []SourceHealth `json:"source_health,omitempty"`
	// SpecDoc points consumers (especially LLM-driven ones) at the
	// canonical methodology + threshold reference so they don't
	// hallucinate band edges. It is the published URL rather than a
	// repository path: a remote MCP client can fetch the former and
	// cannot open the latter. Same value on every response.
	SpecDoc string `json:"spec_doc"`
}

// RegimeSummary is the compact, agent-first reading of a regime snapshot.
// It deliberately avoids probabilities or trade instructions: the fields
// describe the evidence balance, coverage, and current condition only.
type RegimeSummary struct {
	Label             string   `json:"label"`
	Evidence          string   `json:"evidence"` // cluster-level balance
	IndicatorEvidence string   `json:"indicator_evidence,omitempty"`
	PunchLine         string   `json:"punch_line"`
	Confidence        string   `json:"confidence"`
	DominantRisks     []string `json:"dominant_risks,omitempty"`
	NotAdvice         string   `json:"not_advice,omitempty"`
}

// RegimePosture is the canonical display/policy read for market-regime
// consumers. UIs should render this instead of deriving their own tone from raw
// cluster counts.
type RegimePosture struct {
	Label      string `json:"label,omitempty"`
	Tone       string `json:"tone,omitempty"`
	Stage      string `json:"stage,omitempty"`
	Severity   string `json:"severity,omitempty"`
	Readiness  string `json:"readiness,omitempty"`
	Confidence string `json:"confidence,omitempty"`
	Evidence   string `json:"evidence,omitempty"`
}

// RegimeWarning is a structured data-quality or availability issue scoped
// to one regime indicator. Severity is "info", "warning", or "error" from
// the point of view of interpreting the snapshot, not the RPC transport.
type RegimeWarning struct {
	Code     string `json:"code"`
	Scope    string `json:"scope"`
	Severity string `json:"severity"`
	Message  string `json:"message"`
	Impact   string `json:"impact"`
	Action   string `json:"action"`
}

// RegimeComposite is the daemon-side rollup of the regime rows.
// Verdict mirrors the CLI's text rendering verbatim ("Normal regime",
// "Stress signal present", etc.) so consumers can show the same
// non-advisory headline without re-implementing the band logic. The raw
// row counts are exposed alongside cluster counts so related signals
// (e.g. VIX term structure + VVIX, HYG proxy + cash credit spreads) do
// not double-count as independent macro confirmations.
//
// RankedCount + UnrankedCount sum to the indicator count; cluster counts
// sum to the cluster count. Verdict is based on clusters, not raw rows.
type RegimeComposite struct {
	Verdict              string `json:"verdict"`
	GreenCount           int    `json:"green_count"`
	YellowCount          int    `json:"yellow_count"`
	RedCount             int    `json:"red_count"`
	RankedCount          int    `json:"ranked_count"`
	UnrankedCount        int    `json:"unranked_count"`
	ClusterGreenCount    int    `json:"cluster_green_count"`
	ClusterYellowCount   int    `json:"cluster_yellow_count"`
	ClusterRedCount      int    `json:"cluster_red_count"`
	ClusterRankedCount   int    `json:"cluster_ranked_count"`
	ClusterUnrankedCount int    `json:"cluster_unranked_count"`
	// ClusterEligibleRedCount counts the red clusters that may confirm
	// stress: eligible evidence that survived the cluster combination, where
	// a co-sign red counts only beside a standing stress witness.
	// ClusterProvisionalRedCount counts the stress witnesses that warn
	// without confirming: a provisional witness red, or cash credit widening.
	// A co-sign red with no witness beside it is context and is not counted.
	ClusterEligibleRedCount    int `json:"cluster_eligible_red_count"`
	ClusterProvisionalRedCount int `json:"cluster_provisional_red_count,omitempty"`
}
