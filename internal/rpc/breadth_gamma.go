// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import "time"

// BreadthSPXParams is the input for MethodBreadthSPX. All fields are
// optional with sensible defaults — the dashboard generator calls this
// with empty params for the canonical view.
type BreadthSPXParams struct {
	// HistoryDays bounds the trailing daily series. Default 30 when
	// zero or negative; capped at 90 to keep the wire payload bounded.
	HistoryDays int `json:"history_days,omitempty"`
	// TimeoutMs bounds the wait when the engine has a fresh value but
	// the wire envelope is still being assembled. Default 5000 ms when
	// zero. Does not affect the multi-minute cold-start fan-out; that
	// path returns immediately with State="computing".
	TimeoutMs int `json:"timeout_ms,omitempty"`
}

// BreadthDailyValue is one trailing daily breadth reading. The two
// SMA readings (50-day and 200-day) plus the constituent counts for
// new 52-week highs/lows are carried per session so a renderer can
// chart all four series in one history call. Units: percentages in
// [0, 100] for the SMA readings; raw counts for the highs/lows.
type BreadthDailyValue struct {
	Participation     *BreadthParticipation `json:"participation,omitempty"`
	Date              string                `json:"date"` // YYYY-MM-DD
	PctAbove50DMA     float64               `json:"pct_above_50dma"`
	PctAbove200DMA    *float64              `json:"pct_above_200dma,omitempty"`
	NewHighs          *int                  `json:"new_highs"`
	NewLows           *int                  `json:"new_lows"`
	MemberCount       int                   `json:"member_count"`
	Coverage50        int                   `json:"coverage_50"`
	Coverage200       int                   `json:"coverage_200"`
	CoverageHighsLows int                   `json:"coverage_highs_lows"`
}

// BreadthState classifies the engine's compute-pipeline state at the
// moment a result envelope was assembled. Distinct from a generic
// "status" because the consumer's branching logic depends on which
// state the engine is in, not just whether the value is present:
//
//   - cold: no snapshot has ever been computed AND no refresh is in
//     flight. The engine exists but hasn't been kicked yet. Treat as
//     "indicator not yet available" — typically only seen during the
//     ~few-second window between daemon start and postConnectSetup
//     launching the scheduler.
//   - computing: no snapshot exists yet and a refresh is in flight. Renderers
//     show a loading state.
//   - ready: a snapshot exists. Value/History are authoritative enough to
//     rank; Refreshing says whether a newer snapshot is being computed.
//   - degraded: a snapshot exists but its coverage is below the
//     engine's threshold (e.g. partial fan-out completed). Value is
//     present but should be rendered with a warning — the underlying
//     constituent coverage is insufficient.
//
// Codified on the wire (rather than left as a side-channel via
// engine.IsRefreshing) so every consumer reads the same state without
// remembering to call a sibling method or infer readiness from zero values.
type BreadthState string

// Breadth states distinguish startup and computation progress from usable and
// coverage-degraded snapshots.
const (
	BreadthStateCold      BreadthState = "cold"
	BreadthStateComputing BreadthState = "computing"
	BreadthStateReady     BreadthState = "ready"
	BreadthStateDegraded  BreadthState = "degraded"
)

// BreadthRefreshFailure is a redacted allowlisted reason for the latest
// breadth refresh problem. Raw per-symbol broker errors remain daemon-local.
type BreadthRefreshFailure string

// Breadth refresh failure values are the allowlisted wire vocabulary.
const (
	BreadthRefreshFailureFetch     BreadthRefreshFailure = "fetch_failed"
	BreadthRefreshFailurePersist   BreadthRefreshFailure = "persist_failed"
	BreadthRefreshFailureCancelled BreadthRefreshFailure = "cancelled"
	// BreadthRefreshFailureTimeout marks a fetch that waited out its budget
	// unanswered.
	BreadthRefreshFailureTimeout BreadthRefreshFailure = "timeout"
	// BreadthRefreshFailureTransport marks an attempt refused or aborted by
	// the engine's transport gate (bulk lane down, historical farm broken):
	// the universe was not swept, so the failure is not a coverage verdict.
	BreadthRefreshFailureTransport BreadthRefreshFailure = "transport_unavailable"
)

// BreadthRefreshProgress makes the long IBKR-paced fan-out observable without
// exposing symbols or broker text. Processed includes successful and failed
// symbol fetches; Failed counts only the failures, so a completed pass with
// zero usable bars is distinguishable from a healthy one. NextAttempt is the
// scheduler's next planned refresh.
type BreadthRefreshProgress struct {
	SessionKey  string                `json:"session_key"`
	StartedAt   time.Time             `json:"started_at"`
	Processed   int                   `json:"processed"`
	Failed      int                   `json:"failed,omitempty"`
	Total       int                   `json:"total"`
	Deadline    time.Time             `json:"deadline,omitzero"`
	NextAttempt time.Time             `json:"next_attempt,omitzero"`
	LastFailure BreadthRefreshFailure `json:"last_failure,omitempty"`
}

// BreadthSPXResult is the payload for MethodBreadthSPX. The two
// SMA percentages plus the new-highs/lows count are surfaced as
// separate fields so consumers can read each independently;
// History carries the trailing daily series for sparkline
// rendering. The payload carries no band: the daemon classifies
// breadth green / yellow / red on the regime snapshot's breadth row
// (RegimeBreadth).
//
// The Source / Method strings name the data provenance and
// computation path so renderers can disclose how the number was
// derived. Method is a short token; longer methodology disclosure
// lives in the spec doc.
type BreadthSPXResult struct {
	// State classifies the engine pipeline at the moment this envelope
	// was assembled (cold / computing / ready / degraded). Consumers
	// should branch on this, not on (value==0 && history==[]) heuristics.
	// See BreadthState docs for semantics.
	State BreadthState `json:"state"`
	// Refreshing is true when a newer breadth run is in flight or waiting to
	// retry while this envelope serves the last good snapshot.
	Refreshing bool `json:"refreshing,omitempty"`
	// Refresh is the current or most recently completed paced-pass progress.
	// It remains available after completion so operators can distinguish a
	// slow advancing run, a stopped run, and the last classified failure.
	Refresh *BreadthRefreshProgress `json:"refresh,omitempty"`
	// PctAbove50DMA is the current fast-window reading: percentage of
	// S&P 500 constituents trading above their own 50-day SMA. 0-100;
	// 50 is the symmetric midpoint. Spec rule of thumb: > 55 healthy,
	// 40-55 watch, < 40 with SPX at highs is the classic late-cycle
	// divergence. Zero is meaningful only when State == "ready" (a
	// State other than "ready" can carry the field at 0 as the "no
	// data yet" sentinel).
	PctAbove50DMA float64 `json:"pct_above_50dma"`
	// Coverage reports the separate denominators; secondary measurements
	// are nil when no member has the required complete history.
	MemberCount       int `json:"member_count"`
	Coverage50        int `json:"coverage_50"`
	Coverage200       int `json:"coverage_200"`
	CoverageHighsLows int `json:"coverage_highs_lows"`
	// PctAbove200DMA is the percentage above the 200-session SMA.
	PctAbove200DMA *float64 `json:"pct_above_200dma"`
	// NewHighsToday is the count of constituents whose latest close
	// strictly exceeded their trailing 252-bar max (~1 year of
	// trading sessions ≈ "52-week high"). Names with < 252 sessions
	// of cached history are skipped.
	NewHighsToday *int `json:"new_highs_today"`
	// NewLowsToday is the symmetric count for new 252-bar lows.
	NewLowsToday *int `json:"new_lows_today"`
	// NetNewHighsPct is (NewHighsToday - NewLowsToday) / coverage × 100
	// where coverage is the count of names with enough history to
	// contribute. The classic "narrow rally" pattern is SPX near
	// highs with NetNewHighsPct near zero or negative — a small
	// number of mega-caps carrying the index while the median name
	// is rolling over.
	NetNewHighsPct *float64 `json:"net_new_highs_pct"`
	// History is the trailing daily series, oldest first. Length is
	// bounded by BreadthSPXParams.HistoryDays. Each point carries
	// both SMA readings plus the new-highs/lows counts.
	History []BreadthDailyValue `json:"history,omitempty"`
	// Source identifies the data provenance for the headline value.
	// Free-form; renderers display verbatim.
	Source string `json:"source"`
	// Method is a short token naming the computation path so renderers
	// can disclose methodology. Current token:
	// "constituent-fanout-50/200dma+nh-v3"
	// (50-DMA + 200-DMA + new highs/lows over 252-bar rolling
	// max/min — all computed locally from constituent daily closes
	// pulled via IBKR's historical-bar feed, since IBKR doesn't
	// redistribute the underlying S&P DJI / NYSE breadth indices on
	// retail subscriptions).
	Method string `json:"method"`
	// AsOf is the daemon's wall-clock when the result was assembled.
	AsOf time.Time `json:"as_of"`
	// SessionKey is the US-equity session date represented by the
	// computed daily bars. It may differ from AsOf on weekends,
	// holidays, and before the current session's close is settled.
	SessionKey string `json:"session_key,omitempty"`
	// Stale reports that SessionKey is not the latest completed US-equity
	// session — the reading is a real past close, not the current one.
	// The engine withholds a below-coverage refresh and keeps serving the
	// previous snapshot, so a lane that stops producing serves plausible
	// numbers indefinitely; this is the field that dates them. It is
	// deliberately separate from State, which stays "ready" for a stale
	// snapshot: State gates whether regime, composite, and the brief
	// consume breadth at all, and a stale close is still evidence there.
	Stale bool `json:"stale,omitempty"`
	// SpotAt is the gateway-observation timestamp for the headline,
	// distinct from AsOf which covers history + headline.
	SpotAt time.Time `json:"spot_at,omitzero"`
	// DataType reflects the gateway's feed state when the headline
	// was captured — "live", "delayed", "frozen", "delayed-frozen",
	// or "" when no notice has arrived yet. Renderers use this to
	// dim the headline.
	DataType string `json:"data_type,omitempty"`
}

// GammaZeroSPXStatus values are returned on GammaZeroSPXResult.Status and
// drive the dashboard generator's "render the number" vs "render a
// loading state" choice. The compute is heavy (several minutes against
// hundreds of option legs) and runs on a daemon-internal goroutine, so the
// wire shape always carries a state. The daemon normally prewarms after
// gateway startup. Successful last-good data is served while a newer compute
// refreshes behind it after the 15-minute RTH soft TTL; outside regular option
// hours automatic refresh is not due.
//
// The four states mirror BreadthState's cold/computing/ready/error
// semantics so consumers can branch on Status uniformly across the two
// state-machine engines.
const (
	// GammaZeroStatusCold — no usable last-good exists and no compute is in
	// flight. This can persist off-hours because automatic refresh is not due.
	// Distinct from Computing, which will resolve without another kick.
	GammaZeroStatusCold = "cold"
	// GammaZeroStatusComputing — a background compute is in flight and no
	// usable last-good can be served; the EtaSeconds / Progress fields carry
	// refresh hints. Callers who can wait may set GammaZeroSPXParams.WaitMs >
	// 0 on the request to block up to that budget for the result.
	GammaZeroStatusComputing = "computing"
	// GammaZeroStatusReady — Result is the served successful last-good. During
	// RTH a newer calculation may refresh behind it; off-hours it can be
	// retained as typed closed-session context.
	GammaZeroStatusReady = "ready"
	// GammaZeroStatusError — the last compute failed; Error carries the
	// classified reason. Callers retry by re-invoking the method.
	GammaZeroStatusError = "error"
)

// Scope values for GammaZeroSPXParams.Scope. Empty Scope defaults to
// "spy+spx". The combined scope prefers fresh SPY+SPX; when a fresh SPX
// slice is unavailable it may compose fresh/cached SPY with the last
// successful SPX slice and mark the result degraded. If no usable SPX
// slice exists, combined degrades to SPY-only with a structured warning.
const (
	GammaZeroScopeSPY      = "spy"
	GammaZeroScopeSPX      = "spx"
	GammaZeroScopeCombined = "spy+spx"
)

// GammaZeroSPXParams is the input for MethodGammaZeroSPX. All fields are
// optional; defaults match the v1 calibration window documented in
// docs/internals/regime-dashboard.md.
type GammaZeroSPXParams struct {
	// WaitMs is the maximum time the daemon blocks on an in-flight or
	// just-kicked-off compute before returning the current state. 0
	// (the default) means "return immediately with whatever state we
	// have." A non-zero value is capped daemon-side to keep the RPC
	// under the per-method deadline.
	WaitMs int `json:"wait_ms,omitempty"`
	// Force, when true, starts a fresh diagnostic compute. If a good
	// cached result is already serving, the daemon keeps serving it and
	// promotes the forced compute only on success. Useful for diagnostics;
	// dashboards should leave this off and let the daily cache handle
	// freshness.
	Force bool `json:"force,omitempty"`
	// Scope selects which underlying(s) to compute. One of GammaZeroScopeSPY
	// ("spy"), GammaZeroScopeSPX ("spx"), or GammaZeroScopeCombined ("spy+spx").
	// Empty defaults to "spy+spx" with SPX-skipped fallback.
	Scope string `json:"scope,omitempty"`
	// IncludeProfiles asks clients/renderers to retain the full profile
	// arrays in JSON/MCP responses. The daemon compute always produces
	// profiles where meaningful; thin adapters may strip them by default
	// to keep agent/tool payloads compact.
	IncludeProfiles bool `json:"include_profiles,omitempty"`
}

// GammaZeroParams echoes the v1 calibration window back to the caller so
// renderers can show "computed over N expirations within ±X%." Future
// versions can add fields here without breaking the result shape — every
// renderer-relevant tuning parameter lives on this echo.
type GammaZeroParams struct {
	// ExpiryCount is the number of nearest non-0DTE-post-settlement
	// expirations included in the aggregation.
	ExpiryCount int `json:"expiry_count"`
	// StrikeWidthPct is the half-width of the strike grid around spot,
	// expressed as a fraction (0.10 = ATM ± 10 %).
	StrikeWidthPct float64 `json:"strike_width_pct"`
	// SweepRangePct is the half-range of the spot sweep used to find
	// the zero-crossing (0.15 = [0.85, 1.15] × spot).
	SweepRangePct float64 `json:"sweep_range_pct"`
	// WorkerCount is the per-leg fan-out concurrency. 4 matches the
	// documented safe gateway throttle; bumping it requires retuning
	// AcquireMarketDataSlot.
	WorkerCount int `json:"worker_count"`
}

// GammaProfilePoint is one (spot, dealer_gex) sample from the sweep.
// GEX is signed under the Perfiliev convention (call gamma positive,
// put gamma negative); a sign flip across two adjacent points is what
// the renderer reads as a "zero crossing."
type GammaProfilePoint struct {
	Spot float64 `json:"spot"`
	GEX  float64 `json:"gex"`
}

// StrikeConcentration is one row of the "where dealer hedging
// concentrates" table — the top strikes ranked by sign-agnostic gamma
// notional |Γ| × OI × multiplier × spot² × 0.01. This is the more
// robust signal in regimes where the Perfiliev dealer-sign assumption
// can invert (covered-call ETF flow, autocall barrier proximity); the
// renderer can present it alongside ZeroGamma as a "call wall / put
// wall" view that's sign-convention agnostic.
type StrikeConcentration struct {
	// Underlying identifies which index this strike belongs to —
	// "SPY" or "SPX" today. Populated by single-underlying computes
	// with that compute's sym, and carried through the combined-scope
	// merge so the renderer can label per-row in the top-strikes
	// table without re-deriving from the trading class. Empty means
	// the only underlying in scope.
	Underlying string `json:"underlying,omitempty"`
	// TradingClass is the listed class on the contract — "SPY",
	// "SPX" (AM-settled monthly), "SPXW" (PM-settled weekly).
	// Distinct from Underlying for SPX which lists both classes.
	// Empty in single-class results that don't need disambiguation.
	TradingClass string  `json:"trading_class,omitempty"`
	Strike       float64 `json:"strike"`
	Expiry       string  `json:"expiry"` // YYYY-MM-DD
	Right        string  `json:"right"`  // "C" | "P"
	AbsGEX       float64 `json:"abs_gex"`
	OI           int64   `json:"open_interest"`
}

// GammaLegDiagnosticCounts splits the priced-leg funnel into the
// conditions required for dealer GEX contribution. A leg can price and
// still fail to contribute when open interest is missing/zero, gamma is
// degenerate, or the resulting OI-weighted absolute GEX is zero. Missing
// OI is unknown, not zero; OpenInterestObservedLegs keeps that distinct
// from an observed zero-OI tick.
type GammaLegDiagnosticCounts struct {
	PricedLegs               int `json:"priced_legs"`
	ModelTickLegs            int `json:"model_tick_legs,omitempty"`
	DerivedLiveMidLegs       int `json:"derived_live_mid_legs,omitempty"`
	DerivedPrevCloseLegs     int `json:"derived_prev_close_legs,omitempty"`
	OpenInterestObservedLegs int `json:"oi_observed_legs,omitempty"`
	OILiveObservedLegs       int `json:"oi_live_observed_legs,omitempty"`
	OICarriedForwardLegs     int `json:"oi_carried_forward_legs,omitempty"`
	OpenInterestLegs         int `json:"oi_positive_legs"`
	GammaPositiveLegs        int `json:"gamma_positive_legs"`
	AbsGEXLegs               int `json:"abs_gex_positive_legs"`
}

// GammaLegDiagnostics carries the leg-quality funnel for the whole
// result plus splits that identify whether the drop happened at the
// underlying or trading-class level (for example SPX vs SPXW).
type GammaLegDiagnostics struct {
	Total          GammaLegDiagnosticCounts            `json:"total"`
	ByUnderlying   map[string]GammaLegDiagnosticCounts `json:"by_underlying,omitempty"`
	ByTradingClass map[string]GammaLegDiagnosticCounts `json:"by_trading_class,omitempty"`
}

// GammaCollectionDiagnostic exposes the source-level option-chain funnel for
// one (underlying, trading class, expiry) slice. It separates contract
// discovery/prewarm from option market-data and OI capture so a blocked gamma
// result can name the source failure rather than only reporting a rankability
// gate.
type GammaCollectionDiagnostic struct {
	Underlying               string `json:"underlying"`
	TradingClass             string `json:"trading_class,omitempty"`
	Expiry                   string `json:"expiry,omitempty"` // YYYY-MM-DD
	QualifiedContracts       int    `json:"qualified_contracts"`
	RequestedLegs            int    `json:"requested_legs"`
	PricedLegs               int    `json:"priced_legs"`
	ModelTickLegs            int    `json:"model_tick_legs,omitempty"`
	DerivedLiveMidLegs       int    `json:"derived_live_mid_legs,omitempty"`
	DerivedPrevCloseLegs     int    `json:"derived_prev_close_legs,omitempty"`
	MarketDataGenericTicks   string `json:"market_data_generic_ticks,omitempty"`
	OIGenericTickRequested   bool   `json:"oi_generic_tick_101_requested,omitempty"`
	OILiveObservedLegs       int    `json:"oi_live_observed_legs,omitempty"`
	OICarriedForwardLegs     int    `json:"oi_carried_forward_legs,omitempty"`
	OIPositiveLegs           int    `json:"oi_positive_legs,omitempty"`
	OIMissingLegs            int    `json:"oi_missing_legs,omitempty"`
	ContractMissingLegs      int    `json:"contract_missing_legs,omitempty"`
	Timeouts                 int    `json:"timeouts,omitempty"`
	PacingErrors             int    `json:"pacing_errors,omitempty"`
	FarmErrors               int    `json:"farm_errors,omitempty"`
	EntitlementErrors        int    `json:"entitlement_errors,omitempty"`
	SubscriptionRejects      int    `json:"subscription_rejects,omitempty"`
	StrikeCandidates         int    `json:"strike_candidates,omitempty"`
	StrikeSelected           int    `json:"strike_selected,omitempty"`
	StrikeCap                int    `json:"strike_cap,omitempty"`
	StrikeCapTruncated       bool   `json:"strike_cap_truncated,omitempty"`
	ExpiryCapTruncated       bool   `json:"expiry_cap_truncated,omitempty"`
	CollectionDurationMS     int64  `json:"collection_duration_ms,omitempty"`
	OISourceStatus           string `json:"oi_source_status,omitempty"` // live_observed | carried_forward | mixed | missing
	CarriedForwardSource     string `json:"carried_forward_source,omitempty"`
	CarriedForwardObservedAt string `json:"carried_forward_observed_at,omitempty"`
}

// Gamma rankability and quality-gate values keep displayable context separate
// from evidence that may participate in downstream regime decisions.
const (
	GammaRankabilityRankable    = "rankable"
	GammaRankabilityContextOnly = "context_only"
	GammaRankabilityBlocked     = "blocked"
	GammaRankabilityUnavailable = "unavailable"

	GammaQualityGatePass    = "pass"
	GammaQualityGateContext = "context"
	GammaQualityGateBlock   = "block"

	// GammaQualityGateFreshness, GammaQualityGateSPXCoverage, and
	// GammaFreshnessSessionMismatch cross the package boundary: the regime
	// input-currency model asks whether a non-rankable gamma result is blocked
	// on its publication cadence alone.
	GammaQualityGateFreshness     = "freshness"
	GammaQualityGateSPXCoverage   = "spx_coverage"
	GammaFreshnessSessionMismatch = "session_mismatch"
)

// GammaSignalQuality is the trading-grade gate for the gamma payload.
// The signed regime and sign-agnostic magnitude can be displayed whenever
// Result is present, but downstream regime/Stress consumers must only count
// the gamma band as market evidence when Rankability == "rankable".
type GammaSignalQuality struct {
	Rankability       string                        `json:"rankability"`
	RankabilityReason string                        `json:"rankability_reason,omitempty"`
	Freshness         string                        `json:"freshness,omitempty"`
	Session           string                        `json:"session,omitempty"`
	SessionKey        string                        `json:"session_key,omitempty"`
	CurrentSessionKey string                        `json:"current_session_key,omitempty"`
	AsOf              time.Time                     `json:"as_of,omitzero"`
	AgeSeconds        int64                         `json:"age_seconds,omitempty"`
	MaxAgeSeconds     int64                         `json:"max_age_seconds,omitempty"`
	Coverage          GammaQualityCoverage          `json:"coverage"`
	Gates             []GammaQualityGate            `json:"gates,omitempty"`
	Blockers          []string                      `json:"blockers,omitempty"`
	Context           []string                      `json:"context,omitempty"`
	ByUnderlying      map[string]GammaSignalQuality `json:"by_underlying,omitempty"`
}

// GammaQualityCoverage carries the numeric diagnostics used by the quality
// gates. Ratios are percentages in human units (95.0 means 95%).
type GammaQualityCoverage struct {
	PricedLegs           int     `json:"priced_legs"`
	RequestedLegs        int     `json:"requested_legs,omitempty"`
	FanoutCompletePct    float64 `json:"fanout_complete_pct,omitempty"`
	ModelTickLegs        int     `json:"model_tick_legs,omitempty"`
	DerivedLiveMidLegs   int     `json:"derived_live_mid_legs,omitempty"`
	DerivedPrevCloseLegs int     `json:"derived_prev_close_legs,omitempty"`
	OIObservedLegs       int     `json:"oi_observed_legs"`
	OILiveObservedLegs   int     `json:"oi_live_observed_legs,omitempty"`
	OICarriedForwardLegs int     `json:"oi_carried_forward_legs,omitempty"`
	OIPositiveLegs       int     `json:"oi_positive_legs"`
	GEXLegs              int     `json:"gex_legs"`
	OIObservedPct        float64 `json:"oi_observed_pct,omitempty"`
	OILiveObservedPct    float64 `json:"oi_live_observed_pct,omitempty"`
	OICarriedForwardPct  float64 `json:"oi_carried_forward_pct,omitempty"`
	OIPositivePct        float64 `json:"oi_positive_pct,omitempty"`
	DerivedIVPct         float64 `json:"derived_iv_pct,omitempty"`
	TopConcentrationPct  float64 `json:"top_concentration_pct,omitempty"`
	ExpirationCount      int     `json:"expiration_count,omitempty"`
	Has0DTE              bool    `json:"has_0dte"`
	Has1To7DTE           bool    `json:"has_1to7_dte"`
	HasTerm              bool    `json:"has_term"`
	SkewFitExpiries      int     `json:"skew_fit_expiries,omitempty"`
	MedianSkewRSquared   float64 `json:"median_skew_r_squared,omitempty"`
	MinSkewRSquared      float64 `json:"min_skew_r_squared,omitempty"`
}

// GammaQualityGate is one explicit quality decision. Status is "pass",
// "context", or "block"; block gates prevent rankability, context gates
// preserve the payload as context only.
type GammaQualityGate struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
}

// GammaWarningDetail is the human/agent-facing warning surface. The
// daemon may use compact codes internally, but the wire carries this
// scoped explanation so renderers do not have to decode raw tokens.
type GammaWarningDetail struct {
	// Code is the stable warning token, without lossy prose parsing.
	// Examples: "throttled", "0dte_no_legs",
	// "spx_unavailable:354", "oi_missing".
	Code string `json:"code"`
	// Scope names the affected slice: "SPY", "SPX", "SPY+SPX", or a
	// narrower trading class / expiry when the condition is that local.
	Scope string `json:"scope,omitempty"`
	// Severity is one of "info", "data_quality", or "methodology".
	// Renderers can show data_quality prominently and tuck info under
	// an expanded view.
	Severity string `json:"severity,omitempty"`
	// Message is a short user-facing explanation of the condition.
	Message string `json:"message"`
	// Impact explains how to read the gamma result in light of the
	// warning. Empty when the message is self-contained.
	Impact string `json:"impact,omitempty"`
	// Action is an optional non-advisory operational next step, such as
	// retrying during RTH or suppressing a known SPX entitlement banner.
	Action string `json:"action,omitempty"`
}

// GammaIndexSummary is a compact interpretation of one per-underlying
// gamma compute. It gives agents and text renderers the answer they
// usually need without walking profile arrays or knowing the raw
// sign-convention details.
type GammaIndexSummary struct {
	Underlying      string   `json:"underlying,omitempty"`
	SpotUnderlying  float64  `json:"spot_underlying,omitempty"`
	DataType        string   `json:"data_type,omitempty"`
	ZeroGamma       *float64 `json:"zero_gamma,omitempty"`
	ZeroGammaStatus string   `json:"zero_gamma_status,omitempty"`
	Regime          string   `json:"regime,omitempty"`
	SweepLowAbs     float64  `json:"sweep_low_abs,omitempty"`
	SweepHighAbs    float64  `json:"sweep_high_abs,omitempty"`
	LegCount        int      `json:"leg_count,omitempty"`
	PricedLegCount  int      `json:"priced_leg_count,omitempty"`
	GammaTotalAbs   float64  `json:"gamma_total_abs,omitempty"`
	Confidence      string   `json:"confidence,omitempty"`
	Interpretation  string   `json:"interpretation,omitempty"`
}

// GammaZeroSummary is the compact, non-advisory readout of a gamma
// result. The raw fields remain canonical for charting and backtests;
// Summary is for humans and agents answering "which gamma zero, if
// any, did we identify?"
type GammaZeroSummary struct {
	PrimaryStatement string                       `json:"primary_statement,omitempty"`
	ZeroGammaStatus  string                       `json:"zero_gamma_status,omitempty"`
	Regime           string                       `json:"regime,omitempty"`
	Confidence       string                       `json:"confidence,omitempty"`
	NotAdvice        string                       `json:"not_advice,omitempty"`
	PerIndex         map[string]GammaIndexSummary `json:"per_index,omitempty"`
}

// SkewFitInfo is the per-expiry diagnostic for the sticky-moneyness
// skew curve fitted at snapshot time. Populated only when SkewModel
// reports a fitted model (e.g. "sticky-moneyness-v1"); a renderer can
// surface it as "skew fit: 12 pts · R² 0.94 · m ∈ [-0.12, +0.09]" so
// the reader can audit how well the curve actually fit the observed
// IVs before acting on the zero-gamma level it implies.
//
// Range is the moneyness window m = ln(K/S) the curve was fitted over;
// scenario spots that push a leg's moneyness outside the window are
// clamped to the boundary during the sweep.
type SkewFitInfo struct {
	Points   int     `json:"points"`
	RSquared float64 `json:"r_squared"`
	// ResidualRMS is the root-mean-square fit residual in IV (vol)
	// units over the fitted legs. R² is amplitude-relative — a flat
	// smile reads as a poor fit even when residuals are tiny, and a
	// steep one as a good fit despite large absolute errors — so the
	// RMS is the number that actually bounds the repricing error the
	// sticky-moneyness sweep consumes. Zero means no residual was recorded.
	ResidualRMS float64    `json:"residual_rms,omitempty"`
	Range       [2]float64 `json:"range"`
}

// GammaZeroComputed is the actual zero-gamma payload — populated when
// GammaZeroSPXResult.Status is GammaZeroStatusReady. Kept as a separate
// struct so the envelope (Status / Eta / Progress / Result pointer)
// can evolve independently of the computation payload.
//
// Sign convention: ZeroGamma assumes the 2018-era "dealers long calls,
// short puts" Perfiliev convention. This is a defensible baseline at
// the SPX index level but can invert near autocallable barriers and
// when covered-call ETF flow dominates. Treat ZeroGamma as a regime
// hint, not a precise level; consult TopStrikes (sign-agnostic) for
// the more robust positioning view. See docs/internals/regime-dashboard.md
// for the full methodology disclosure.
//
// Combined-scope semantics:
//
// When Scope == "spy+spx", there is intentionally no top-level
// ZeroGamma, GapPct, GammaSign, SpotUnderlying, or horizon bucket.
// SPY and SPX live on different price scales, so consumers must read
// per_index.SPY and per_index.SPX for price-level regime detail. The
// combined top level is limited to scale-safe diagnostics: summary,
// regime agreement, sign-agnostic magnitude, top strikes, counts,
// warnings, method/source, citations, timestamps, and the per-index map.
type GammaZeroComputed struct {
	// SpotUnderlying is the price of the underlying instrument
	// (SPY or SPX — see Source) at which the aggregation was anchored;
	// a combined result carries it per index only. Field was renamed
	// from SpotSPX when the compute moved from SPX to the more liquid SPY
	// chain (SPY has continuous extended-hours quoting and a single
	// trading class, which keeps the compute robust off-hours).
	SpotUnderlying float64 `json:"spot_underlying,omitempty"`
	// SpotAt is the gateway-observation timestamp for SpotUnderlying.
	// Distinct from AsOf which covers the whole computation.
	SpotAt time.Time `json:"spot_at,omitzero"`
	// DataType is the gateway feed state shared by the underlying spot and
	// option-model inputs. Delayed results are accepted only when the option
	// fan-out used IBKR's delayed model-computation tick 83 throughout.
	DataType string `json:"data_type,omitempty"`

	// ZeroGamma is the dealer γ-zero level under the Perfiliev convention
	// (the spot where dealer net gamma crosses zero). nil when no
	// crossing exists within the sweep window — inspect GammaSign in
	// that case to learn whether the whole sweep is long-γ or short-γ.
	ZeroGamma *float64 `json:"zero_gamma,omitempty"`
	// GapPct is (SpotUnderlying − ZeroGamma) / ZeroGamma × 100. nil iff
	// ZeroGamma is nil. Sign convention: positive = spot above γ-zero
	// (dampening regime); negative = below γ-zero (amplifying regime).
	GapPct *float64 `json:"gap_pct,omitempty"`
	// GammaSign is "positive" or "negative" and is meaningful only when
	// ZeroGamma is nil — it tells the renderer which side of zero the
	// whole sweep landed on so the UI can say "all long-gamma" or "all
	// short-gamma in window."
	GammaSign string `json:"gamma_sign,omitempty"`
	// Profile is the full (spot, gex) sweep, sorted by scenario spot.
	Profile []GammaProfilePoint `json:"profile,omitempty"`
	// ProfilesUnavailable says why every profile of this result is absent
	// when it had some: after a restart the store can hold a newer gamma
	// result than the retained regime was built on. Empty otherwise.
	ProfilesUnavailable string `json:"profiles_unavailable,omitempty"`
	// ProfileMetrics retains exact local sign and detected crossings even
	// on compact surfaces that omit the full scenario arrays.
	ProfileMetrics     *GammaProfileMetrics `json:"profile_metrics,omitempty"`
	ProfileMetrics0DTE *GammaProfileMetrics `json:"profile_metrics_0dte,omitempty"`
	ProfileMetrics1to7 *GammaProfileMetrics `json:"profile_metrics_1to7,omitempty"`
	ProfileMetricsTerm *GammaProfileMetrics `json:"profile_metrics_term,omitempty"`
	// OptionSkews uses eligible observed IV observations regardless of OI availability.
	OptionSkews []OptionSkew `json:"option_skews,omitempty"`
	// Insight is a bounded explanation of this underlying's modeled book.
	Insight *GammaInsight `json:"insight,omitempty"`

	// GammaTotalAbs is the sign-agnostic magnitude signal at
	// SpotUnderlying: Σ |Γ| × OI × 100 × SpotUnderlying² × 0.01. In
	// dollar gamma terms: gross sampled convexity scaled to a 1% move.
	// This is not net dealer inventory or observed dealer hedging flow.
	GammaTotalAbs float64 `json:"gamma_total_abs"`
	// GammaTotalAbsConvention names the sign-handling for GammaTotalAbs
	// so downstream renderers can label it without re-deriving
	// methodology. Today's value is "sign-agnostic" — every leg's
	// magnitude |Γ|·OI·100·spot²·0.01 is summed unconditionally. This
	// is the convention-free read the M2 methodology refresh promotes
	// to co-primary alongside the signed γ-zero level.
	GammaTotalAbsConvention string `json:"gamma_total_abs_convention,omitempty"`
	// TopStrikes ranks individual option contracts by absolute gamma notional.
	TopStrikes []StrikeConcentration `json:"top_strikes"`
	// TopConcentrationPct is TopStrikes[0].AbsGEX / GammaTotalAbs × 100 —
	// what share of the sign-agnostic |Γ|·OI sum is parked at the single
	// largest strike. Renderers surface it as a one-line "this strike
	// dominates" cue alongside the table. Zero when TopStrikes is empty
	// or GammaTotalAbs is zero.
	TopConcentrationPct float64 `json:"top_concentration_pct,omitempty"`

	// SweepLowAbs / SweepHighAbs are the absolute spot bounds of the
	// sweep window in dollars: SpotUnderlying × (1 ± Params.SweepRangePct).
	// Surfaced for renderers that want to print "γ-zero outside swept
	// range $A.AA-$C.CC" without re-deriving the multiplication.
	SweepLowAbs  float64 `json:"sweep_low_abs,omitempty"`
	SweepHighAbs float64 `json:"sweep_high_abs,omitempty"`

	// Expirations is the YYYY-MM-DD list of expirations actually
	// included in the aggregation (after 0DTE-post-settlement filtering
	// and SPXW/SPX merging).
	Expirations []string `json:"expirations"`
	// LegCount is the number of option legs that contributed non-zero
	// open-interest-weighted gamma exposure to the profile. It excludes
	// priced legs whose IV landed but whose OI was missing/zero. Missing
	// OI is unknown, not zero, so those legs are omitted from dealer GEX
	// rather than zero-substituted.
	LegCount int `json:"leg_count"`
	// PricedLegCount is the number of option legs that delivered IV (or
	// a BS-IV fallback) and were usable for skew fitting. It can exceed
	// LegCount when IBKR supplied prices/IV but not open interest.
	PricedLegCount int `json:"priced_leg_count,omitempty"`
	// DerivedIVLegs counts how many priced legs used the BS-IV
	// Newton-Raphson fallback because the gateway never pushed a
	// model-computation tick. Pre-market this is often equal to
	// PricedLegCount (the model engine is idle); during regular hours it
	// should stay at 0. Renderers surface a "compute used N derived
	// IVs" disclosure so readers can tell those IVs came from option
	// quote/close inversion rather than live model ticks.
	DerivedIVLegs int `json:"derived_iv_legs,omitempty"`
	// ModelTickLegs counts priced legs whose IV came from IBKR's
	// option model-computation tick. DerivedLiveMidLegs and
	// DerivedPrevCloseLegs split the BS-IV fallback by price anchor:
	// live bid/ask midpoint versus prior-session option close. The
	// split is optional and additive; legacy consumers can continue to
	// read DerivedIVLegs as the total fallback count.
	ModelTickLegs        int `json:"model_tick_legs,omitempty"`
	DerivedLiveMidLegs   int `json:"derived_live_mid_legs,omitempty"`
	DerivedPrevCloseLegs int `json:"derived_prev_close_legs,omitempty"`
	// LegDiagnostics explains how priced legs flowed through the
	// GEX-contribution funnel. It is especially useful when a forced
	// off-hours run prices legs but every row has missing/zero OI.
	LegDiagnostics *GammaLegDiagnostics `json:"leg_diagnostics,omitempty"`
	// CollectionDiagnostics exposes the source-level request funnel per
	// underlying/tradingClass/expiry: contracts qualified, market-data legs
	// requested, priced legs, live-vs-carried OI, timeouts, rejects, and cap
	// truncation. This is the production diagnostic surface for deciding
	// whether gamma is source-limited or merely gate-blocked.
	CollectionDiagnostics []GammaCollectionDiagnostic `json:"collection_diagnostics,omitempty"`
	// Quality is the explicit rankability contract for gamma as an
	// algo-trading signal. Result can be present while Quality says
	// "context_only" or "blocked"; regime/Stress consumers must not
	// count the gamma band unless this says "rankable".
	Quality *GammaSignalQuality `json:"quality,omitempty"`
	// Warnings is the daemon-internal list of non-fatal condition codes:
	// "no_crossing_in_window", "spxw_partial_oi", "throttled",
	// "all_iv_derived". Empty when the computation was clean. It is not
	// serialized; wire consumers read WarningDetails instead.
	// Runs whose leg coverage falls below the compute's minimum
	// persist threshold are surfaced as Status="error" with no
	// Result, not as a warning — see the compute's coverage
	// gate (mirror of breadth's MinCoverageFraction=0.80 pattern).
	Warnings []string `json:"-"`
	// WarningDetails is the serialized warning surface: scoped,
	// user-facing explanations plus optional impact/action text.
	WarningDetails []GammaWarningDetail `json:"warning_details,omitempty"`
	// Summary is a compact interpretation of the result. It is designed
	// for CLI/MCP consumers that need to answer "what did the model
	// identify?" before drilling into profile arrays.
	Summary *GammaZeroSummary `json:"summary,omitempty"`

	// ZeroGamma0DTE / Profile0DTE / GammaSign0DTE / LegCount0DTE are the
	// same headline triple computed over legs with DTE == 0 only —
	// same-day expiries before their settlement cutoff. Captures the
	// short-fuse flow that Cboe's 2025 data shows is ~59% of SPX
	// volume, isolated from the longer-dated weeklies and monthlies.
	// Nil when no 0DTE legs fell in the bucket (e.g. mid-week after
	// Monday's daily settled, before the next daily lists) OR when
	// the sweep over those legs had no crossing inside the ±10% band.
	// GammaSign0DTE="no_data" plus a "0dte_no_legs" warning communicate
	// the empty-bucket case.
	ZeroGamma0DTE *float64            `json:"zero_gamma_0dte,omitempty"`
	Profile0DTE   []GammaProfilePoint `json:"profile_0dte,omitempty"`
	GammaSign0DTE string              `json:"gamma_sign_0dte,omitempty"`
	LegCount0DTE  int                 `json:"leg_count_0dte,omitempty"`

	// ZeroGamma1to7 / Profile1to7 / GammaSign1to7 / LegCount1to7 are the
	// matching triple for legs with 0 < DTE ≤ 7 days — overnight
	// through one calendar week. Captures end-of-week dynamics
	// (weeklies, EOW Friday flow) without commingling with the 0DTE
	// term that swamps the bucket on a third Friday.
	ZeroGamma1to7 *float64            `json:"zero_gamma_1to7,omitempty"`
	Profile1to7   []GammaProfilePoint `json:"profile_1to7,omitempty"`
	GammaSign1to7 string              `json:"gamma_sign_1to7,omitempty"`
	LegCount1to7  int                 `json:"leg_count_1to7,omitempty"`

	// ZeroGammaTerm / ProfileTerm / GammaSignTerm / LegCountTerm are the
	// matching triple for legs with DTE > 7 days — monthly OPEX and
	// quarterly horizons. Slower-moving than the two near buckets;
	// dominated by collar/structured-product positioning rather than
	// dealer-flow speed.
	ZeroGammaTerm *float64            `json:"zero_gamma_term,omitempty"`
	ProfileTerm   []GammaProfilePoint `json:"profile_term,omitempty"`
	GammaSignTerm string              `json:"gamma_sign_term,omitempty"`
	LegCountTerm  int                 `json:"leg_count_term,omitempty"`

	// MethodologyCitations is the short bibliography backing the
	// methodology disclosure. Each entry is a single line of the form
	// "Author (Year) — short claim". Surfaced on the result envelope so
	// renderers can show the citations alongside the headline numbers
	// without the user having to consult out-of-band documentation.
	MethodologyCitations []string `json:"methodology_citations,omitempty"`

	// SkewModel names the IV model used during the sweep. v2 cutover:
	// "sticky-moneyness-v1" means a quadratic skew curve in
	// log-moneyness was fitted per expiry and σ was looked up at each
	// (scenario spot, strike) pair. Empty when the curve fell back to
	// sticky-IV everywhere (degenerate fits across every expiry); a
	// per-expiry fallback shows up in warning_details.
	SkewModel string `json:"skew_model,omitempty"`
	// SkewFitQuality is one SkewFitInfo per expiry that fitted a curve
	// successfully. Keyed by compact YYYYMMDD. Renderers can show fit
	// quality alongside the headline so the reader can audit how
	// confident the underlying skew curve is.
	SkewFitQuality map[string]SkewFitInfo `json:"skew_fit_quality,omitempty"`

	// Params echoes the v1 calibration window so a renderer can show
	// "computed over 6 expirations inside ATM ± 10%" without consulting
	// out-of-band documentation. The daemon caps the live fan-out to
	// the nearest 80 listed strikes per expiry; warning_details includes
	// strike_budget_capped when the candidate window exceeded that cap.
	Params GammaZeroParams `json:"params"`
	// Source identifies the data provenance for the headline numbers.
	Source string `json:"source"`
	// AuthorityProvenance is empty for a current-code compute. A non-empty
	// value identifies an explicit persistence recovery path and is consumed
	// by the gamma quality gate; recovered evidence remains displayable but
	// cannot become a rankable trading signal merely because its timestamp is
	// inside the current session.
	AuthorityProvenance string `json:"authority_provenance,omitempty"`
	// Method is a short stable token for the computation path. v3:
	// "bs-gamma-profile-v3-stickymoneyness-0dte-split". The v3 bump
	// signals two semantic changes from v2:
	//   - horizon split is now 0DTE / 1-7 / >7 (was ≤7 / >7), because
	//     Cboe 2025 data shows 0DTE = ~59% of SPX volume and lumping
	//     it with weeklies muddies the signal.
	//   - the per-leg snapshot gamma is BS-recomputed from captured IV
	//     rather than read from the gateway's optional Greeks tick;
	//     fixes a v2 race where IV-but-no-Greeks legs contributed 0 to
	//     GammaTotalAbs.
	// "perfiliev" is dropped from the token because Perfiliev's
	// published method used sticky-IV; the sticky-moneyness refinement
	// is citable to Derman / Daglish-Hull-Suo (see MethodologyCitations).
	// Full disclosure lives in docs/internals/regime-dashboard.md so
	// renderers can deep-link.
	Method string `json:"method"`
	// AsOf is the daemon's wall-clock when the compute finished.
	AsOf time.Time `json:"as_of"`
	// DurationMS is honest about how long the compute took on the wall
	// clock; useful for tuning ExpiryCount / StrikeWidthPct.
	DurationMS int64 `json:"duration_ms"`

	// Scope is the discriminator for combined-vs-single-underlying
	// payloads:
	//   "spy"     — SPY-only; PerIndex is nil
	//   "spx"     — SPX-only (--only=spx); PerIndex is nil
	//   "spy+spx" — combined; price-level fields stay under PerIndex
	//               because there is no meaningful combined price scale.
	// Empty is treated as Scope="spy" by legacy renderers only.
	Scope string `json:"scope,omitempty"`

	// PerIndex carries the per-underlying detail when Scope="spy+spx".
	// Nil for single-underlying scopes. Keys are uppercased symbols
	// ("SPY", "SPX"). Each entry is a self-contained GammaZeroComputed
	// with its own Scope ("spy" or "spx"), so a renderer can recurse on
	// the per-index slice and reuse the single-underlying formatting.
	//
	// Pointer values rather than struct values so the field can be
	// nil-checked rather than length-tested in renderers, and so the
	// recursive type doesn't bloat the SPY-only path's payload.
	PerIndex map[string]*GammaZeroComputed `json:"per_index,omitempty"`

	// PartialClasses surfaces per-trading-class entitlement gaps when
	// one class of an underlying lands but the other 354s. Keyed by
	// the unreachable trading class (e.g. {"SPX": "354"} when SPX-class
	// AM-monthlies return "not subscribed" but SPXW-class weeklies
	// land). Empty when both classes land cleanly OR when neither
	// lands (the latter surfaces as Status="error" upstream).
	PartialClasses map[string]string `json:"partial_classes,omitempty"`

	// RegimeAgreement classifies whether the SPY and SPX dealer-gamma
	// regimes agree, populated only on Scope="spy+spx" runs. One of:
	//
	//   "agree:long-gamma"  — both indices' sweeps stay positive (dealer
	//                         long-γ across the ±15% window, stabilizing).
	//   "agree:short-gamma" — both stay negative (short-γ, amplifying).
	//   "agree:transition-gamma" — both are within ±2% of their γ-zero
	//                         crossings. The per-index ZeroGamma levels
	//                         carry the precise prices.
	//   "disagree"          — one index is long-γ, the other short-γ
	//                         (or transition while the other isn't).
	//                         The actionable signal: institutional SPX
	//                         book and retail/ETF SPY book are positioned
	//                         opposite, which the regime-call use case
	//                         cares about more than any combined number.
	//   ""                  — at least one bucket has no data; can't
	//                         classify. Renderers fall back to per-index.
	//
	// Replaces the earlier DecoupledCorr field, which gated on 20-day
	// price correlation. Price correlation stays > 0.99 essentially
	// always; that gate never fired and missed the actual case worth
	// flagging — gamma regimes that decouple while prices stay tightly
	// correlated.
	RegimeAgreement string `json:"regime_agreement,omitempty"`
}

// ExplicitlyRankable reports whether the reading's own quality record says it
// may rank a regime. A missing reading or a missing record does not.
func (c *GammaZeroComputed) ExplicitlyRankable() bool {
	return c != nil && c.Quality != nil && c.Quality.Rankability == GammaRankabilityRankable
}

// GammaZeroSPXResult is the envelope returned by MethodGammaZeroSPX.
// Always carries a Status; Result is populated when Status is "ready".
// The split (envelope vs computed payload) keeps the wire stable while
// the compute pipeline can evolve — adding fields to GammaZeroComputed
// doesn't churn the polling contract.
type GammaZeroSPXResult struct {
	// Status is one of GammaZeroStatusComputing / Ready / Error.
	Status string `json:"status"`
	// Refreshing is true when a newer compute is in flight while this
	// envelope serves the last good result. Ready + StartedAt cannot express
	// that: StartedAt describes the compute that produced Result, so without
	// this field a consumer cannot tell a current-session compute in flight
	// from one that never started. Mirrors BreadthSPXResult.Refreshing.
	Refreshing bool `json:"refreshing,omitempty"`
	// StartedAt is when the currently-relevant compute kicked off — for
	// "computing", that's the in-flight job; for "ready", it's the
	// compute that produced Result. Nil if no compute has ever started.
	StartedAt *time.Time `json:"started_at,omitempty"`
	// EtaSeconds is an initial estimate of the total wall-clock the
	// compute will need from kickoff. Used by renderers to show a
	// progress meter or set a polling cadence. 0 when Status != computing.
	EtaSeconds int `json:"eta_seconds,omitempty"`
	// Progress is a 0-100 hint, best-effort. 0 when Status != computing.
	Progress int `json:"progress,omitempty"`
	// Result is populated when Status == "ready".
	Result *GammaZeroComputed `json:"result,omitempty"`
	// DiagnosticResult is populated when a compute failed after collecting
	// source-level evidence (for example priced option legs with no usable OI),
	// or when a preserved ready cache has a newer failed diagnostic refresh.
	// It must not be treated as a trading signal; it exists to expose the
	// option-chain/OI source blocker that prevented Result from updating.
	DiagnosticResult *GammaZeroComputed `json:"diagnostic_result,omitempty"`
	// Error is populated when Status == "error".
	Error string `json:"error,omitempty"`
	// ColdReasonCode / ColdReason / ColdAction are populated when the
	// daemon knows why no fresh result can be served, and say when the
	// next attempt is due. On Status == "cold" they distinguish a
	// first-run cache from a persisted snapshot that existed but was
	// rejected by schema, methodology, or data-quality gates. They are
	// also populated on Status == "error" when the failed attempt is
	// being retained across a closed options session, where no automatic
	// retry runs until the next regular session — Error still carries the
	// failure itself and is not softened.
	ColdReasonCode string `json:"cold_reason_code,omitempty"`
	ColdReason     string `json:"cold_reason,omitempty"`
	ColdAction     string `json:"cold_action,omitempty"`
	// RetryOfErrorAt + RetryOfErrorSummary are non-nil/non-empty only
	// when Status == "computing" AND the in-flight compute was kicked
	// because the previous attempt failed past gammaErrorRetryTTL. The
	// renderer surfaces them as "computing · retry of <summary> at
	// HH:MM:SS" so the user sees the prior failure context — without
	// this, the dashboard silently switched from "error" to "computing"
	// and the user had to grep the daemon log to understand why.
	RetryOfErrorAt      *time.Time `json:"retry_of_error_at,omitempty"`
	RetryOfErrorSummary string     `json:"retry_of_error_summary,omitempty"`
}

// StripGammaProfiles removes chart-sized sweep arrays from a gamma result
// while preserving headline levels, summaries, warning details, counts, and
// top strikes. CLI JSON and MCP use this by default so agents do not receive
// tens of kilobytes of points unless they explicitly ask for profiles.
func StripGammaProfiles(r *GammaZeroSPXResult) {
	if r == nil {
		return
	}
	stripGammaComputedProfiles(r.Result)
	stripGammaComputedProfiles(r.DiagnosticResult)
}

// StripRegimeGammaProfiles removes large gamma profiles from every regime
// projection while preserving its summary and quality evidence.
func StripRegimeGammaProfiles(r *RegimeSnapshotResult) {
	if r == nil {
		return
	}
	StripGammaProfiles(&r.GammaZero.Envelope)
}

// CompactRegimeSnapshot removes methodology prose and chart/history payloads
// from a regime response while preserving the current measurements, summary,
// composite counts, streaks, quality provenance, scoped warnings, and gamma
// headline diagnostics. CLI --json and MCP use this default shape so agent
// consumers get the decision surface without multi-kilobyte notes blocks.
func CompactRegimeSnapshot(r *RegimeSnapshotResult) {
	if r == nil {
		return
	}
	StripRegimeGammaProfiles(r)
	r.VIXTermStructure.Notes = ""
	r.VolOfVol.Notes = ""
	r.HYGSPYDivergence.Notes = ""
	r.CreditSpreads.Notes = ""
	r.FundingStress.Notes = ""
	r.USDJPY.Notes = ""
	r.GammaZero.Notes = ""
	r.Breadth.Notes = ""
	r.Breadth.Envelope.History = nil
}

func stripGammaComputedProfiles(c *GammaZeroComputed) {
	if c == nil {
		return
	}
	c.Profile = nil
	c.ProfilesUnavailable = ""
	c.Profile0DTE = nil
	c.Profile1to7 = nil
	c.ProfileTerm = nil
	for _, sub := range c.PerIndex {
		stripGammaComputedProfiles(sub)
	}
}
