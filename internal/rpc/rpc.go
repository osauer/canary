// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/osauer/canary/v3/internal/risk"
)

// Daemon method names are stable wire identifiers shared by every adapter.
const (
	MethodAccountSummary          = "account.summary"
	MethodPositionsList           = "positions.list"
	MethodPositionsRisk           = "positions.risk"
	MethodQuoteSnapshot           = "quote.snapshot"
	MethodQuoteSubscribe          = "quote.subscribe"
	MethodDisplaySubscribe        = "display.subscribe"
	MethodChainFetch              = "chain.fetch"
	MethodChainExpiries           = "chain.expiries"
	MethodTechnical               = "technical.snapshot"
	MethodMarketCalendar          = "market.calendar"
	MethodStatusHealth            = "status.health"
	MethodTradingStatus           = "trading.status"
	MethodCashSweepPreferencesGet = "settings.cash_sweep.get"
	MethodCashSweepPrioritySet    = "settings.cash_sweep.set_priority"
	MethodSettingsGet             = "settings.get"
	MethodSettingsUpdate          = "settings.update"
	MethodOrdersOpen              = "orders.open"
	MethodOrdersHistory           = "orders.history"
	MethodOrderStatus             = "order.status"
	MethodOrderPreview            = "order.preview"
	MethodStrategyPreview         = "strategy.preview"
	MethodBreadthSPX              = "breadth.spx"
	MethodGammaZeroSPX            = "gamma.zero_spx"
	MethodRegimeSnapshot          = "regime.snapshot"
	MethodRegimeMonitor           = "regime.monitor"
	MethodStressSnapshot          = "stress.snapshot"
	MethodOrderPlace              = "order.place"
	MethodOrderModify             = "order.modify"
	MethodOrderCancel             = "order.cancel"
	// MethodOrderStage stages one reviewed order untransmitted in TWS; a
	// person transmits it there. It is served by every build.
	MethodOrderStage = "order.stage"
	// MethodStagingStatus reports the staging switch, the account it is tied
	// to, the caps in force and the staged orders Canary remembers.
	MethodStagingStatus = "staging.status"
	// MethodStagingSet turns staging on or off.
	MethodStagingSet = "staging.set"
	// MethodStagingClear records that the person deleted the waiting staged
	// lines in TWS. Human terminal only.
	MethodStagingClear = "staging.clear"
)

// Error codes classify terminal request failures carried by Error.Code.
const (
	CodeUnknownMethod      = "unknown_method"
	CodeBadRequest         = "bad_request"
	CodeGatewayUnavailable = "gateway_unavailable"
	CodeSymbolInactive     = "symbol_inactive"
	CodeTimeout            = "timeout"
	CodeTradingDisabled    = "trading_disabled"
	// CodeOrderStagingRefused means an order was not staged in TWS; the
	// message says why.
	CodeOrderStagingRefused = "order_staging_refused"
	CodeInternal            = "internal"
)

// CodeRegimeUnavailable means the daemon has no complete, validated
// last-good regime snapshot to serve. It is deliberately distinct from
// gateway_unavailable: a disconnected gateway does not make a persisted
// last-good snapshot disappear, while a cold authority cannot return a
// partial dashboard as if it were current state.
const CodeRegimeUnavailable = "regime_unavailable"

// CodeNotApplicable answers a method this daemon's broker does not serve: off for
// this broker, not broken. An MCP tool returns it as a result, never an error.
const CodeNotApplicable = "not_applicable"

// MarketDataType values carried on Quote.DataType, Frame.DataType, and
// ChainResult.DataType. IBKR's tickMarketDataType message (58) maps
// gateway feed state onto live, frozen, delayed and delayed-frozen; the
// daemon sets unknown, prev_close and closed from its own reading of the
// quote and the session. Adapters render a badge based on the value.
// HealthResult.DataType remains on the wire shape (omitempty) for
// renderer-fallback compatibility but is no longer written by the daemon:
// status has no per-request data type to report.
//
// Empty string means the gateway has not sent a notice yet; it is treated
// as live for rendering (see IsLiveDataType).
const (
	MarketDataUnknown       = "unknown"
	MarketDataLive          = "live"
	MarketDataFrozen        = "frozen"
	MarketDataDelayed       = "delayed"
	MarketDataDelayedFrozen = "delayed-frozen"
	MarketDataPrevClose     = "prev_close"
	MarketDataClosed        = "closed"
)

// IsLiveDataType reports whether the gateway's per-reqID feed state is
// "live ticks", treating empty-string the same as live (no notice yet).
// Used by renderers to decide whether to dim a row or show a phase badge.
func IsLiveDataType(dt string) bool {
	return dt == "" || dt == MarketDataLive
}

// IsOptionRTH reports whether the given instant falls within U.S. listed-
// equity-option regular trading hours: weekdays 09:30–16:00 ET.
//
// Used in preference to IsLiveDataType for the option chain because the
// underlying ETF can stay "live" via extended-hours quoting on SMART/ARCA
// while the option markets themselves are closed — IsLiveDataType won't
// fire in that window, but the chain has
// no bid/ask and IVs come from IBKR's model-computation engine off
// prior-session prices. The clock-gated check captures that state.
//
// Holidays are NOT modeled. The fall-through is "open" on those days; the
// existing model-tick → BS-IV fallback chain keeps results usable, and a
// missed disclosure on a holiday is preferable to mis-flagging a regular
// session.
//
// Display cadence only — never use this for policy blockers or eligibility
// gates. Those must go through a marketcal-backed authority (the daemon's
// optionSessionOpen), which models holidays, early closes, and the 16:15
// options close, and falls back to the weekday clock only outside the
// calendar's embedded coverage.
//
// Fail-open: if the America/New_York zone can't be loaded (e.g. tzdata
// missing in a minimal container), returns true so the banner stays
// suppressed rather than firing during RTH.
func IsOptionRTH(now time.Time) bool {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		return true
	}
	t := now.In(ny)
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday {
		return false
	}
	open := time.Date(t.Year(), t.Month(), t.Day(), 9, 30, 0, 0, ny)
	closeT := time.Date(t.Year(), t.Month(), t.Day(), 16, 0, 0, 0, ny)
	return !t.Before(open) && t.Before(closeT)
}

// SessionClass classifies an instant by its U.S. equity-options session
// phase. Callers that need different cadence in pre vs RTH vs post vs
// closed (most prominently the gamma cache's session-aware soft-TTL)
// branch on this rather than re-deriving the boundaries themselves.
//
// Boundaries (America/New_York):
//   - Pre   : weekdays 04:00–09:30
//   - RTH   : weekdays 09:30–16:00
//   - Post  : weekdays 16:00–20:00
//   - Closed: everything else (overnight + weekends)
//
// Holidays are NOT modeled — same fall-through policy as IsOptionRTH.
type SessionClass int

// Session classes partition the U.S. equity-options day using the boundaries
// documented on [SessionClass].
const (
	SessionClosed SessionClass = iota
	SessionPre
	SessionRTH
	SessionPost
)

// String renders the session class for log lines and debug output.
// Not load-bearing on the wire (the gamma cache holds the enum value
// directly), but used in test failure messages and warning logs.
func (c SessionClass) String() string {
	switch c {
	case SessionPre:
		return "pre"
	case SessionRTH:
		return "rth"
	case SessionPost:
		return "post"
	default:
		return "closed"
	}
}

// ClassifySession returns the SessionClass containing now. Fail-safe:
// if America/New_York can't be loaded (minimal container, missing
// tzdata), returns SessionRTH — the broadest "treat as active" answer
// so refresh cadence isn't accidentally disabled under degraded zone
// data. Mirrors IsOptionRTH's fail-open policy.
func ClassifySession(now time.Time) SessionClass {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		return SessionRTH
	}
	t := now.In(ny)
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday {
		return SessionClosed
	}
	pre := time.Date(t.Year(), t.Month(), t.Day(), 4, 0, 0, 0, ny)
	open := time.Date(t.Year(), t.Month(), t.Day(), 9, 30, 0, 0, ny)
	closeT := time.Date(t.Year(), t.Month(), t.Day(), 16, 0, 0, 0, ny)
	post := time.Date(t.Year(), t.Month(), t.Day(), 20, 0, 0, 0, ny)
	switch {
	case t.Before(pre):
		return SessionClosed
	case t.Before(open):
		return SessionPre
	case t.Before(closeT):
		return SessionRTH
	case t.Before(post):
		return SessionPost
	default:
		return SessionClosed
	}
}

// Frame-level error codes used in FrameError.Code. These are terminal: a
// frame carrying any of these is the last frame the consumer will receive
// on its subscription. Distinct from the request-envelope error codes
// because the wire shape (frame, not Error) and lifecycle (mid-stream
// vs synchronous) are different concerns.
const (
	FrameErrGatewayLost    = "gateway_lost"
	FrameErrDaemonShutdown = "daemon_shutdown"
)

// SecType values carried on PositionView.SecType. The daemon maps IBKR's
// raw three-letter SecType codes ("STK", "OPT") onto the canonical wire
// values below in positionSecType — full words, not the short forms IBKR
// accepts on ContractParams (a different path; see the doc-comment there).
//
// Compare against these constants in renderers and filters rather than
// literal strings. The constants prevent adapters from drifting between
// broker and canonical spellings.
const (
	SecTypeStock  = "STOCK"
	SecTypeOption = "OPTION"
	SecTypeFuture = "FUTURE"
	SecTypeIndex  = "INDEX"
)

// PositionQuotesAsStock reports whether a non-option position row is an
// equity — the only secType for which a stock quote on the bare symbol
// describes the holding. The non-option slice of PositionsResult carries
// every secType that is not OPT (BOND, BILL, FUND, FUT, CASH); those rows
// share the slice because they are not options, not because they are stocks,
// and joining one to an equity surface by symbol decorates a treasury
// symbolled "T" with AT&T's quote. This is the one shared classification for
// that join — daemon, CLI, and MCP must all use it rather than re-deriving
// it from the slice name. Unknown and absent secTypes classify false: absence
// of a type is not stock authority.
func PositionQuotesAsStock(row PositionView) bool {
	switch strings.ToUpper(strings.TrimSpace(row.SecType)) {
	case SecTypeStock, "STK", "ETF":
		return true
	default:
		return false
	}
}

// Request is one custom daemon-protocol request. Params contains the typed
// method payload; an absent Params value is distinct only where that method's
// decoder says so.
type Request struct {
	ID     string          `json:"id"`
	Method string          `json:"method"`
	Params json.RawMessage `json:"params,omitempty"`
}

// Response is one custom daemon-protocol response. Unary success uses Result;
// streams emit Frame values and terminate with End. Error is terminal when Ok
// is false.
type Response struct {
	ID     string          `json:"id"`
	Ok     bool            `json:"ok"`
	Result json.RawMessage `json:"result,omitempty"`
	Frame  json.RawMessage `json:"frame,omitempty"`
	Stream bool            `json:"stream,omitempty"`
	End    bool            `json:"end,omitempty"`
	Error  *Error          `json:"error,omitempty"`
}

// Error is the structured error payload for a failed request.
type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Fingerprint is a semantic identity for alert/dedupe surfaces. The Key is a
// stable sha256 over classified state, not raw prices, timestamps, or rendered
// prose. Monitors should use it to suppress duplicate alerts.
type Fingerprint struct {
	Version string `json:"version"`
	Key     string `json:"key"`
}

// Error implements the error interface so callers can return *Error.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	if e.Code != "" {
		return e.Code + ": " + e.Message
	}
	return e.Message
}

// ContractParams names a tradeable instrument on the REQUEST side.
//
// Asymmetry to watch for: SecType here uses the IBKR API's three-letter
// short form ("STK", "OPT", "FUT", "IND") because that's what the gateway
// accepts in reqMktData / reqContractDetails. The RESPONSE side
// (PositionView.SecType) uses the full word ("STOCK", "OPTION", ...) —
// see the SecType* constants above. The two shapes flow on different
// paths and the gateway uses different vocabularies at each end; this
// type uses the request vocabulary.
//
// Market is an optional shorthand for stock routing defaults. Empty / "us"
// preserves the legacy US SMART/USD path; "de" selects the German/Xetra
// EUR route used by IBKR's IBIS listing codes. Exchange/Currency/PrimaryExch
// override the shorthand when supplied.
//
// SecType "STK" for stocks/ETFs; "OPT" for options (Expiry, Strike,
// Right required).
type ContractParams struct {
	ConID int `json:"con_id,omitempty"`
	// Instrument may stand in for con_id on a request. The daemon resolves it
	// to the fields here and clears it, so no handler and no echo carries it.
	Instrument   InstrumentID `json:"instrument,omitzero"`
	Symbol       string       `json:"symbol"`
	SecType      string       `json:"sec_type,omitempty"` // STK | OPT | FUT | IND (request-side; see asymmetry note)
	Market       string       `json:"market,omitempty"`   // IBKR: us | de | uk; OpenD also hk | sg | cn | jp
	Exchange     string       `json:"exchange,omitempty"` // SMART, IBIS, ...
	PrimaryExch  string       `json:"primary_exchange,omitempty"`
	Currency     string       `json:"currency,omitempty"`
	LocalSymbol  string       `json:"local_symbol,omitempty"`
	TradingClass string       `json:"trading_class,omitempty"`
	Expiry       string       `json:"expiry,omitempty"` // YYYYMMDD
	Strike       float64      `json:"strike,omitempty"`
	Right        string       `json:"right,omitempty"` // C | P
	Multiplier   int          `json:"multiplier,omitempty"`
	// MinTick is the venue minimum price increment, enriched daemon-side from
	// broker contract details when known. Zero means unresolved: price
	// rounding falls back to the static US-style grid (0.01 for stocks) and
	// the broker's WhatIf refuses an increment the venue does not accept.
	MinTick float64 `json:"min_tick,omitempty"`
}

// QuoteSnapshotParams is the input for MethodQuoteSnapshot.
type QuoteSnapshotParams struct {
	Contract         ContractParams `json:"contract"`
	TimeoutMs        int            `json:"timeout_ms,omitempty"`
	IncludeLiquidity bool           `json:"include_liquidity,omitempty"`
}

// QuoteSubscribeParams is the input for MethodQuoteSubscribe.
type QuoteSubscribeParams struct {
	Contract ContractParams `json:"contract"`
}

// PositionsListParams filters the positions response. Both fields are
// honoured by the daemon (handlePositionsList in internal/daemon/handlers.go).
// Symbol matches the underlying (or the synthetic option key); empty returns
// every position. Type narrows to stocks ("stk") or options ("opt"); empty
// returns both. Filters are applied before the FX / Greeks decoration, so a
// narrowed query is also faster.
type PositionsListParams struct {
	Symbol string `json:"symbol,omitempty"`
	Type   string `json:"type,omitempty"` // stk | opt
}

// ChainFetchParams selects strikes around a centre for an expiry: Width
// listed strikes either side of the one nearest CenterStrike, or nearest the
// spot price when CenterStrike is zero.
type ChainFetchParams struct {
	Symbol       string  `json:"symbol"`
	Expiry       string  `json:"expiry"`                  // YYYY-MM-DD or YYYYMMDD
	Width        int     `json:"width"`                   // strikes each side of the centre, at most 15
	Side         string  `json:"side"`                    // calls | puts | both
	TradingClass string  `json:"trading_class,omitempty"` // SPX | SPXW for multi-class index chains; empty = auto
	CenterStrike float64 `json:"center_strike,omitempty"` // strike to centre on; zero = spot
}

// TechnicalParams asks the daemon to compute weekly-screening indicators from
// daily bars. Symbols may be passed as a comma-separated string by the CLI or
// as an array by MCP after normalisation.
type TechnicalParams struct {
	Symbols      []string `json:"symbols"`
	Benchmark    string   `json:"benchmark,omitempty"`     // default SPY
	LookbackDays int      `json:"lookback_days,omitempty"` // calendar days, default 420
	Market       string   `json:"market,omitempty"`        // us | de; applies to Symbols, not Benchmark
	Exchange     string   `json:"exchange,omitempty"`
	PrimaryExch  string   `json:"primary_exchange,omitempty"`
	Currency     string   `json:"currency,omitempty"`
	LocalSymbol  string   `json:"local_symbol,omitempty"`
	TradingClass string   `json:"trading_class,omitempty"`
}

// TechnicalRow is one symbol's trend, relative-strength, volatility, and
// liquidity summary. Percentage-like fields are decimal fractions:
// 0.10 means +10%. RS is symbol return minus benchmark return over the same
// trading-bar window.
type TechnicalRow struct {
	Symbol              string    `json:"symbol"`
	Currency            string    `json:"currency,omitempty"`
	Price               *float64  `json:"price,omitempty"`
	PriceAsOf           string    `json:"price_as_of,omitempty"`
	Bars                int       `json:"bars"`
	SMA50               *float64  `json:"sma_50,omitempty"`
	SMA200              *float64  `json:"sma_200,omitempty"`
	PctAbove50DMA       *float64  `json:"pct_above_50dma,omitempty"`
	PctAbove200DMA      *float64  `json:"pct_above_200dma,omitempty"`
	Return21D           *float64  `json:"return_21d,omitempty"`
	Return63D           *float64  `json:"return_63d,omitempty"`
	Return126D          *float64  `json:"return_126d,omitempty"`
	BenchmarkReturn63D  *float64  `json:"benchmark_return_63d,omitempty"`
	BenchmarkReturn126D *float64  `json:"benchmark_return_126d,omitempty"`
	RS63D               *float64  `json:"rs_63d,omitempty"`
	RS126D              *float64  `json:"rs_126d,omitempty"`
	ATR14               *float64  `json:"atr_14,omitempty"`
	ATRPct              *float64  `json:"atr_pct,omitempty"`
	AvgVolume20D        *int64    `json:"avg_volume_20d,omitempty"`
	AvgDollarVolume20D  *float64  `json:"avg_dollar_volume_20d,omitempty"`
	LiquiditySampleDays int       `json:"liquidity_sample_days,omitempty"`
	TrendState          string    `json:"trend_state,omitempty"`
	DataQuality         string    `json:"data_quality,omitempty"` // ok | partial | insufficient_data | error
	MissingReasons      []string  `json:"missing_reasons,omitempty"`
	Error               string    `json:"error,omitempty"`
	AsOf                time.Time `json:"as_of,omitzero"`
}

// TechnicalResult is MethodTechnical's payload.
type TechnicalResult struct {
	Benchmark      string         `json:"benchmark"`
	LookbackDays   int            `json:"lookback_days"`
	Market         string         `json:"market,omitempty"`
	Exchange       string         `json:"exchange,omitempty"`
	PrimaryExch    string         `json:"primary_exchange,omitempty"`
	Currency       string         `json:"currency,omitempty"`
	Rows           []TechnicalRow `json:"rows"`
	WarningDetails []DataWarning  `json:"warning_details,omitempty"`
	AsOf           time.Time      `json:"as_of"`
}

// MarketCalendarParams requests official exchange-session context. The daemon
// normalizes Market to the stable result.market token. Date is YYYY-MM-DD in
// that market's timezone and is evaluated at local noon. A nonzero At takes
// precedence over Date and queries the market at that exact instant. Days is
// the number of forward calendar dates, including the selected date; zero or
// negative selects 14, and values above 400 are capped at 400.
type MarketCalendarParams struct {
	Market string    `json:"market,omitempty"`
	Date   string    `json:"date,omitempty"`
	At     time.Time `json:"at,omitzero"`
	Days   int       `json:"days,omitempty"`
	// Symbol asks, for the us market only, for the broker's own hours of one
	// US stock beside the calendar (BrokerHours).
	Symbol string `json:"symbol,omitempty"`
}

// MarketWindow is a scheduled interval with an inclusive open and exclusive
// close. Gaps between windows are not tradable under this calendar contract.
type MarketWindow struct {
	Open  time.Time `json:"open"`
	Close time.Time `json:"close"`
}

// MarketSession is one official market-calendar row. Open and Close are present
// only for supported trading dates. State unknown means the date is outside
// official coverage, not that the market is closed. IsOpen describes the queried
// instant; future rows describe schedules and do not assert live market state.
type MarketSession struct {
	Market        string         `json:"market"`
	Label         string         `json:"label,omitempty"`
	Date          string         `json:"date"`
	Timezone      string         `json:"timezone"`
	State         string         `json:"state"`
	IsOpen        bool           `json:"is_open"`
	Reason        string         `json:"reason,omitempty"`
	Open          time.Time      `json:"open,omitzero"`
	Close         time.Time      `json:"close,omitzero"`
	Windows       []MarketWindow `json:"windows,omitempty"`
	NextOpen      *time.Time     `json:"next_open,omitempty"`
	NextClose     *time.Time     `json:"next_close,omitempty"`
	Source        string         `json:"source,omitempty"`
	SourceURL     string         `json:"source_url,omitempty"`
	CoverageStart string         `json:"coverage_start,omitempty"`
	CoverageEnd   string         `json:"coverage_end,omitempty"`
	Notes         string         `json:"notes,omitempty"`
	// Extended, Phase and TradeDate describe the US stock trade day around
	// the regular session. Only the calendar read fills them, and only for
	// us_equity; State, IsOpen, Open, Close and Windows keep describing the
	// regular session alone.
	//
	// Extended is set on a session date: the night, pre-market and
	// after-hours windows stocks trade in around its regular session.
	Extended *MarketExtendedHours `json:"extended,omitempty"`
	// Phase is where the read's instant falls: overnight, pre_market,
	// regular, post_market or closed. Set on the session for that instant.
	Phase string `json:"phase,omitempty"`
	// TradeDate is the session date a stock trade at that instant carries
	// (it rolls at 20:00 New York); set while Phase is not closed.
	TradeDate string `json:"trade_date,omitempty"`
}

// MarketExtendedHours are the windows US stocks trade in around one regular
// session. Overnight opens at 21:00 New York on the calendar day before the
// session date and is absent for dates before the night session existed.
type MarketExtendedHours struct {
	Overnight  *MarketWindow `json:"overnight,omitempty"`
	PreMarket  *MarketWindow `json:"pre_market,omitempty"`
	PostMarket *MarketWindow `json:"post_market,omitempty"`
}

// MarketBrokerHours is what the broker itself says one stock's hours are,
// read from its contract details at AsOf: every window it lists in which
// the stock can trade, and the ones it calls liquid (the regular session).
// It is evidence to hold against the calendar, not a schedule Canary acts
// on. Unavailable says why there are no windows.
type MarketBrokerHours struct {
	Symbol      string         `json:"symbol"`
	ConID       int            `json:"con_id,omitempty"`
	Timezone    string         `json:"timezone,omitempty"`
	Trading     []MarketWindow `json:"trading,omitempty"`
	Liquid      []MarketWindow `json:"liquid,omitempty"`
	Unavailable string         `json:"unavailable,omitempty"`
	AsOf        time.Time      `json:"as_of"`
}

// MarketCalendarResult is MethodMarketCalendar's payload.
type MarketCalendarResult struct {
	Market        string          `json:"market"`
	Label         string          `json:"label"`
	Timezone      string          `json:"timezone"`
	AsOf          time.Time       `json:"as_of"`
	CoverageStart string          `json:"coverage_start"`
	CoverageEnd   string          `json:"coverage_end"`
	Source        string          `json:"source"`
	SourceURL     string          `json:"source_url"`
	Session       MarketSession   `json:"session"`
	Sessions      []MarketSession `json:"sessions,omitempty"`
	// BrokerHours answers MarketCalendarParams.Symbol.
	BrokerHours *MarketBrokerHours `json:"broker_hours,omitempty"`
}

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
// docs/docs/internals/regime-dashboard.md.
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
// the more robust positioning view. See docs/docs/internals/regime-dashboard.md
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
	// Runs whose leg coverage falls below the MinLegCoverageFraction
	// persist threshold are surfaced as Status="error" with no
	// Result, not as a warning — see gamma_zero_compute's coverage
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
	// Full disclosure lives in docs/docs/internals/regime-dashboard.md so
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
	c.Profile0DTE = nil
	c.Profile1to7 = nil
	c.ProfileTerm = nil
	for _, sub := range c.PerIndex {
		stripGammaComputedProfiles(sub)
	}
}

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
	// NextDueAt is a producer-verified publication boundary for a not_due
	// daily close. It never makes the observation confirmation-eligible.
	NextDueAt *time.Time `json:"next_due_at,omitempty"`
}

// Regime freshness values compare a row with its native publication cadence.
// Only fresh is confirmation-eligible; the rest are context or defect
// (internal-docs/design/regime-input-currency.md).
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
	// judged on these alone (owner decision 2026-11-24 18:26 CET, "Yes,
	// closes only"): HYGClose against HYG50DMA, SPYClose against 97% of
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

// Quote is the daemon's snapshot result.
//
// RegularClose is the latest completed regular-session close (daily bars when
// the market is closed; the gateway close tick during regular hours).
// QuotePrice is the current live/pre/post/overnight indication selected from
// last → mark → bid/ask midpoint → bid → ask. Price/PriceSource are retained
// as the legacy selected-price pair and mirror QuotePrice when an indicative
// quote exists, otherwise RegularClose. PrevClose is the comparison anchor for
// Price: usually RegularClose for an indicative/live quote, and
// PriorRegularClose for a historical-close-only row. No fabrication: missing
// price families stay nil.
//
// Unit conventions:
//   - ChangePct is in PERCENT units (0.70 means 0.70 %, not 70 %). A
//     renderer appends a trailing % without multiplying.
//   - IV is a DECIMAL FRACTION (0.247 means 24.7 %). A renderer
//     multiplies by 100 before printing. Same convention across every
//     IV-bearing field in this package (chain expiries, chain strikes,
//     position rows).
type Quote struct {
	// ReceivedAt is the latest actual price-tick receipt, never the query time.
	ReceivedAt time.Time      `json:"received_at,omitzero"`
	Symbol     string         `json:"symbol"`
	Contract   ContractParams `json:"contract"`
	Instrument InstrumentID   `json:"instrument,omitzero"`
	// Delivery says how the quote arrived, stream or snapshot, on a broker with
	// both; absent otherwise.
	Delivery string   `json:"delivery,omitempty"`
	Bid      *float64 `json:"bid"`
	Ask      *float64 `json:"ask"`
	Last     *float64 `json:"last"`
	Mark     *float64 `json:"mark,omitempty"`
	// Price is the legacy selected price: QuotePrice when the gateway has a
	// current indication, otherwise RegularClose. PriceSource names the
	// selected input so consumers can avoid treating a close-only fallback
	// as a live last trade.
	Price             *float64  `json:"price,omitempty"`
	PriceSource       string    `json:"price_source,omitempty"`
	RegularClose      *float64  `json:"regular_close,omitempty"`
	RegularCloseAt    time.Time `json:"regular_close_at,omitzero"`
	PriorRegularClose *float64  `json:"prior_regular_close,omitempty"`
	RegularChange     *float64  `json:"regular_change,omitempty"`
	RegularChangePct  *float64  `json:"regular_change_pct,omitempty"`
	QuotePrice        *float64  `json:"quote_price,omitempty"`
	QuotePriceSource  string    `json:"quote_price_source,omitempty"`
	QuotePriceAt      time.Time `json:"quote_price_at,omitzero"`
	// TradeAt is the broker-reported last-trade time, never a local receipt.
	// Zero means IBKR did not supply a trade timestamp.
	TradeAt time.Time `json:"trade_at,omitzero"`
	// TradePhase locates TradeAt relative to the supported regular session:
	// pre_market, regular, post_market or closed; empty means unknown.
	TradePhase          string    `json:"trade_phase,omitempty"`
	QuotePriceAsOf      string    `json:"quote_price_as_of,omitempty"`
	QuoteChange         *float64  `json:"quote_change,omitempty"`
	QuoteChangePct      *float64  `json:"quote_change_pct,omitempty"`
	PrevClose           *float64  `json:"prev_close"`
	Change              *float64  `json:"change"`
	ChangePct           *float64  `json:"change_pct"`
	DayOpen             *float64  `json:"day_open,omitempty"` // session open as quoted; before the open it can name the previous session's
	DayHigh             *float64  `json:"day_high,omitempty"`
	DayLow              *float64  `json:"day_low,omitempty"`
	Week52High          *float64  `json:"week_52_high,omitempty"`
	Week52Low           *float64  `json:"week_52_low,omitempty"`
	BidSize             *int      `json:"bid_size,omitempty"`
	AskSize             *int      `json:"ask_size,omitempty"`
	Volume              *int64    `json:"volume,omitempty"`
	AvgVolume           *int64    `json:"avg_volume,omitempty"`
	AvgVolume20D        *int64    `json:"avg_volume_20d,omitempty"`
	AvgDollarVolume20D  *float64  `json:"avg_dollar_volume_20d,omitempty"`
	LiquidityStatus     string    `json:"liquidity_status,omitempty"` // ok | partial | unavailable
	LiquiditySource     string    `json:"liquidity_source,omitempty"` // daily_bars
	LiquidityAsOf       time.Time `json:"liquidity_as_of,omitzero"`
	LiquiditySampleDays int       `json:"liquidity_sample_days,omitempty"`
	IV                  *float64  `json:"iv"`
	IVStatus            string    `json:"iv_status"`
	DataType            string    `json:"data_type"`
	FeedType            string    `json:"feed_type,omitempty"`
	SpreadPct           *float64  `json:"spread_pct,omitempty"`
	// QuoteQuality is a compact machine hint: "firm", "indicative",
	// "wide", "prev_close", "stale", or "missing". It summarizes the
	// selected price and its feed, spread, and session context; a price
	// from IBKR's delayed feed is never "firm". WarningDetails carries the
	// explainable reasons.
	QuoteQuality string `json:"quote_quality,omitempty"`
	Indicative   bool   `json:"indicative,omitempty"`
	VolumePhase  string `json:"volume_phase,omitempty"`
	// PriceAt is the best timestamp for Price. For last trades this is
	// IBKR tick-string 45 when delivered; for prev_close fallbacks it is
	// the official prior regular-session close; otherwise it is the local
	// observation time. PriceAsOf is the preformatted human label renderers
	// can show directly ("At close: May 22 at 04:01:02 PM EDT").
	PriceAt        time.Time     `json:"price_at,omitzero"`
	PriceAsOf      string        `json:"price_as_of,omitempty"`
	Stale          bool          `json:"stale,omitempty"`
	StaleReason    string        `json:"stale_reason,omitempty"`
	WarningDetails []DataWarning `json:"warning_details,omitempty"`
	AsOf           time.Time     `json:"as_of"`
	// SessionContext explains whether the relevant market was open at the
	// quote time. Populated when the context is useful for interpreting a
	// stale/frozen/missing quote; omitted on ordinary live in-session rows.
	SessionContext *MarketSession `json:"session_context,omitempty"`
}

// Frame is a single streaming tick. DataType carries the gateway's
// per-reqID market-data-type notice (live / frozen / delayed /
// delayed-frozen) so adapters can render a badge — important after
// hours, where frozen mode delivers a single snapshot and then goes
// silent. Empty string means "unknown" (the gateway hasn't sent the
// notice yet); the CLI treats that the same as "live" for rendering.
//
// Error is the terminal-error variant: when populated, the price/size
// fields are nil and this is the last frame the consumer will receive
// on the subscription. Codes are the FrameErr* constants. Backward-
// compatible because of omitempty — older consumers parsing tick frames
// see no Error field and continue to work.
type Frame struct {
	T        time.Time   `json:"t"`
	Bid      *float64    `json:"bid,omitempty"`
	Ask      *float64    `json:"ask,omitempty"`
	Last     *float64    `json:"last,omitempty"`
	BidSize  *int        `json:"bid_size,omitempty"`
	AskSize  *int        `json:"ask_size,omitempty"`
	DataType string      `json:"data_type,omitempty"`
	Error    *FrameError `json:"error,omitempty"`
}

// FrameError is the terminal error payload carried in Frame.Error. Code is
// one of the FrameErr* constants; Message is a single-sentence human
// description suitable for surfacing in CLI/MCP client output.
type FrameError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// PositionView is the wire shape of one position returned to adapters.
//
// DayChange / DayChangePct describe how far the account valuation mark sits
// from RegularClose. Pointers so "no data" (no daily bar yet, options where
// we don't track contract-level prev close) is distinct from "exactly flat".
// The daemon caches close anchors per underlying so the first call pre-warms
// and subsequent ones are instant — no fabrication.
//
// MarketValue is serialized as market_value_ccy: the broker's own market value
// for the position, in the contract currency named by the row's Currency field.
// It is NOT derived from Mark and Quantity. A bond quotes as a percentage of
// par against a face-value quantity, so the product overstates such a row by
// roughly 100×; the two agree only for equities and options, which is what made
// the old identity look like a definition.
// MarketValueBase / UnrealizedPnLBase / RealizedPnLBase / DailyPnLBase are
// populated when the daemon knows the account base currency and either the row
// is already in base currency or FXRate is available. nil = conversion
// unavailable, never zero-substituted.
//
// FXRate is the gateway-reported BASE/CCY conversion. It stays nil on
// same-currency books because the conversion is implicitly 1.0.
//
// Delta/Gamma/Theta/Vega populate on option positions when the daemon
// captured a valid model-computation tick within budget. nil = unavailable
// (illiquid leg, OOH model abstention, subscribe slot churn) — never zero-
// substituted.
type PositionView struct {
	Lending    *LendingPosition `json:"lending,omitempty"`
	Symbol     string           `json:"symbol"`
	SecType    string           `json:"sec_type"`
	ConID      int              `json:"con_id,omitempty"`
	Instrument InstrumentID     `json:"instrument,omitzero"`
	Exchange   string           `json:"exchange,omitempty"`
	// PrimaryExch is the listing venue IBKR reports for the held contract
	// (IBIS, NASDAQ, NYSE, ...). Position reports usually leave Exchange
	// empty, so consumers that scope work by venue need this field.
	PrimaryExch  string  `json:"primary_exchange,omitempty"`
	Currency     string  `json:"currency,omitempty"`
	LocalSymbol  string  `json:"local_symbol,omitempty"`
	TradingClass string  `json:"trading_class,omitempty"`
	Quantity     float64 `json:"quantity"`
	// Multiplier is the contract multiplier — 1 for stocks, 100 for standard
	// equity options, sometimes higher for index options. Needed by JSON
	// consumers to convert between per-share Mark and per-contract AvgCost
	// on options (IBKR's averageCost is multiplier-inclusive on OPT).
	Multiplier    int     `json:"multiplier"`
	AvgCost       float64 `json:"avg_cost"`
	Mark          float64 `json:"mark"`
	ValuationMark float64 `json:"valuation_mark,omitempty"`
	DataType      string  `json:"data_type,omitempty"`
	// PriceSource names the quote input that produced the row's quote
	// context (last, mark, prev_close, historical_close, ...). Optional
	// because position marks can arrive from the portfolio stream before
	// the daemon has enriched the row with quote data.
	PriceSource       string    `json:"price_source,omitempty"`
	RegularClose      *float64  `json:"regular_close,omitempty"`
	RegularCloseAt    time.Time `json:"regular_close_at,omitzero"`
	PriorRegularClose *float64  `json:"prior_regular_close,omitempty"`
	RegularChange     *float64  `json:"regular_change,omitempty"`
	RegularChangePct  *float64  `json:"regular_change_pct,omitempty"`
	QuotePrice        *float64  `json:"quote_price,omitempty"`
	QuotePriceSource  string    `json:"quote_price_source,omitempty"`
	QuotePriceAt      time.Time `json:"quote_price_at,omitzero"`
	// TradeAt is the broker-reported last-trade time, never a local receipt.
	// Zero means IBKR did not supply a trade timestamp.
	TradeAt time.Time `json:"trade_at,omitzero"`
	// TradePhase locates TradeAt relative to the supported regular session:
	// pre_market, regular, post_market or closed; empty means unknown.
	TradePhase     string   `json:"trade_phase,omitempty"`
	QuotePriceAsOf string   `json:"quote_price_as_of,omitempty"`
	QuoteChange    *float64 `json:"quote_change,omitempty"`
	QuoteChangePct *float64 `json:"quote_change_pct,omitempty"`
	PrevClose      *float64 `json:"prev_close,omitempty"`
	Bid            *float64 `json:"bid,omitempty"`
	Ask            *float64 `json:"ask,omitempty"`
	// DayChange is per-share for stocks (Mark − stock prev close); for
	// options it stays nil because we don't track contract-level prev
	// close on the underlying-grouped path. DayChangePct is the same
	// ratio expressed as a percent. DayChangeMoney is the *position*-level
	// dollar impact: quantity × DayChange for stocks; quantity × multiplier
	// × (Mark − OptionPrevClose) for options when OptionPrevClose is
	// populated. nil when any input is missing — never fabricated.
	DayChange      *float64      `json:"day_change,omitempty"`
	DayChangePct   *float64      `json:"day_change_pct,omitempty"`
	DayChangeMoney *float64      `json:"day_change_money,omitempty"`
	DayHigh        *float64      `json:"day_high,omitempty"`
	DayLow         *float64      `json:"day_low,omitempty"`
	Week52High     *float64      `json:"week_52_high,omitempty"`
	Week52Low      *float64      `json:"week_52_low,omitempty"`
	Volume         *int64        `json:"volume,omitempty"`
	AvgVolume      *int64        `json:"avg_volume,omitempty"`
	PriceAt        time.Time     `json:"price_at,omitzero"`
	PriceAsOf      string        `json:"price_as_of,omitempty"`
	FeedType       string        `json:"feed_type,omitempty"`
	SpreadPct      *float64      `json:"spread_pct,omitempty"`
	QuoteQuality   string        `json:"quote_quality,omitempty"`
	Indicative     bool          `json:"indicative,omitempty"`
	VolumePhase    string        `json:"volume_phase,omitempty"`
	Stale          bool          `json:"stale,omitempty"`
	StaleReason    string        `json:"stale_reason,omitempty"`
	WarningDetails []DataWarning `json:"warning_details,omitempty"`
	// QuoteExpectation classifies whether market data should exist for this
	// contract at all. QuoteExpectationNone means a missing quote, mark, or
	// market-event flag is the expected and correct state, so consumers must
	// not render it as a data-quality defect or as exposure of unknown size.
	// The position stays account truth either way.
	QuoteExpectation       string `json:"quote_expectation,omitempty"`
	QuoteExpectationReason string `json:"quote_expectation_reason,omitempty"`
	// SessionContext explains the trading-calendar state behind PriceAt.
	// Populated when the quote context needs interpretation (closed,
	// pre-market, frozen/stale/missing), matching Quote.SessionContext.
	SessionContext    *MarketSession `json:"session_context,omitempty"`
	MarketValue       float64        `json:"market_value_ccy"`
	MarketValueBase   *float64       `json:"market_value_base,omitempty"`
	FXRate            *float64       `json:"fx_rate,omitempty"`
	UnrealizedPnL     float64        `json:"unrealized_pnl_ccy"`
	UnrealizedPnLBase *float64       `json:"unrealized_pnl_base,omitempty"`
	RealizedPnL       float64        `json:"realized_pnl_ccy"`
	RealizedPnLBase   *float64       `json:"realized_pnl_base,omitempty"`

	// DailyPnL is start-of-trading-day to now P&L in the contract currency.
	// DailyPnLBase retains the account-base reqPnLSingle amount; DailyPnL
	// divides it by FXRate when conversion is required. Missing inputs stay
	// nil, including native P&L when only its base amount is known.
	DailyPnL     *float64 `json:"daily_pnl_ccy,omitempty"`
	DailyPnLBase *float64 `json:"daily_pnl_base,omitempty"`

	// Option-only fields (zero values when not applicable).
	Expiry string  `json:"expiry,omitempty"`
	Strike float64 `json:"strike,omitempty"`
	Right  string  `json:"right,omitempty"`

	Delta *float64 `json:"delta,omitempty"`
	Gamma *float64 `json:"gamma,omitempty"`
	Theta *float64 `json:"theta,omitempty"`
	Vega  *float64 `json:"vega,omitempty"`

	// Option-only contract-level fields populated from the per-leg
	// market-data subscription that captures Greeks (msg 21 tickType 13)
	// plus tick 1/2/9 for the option itself. Nil when the subscription
	// budget expired without delivering the tick — never zero-substituted.
	//
	// OptionBid / OptionAsk let callers detect a wide spread on illiquid
	// contracts where the mark is a midpoint that may not be tradable.
	// OptionPrevClose is the option contract's own prior settle (NOT the
	// underlying's PrevClose above); required for option-level daily P&L
	// without the underlying-vs-option confusion the agent-feedback flagged.
	// IV is the model-computation implied volatility for this leg.
	OptionBid         *float64 `json:"option_bid,omitempty"`
	OptionAsk         *float64 `json:"option_ask,omitempty"`
	OptionPrevClose   *float64 `json:"option_prev_close,omitempty"`
	IV                *float64 `json:"iv,omitempty"`
	MarkOutsideBidAsk bool     `json:"mark_outside_bid_ask,omitempty"`

	// Underlying is the model-computation underlying spot IBKR sent alongside
	// the Greeks (msg 21 tickType 13). The portfolio aggregator pairs delta
	// with this spot to compute dollar delta, so the dollar figure stays
	// consistent with the delta it was modelled against — pairing today's
	// delta with the underlying's prior close gives an apples-and-oranges
	// answer that lies by the size of any overnight gap. nil when the per-
	// leg Greeks tick didn't carry a spot (illiquid leg, model abstention)
	// — never zero-substituted.
	Underlying *float64 `json:"underlying,omitempty"`

	// AtStockPrice values a held option at the price its stock last traded
	// before the open or after the close, when the option itself has no
	// market. Absent while the stock's last trade is in the regular session
	// (Mark is then the value) and when no current stock price was read.
	AtStockPrice *OptionValueAtStock `json:"at_stock_price,omitempty"`
}

// OptionValueAtStock is a model value of one held option at an off-hours
// price of its underlying stock. It is an estimate, not a quote: the option
// has no market at that hour, the volatility is solved from the option's mark
// at the stock's regular close where both are known (else the row's own
// reading) and usually changes at the open, and early exercise, rates and
// dividends are left out (Model names the method). Value is per share, like Mark. A value
// that cannot be computed is absent with Unavailable saying why, never zero.
type OptionValueAtStock struct {
	// StockPrice is the stock's last trade outside the regular session,
	// StockPriceAt the broker's time of that trade and StockPhase where it
	// fell: pre_market or post_market.
	StockPrice   float64   `json:"stock_price"`
	StockPriceAt time.Time `json:"stock_price_at,omitzero"`
	StockPhase   string    `json:"stock_phase"`
	// Value is the model value per share at StockPrice, now.
	Value *float64 `json:"value,omitempty"`
	// Change is Value less the row's Mark and ChangeMoney that change for
	// the whole line in the contract currency; both absent without a mark.
	Change      *float64 `json:"change,omitempty"`
	ChangeMoney *float64 `json:"change_money_ccy,omitempty"`
	// Model names the pricing method and IV the volatility it used.
	Model string   `json:"model,omitempty"`
	IV    *float64 `json:"iv,omitempty"`
	// Unavailable says why there is no Value.
	Unavailable string `json:"unavailable,omitempty"`
}

// PositionsResult wraps the array so the daemon can attach metadata later.
// ByUnderlying groups stock + option legs per underlying — always populated
// so JSON consumers can rely on it. The CLI's "--by underlying" view renders
// from this; the default view keeps the flat Stocks/Options arrays.
//
// Portfolio carries the book-wide aggregates of the stock and option legs.
// Aggregates are computed daemon-side so JSON consumers and the CLI
// render the same numbers. Always-non-nil pointer; fields inside are nil
// when their inputs were unavailable — see PositionsPortfolio doc for the
// contract.
type PositionsResult struct {
	// DataType reflects the per-position mark-price feed when the daemon
	// can summarise it; left empty (omitted) when positions arrive purely
	// from the portfolio update stream without per-symbol feed state.
	DataType string         `json:"data_type,omitempty"`
	AsOf     time.Time      `json:"as_of"`
	Stocks   []PositionView `json:"stocks"`
	Options  []PositionView `json:"options"`
	// NotServed lists holdings this broker's reads cannot analyse, at the
	// broker's own price and value. Exposure, limits and the portfolio totals
	// leave them out, and the portfolio does not read as complete.
	NotServed          []PositionView             `json:"not_served,omitempty"`
	ByUnderlying       []PositionGroup            `json:"by_underlying"`
	Strategies         []PositionStrategy         `json:"strategies,omitempty"`
	StrategyIssues     []StrategyGroupingIssue    `json:"strategy_issues,omitempty"`
	Portfolio          *PositionsPortfolio        `json:"portfolio,omitempty"`
	ProtectionCoverage *ProtectionCoverageSummary `json:"protection_coverage,omitempty"`
	AccountID          string                     `json:"account_id,omitempty"`
	// Authority is the account scope and portfolio-stream receipt contract.
	// It is additive so older stored/test payloads remain readable; current
	// daemon responses always populate it.
	Authority *AccountDataAuthority `json:"authority,omitempty"`
	// Bonds classifies every held BOND row as a bill or a bond with its
	// maturity and currency. The rows stay in Stocks with their valuation;
	// this section adds the classification and is keyed by con_id.
	Bonds []PositionBond `json:"bonds,omitempty"`
	// BondRisk sums the held bonds' value, rate risk and issuers
	// (internal-docs/design/bond-risk.md, phase 1); nil when none is held.
	BondRisk *risk.BondBook `json:"bond_risk,omitempty"`
}

// Position strategy sources, states, and operations form the typed contract
// shared by daemon-owned grouping and read-only adapters.
const (
	PositionStrategySourceCanary   = "canary_lineage"
	PositionStrategySourceInferred = "inferred"

	PositionStrategyStatusCurrent = "current"
	PositionStrategyStatusReview  = "review_required"

	StrategyOperationClose  = "close"
	StrategyOperationReduce = "reduce"
	// StrategyOperationAdd buys more whole units of a held strategy as one
	// combination; every leg opens in the strategy's ratio.
	StrategyOperationAdd = "add"
	// StrategyOperationOpen buys a new debit vertical from flat as one
	// combination: one option bought, one of the same expiry sold further
	// out of the money (StrategyPreviewParams.Open).
	StrategyOperationOpen = "open"
)

// PositionStrategy is the daemon-owned grouping of exact held contracts.
// Units are whole strategy units; signed ratios describe the held direction.
//
// Kind is the shape (vertical, calendar, butterfly, iron_condor, collar).
// Name is what a trader calls the held position, direction included, in
// lower case ("bear put spread", "short strangle", "long call butterfly"),
// so no client derives it from the legs; it is empty where the shape has no
// settled name (an uneven calendar, a pair across rights and expiries).
//
// Legs are the option contracts, which trade together as one combo. Stock is
// the shares a covered call or a collar is written against: it names the
// position, takes part in no combo order and is absent everywhere else.
type PositionStrategy struct {
	ID                  string                `json:"id"`
	Revision            int64                 `json:"revision"`
	Underlying          string                `json:"underlying"`
	Kind                string                `json:"kind,omitempty"`
	Name                string                `json:"name,omitempty"`
	Source              string                `json:"source"`
	Status              string                `json:"status"`
	Units               int                   `json:"units"`
	Legs                []PositionStrategyLeg `json:"legs"`
	Stock               *PositionStrategyLeg  `json:"stock,omitempty"`
	PositionFingerprint string                `json:"position_fingerprint"`
	GuaranteedCombo     bool                  `json:"guaranteed_combo"`
	Actionable          bool                  `json:"actionable"`
	Reason              string                `json:"reason,omitempty"`
}

// PositionStrategyLeg allocates an exact current position to one strategy.
// Ratio is positive for a held long leg and negative for a held short leg.
// For a strategy's Stock, Quantity is the shares the option legs cover and
// Ratio the shares per unit; the holding may be larger.
type PositionStrategyLeg struct {
	Contract ContractParams `json:"contract"`
	Quantity float64        `json:"quantity"`
	Ratio    int            `json:"ratio"`
}

// StrategyGroupingIssue explains why current option legs remain standalone.
type StrategyGroupingIssue struct {
	Underlying string `json:"underlying"`
	LegCount   int    `json:"leg_count"`
	Reason     string `json:"reason"`
}

// PositionStrategiesView is the read-only option-strategy projection that
// the canary_strategies MCP tool and this command serve from one positions
// read:
//
//	canary strategies list --json
//
// Authority is that read's account scope and
// portfolio-stream receipt, carried unchanged: the strategies stand as account
// truth only while it is available, and an unavailable read's empty list is
// not an empty book. Strategies is never null.
type PositionStrategiesView struct {
	Strategies []PositionStrategy      `json:"strategies"`
	Issues     []StrategyGroupingIssue `json:"issues,omitempty"`
	AsOf       time.Time               `json:"as_of"`
	Authority  *AccountDataAuthority   `json:"authority,omitempty"`
}

// NewPositionStrategiesView projects a positions read onto its strategies,
// keeping the read's authority so no adapter drops the reason a book could
// not be read.
func NewPositionStrategiesView(res *PositionsResult) PositionStrategiesView {
	if res == nil {
		return PositionStrategiesView{Strategies: []PositionStrategy{}}
	}
	view := PositionStrategiesView{Strategies: res.Strategies, Issues: res.StrategyIssues, AsOf: res.AsOf, Authority: res.Authority}
	if view.Strategies == nil {
		view.Strategies = []PositionStrategy{}
	}
	return view
}

// Unavailable reports whether the read behind the view cannot stand as
// account truth. A view without authority comes from a daemon that predates
// the contract and is read as before.
func (v PositionStrategiesView) Unavailable() bool {
	return v.Authority != nil && v.Authority.Availability != AccountDataAvailable
}

// PositionsPortfolio is the daemon-side aggregator across all open legs.
//
// EffectiveDelta sums per-leg signed share-equivalent exposure:
//   - stocks contribute their signed quantity (long 100 sh => +100)
//   - options contribute delta × signed contract qty × multiplier
//
// DollarDelta multiplies each leg's share-equivalent exposure by the
// leg's contract-currency spot and sums; result is reported in
// DollarDeltaCurrency: a single ISO code when every contributing leg
// agrees, "MIX" when not. DollarDeltaBase is the base-currency rollup when
// every leg converts.
//
// DailyTheta is Σ (theta × signed contract qty × multiplier). IBKR
// already reports theta as daily decay, so the sum is the daily P&L
// from time decay assuming everything else holds. The value is in
// DailyThetaCurrency, computed with the same single-ccy-or-"MIX"
// convention as DollarDeltaCurrency: a single ISO code when every
// contributing option leg agrees, "MIX" when not. Renderers should
// surface "MIX" rather than picking a symbol — the sum is genuinely
// undefined in mixed-currency books.
//
// GreeksCoverage is the count of option legs whose Greeks were captured
// over the total — useful for the renderer to flag partial coverage
// when the model tick didn't arrive for some legs.
type PositionsPortfolio struct {
	EffectiveDelta          *float64             `json:"effective_delta,omitempty"`
	DollarDelta             *float64             `json:"dollar_delta_ccy,omitempty"`
	DollarDeltaCurrency     string               `json:"dollar_delta_ccy_currency,omitempty"`
	DollarDeltaBase         *float64             `json:"dollar_delta_base,omitempty"`
	DollarDeltaBaseCurrency string               `json:"dollar_delta_base_currency,omitempty"`
	DailyTheta              *float64             `json:"daily_theta_ccy,omitempty"`
	DailyThetaCurrency      string               `json:"daily_theta_ccy_currency,omitempty"`
	DailyThetaBase          *float64             `json:"daily_theta_base,omitempty"`
	DailyThetaBaseCurrency  string               `json:"daily_theta_base_currency,omitempty"`
	Gamma                   *float64             `json:"gamma,omitempty"`
	Vega                    *float64             `json:"vega,omitempty"`
	GreeksCoverage          int                  `json:"greeks_coverage"`
	GreeksTotal             int                  `json:"greeks_total"`
	BaseCurrency            string               `json:"base_currency,omitempty"`
	NetLiquidationBase      *float64             `json:"net_liquidation_base,omitempty"`
	ExposureBase            []UnderlyingExposure `json:"exposure_base,omitempty"`

	// ExposureUnmeasured names the held underlyings absent from ExposureBase:
	// no base-currency market value could be computed for the group, so it
	// carries no row at all rather than a zero one. A consumer that compares an
	// ExposureBase subtotal against a threshold must read a non-empty list as
	// proof the subtotal is partial — the sum understates, and understatement
	// is the quiet direction. Empty on a fully measured book.
	ExposureUnmeasured []string `json:"exposure_unmeasured,omitempty"`

	// FXSensitivityPerPct estimates the change in base-currency P&L for a 1%
	// move in the non-base contract currency, holding everything else
	// constant. Computed as Σ (non-base market value in base) × 0.01.
	// Useful as a quick answer to "how much of my book is FX-exposed?".
	FXSensitivityPerPct *float64 `json:"fx_sensitivity_per_pct,omitempty"`
	FXBaseCurrency      string   `json:"fx_base_currency,omitempty"`
}

// PositionGroup aggregates the stock leg (if any) and option legs per
// underlying. GroupUnrealizedPnL/GroupMarketValue are serialized with *_ccy
// names because they are local/security-currency sums across all legs. *_base
// fields are filled only when every contributing row can be converted to the
// account base currency. GroupEffectiveDelta / GroupDollarDelta are coherent
// per-underlying exposures (unlike portfolio-level share-equivalent sums
// across unrelated symbols).
type PositionGroup struct {
	Underlying               string         `json:"underlying"`
	Stock                    *PositionView  `json:"stock,omitempty"`
	Options                  []PositionView `json:"options"`
	GroupMarketValue         float64        `json:"group_market_value_ccy"`
	GroupMarketValueBase     *float64       `json:"group_market_value_base,omitempty"`
	GroupMarketValuePctNLV   *float64       `json:"group_market_value_pct_nlv,omitempty"`
	GroupUnrealizedPnL       float64        `json:"group_unrealized_pnl_ccy"`
	GroupUnrealizedPnLBase   *float64       `json:"group_unrealized_pnl_base,omitempty"`
	GroupDailyPnLBase        *float64       `json:"group_daily_pnl_base,omitempty"`
	GroupEffectiveDelta      *float64       `json:"group_effective_delta,omitempty"`
	GroupDollarDelta         *float64       `json:"group_dollar_delta_ccy,omitempty"`
	GroupDollarDeltaCurrency string         `json:"group_dollar_delta_ccy_currency,omitempty"`
	GroupDollarDeltaBase     *float64       `json:"group_dollar_delta_base,omitempty"`
}

// UnderlyingExposure is the compact base-currency exposure table embedded in
// PositionsPortfolio. Rows are sorted by absolute MarketValueBase descending
// so agents can read the dominant exposures without re-aggregating.
type UnderlyingExposure struct {
	Underlying        string   `json:"underlying"`
	MarketValueBase   float64  `json:"market_value_base"`
	MarketValuePctNLV *float64 `json:"market_value_pct_nlv,omitempty"`
	EffectiveDelta    *float64 `json:"effective_delta,omitempty"`
	DollarDeltaBase   *float64 `json:"dollar_delta_base,omitempty"`
	UnrealizedPnLBase *float64 `json:"unrealized_pnl_base,omitempty"`
	DailyPnLBase      *float64 `json:"daily_pnl_base,omitempty"`
	BaseCurrency      string   `json:"base_currency,omitempty"`
}

// AccountResult is the wire shape of MethodAccountSummary.
//
// CurrencyExposure decomposes the portfolio by contract currency: one
// row per non-base currency the gateway reported via $LEDGER:ALL. Rows
// reconcile within ~0.5%: NetLiquidationCcy × ExchangeRate ≈ contribution
// to base NetLiquidation. Empty array on a same-currency account.
//
// UnrealizedPnL / RealizedPnL are the gateway-reported base-currency
// session totals. Cushion is ExcessLiquidity / NetLiquidation as
// reported by the gateway (not derived locally) — a ratio, unitless.
// AccountType identifies the broker's account ownership structure, such as
// "INDIVIDUAL". It does not establish cash versus margin trading regime;
// the passive stream diagnostic classifies recognized TradingType-S values.
// LookAhead* fields project the post-overnight-margin-cycle state — useful
// to spot "fine now, blown by tonight" cases on portfolio-margin books.
// Legacy scalar fields remain float64 for wire compatibility. Authority.Fields
// is the source of truth for whether each one was observed: an available field
// with value zero is a genuine zero, while an unavailable field's numeric zero
// is only the Go zero value and must render as missing.
//
// DailyPnL / PnLUnrealizedTotal / PnLRealizedTotal are populated from
// the gateway's reqPnL stream (TWS msg 94). DailyPnL is start-of-
// trading-day to now — the figure TWS shows in the portfolio header.
// PnLUnrealizedTotal / PnLRealizedTotal come from the same msg 94 frame
// (fields 3 & 4) but are the account's TOTAL unrealized / realized P&L
// (inception to now), NOT a decomposition of DailyPnL — they do not sum
// to it. They measure the same quantity as the session-running
// UnrealizedPnL / RealizedPnL above but arrive on a different feed
// (reqPnL vs account-updates), so the two can legitimately differ.
// All three are *float64 — nil means "no data yet" (pre-handshake,
// before the first stream frame), "no entitlement" (the gateway doesn't
// emit PnL for unentitled accounts), or "DBL_MAX sentinel" (gateway
// hasn't computed the slice). Never zero-substituted. PnLUnrealizedTotal
// / PnLRealizedTotal stay nil on older server versions that emit only
// the bare dailyPnL field. DailyPnLObservation carries the redacted source
// state so a regular-session failure cannot become healthy merely because
// the market closed.
type AccountResult struct {
	AccountID            string               `json:"account_id"`
	AccountType          string               `json:"account_type,omitempty"`
	BaseCurrency         string               `json:"base_currency"`
	NetLiquidation       float64              `json:"net_liquidation"`
	BuyingPower          float64              `json:"buying_power"`
	AvailableFunds       float64              `json:"available_funds"`
	ExcessLiquidity      float64              `json:"excess_liquidity"`
	TotalCash            float64              `json:"total_cash"`
	MaintenanceMargin    float64              `json:"maintenance_margin"`
	InitialMargin        float64              `json:"initial_margin"`
	GrossPositionValue   float64              `json:"gross_position_value"`
	UnrealizedPnL        float64              `json:"unrealized_pnl"`
	RealizedPnL          float64              `json:"realized_pnl"`
	Cushion              float64              `json:"cushion"`
	LookAheadInitMargin  float64              `json:"look_ahead_init_margin"`
	LookAheadMaintMargin float64              `json:"look_ahead_maint_margin"`
	LookAheadAvailable   float64              `json:"look_ahead_available_funds"`
	LookAheadExcess      float64              `json:"look_ahead_excess_liquidity"`
	DailyPnL             *float64             `json:"daily_pnl,omitempty"`
	DailyPnLObservation  *DailyPnLObservation `json:"daily_pnl_observation,omitempty"`
	PnLUnrealizedTotal   *float64             `json:"pnl_unrealized_total,omitempty"`
	PnLRealizedTotal     *float64             `json:"pnl_realized_total,omitempty"`
	CurrencyExposure     []CurrencyExposure   `json:"currency_exposure,omitempty"`
	// DataType is reserved for account-feed state; the account-summary
	// path is gateway-direct with no live/delayed dimension and the field
	// is currently left empty (omitted). Kept for shape parity with the
	// market-data surfaces.
	DataType string    `json:"data_type,omitempty"`
	AsOf     time.Time `json:"as_of"`
	// Authority carries the concrete account/mode, producer, freshness, and
	// per-field availability. Current daemon responses always populate it.
	Authority *AccountDataAuthority `json:"authority,omitempty"`
	// BaseCurrencyLedger is the base currency's own $LEDGER row, which
	// CurrencyExposure leaves out so FX consumers never count base as
	// exposure. The cash sweep reads the base currency's cash from it. Nil
	// when the base is unproven or the ledger carried no base row.
	BaseCurrencyLedger *CurrencyExposure `json:"base_currency_ledger,omitempty"`
	// CashLedger reports the supplemental Web API source without changing the
	// TWS account-summary authority or timestamp.
	CashLedger            *CashLedgerHealth             `json:"cash_ledger,omitempty"`
	SettlementObservation *AccountSettlementObservation `json:"settlement_observation,omitempty"`
	StreamObservation     *AccountStreamObservation     `json:"account_stream_observation,omitempty"`
}

// CashLedgerHealth is value-free source health for the optional broker ledger.
type CashLedgerHealth struct {
	Source string    `json:"source"`
	Status string    `json:"status"`
	Reason string    `json:"reason,omitempty"`
	AsOf   time.Time `json:"as_of,omitzero"`
}

// WebCashObservation preserves one broker row and its original source time.
// Scope must match the independently observed TWS account/mode.
type WebCashObservation struct {
	Currency    string           `json:"currency"`
	Scope       AccountDataScope `json:"scope"`
	CashBalance float64          `json:"cash_balance"`
	SettledCash float64          `json:"settled_cash"`
	AsOf        time.Time        `json:"as_of"`
}

// DailyPnLObservation is the value-free health record for the account Daily
// P&L feed. SessionKey is the official US-equity session the state belongs to.
type DailyPnLObservation struct {
	Status     DailyPnLObservationStatus `json:"status"`
	SessionKey string                    `json:"session_key,omitempty"`
	AsOf       time.Time                 `json:"as_of"`
}

// DailyPnLObservationStatus is the closed set of Daily P&L feed states.
type DailyPnLObservationStatus string

// Daily P&L observation statuses exposed across daemon surfaces.
const (
	DailyPnLObservationOK      DailyPnLObservationStatus = "ok"
	DailyPnLObservationMissing DailyPnLObservationStatus = "missing"
	DailyPnLObservationInvalid DailyPnLObservationStatus = "invalid"
	DailyPnLObservationStale   DailyPnLObservationStatus = "stale"
	DailyPnLObservationNotDue  DailyPnLObservationStatus = "not_due"
)

// CurrencyExposure is one row in AccountResult.CurrencyExposure.
// Values are reported in the named currency (the "Ccy" suffix); the
// ExchangeRate field is BASE per CCY (i.e. "how many base-currency
// units 1 unit of the named currency converts to" — matches IBKR's
// $LEDGER semantics so reconciliation works without inversion).
// Fields are populated only when the gateway delivered them; absent
// fields are 0, never fabricated. A rate worked out from the account's own
// totals rather than quoted is flagged ExchangeRateImplied.
type CurrencyExposure struct {
	Currency             string  `json:"currency"`
	NetLiquidationCcy    float64 `json:"net_liquidation_ccy"`
	CashCcy              float64 `json:"cash_ccy"`
	StockMarketValueCcy  float64 `json:"stock_market_value_ccy"`
	OptionMarketValueCcy float64 `json:"option_market_value_ccy"`
	UnrealizedPnLCcy     float64 `json:"unrealized_pnl_ccy"`
	RealizedPnLCcy       float64 `json:"realized_pnl_ccy"`
	ExchangeRate         float64 `json:"exchange_rate"`
	// ExchangeRateImplied says the rate is worked out from the account's own totals,
	// not quoted.
	ExchangeRateImplied bool    `json:"exchange_rate_implied,omitempty"`
	NetLiquidationBase  float64 `json:"net_liquidation_base"`
	// NetLiquidationObserved says the broker sent this currency's net
	// liquidation, so NetLiquidationCcy and NetLiquidationBase are its figure
	// and not an absent field read as zero. Rule 14 sums a row only when this
	// is set; an unobserved row holding cash or stock leaves the sum unknown.
	NetLiquidationObserved bool `json:"net_liquidation_observed,omitempty"`
	// CashObserved says the ledger row carried a CashBalance value, so CashCcy
	// is an observation and not an absent field read as zero. The cash sweep
	// reads a currency's cash only when this is set.
	CashObserved bool `json:"cash_observed,omitempty"`
	// SettledCashCcy is the ledger row's SettledCash in this currency; nil
	// when the gateway sent none. The cash sweep prefers it to settled cash
	// derived from Canary's order journal.
	SettledCashCcy *float64 `json:"settled_cash_ccy,omitempty"`
	// SettledCashSchedule is TWS's dated settled-cash schedule for this
	// currency and whether the daemon admitted it; nil when TWS sent none.
	// The cash sweep reads an admitted schedule's low as settled cash, the
	// lower of the two when SettledCashCcy is present too.
	SettledCashSchedule *SettledCashSchedule `json:"settled_cash_schedule,omitempty"`
	// WebCash is supplemental exact-currency evidence, never a BASE aggregate.
	WebCash *WebCashObservation `json:"web_cash,omitempty"`
	// Interest is the broker's credit and debit rate on this currency's cash
	// from the Flex statement's Interest Details (Tiers) section; nil while
	// the daemon has not read the statements for this account yet.
	Interest *CashInterestRates `json:"interest,omitempty"`
}

// ChainStrike is one strike row in a chain.
type ChainStrike struct {
	Strike float64 `json:"strike"`
	IsATM  bool    `json:"is_atm,omitempty"`

	CallBid       *float64 `json:"call_bid"`
	CallAsk       *float64 `json:"call_ask"`
	CallLast      *float64 `json:"call_last"`
	CallPrevClose *float64 `json:"call_prev_close,omitempty"`
	CallIV        *float64 `json:"call_iv"`
	CallDelta     *float64 `json:"call_delta"`
	// CallGamma, CallTheta and CallVega come from the broker's model tick,
	// per share; nil when the broker did not deliver that Greek.
	CallGamma *float64 `json:"call_gamma,omitempty"`
	CallTheta *float64 `json:"call_theta,omitempty"`
	CallVega  *float64 `json:"call_vega,omitempty"`
	CallOI    *int64   `json:"call_oi"`
	// CallVolume is the contract's volume today; nil when unobserved.
	CallVolume *int64 `json:"call_volume,omitempty"`
	// CallConID is the call's broker contract id when Canary resolved it.
	CallConID      int       `json:"call_con_id,omitempty"`
	CallAsOf       time.Time `json:"call_as_of,omitzero"`
	CallDataStatus string    `json:"call_data_status,omitempty"`
	CallIVStatus   string    `json:"call_iv_status,omitempty"`
	CallOIStatus   string    `json:"call_oi_status,omitempty"`

	PutBid        *float64  `json:"put_bid"`
	PutAsk        *float64  `json:"put_ask"`
	PutLast       *float64  `json:"put_last"`
	PutPrevClose  *float64  `json:"put_prev_close,omitempty"`
	PutIV         *float64  `json:"put_iv"`
	PutDelta      *float64  `json:"put_delta"`
	PutGamma      *float64  `json:"put_gamma,omitempty"`
	PutTheta      *float64  `json:"put_theta,omitempty"`
	PutVega       *float64  `json:"put_vega,omitempty"`
	PutOI         *int64    `json:"put_oi"`
	PutVolume     *int64    `json:"put_volume,omitempty"`
	PutConID      int       `json:"put_con_id,omitempty"`
	PutAsOf       time.Time `json:"put_as_of,omitzero"`
	PutDataStatus string    `json:"put_data_status,omitempty"`
	PutIVStatus   string    `json:"put_iv_status,omitempty"`
	PutOIStatus   string    `json:"put_oi_status,omitempty"`
}

// ChainExpiriesParams is the input for MethodChainExpiries.
//
// WithIV asks the daemon to fetch ATM implied volatility per expiry. The
// daemon caches results, picks the ATM strike per expiry, and runs the
// per-expiry subscribes through a bounded worker pool — first call costs
// a few seconds for a typical name, subsequent calls within the cache
// TTL are instant.
//
// AllExpiries lifts the default cap (the 12 nearest expiries). Off by
// default because the back-half LEAPS are rarely consulted and pay the
// IV-fetch cost for no decision value.
//
// MinDTE/MaxDTE/TargetDTE narrow expiry-list mode before any IV fan-out.
// TargetDTE returns the single listed expiry closest to the requested day
// count, after MinDTE/MaxDTE filtering when those are also set. This lets
// agents ask for "roughly 120 DTE" without fetching IV for every weekly.
//
// Empty Symbol → bad_request.
type ChainExpiriesParams struct {
	Symbol        string `json:"symbol"`
	WithIV        bool   `json:"with_iv,omitempty"`
	AllExpiries   bool   `json:"all_expiries,omitempty"`
	RequireLiveIV bool   `json:"require_live_iv,omitempty"`
	MinDTE        int    `json:"min_dte,omitempty"`
	MaxDTE        int    `json:"max_dte,omitempty"`
	TargetDTE     int    `json:"target_dte,omitempty"`
}

// ChainExpiry is one row in MethodChainExpiries' response. IV is nil when
// --with-iv wasn't requested or when the per-strike IV fetch timed out;
// IVStatus disambiguates ("ok" | "unavailable" | "timeout"). IVSource names
// how the value was obtained ("live_model" | "cached" | "unavailable");
// IVQuality tells consumers whether to trust it for term-structure decisions
// ("live_model" | "cached" | "reused_fallback" | "unavailable").
//
// DTE is the integer day count from "today (local)" to the expiry date,
// inclusive of the expiry day (so a same-day expiry has DTE=0, next-day
// has DTE=1). Surfaced separately from ImpliedMove so consumers can
// derive their own term-structure math.
//
// ImpliedMove is the 1-σ expected dollar move by expiration, computed as
// spot × IV × √(DTE/365). Populated only when IV and spot are both
// available; otherwise nil. The matching ImpliedMovePct is the same value
// expressed as a fraction of spot (so 0.042 means 4.2%).
type ChainExpiry struct {
	Date           string    `json:"date"` // YYYY-MM-DD
	DTE            int       `json:"dte,omitempty"`
	IV             *float64  `json:"iv,omitempty"`
	IVStatus       string    `json:"iv_status,omitempty"`
	IVSource       string    `json:"iv_source,omitempty"`
	IVQuality      string    `json:"iv_quality,omitempty"`
	IVAsOf         time.Time `json:"iv_as_of,omitzero"`
	ImpliedMove    *float64  `json:"implied_move,omitempty"`
	ImpliedMovePct *float64  `json:"implied_move_pct,omitempty"`
}

// ChainExpiriesResult is MethodChainExpiries' payload. Expiries are sorted
// ascending and deduped across exchanges by the daemon.
//
// Spot is the underlying mid the daemon used to pick the per-expiry ATM
// strike and to compute ImpliedMove. Zero when the spot probe failed or
// WithIV wasn't requested. SpotSource names the selected-price source
// ("last", "mid", "prev_close", "historical_close", ...); SpotAsOf is the
// best timestamp known for that selected price.
type ChainExpiriesResult struct {
	Symbol         string        `json:"symbol"`
	Spot           float64       `json:"spot,omitempty"`
	SpotSource     string        `json:"spot_source,omitempty"`
	SpotAsOf       time.Time     `json:"spot_as_of,omitzero"`
	Expiries       []ChainExpiry `json:"expiries"`
	WarningDetails []DataWarning `json:"warning_details,omitempty"`
	AsOf           time.Time     `json:"as_of"`
}

// ChainLegSummary is a compact executable-leg descriptor used by chain
// liquidity summaries. It duplicates a subset of ChainStrike side fields so a
// consumer can answer "which leg should I inspect first?" without walking the
// whole grid.
type ChainLegSummary struct {
	Right     string   `json:"right"` // C | P
	Strike    float64  `json:"strike"`
	Bid       float64  `json:"bid,omitempty"`
	Ask       float64  `json:"ask,omitempty"`
	Mid       float64  `json:"mid,omitempty"`
	Spread    float64  `json:"spread,omitempty"`
	SpreadPct float64  `json:"spread_pct,omitempty"`
	OI        *int64   `json:"oi,omitempty"`
	Delta     *float64 `json:"delta,omitempty"`
}

// ChainTradableSummary is the top-level option-chain census a trader needs
// before reading strike rows. LiveBidAskLegs is the executable count; stale,
// model-only, subscribe-error, and no-quote counts explain why the rest are
// not immediately tradable.
type ChainTradableSummary struct {
	TotalLegs          int     `json:"total_legs"`
	LiveBidAskLegs     int     `json:"live_bid_ask_legs"`
	OneSidedLiveLegs   int     `json:"one_sided_live_legs"`
	StaleLegs          int     `json:"stale_legs"`
	ModelOnlyLegs      int     `json:"model_only_legs"`
	SubscribeErrorLegs int     `json:"subscribe_error_legs"`
	NoQuoteLegs        int     `json:"no_quote_legs"`
	OICoveredLegs      int     `json:"oi_covered_legs"`
	OICoveragePct      float64 `json:"oi_coverage_pct"`
	OptionsTradable    bool    `json:"options_tradable"`
	FeedGap            string  `json:"feed_gap,omitempty"` // stale_close_only | thin_contract | unknown_feed_gap
}

// ChainLiquiditySummary surfaces the decision-grade option-liquidity facts
// before the raw grid. Spread percentages are fractions (0.10 = 10%).
type ChainLiquiditySummary struct {
	LiquidityGrade           string           `json:"liquidity_grade"` // good | fair | poor | untradable
	ATMSpreadPct             *float64         `json:"atm_spread_pct,omitempty"`
	NearestLiveCall          *ChainLegSummary `json:"nearest_live_call,omitempty"`
	NearestLivePut           *ChainLegSummary `json:"nearest_live_put,omitempty"`
	MinSpreadLiveStrike      *ChainLegSummary `json:"min_spread_live_strike,omitempty"`
	OICoveragePct            float64          `json:"oi_coverage_pct"`
	RecommendedStructureHint string           `json:"recommended_structure_hint"` // stock_only | shares_or_spreads | calls_ok | untradable_chain
}

// ChainResult is MethodChainFetch's payload. SpotSource names the selected
// underlying price source used to anchor ATM ("last", "mid", "prev_close",
// "historical_close", ...); SpotAsOf is the best timestamp known for that
// selected price.
type ChainResult struct {
	Symbol           string                 `json:"symbol"`
	TradingClass     string                 `json:"trading_class,omitempty"`
	Spot             float64                `json:"spot"`
	SpotSource       string                 `json:"spot_source,omitempty"`
	SpotAsOf         time.Time              `json:"spot_as_of,omitzero"`
	Expiry           string                 `json:"expiry"`
	DTE              int                    `json:"dte"`
	DataType         string                 `json:"data_type"`
	FeedType         string                 `json:"feed_type,omitempty"`
	SessionState     string                 `json:"session_state,omitempty"`
	TradableSummary  *ChainTradableSummary  `json:"tradable_summary,omitempty"`
	LiquiditySummary *ChainLiquiditySummary `json:"liquidity_summary,omitempty"`
	Strikes          []ChainStrike          `json:"strikes"`
	WarningDetails   []DataWarning          `json:"warning_details,omitempty"`
	AsOf             time.Time              `json:"as_of"`
}

// BackgroundTaskStatus names a daemon-internal long-running task that
// is currently executing or waiting for a scheduled retry. Used by
// canary status to surface activity that would otherwise be invisible
// — a fresh autospawned daemon mid-bootstrap looks identical to an
// idle one from outside. The surface deliberately carries no required
// state enum: presence in the HealthResult.BackgroundTasks list IS
// the state ("this task is still active"). Tasks that are
// idle/ready/cold are omitted entirely, keeping the wire payload
// bounded and the user-facing rendering compact.
//
// Current task names:
//   - "breadth-spx" — the SPX 50-DMA breadth engine is running a
//     refresh or waiting for a below-threshold bootstrap retry.
//   - "gamma-zero" — the SPX zero-gamma compute is fanning out
//     across option legs.
//
// Renderers should treat unknown names as informational rather than
// errors; new background tasks added in future versions are
// forward-compatible by design.
type BackgroundTaskStatus struct {
	// Name is a stable token identifying the task. Stable across
	// daemon versions; one of the documented values above.
	Name       string    `json:"name"`
	Status     string    `json:"status,omitempty"`
	Scope      string    `json:"scope,omitempty"`
	StartedAt  time.Time `json:"started_at,omitzero"`
	EtaSeconds int       `json:"eta_seconds,omitempty"`
	Progress   int       `json:"progress,omitempty"`
}

// DataWarning is the common structured warning shape used by price-level
// tools. It deliberately matches RegimeWarning / GammaWarningDetail's JSON
// contract so agents can handle freshness and provenance uniformly.
type DataWarning struct {
	Code     string `json:"code"`
	Scope    string `json:"scope,omitempty"`
	Severity string `json:"severity,omitempty"`
	Message  string `json:"message"`
	Impact   string `json:"impact,omitempty"`
	Action   string `json:"action,omitempty"`
}

// SubsystemHealth is a compact status.health diagnostic for tool families
// that can degrade independently while the gateway remains connected.
type SubsystemHealth struct {
	Name        string    `json:"name"`
	Status      string    `json:"status"`
	Message     string    `json:"message,omitempty"`
	LastError   string    `json:"last_error,omitempty"`
	LastErrorAt time.Time `json:"last_error_at,omitzero"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	EtaSeconds  int       `json:"eta_seconds,omitempty"`
	Progress    int       `json:"progress,omitempty"`
}

// DataQualityHealth is a compact status.health diagnostic for decision
// surfaces that can serve a snapshot while carrying degraded or stale inputs.
// It is intentionally higher-level than regime.warning_details or
// gamma.warning_details: status answers whether downstream reads need extra
// caution, not every low-level row that caused it.
type DataQualityHealth struct {
	Surface          string    `json:"surface"`
	Status           string    `json:"status"`
	CadenceState     string    `json:"cadence_state,omitempty"`
	Summary          string    `json:"summary,omitempty"`
	StaleClusters    []string  `json:"stale_clusters,omitempty"`
	PartialClusters  []string  `json:"partial_clusters,omitempty"`
	DegradedClusters []string  `json:"degraded_clusters,omitempty"`
	AsOf             time.Time `json:"as_of,omitzero"`
}

// Data cadence values summarize whether a decision surface has current,
// expected-but-not-due, missed, absent, or unclassified evidence.
const (
	DataCadenceCurrent       = "current"
	DataCadenceNotDue        = "not_due"
	DataCadenceMissedSession = "missed_session"
	DataCadenceNoLastGood    = "no_last_good"
	DataCadenceUnknown       = "unknown"
)

// DataFarmHealth is emitted on status.health only for data farms that
// currently need operator attention. Healthy farms are intentionally omitted
// to keep the normal status surface quiet.
type DataFarmHealth struct {
	Name    string    `json:"name"`
	Type    string    `json:"type,omitempty"`
	Status  string    `json:"status"`
	Code    int       `json:"code,omitempty"`
	Message string    `json:"message,omitempty"`
	AsOf    time.Time `json:"as_of,omitzero"`
}

// BackendLinkHealth counts TWS↔IBKR upstream-link losses (code 1100) and the
// paired restore outcomes (1101/1102) since the daemon's broker connection
// started. Durations are whole seconds. LossesInMaintenanceWindow is the
// subset of Losses that began inside a configured broker maintenance window
// (expected resets, not incident evidence).
type BackendLinkHealth struct {
	Down                      bool      `json:"down"`
	ChangedAt                 time.Time `json:"changed_at,omitzero"`
	Losses                    int       `json:"losses"`
	LossesInMaintenanceWindow int       `json:"losses_in_maintenance_window,omitempty"`
	LastOutageSeconds         int64     `json:"last_outage_seconds,omitempty"`
	LongestOutageSeconds      int64     `json:"longest_outage_seconds,omitempty"`
}

// MarketDataAccessHealth reports one route key the gateway is currently
// refusing market data for, so a missing subscription is legible in one place
// instead of being re-diagnosed per feature.
//
// This is an observation of a time-windowed rejection, never an entitlement
// record: nothing persists it, nothing may gate on it, and it can be wrong in
// both directions (a delayed-data fallback or a farm outage can produce a
// rejection for a name the account does hold, and a name never requested during
// the window produces no row at all). Consumers degrade loudly and keep serving
// — a cached result stays valid while a fresh fetch for the same key would be
// refused.
//
// Reason is derived from Code through MarketDataAccessReason. Message is
// deliberately absent: broker free text is untrusted and never reaches a typed
// field or a classification input.
type MarketDataAccessHealth struct {
	// FallbackDataType is populated only after a delayed price was observed.
	FallbackDataType string `json:"fallback_data_type,omitempty"`
	// FallbackReceivedAt is local receipt time, never the broker price time.
	FallbackReceivedAt time.Time `json:"fallback_received_at,omitzero"`
	// RouteKey is the connector's own subscription key — a bare symbol, or
	// the pipe-joined contract route for an explicitly routed request.
	RouteKey string `json:"route_key"`
	// Symbol is RouteKey's leading symbol component, for display.
	Symbol     string    `json:"symbol,omitempty"`
	Code       int       `json:"code"`
	Reason     string    `json:"reason"`
	ObservedAt time.Time `json:"observed_at,omitzero"`
	// RetryAt is when the suppression window lifts and the next request for
	// this key reaches the gateway again.
	RetryAt time.Time `json:"retry_at,omitzero"`
}

// Gateway phases distinguish the local TWS/Gateway API socket from the
// gateway's own upstream broker link. Connected remains the compatibility
// authority and must not be inferred from LastError prose. PortRejecting is
// a port whose listener accepts the TCP connection and closes or resets it
// before the API handshake: the app owns the port, but nothing reaches its
// API — a login or prompt it is waiting on, a trusted-IP rule, or an OS
// firewall resetting the connection.
const (
	GatewayPhaseConnecting      = "connecting"
	GatewayPhasePortDown        = "port_down"
	GatewayPhasePortRejecting   = "port_rejecting"
	GatewayPhaseAPINotReady     = "api_not_ready"
	GatewayPhaseBackendLinkDown = "backend_link_down"
	GatewayPhaseReady           = "ready"
)

// GatewayRestartHealth annotates local API availability against an operator
// schedule. It is diagnostic only: no field grants readiness, suppresses alerts,
// changes broker configuration, or proves the cause of a disconnection.
type GatewayRestartHealth struct {
	State            string    `json:"state"`
	Reason           string    `json:"reason"`
	Source           string    `json:"source"`
	Freshness        string    `json:"freshness"`
	APIDiscovery     string    `json:"api_discovery"`
	Time             string    `json:"time,omitempty"`
	Timezone         string    `json:"timezone,omitempty"`
	TimezoneSource   string    `json:"timezone_source"`
	AsOf             time.Time `json:"as_of"`
	ConfigLoadedAt   time.Time `json:"config_loaded_at,omitzero"`
	ScheduledAt      time.Time `json:"scheduled_at,omitzero"`
	Deadline         time.Time `json:"deadline,omitzero"`
	OutageObservedAt time.Time `json:"outage_observed_at,omitzero"`
	RecoveredAt      time.Time `json:"recovered_at,omitzero"`
}

// PortRejectionHealth is the evidence behind GatewayPhasePortRejecting: the
// local API listener that accepted the TCP connection and ended it before
// the API handshake. App and PID name the IBKR process found on the host;
// both are absent when none was detected.
type PortRejectionHealth struct {
	Host string `json:"host"`
	Port int    `json:"port"`
	// Ended is "closed" (the listener sent FIN before reading a byte) or
	// "reset" (it sent RST).
	Ended string `json:"ended"`
	App   string `json:"app,omitempty"`
	PID   int    `json:"pid,omitempty"`
}

// Market-data access reasons classify a rejection by IBKR code alone.
const (
	MarketDataAccessNotSubscribed = "not_subscribed"
	MarketDataAccessRejected      = "rejected"
)

// MarketDataAccessReason maps an IBKR rejection code to its typed reason.
// Unknown codes classify as MarketDataAccessRejected rather than guessing.
func MarketDataAccessReason(code int) string {
	if code == 354 {
		return MarketDataAccessNotSubscribed
	}
	return MarketDataAccessRejected
}

// Account modes classify the connected broker account; they do not describe
// market-data freshness or grant broker-write authority.
const (
	AccountModeUnknown = "unknown"
	AccountModePaper   = "paper"
	AccountModeLive    = "live"
)

// OpenDAccountChoice is a real account detection could not settle on.
type OpenDAccountChoice struct {
	Account string   `json:"account"`
	Type    string   `json:"type,omitempty"`
	Markets []string `json:"markets,omitempty"`
}

// OpenDHealth is what OpenD says about itself, for the status rows.
type OpenDHealth struct {
	// ProgramStatus is OpenD's program status in OpenD's words; ProgramDetail its
	// description when it gave one.
	ProgramStatus string `json:"program_status,omitempty"`
	ProgramDetail string `json:"program_detail,omitempty"`
	ServerVersion int    `json:"server_version,omitempty"`
	BuildNo       int    `json:"build_no,omitempty"`
	// MinServerVersion is the lowest serverVer this build accepts.
	MinServerVersion int    `json:"min_server_version"`
	QuoteLoggedIn    bool   `json:"quote_logged_in"`
	TradeLoggedIn    bool   `json:"trade_logged_in"`
	Environment      string `json:"environment,omitempty"`
	ConnID           uint64 `json:"conn_id,omitempty"`
	// Markets are the markets the account list authorises for the pin.
	Markets []string `json:"markets,omitempty"`
	// AccountEnding is the last digits of an account detected from OpenD's list,
	// empty when [opend] account pins it.
	AccountEnding string `json:"account_ending,omitempty"`
	// AccountChoices are the login's real accounts when detection could not choose
	// one, in full: the owner pins one of them.
	AccountChoices []OpenDAccountChoice `json:"account_choices,omitempty"`
	// QuoteRights is the login's quote rights as OpenD reports them: market to level.
	QuoteRights map[string]string `json:"quote_rights,omitempty"`
	// Quotas are OpenD-wide, and zero until OpenD has said.
	SubscriptionsUsed int `json:"subscriptions_used"`
	SubscriptionQuota int `json:"subscription_quota"`
	HistoryUsed       int `json:"history_used"`
	HistoryQuota      int `json:"history_quota"`
	// NotServed names, in words, what this broker does not serve.
	NotServed []string `json:"not_served,omitempty"`
}

// BrokerCapabilities says what the daemon's broker can do, per broker.
type BrokerCapabilities struct {
	Broker         string `json:"broker"`
	Preview        string `json:"preview"`
	Unlock         string `json:"unlock"`
	Statements     string `json:"statements"`
	Reconciliation bool   `json:"reconciliation"`
	Edge           bool   `json:"edge"`
}

// Broker preview forms.
const (
	BrokerPreviewWhatIf      = "whatif"
	BrokerPreviewMaxQuantity = "max_quantity"
)

// HealthResult is the response to MethodStatusHealth.
//
// PortOrigin / TLSOrigin record how the daemon arrived at the values
// shown — "pinned" (user wrote them in config), "discovered" (probe found
// the gateway), or "default" (built-in fallback). Alternates lists other
// ports that responded during discovery but lost the first-hit race.
// Empty alternates is the common case (single gateway up).
type HealthResult struct {
	// OpenD is OpenD's own state, present only under that broker.
	OpenD *OpenDHealth `json:"opend,omitempty"`
	// Broker is the kind of broker this daemon serves, absent for IBKR; a client of
	// two daemons binds it as the order route.
	Broker        string            `json:"broker,omitempty"`
	Verdict       HealthVerdict     `json:"verdict"`
	DataHealth    *DataHealthResult `json:"data_health,omitempty"`
	DaemonVersion string            `json:"daemon_version"`
	DaemonStarted time.Time         `json:"daemon_started"`
	UptimeSeconds int64             `json:"uptime_seconds"`
	Account       string            `json:"account,omitempty"`
	// ConnectedAccount is the one account the connected TWS/Gateway session is
	// scoped to, never a list. It is the code the session advertises via
	// managedAccounts / accountSummary when that is a single account, and the
	// configured [gateway].account pin when the login holds several and the
	// advertised value is the comma-joined inventory. It is empty when neither
	// is one concrete account — an unpinned multi-account login has no account
	// to name. It differs from Account when [gateway].account is empty and the
	// daemon auto-detected the account after handshake. The session's full
	// inventory is not served here.
	ConnectedAccount string `json:"connected_account,omitempty"`
	// AccountMode is the daemon's best classification of the connected
	// endpoint/account: "paper", "live", or "unknown".
	AccountMode   string `json:"account_mode,omitempty"`
	GatewayHost   string `json:"gateway_host"`
	GatewayPort   int    `json:"gateway_port"`
	GatewayTLS    bool   `json:"gateway_tls"`
	NegotiatedTLS bool   `json:"negotiated_tls"`
	PortOrigin    string `json:"port_origin"`
	TLSOrigin     string `json:"tls_origin"`
	Alternates    []int  `json:"alternates,omitempty"`
	ClientID      int    `json:"client_id"`
	Connected     bool   `json:"connected"`
	// GatewayPhase classifies which connectivity boundary currently blocks
	// service. A backend_link_down phase can coexist with Connected=true: the
	// local API session is ready while TWS reports its IBKR backend link lost.
	GatewayPhase   string    `json:"gateway_phase"`
	GatewayPhaseAt time.Time `json:"gateway_phase_at,omitzero"`
	// PortRejection is present exactly while GatewayPhase is
	// GatewayPhasePortRejecting; LastError then carries the hint for the
	// app that owns the port.
	PortRejection *PortRejectionHealth `json:"port_rejection,omitempty"`
	// BackendLink summarizes TWS↔IBKR upstream-link flapping since the daemon
	// connected: loss count plus last/longest outage. Present once at least
	// one loss was observed or the link is currently down, so chronic
	// flapping is one counted observation instead of scattered warnings.
	BackendLink *BackendLinkHealth `json:"backend_link,omitempty"`
	// GatewayRestart is diagnostic context, independent of connectivity and data health.
	GatewayAPI     *GatewayAPIHealth     `json:"gateway_api,omitempty"`
	GatewaySetup   *GatewaySetupHealth   `json:"gateway_setup,omitempty"`
	GatewayRestart *GatewayRestartHealth `json:"gateway_restart,omitempty"`
	DataType       string                `json:"data_type,omitempty"`
	ServerVersion  int                   `json:"server_version,omitempty"`
	LastError      string                `json:"last_error,omitempty"`
	// BackgroundTasks lists daemon-internal long-running computes that
	// are running or waiting for a scheduled retry. Empty when nothing
	// is active. Always present on the wire (never omitted) so
	// consumers can rely on an empty list to mean "idle" without
	// inferring from absence:
	//
	//	len(result.background_tasks) == 0
	BackgroundTasks []BackgroundTaskStatus `json:"background_tasks"`
	// AnswerPath reports, per broker connection, whether the Gateway answers
	// what the connection asks.
	AnswerPath  []ConnectionAnswerPath `json:"answer_path,omitempty"`
	Subsystems  []SubsystemHealth      `json:"subsystems,omitempty"`
	DataQuality []DataQualityHealth    `json:"data_quality,omitempty"`
	DataFarms   []DataFarmHealth       `json:"data_farms,omitempty"`
	// Strategies is each register entry's state and its month's row as the
	// proposal engine last served it, the core first; absent while the
	// register is empty.
	Strategies []StrategyHealth `json:"strategies,omitempty"`
	// MarketDataAccess lists route keys the gateway is currently refusing
	// market data for. Empty is the normal case and the only claim absence
	// makes is that nothing was refused inside the window — not that every
	// name is entitled.
	MarketDataAccess []MarketDataAccessHealth `json:"market_data_access,omitempty"`
	// Members carries the runtime SPX-membership state: source
	// (cache vs embedded), count, as-of timestamp, refresh health.
	// Populated unconditionally — even when the daemon falls back
	// to the embedded list, the user needs to see WHICH list it's
	// using so silent parser rot / disabled-refresh shows up in
	// canary status. Zero-value Source means the daemon doesn't
	// know yet (engine construction failed); the CLI hides the row
	// in that case.
	Members MembersHealth `json:"members"`
	Trading TradingStatus `json:"trading"`
	// PushDelivery is the latest Web Push delivery proof the paired app host
	// reported: last push sent, last device acknowledgement, and why it is
	// silent. Absent when no app host has ever reported.
	PushDelivery *PushDeliveryStatus `json:"push_delivery,omitempty"`
	// Executions says which of the account's executions reach this daemon:
	// every client's once a fill from another API client or TWS has been seen,
	// otherwise this client's own orders only, with the TWS setting that widens
	// it. Absent when the fill-quote store is not bound.
	Executions *ExecutionVisibilityHealth `json:"executions,omitempty"`
}

// Trading status values describe MCP exposure and live-override readiness;
// readiness is local evidence, not broker permission or submit authority.
const (
	TradingMCPDisabled = "disabled"

	TradingLiveOverrideBlocked = "blocked"
	TradingLiveOverrideReady   = "ready"
)

// TradingBlocker explains one local reason an order write cannot proceed.
type TradingBlocker struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Action  string `json:"action,omitempty"`
}

// TradingStatus is the local order-entry readiness surface. It is deliberately
// separate from broker permission: TWS / IB Gateway can still reject writes
// after all local gates pass.
type TradingStatus struct {
	// BrokerCapabilities is what this broker can do; the Capabilities row reads it.
	BrokerCapabilities *BrokerCapabilities `json:"broker_capabilities,omitempty"`
	// Broker is the broker kind of the account below, absent for IBKR so a record
	// written before the second broker keeps its bytes.
	Broker string `json:"broker,omitempty"`
	// AccountMode is the paper or live mode the broker session reported for the
	// account, under a broker whose mode a port and a prefix cannot tell.
	AccountMode    string           `json:"account_mode,omitempty"`
	Mode           string           `json:"mode"`
	Endpoint       string           `json:"endpoint,omitempty"`
	GatewayHost    string           `json:"gateway_host,omitempty"`
	GatewayPort    int              `json:"gateway_port,omitempty"`
	PortOrigin     string           `json:"port_origin,omitempty"`
	Account        string           `json:"account,omitempty"`
	AccountOrigin  string           `json:"account_origin,omitempty"`
	ClientID       int              `json:"client_id,omitempty"`
	ClientIDOrigin string           `json:"client_id_origin,omitempty"`
	MCPTrading     string           `json:"mcp_trading"`
	CanPreview     bool             `json:"can_preview"`
	CanWrite       bool             `json:"can_write"`
	WriteBlockers  []TradingBlocker `json:"write_blockers,omitempty"`
	OpenOrders     int              `json:"open_orders,omitempty"`
	LastOrderEvent string           `json:"last_order_event,omitempty"`
	LiveOverride   string           `json:"live_override,omitempty"`
	Blocked        bool             `json:"blocked"`
	Blockers       []TradingBlocker `json:"blockers,omitempty"`
	// Freeze mirrors the runtime trading.freeze setting in every trading
	// mode: true while new broker writes are frozen and only cancels pass.
	// It reports the setting; WriteBlockers and CanWrite carry its effect.
	Freeze bool `json:"freeze"`
	// TradingControlGeneration is the platform-settings generation of the
	// runtime trading control, the freeze (the runtime limit overrides it once
	// also covered are retired). It advances on every change, so a reader
	// comparing two observations sees a freeze set and lifted in between even
	// when Freeze reads the same.
	TradingControlGeneration uint64 `json:"trading_control_generation"`
	// OrderLimits is the risk constitution's [order_limits] in force: the
	// order cap every preview and broker send is judged by and how it is
	// bound, or the missing keys that refuse every preview. Absent while
	// order entry is disabled.
	OrderLimits *risk.OrderLimitsInForce `json:"order_limits,omitempty"`
	// BrokerPermissions is what IBKR's own previews showed about the
	// account's trading permission per product class. IBKR offers no read of
	// the permissions, so each state is evidence: a preview the broker
	// accepted or refused for want of permission. Futures carry a row
	// always; another class once a preview has shown it.
	BrokerPermissions []BrokerPermission `json:"broker_permissions,omitempty"`
}

// Broker permission classes and states.
const (
	BrokerPermissionFutures = "futures"
	BrokerPermissionOptions = "options"
	BrokerPermissionStocks  = "stocks"
	BrokerPermissionBonds   = "bonds"

	BrokerPermissionEnabled    = "enabled"
	BrokerPermissionNotEnabled = "not_enabled"
	BrokerPermissionUnknown    = "unknown"

	// BrokerPermissionNotEnabledCode is the blocker of an order or plan in a
	// class IBKR refused for want of permission.
	BrokerPermissionNotEnabledCode = "broker_permission_not_enabled"
)

// BrokerPermission is one product class's trading permission at IBKR as the
// broker's last preview showed it. CheckedAt is when; Source says which
// preview (Canary's daily check or the trader's own); Detail carries the
// broker's refusal text, or why the state is still unknown.
type BrokerPermission struct {
	Class     string    `json:"class"`
	State     string    `json:"state"`
	CheckedAt time.Time `json:"checked_at,omitzero"`
	Source    string    `json:"source,omitempty"`
	Detail    string    `json:"detail,omitempty"`
	Action    string    `json:"action,omitempty"`
}

// Order constants are the allowlisted action, order-type, time-in-force,
// strategy, and trailing-offset vocabulary accepted by daemon order requests.
const (
	OrderActionBuy  = "BUY"
	OrderActionSell = "SELL"

	OrderTypeLMT        = "LMT"
	OrderTypeTRAIL      = "TRAIL"
	OrderTypeTRAILLIMIT = "TRAIL LIMIT"

	OrderTIFDay = "DAY"
	// OrderTIFGTC persists until filled or cancelled. Accepted for broker
	// trail orders only: a protective stop that dies at the session close
	// is absent exactly when the overnight gap it covers opens up.
	OrderTIFGTC = "GTC"

	OrderStrategyPatientLimit  = "patient-limit"
	OrderStrategyExplicitLimit = "explicit-limit"
	OrderStrategyBrokerTrail   = "broker-trail"
	// OrderStrategyBoundedLimit prices a limit from the live quote inside an
	// OrderBoundedLimit. It is daemon-internal: only the queued executor sets
	// the bound, and a request that names it without one is refused.
	OrderStrategyBoundedLimit = "bounded-limit"
	// OrderStrategyAllowanceLimit prices a limit the policy's allowance
	// beyond the touch: below the bid for a sale, above the ask for a
	// purchase. It is daemon-internal: only a percent reduction sets the
	// allowance, and a request that names it without one is refused.
	OrderStrategyAllowanceLimit = "allowance-limit"

	OrderTrailBasisInstrumentPrice = "instrument_price"
	OrderTrailOffsetPercent        = "percent"
	OrderTrailOffsetAmount         = "amount"

	// OrderTriggerMethodDefault is an allowlisted broker trigger method.
	OrderTriggerMethodDefault = 0
	// OrderTriggerMethodDoubleBidAsk is an allowlisted broker trigger method.
	OrderTriggerMethodDoubleBidAsk = 1
	// OrderTriggerMethodLast is an allowlisted broker trigger method.
	OrderTriggerMethodLast = 2
	// OrderTriggerMethodDoubleLast is an allowlisted broker trigger method.
	OrderTriggerMethodDoubleLast = 3
	// OrderTriggerMethodBidAsk is an allowlisted broker trigger method.
	OrderTriggerMethodBidAsk = 4
	// OrderTriggerMethodLastOrBidAsk is an allowlisted broker trigger method.
	OrderTriggerMethodLastOrBidAsk = 7
	// OrderTriggerMethodMidpoint is an allowlisted broker trigger method.
	OrderTriggerMethodMidpoint = 8

	// OrderOriginAgent identifies an audited request origin; it does not grant authority by itself.
	// Request origins for broker writes. Adapters stamp every write request;
	// the daemon journals origin for audit and may apply origin-specific
	// policy. A missing or unknown origin is treated as OrderOriginAgent, so
	// new adapters must opt in to a human origin.
	OrderOriginAgent = "agent"
	// OrderOriginHumanTTY identifies an audited request origin; it does not grant authority by itself.
	OrderOriginHumanTTY = "human-tty"
	// OrderOriginDaemonPreAuthorised marks a broker write the daemon's own
	// scheduler issues for a proposal in a pre-authorised protection bucket
	// after the veto window. The write gate accepts it only while the
	// scheduler holds a grant for that exact proposal and the active policy
	// still lists its bucket; every other gate applies unchanged.
	OrderOriginDaemonPreAuthorised = "daemon-preauthorised"
	// OrderOriginDaemonOwnerQueued marks a broker write the daemon's queued
	// executor issues for one queued authorisation the owner signed and Desk
	// armed. The write gate accepts it only while the executor holds a grant
	// for that exact record and the record is still an authorised intent
	// (armed, held or sending); every other gate applies unchanged.
	OrderOriginDaemonOwnerQueued = "daemon-owner-queued"
	// OrderOriginDaemonProtectiveGuard marks a modify or cancel the daemon's
	// protective stop guard issues to keep one of Canary's own working sell
	// stops no larger than the long stock position. The write gate accepts it
	// only while the guard holds a grant for that exact order and change;
	// every other gate applies unchanged.
	OrderOriginDaemonProtectiveGuard = "daemon-protective-guard"
	// OrderOriginDeskAutomatic marks a broker write the daemon's Desk
	// execution handler issues for one served proposal row under the owner's
	// standing automatic mandate (desk.execution.submit with the automatic
	// authorisation). The write gate accepts it only while that submission
	// holds a grant for the exact row, and the wire guard re-reads the
	// mandate under the wire lock; every other gate applies unchanged.
	OrderOriginDeskAutomatic = "desk-automatic"
	// OrderOriginPairedDevice identifies an audited request origin; it does not grant authority by itself.
	OrderOriginPairedDevice = "human-paired-device"

	OrderPositionEffectOpen      = "open"
	OrderPositionEffectIncrease  = "increase"
	OrderPositionEffectReduce    = "reduce"
	OrderPositionEffectClose     = "close"
	OrderPositionEffectFlip      = "flip"
	OrderPositionEffectOpenShort = "open_short"

	// OrderWhatIfStatusUnavailable classifies broker WhatIf evidence.
	OrderWhatIfStatusUnavailable = "unavailable"
	// OrderWhatIfStatusAccepted classifies broker WhatIf evidence.
	OrderWhatIfStatusAccepted = "accepted"
	// OrderWhatIfStatusRejected classifies broker WhatIf evidence.
	OrderWhatIfStatusRejected = "rejected"

	// OrderTokenScopePlace binds a preview token to one order operation.
	OrderTokenScopePlace = "place"
	// OrderTokenScopeProtectedAdd prevents an older binary dropping the child.
	OrderTokenScopeProtectedAdd = "protected-add"
	// OrderTokenScopeModify binds a preview token to one order operation.
	OrderTokenScopeModify = "modify"
	// OrderTokenScopeExercise binds a preview token to one reduce-only option exercise.
	OrderTokenScopeExercise = "exercise"
	// OrderTokenScopeStrategy binds a preview token to one proportional close
	// or reduction of a daemon-owned strategy group.
	OrderTokenScopeStrategy = "strategy"
	// OrderTokenScopeStage binds a preview token to staging one order
	// untransmitted in TWS. It can never place, change or cancel an order.
	OrderTokenScopeStage = "stage"

	// OrderLifecyclePreviewed is a durable order-lifecycle classification.
	OrderLifecyclePreviewed = "previewed"
	// OrderLifecyclePendingSubmit is a durable order-lifecycle classification.
	OrderLifecyclePendingSubmit = "pending_submit"
	// OrderLifecyclePreSubmitted is a durable order-lifecycle classification.
	OrderLifecyclePreSubmitted = "pre_submitted"
	// OrderLifecycleSubmitted is a durable order-lifecycle classification.
	OrderLifecycleSubmitted = "submitted"
	// OrderLifecyclePartiallyFilled is a durable order-lifecycle classification.
	OrderLifecyclePartiallyFilled = "partially_filled"
	// OrderLifecycleFilled is a durable order-lifecycle classification.
	OrderLifecycleFilled = "filled"
	// OrderLifecyclePendingCancel is a durable order-lifecycle classification.
	OrderLifecyclePendingCancel = "pending_cancel"
	// OrderLifecycleCancelled is a durable order-lifecycle classification.
	OrderLifecycleCancelled = "cancelled"
	// OrderLifecycleRejected is a durable order-lifecycle classification.
	OrderLifecycleRejected = "rejected"
	// OrderLifecycleInactive is a durable order-lifecycle classification.
	OrderLifecycleInactive = "inactive"
	// OrderLifecycleDeactivated is retained at IBKR but cannot execute until activated.
	OrderLifecycleDeactivated = "deactivated"
	// OrderLifecycleUnknownReconcileRequired is a durable order-lifecycle classification.
	OrderLifecycleUnknownReconcileRequired = "unknown_reconcile_required"
	// OrderLifecycleExpiredInferred marks a DAY order whose effective session
	// closed without a terminal broker callback. It is local calendar
	// inference — never broker-confirmed — and such rows stay cancel- and
	// modify-ineligible. (GTC rows instead heal via the open-order snapshot
	// reconcile, see OrderLifecycleClosedReconciled.)
	OrderLifecycleExpiredInferred = "expired_inferred"
	// OrderLifecycleClosedReconciled marks a journal row that a complete
	// broker open-order snapshot no longer reported: the terminal callback
	// (fill, cancel, broker-side expiry) was missed while the daemon was not
	// listening. The final broker state is unknown — cancelled or filled
	// outside the daemon's view — so broker statements stay authoritative;
	// this status only closes the local row.
	OrderLifecycleClosedReconciled = "closed_reconciled"

	OrderReconciliationKindShortEntryFull   = "short_entry_full"
	OrderReconciliationKindShortEntryExcess = "short_entry_excess"
	OrderReconciliationSeverityCritical     = "critical"
)

// OrdersOpenParams reads the current broker account/mode open-order view.
type OrdersOpenParams struct{}

// OrdersHistoryParams reads bounded local order-journal history for the
// current broker account/mode. Since and Until accept RFC3339 timestamps or
// YYYY-MM-DD UTC dates; Limit caps returned grouped order rows, while
// EventLimit caps returned lifecycle events per grouped order row.
type OrdersHistoryParams struct {
	Since      string `json:"since,omitempty"`
	Until      string `json:"until,omitempty"`
	Limit      int    `json:"limit,omitempty"`
	EventLimit int    `json:"event_limit,omitempty"`
}

// OrderStatusParams identifies one journal-backed order view by order ref,
// IBKR order ID, or permanent ID.
type OrderStatusParams struct {
	ID string `json:"id"`
}

// OrderPreviewParams asks the daemon to validate and price an order draft,
// then mint a short-lived preview token. The preview path never places the
// order; place/modify/cancel remain separate gated RPCs.
type OrderPreviewParams struct {
	AttachedStop *AttachedStockStop `json:"attached_stop,omitempty"`
	// An explicit Adaptive limit remains bound to the ordinary preview token
	// and owner-confirmed execution gates; it grants no controller authority.
	AdaptivePriority string          `json:"adaptive_priority,omitempty"`
	Add              bool            `json:"add,omitempty"`
	Action           string          `json:"action"` // BUY | SELL, case-insensitive
	Contract         ContractParams  `json:"contract"`
	Quantity         int             `json:"quantity"`
	OrderType        string          `json:"order_type,omitempty"` // LMT | TRAIL | TRAIL LIMIT
	LimitPrice       *float64        `json:"limit_price,omitempty"`
	Trail            *OrderTrailSpec `json:"trail,omitempty"`
	// TriggerMethod is the IBKR stop/trigger method integer. Zero delegates
	// to IBKR defaults; protective stock/ETF trails default to LAST (2).
	TriggerMethod int    `json:"trigger_method,omitempty"`
	Strategy      string `json:"strategy,omitempty"` // default patient-limit for stocks/ETFs
	TIF           string `json:"tif,omitempty"`      // default DAY
	OutsideRTH    bool   `json:"outside_rth,omitempty"`
	ReplaceID     string `json:"replace_id,omitempty"`
	TimeoutMs     int    `json:"timeout_ms,omitempty"`
	Source        string `json:"source,omitempty"`
	// Stage asks for a review of an order to stage untransmitted in TWS. The
	// token it mints has the stage scope and cannot place an order.
	Stage bool `json:"stage,omitempty"`
	// HandPlaced is daemon-internal: the order.preview handler sets it for an
	// order the owner places by hand, which is never allowed to take the
	// cover from a short option (owner decision 2026-12-06 15:12 CET). The
	// daemon's own previews leave it false. No RPC caller can set it.
	HandPlaced bool `json:"-"`
	// ResolvedStrategy is daemon-internal. External RPC callers can identify a
	// strategy only through StrategyPreviewParams and cannot author combo legs.
	ResolvedStrategy *StrategyOrderDraft `json:"-"`
	// RegisterEntry is daemon-internal: the register entry whose own
	// strategy_rebalance row the preview is for, set only by the proposal
	// engine, so the mandate gate places the order in that entry's sleeve.
	// No RPC caller can set it.
	RegisterEntry string `json:"-"`
	// Bounded is daemon-internal: the bound a bounded-limit strategy prices
	// inside. No RPC caller can set it.
	Bounded *OrderBoundedLimit `json:"-"`
	// Allowance is daemon-internal: the allowance an allowance-limit
	// strategy prices with. No RPC caller can set it.
	Allowance *OrderAllowanceLimit `json:"-"`
	// Bond is daemon-internal: a cash_sweep row's bill conventions, or the
	// terms the daemon builds for BondOrder. No RPC caller can author bond
	// terms.
	Bond *OrderBondTerms `json:"-"`
	// BondOrder asks for one bill or bond by identifier and face amount
	// (internal-docs/design/bond-orders.md). Contract then carries only the
	// security type (BOND or BILL) and the currency, and Quantity stays zero:
	// the daemon resolves the line, the issuer evidence, the order quantity
	// and the terms.
	BondOrder *OrderBondRequest `json:"bond_order,omitempty"`
	// FX is daemon-internal: a currency_leveling row's conversion terms. A
	// CASH preview without them is refused, so no RPC caller can preview a
	// conversion.
	FX *OrderFXTerms `json:"-"`
}

// OrderAllowanceLimit is an allowance-limit draft's pricing: Pct beyond the
// touch, and the touch (the bid for a sale, the ask for a purchase) the
// limit was priced from. A preview sets Reference; the signed draft carries
// both, so the send and its receipt state the same terms.
type OrderAllowanceLimit struct {
	Pct       float64 `json:"pct"`
	Reference float64 `json:"reference,omitempty"`
}

// OrderBoundedLimit bounds a limit priced from the live quote: Concession of
// the way from the mid toward the bid (sell) or the ask (buy), on the tick
// grid, never beyond WorstPrice, and only while the spread is at most
// MaxSpreadPctOfMid percent of the mid.
//
// The step of an unfilled mandate cut sets two more. With MaxGive positive,
// a spread beyond MaxSpreadPctOfMid is not refused: the price then lies at
// most MaxGive from the mid. With ClampToWorst, a price beyond WorstPrice
// lands on it instead of being refused. WorstPrice holds either way.
//
// NoWorstPrice states that the order has no worst price (an exit plan's
// trail sells with no minimum): WorstPrice must then be zero and ClampToWorst
// false. Without it a zero WorstPrice is refused, never read as "no bound".
type OrderBoundedLimit struct {
	Concession        float64
	WorstPrice        float64
	MaxSpreadPctOfMid float64
	MaxGive           float64
	ClampToWorst      bool
	NoWorstPrice      bool
	// WideFloorPctOfMid prices a quote wider than MaxSpreadPctOfMid instead of
	// refusing it, never further from the mid than this percent of the mid
	// (an exit plan's fired trail: half its spread limit).
	WideFloorPctOfMid float64
}

// StrategyPreviewParams requests one constrained group close or reduction.
// The daemon resolves ID and revision against current positions and constructs
// every combo leg; adapters never submit client-authored legs.
type StrategyPreviewParams struct {
	StrategyID       string   `json:"strategy_id"`
	ExpectedRevision int64    `json:"expected_revision"`
	Operation        string   `json:"operation"`
	Units            int      `json:"units,omitempty"`
	LimitPrice       *float64 `json:"limit_price,omitempty"`
	TIF              string   `json:"tif,omitempty"`
	TimeoutMs        int      `json:"timeout_ms,omitempty"`
	Source           string   `json:"source,omitempty"`
	// Open names the two exact contracts of a new vertical for operation
	// open, which takes no strategy ID or revision: nothing is held yet.
	Open *StrategyOpenLegs `json:"open,omitempty"`
}

// StrategyOpenLegs are the bought and sold option of a debit vertical to
// open, as exact option contracts (con_id, symbol, expiry, strike, right,
// trading_class), copied from [MethodStrategySpreads]. The daemon resolves
// both at the broker and refuses anything but a debit vertical.
type StrategyOpenLegs struct {
	Long  ContractParams `json:"long"`
	Short ContractParams `json:"short"`
}

// StrategyOrderDraft is the complete group operation bound into an order
// preview token and journaled with the parent BAG order.
type StrategyOrderDraft struct {
	StrategyID          string             `json:"strategy_id"`
	StrategyRevision    int64              `json:"strategy_revision"`
	PositionFingerprint string             `json:"position_fingerprint"`
	Operation           string             `json:"operation"`
	Units               int                `json:"units"`
	UnitsBefore         int                `json:"units_before"`
	UnitsAfter          int                `json:"units_after"`
	GuaranteedCombo     bool               `json:"guaranteed_combo"`
	Legs                []StrategyOrderLeg `json:"legs"`
}

// StrategyOrderLeg records one proportional before/after position change.
type StrategyOrderLeg struct {
	Contract ContractParams `json:"contract"`
	Ratio    int            `json:"ratio"`
	Action   string         `json:"action"`
	Quantity int            `json:"quantity"`
	Before   float64        `json:"before"`
	After    float64        `json:"after"`
	// Mark is the leg's midpoint at preview, set for an open only: the
	// price its volatility is implied from when the book holds no such leg.
	Mark float64 `json:"mark,omitempty"`
}

// OrderDraft is the canonical local intent bound into a preview token.
type OrderDraft struct {
	AttachedStop     *AttachedStockStop  `json:"attached_stop,omitempty"`
	EntryLink        *StockEntryLink     `json:"entry_link,omitempty"`
	FixedStopPrice   float64             `json:"fixed_stop_price,omitempty"`
	AdaptivePriority string              `json:"adaptive_priority,omitempty"`
	Add              *AddReview          `json:"add,omitempty"`
	Action           string              `json:"action"`
	Contract         ContractParams      `json:"contract"`
	Quantity         int                 `json:"quantity"`
	OrderType        string              `json:"order_type"`
	LimitPrice       float64             `json:"limit_price"`
	Trail            *OrderTrailSpec     `json:"trail,omitempty"`
	TriggerMethod    int                 `json:"trigger_method,omitempty"`
	TIF              string              `json:"tif"`
	OutsideRTH       bool                `json:"outside_rth"`
	Strategy         string              `json:"strategy"`
	OrderRef         string              `json:"order_ref"`
	OpenClose        string              `json:"open_close,omitempty"`
	Source           string              `json:"source,omitempty"`
	StrategyGroup    *StrategyOrderDraft `json:"strategy_group,omitempty"`
	// RegisterEntry names the register entry whose own row this order is
	// (OrderPreviewParams.RegisterEntry, daemon-set, carried in the signed
	// preview token): the mandate gate places it in that entry's sleeve.
	// Empty for every other order, whose units are placed by contract.
	RegisterEntry string `json:"register_entry,omitempty"`
	// OCAGroup and OCAType are the broker one-cancels-all membership the
	// daemon gives the order when it sends it (never from a request): a
	// protective stop's own group, or the group of Canary's own working stop
	// a sale of the same contract joins so that the first fill reduces the
	// other at the broker (internal-docs/design/protective-stop-guard.md).
	// OCAType is IBKR's: 1 cancel with block, 2 reduce with block, 3 reduce
	// without block. Empty and zero mean no group.
	OCAGroup string `json:"oca_group,omitempty"`
	OCAType  int    `json:"oca_type,omitempty"`
	// Bond carries a BOND draft's conventions and grid; nil otherwise.
	Bond *OrderBondTerms `json:"bond,omitempty"`
	// FX carries a CASH draft's conversion terms and the live bid and ask
	// its limit was bounded from; nil otherwise.
	FX *OrderFXTerms `json:"fx,omitempty"`
	// Allowance carries an allowance-limit draft's allowance and the touch
	// its limit was priced from; nil otherwise.
	Allowance *OrderAllowanceLimit `json:"allowance,omitempty"`
}

// OrderTrailSpec is the canonical broker-side trailing-stop intent. Percent
// values use IBKR API semantics: 2 means 2%, and 0.50 means 0.50%.
type OrderTrailSpec struct {
	Basis            string   `json:"basis,omitempty"`
	OffsetType       string   `json:"offset_type"`
	TrailingPercent  *float64 `json:"trailing_percent,omitempty"`
	TrailingAmount   *float64 `json:"trailing_amount,omitempty"`
	InitialStopPrice float64  `json:"initial_stop_price"`
	LimitOffset      *float64 `json:"limit_offset,omitempty"`
	// StopPrice is where a working trailing stop triggers now: the stop price
	// the broker last reported for it (IBKR openOrder trailStopPrice), which
	// ratchets with the price while InitialStopPrice stays where it started.
	// StopPriceAt is when that report was read and StopPriceSource names it
	// (OrderTrailStopSourceBroker). Read rows only; a request never carries
	// them, and they never enter signed terms.
	StopPrice       float64   `json:"stop_price,omitempty"`
	StopPriceAt     time.Time `json:"stop_price_at,omitzero"`
	StopPriceSource string    `json:"stop_price_source,omitempty"`
}

// OrderTrailStopSourceBroker is a trailing stop's current stop as the
// broker's last complete open-order read reported it.
const OrderTrailStopSourceBroker = "broker_open_order"

// OrderQuoteSnapshot captures the market-data inputs used by preview pricing.
type OrderQuoteSnapshot struct {
	Symbol         string         `json:"symbol"`
	Bid            *float64       `json:"bid,omitempty"`
	Ask            *float64       `json:"ask,omitempty"`
	BidSize        *int           `json:"bid_size,omitempty"`
	AskSize        *int           `json:"ask_size,omitempty"`
	Last           *float64       `json:"last,omitempty"`
	Mark           *float64       `json:"mark,omitempty"`
	Midpoint       *float64       `json:"midpoint,omitempty"`
	DataType       string         `json:"data_type,omitempty"`
	QuoteQuality   string         `json:"quote_quality,omitempty"`
	SpreadPct      *float64       `json:"spread_pct,omitempty"`
	PriceAt        time.Time      `json:"price_at,omitzero"`
	PriceAsOf      string         `json:"price_as_of,omitempty"`
	Stale          bool           `json:"stale,omitempty"`
	StaleReason    string         `json:"stale_reason,omitempty"`
	AsOf           time.Time      `json:"as_of,omitzero"`
	SessionContext *MarketSession `json:"session_context,omitempty"`
	Warnings       []DataWarning  `json:"warnings,omitempty"`
}

// OrderPositionImpact reports local position-effect math. Broker permissions
// and margin remain authoritative; this is a disclosure and local safety gate.
type OrderPositionImpact struct {
	Before      float64 `json:"before"`
	After       float64 `json:"after"`
	Effect      string  `json:"effect"`
	AverageCost float64 `json:"average_cost,omitempty"`
	Multiplier  int     `json:"multiplier,omitempty"`
}

// OrderMarginImpact is populated from IBKR WhatIf once the raw preview-only
// path is available in the trading build.
type OrderMarginImpact struct {
	Currency                string   `json:"currency,omitempty"`
	InitialMarginBefore     *float64 `json:"initial_margin_before,omitempty"`
	InitialMarginAfter      *float64 `json:"initial_margin_after,omitempty"`
	MaintenanceMarginBefore *float64 `json:"maintenance_margin_before,omitempty"`
	MaintenanceMarginAfter  *float64 `json:"maintenance_margin_after,omitempty"`
	EquityWithLoanBefore    *float64 `json:"equity_with_loan_before,omitempty"`
	EquityWithLoanAfter     *float64 `json:"equity_with_loan_after,omitempty"`
	Commission              *float64 `json:"commission,omitempty"`
	MinCommission           *float64 `json:"min_commission,omitempty"`
	MaxCommission           *float64 `json:"max_commission,omitempty"`
	CommissionCurrency      string   `json:"commission_currency,omitempty"`
	WarningText             string   `json:"warning_text,omitempty"`
	CompletedStatus         string   `json:"completed_status,omitempty"`
	CompletedTime           string   `json:"completed_time,omitempty"`
}

// OrderWhatIfResult is the broker preview surface. Status is "accepted" only
// after IBKR returns a successful WhatIf response for this exact draft.
type OrderWhatIfResult struct {
	Status             string             `json:"status"`
	RequiredForSubmit  bool               `json:"required_for_submit"`
	Available          bool               `json:"available"`
	Message            string             `json:"message,omitempty"`
	Action             string             `json:"action,omitempty"`
	AdvancedRejectJSON string             `json:"advanced_reject_json,omitempty"`
	Margin             *OrderMarginImpact `json:"margin,omitempty"`
}

// OrderPreviewResult is returned by order.preview. PreviewToken is a daemon-
// signed bearer token for a later place flow; this RPC itself does not submit
// anything to IBKR.
type OrderPreviewResult struct {
	PreviewToken          string    `json:"preview_token,omitempty"`
	PreviewTokenID        string    `json:"preview_token_id,omitempty"`
	PreviewTokenScope     string    `json:"preview_token_scope,omitempty"`
	PreviewTokenExpiresAt time.Time `json:"preview_token_expires_at,omitzero"`
	TokenMinted           bool      `json:"token_minted"`
	SubmitEligible        bool      `json:"submit_eligible"`
	// Executable is retained for older clients and is equivalent to
	// SubmitEligible. A minted preview token is not executable unless an
	// accepted broker WhatIf result is bound into the token.
	Executable bool                `json:"executable"`
	Mode       string              `json:"mode"`
	Account    string              `json:"account"`
	Endpoint   string              `json:"endpoint"`
	ClientID   int                 `json:"client_id"`
	Draft      OrderDraft          `json:"draft"`
	Quote      OrderQuoteSnapshot  `json:"quote"`
	Position   OrderPositionImpact `json:"position"`
	Notional   float64             `json:"notional"`
	// Notional is expressed in NotionalCurrency. NotionalBase is the same
	// amount converted through current typed FX evidence for comparison with
	// MaxNotional, which is always denominated in BaseCurrency.
	NotionalCurrency string            `json:"notional_currency,omitempty"`
	NotionalBase     float64           `json:"notional_base,omitempty"`
	BaseCurrency     string            `json:"base_currency,omitempty"`
	FXRate           float64           `json:"fx_rate,omitempty"` // BaseCurrency per NotionalCurrency.
	FXEvidenceAt     time.Time         `json:"fx_evidence_at,omitzero"`
	FXDataType       string            `json:"fx_data_type,omitempty"`
	FXSource         string            `json:"fx_source,omitempty"`
	MaxNotional      float64           `json:"max_notional,omitempty"`
	WhatIf           OrderWhatIfResult `json:"what_if"`
	Warnings         []DataWarning     `json:"warnings,omitempty"`
	AsOf             time.Time         `json:"as_of"`
}

// OrderPlaceParams redeems a submit-eligible preview token for a broker
// transmit. The daemon revalidates the local trading gate and token binding
// before any socket write.
type OrderPlaceParams struct {
	AcceptAddWarnings bool   `json:"accept_add_warnings,omitempty"`
	PreviewToken      string `json:"preview_token"`
	TimeoutMs         int    `json:"timeout_ms,omitempty"`
	// Origin identifies who is asking (OrderOrigin*) for audit and any
	// origin-specific policy.
	Origin string `json:"origin,omitempty"`
}

// OrderStageParams stages the order a stage-scoped preview token reviewed.
type OrderStageParams struct {
	PreviewToken string `json:"preview_token"`
	TimeoutMs    int    `json:"timeout_ms,omitempty"`
	// Origin identifies who is asking (OrderOrigin*), for the record.
	Origin string `json:"origin,omitempty"`
}

// Staged order states. A staged order waits in TWS until a person transmits
// or deletes it there; Canary learns of a transmit from the broker's first
// report of the order and of a deletion not at all.
const (
	StagedOrderWaiting     = "waiting"
	StagedOrderTransmitted = "transmitted"
	StagedOrderFilled      = "filled"
	StagedOrderEnded       = "ended"
)

// StagedOrder is one order Canary staged untransmitted in TWS.
type StagedOrder struct {
	OrderRef string `json:"order_ref"`
	OrderID  int    `json:"order_id"`
	ClientID int    `json:"client_id"`
	Account  string `json:"account"`
	Mode     string `json:"mode"`
	Endpoint string `json:"endpoint,omitempty"`
	Action   string `json:"action"`
	Quantity int    `json:"quantity"`
	// Symbol is the stock, or an option's underlying.
	Symbol   string `json:"symbol"`
	Currency string `json:"currency,omitempty"`
	// ConID is the broker's contract ID of the stock or option. The fields
	// after it describe a staged option (sec_type OPT) and are absent for a
	// stock. Added 2026-12-15 (single-leg option staging): additive, the
	// document version is unchanged.
	ConID        int     `json:"con_id,omitempty"`
	SecType      string  `json:"sec_type,omitempty"`
	Expiry       string  `json:"expiry,omitempty"` // YYYYMMDD
	Strike       float64 `json:"strike,omitempty"`
	Right        string  `json:"right,omitempty"` // C | P
	TradingClass string  `json:"trading_class,omitempty"`
	LocalSymbol  string  `json:"local_symbol,omitempty"`
	Multiplier   int     `json:"multiplier,omitempty"`
	// LimitPrice is per share; for an option, the premium per share.
	LimitPrice float64 `json:"limit_price"`
	// FeeUpper is the broker's commission bound from the review's WhatIf,
	// in the order's currency; absent when the broker gave none. A waiting
	// buy commits it with its cost (stock-entry admission).
	FeeUpper *float64  `json:"fee_upper,omitempty"`
	TIF      string    `json:"tif"`
	Origin   string    `json:"origin,omitempty"`
	StagedAt time.Time `json:"staged_at"`
	State    string    `json:"state"`
	// BrokerStatus is the broker's last status for the order once a person
	// has transmitted it; empty while it waits.
	BrokerStatus string    `json:"broker_status,omitempty"`
	SeenAt       time.Time `json:"seen_at,omitzero"`
}

// OrderStageResult reports one staged order. Staged means the frame was
// written to TWS, not that TWS shows the line: Canary cannot read an
// untransmitted order back.
type OrderStageResult struct {
	Staged bool        `json:"staged"`
	Order  StagedOrder `json:"order"`
	// Where says in plain words where the person finds the order and what
	// transmitting it does.
	Where   string    `json:"where"`
	Waiting int       `json:"waiting"`
	Today   int       `json:"today"`
	AsOf    time.Time `json:"as_of"`
}

// StagingStatusParams asks for the staging status.
type StagingStatusParams struct{}

// StagingStatus is the staging switch, what it is tied to and what it holds.
type StagingStatus struct {
	Enabled bool `json:"enabled"`
	// Account is the account staging is tied to; empty until the first order
	// is staged or staging is turned on with a broker session connected.
	Account     string `json:"account,omitempty"`
	AccountFrom string `json:"account_from,omitempty"` // config | staging
	Mode        string `json:"mode,omitempty"`
	MaxWaiting  int    `json:"max_waiting,omitempty"`
	MaxPerDay   int    `json:"max_per_day,omitempty"`
	Waiting     int    `json:"waiting"`
	Today       int    `json:"today"`
	Frozen      bool   `json:"frozen,omitempty"`
	// Refusal is why no order can be staged right now, in plain words; empty
	// when one can.
	Refusal string        `json:"refusal,omitempty"`
	Orders  []StagedOrder `json:"orders,omitempty"`
	AsOf    time.Time     `json:"as_of"`
}

// StagingSetParams turns staging on or off. Turning it on with a broker
// session connected ties staging to that session's account.
type StagingSetParams struct {
	Enabled bool   `json:"enabled"`
	Origin  string `json:"origin,omitempty"`
}

// StagingClearParams records that the waiting staged lines were deleted in
// TWS. The daemon accepts it only from a person at a terminal.
type StagingClearParams struct {
	Origin string `json:"origin,omitempty"`
}

// OrderModifyParams applies a constrained modify to a locally tracked open
// order. The preview token must describe the replacement draft; the daemon
// reuses the existing broker order ID instead of creating a new one.
type OrderModifyParams struct {
	ID           string `json:"id"`
	PreviewToken string `json:"preview_token"`
	TimeoutMs    int    `json:"timeout_ms,omitempty"`
	Origin       string `json:"origin,omitempty"`
}

// OrderCancelParams requests cancellation of a locally tracked order. Cancel
// is intentionally identified by local order_ref, IBKR order ID, or permanent
// ID so the daemon can bind the request to journal evidence first.
type OrderCancelParams struct {
	ID        string `json:"id"`
	TimeoutMs int    `json:"timeout_ms,omitempty"`
	// Origin is journaled for audit. Cancel is exempt from the live
	// agent-origin block: refusing a cancel can never reduce risk less than
	// allowing it, though cancelling a protective stop does remove
	// protection — see SECURITY.md.
	Origin string `json:"origin,omitempty"`
}

// OrderPlaceResult reports the durable local and broker-send state of a gated
// placement attempt. Accepted does not imply a fill; LifecycleStatus and
// SendState describe subsequent authority.
type OrderPlaceResult struct {
	AttachedStopOrderID  int        `json:"attached_stop_order_id,omitempty"`
	AttachedStopOrderRef string     `json:"attached_stop_order_ref,omitempty"`
	Accepted             bool       `json:"accepted"`
	Mode                 string     `json:"mode"`
	Account              string     `json:"account"`
	Endpoint             string     `json:"endpoint"`
	ClientID             int        `json:"client_id"`
	OrderRef             string     `json:"order_ref"`
	PreviewTokenID       string     `json:"preview_token_id"`
	ReservedOrderID      int        `json:"reserved_order_id"`
	Draft                OrderDraft `json:"draft"`
	// OCAGroup and OCAType are the broker one-cancels-all membership the
	// order was sent with (see OrderDraft); Draft stays the reviewed draft.
	OCAGroup        string    `json:"oca_group,omitempty"`
	OCAType         int       `json:"oca_type,omitempty"`
	Status          string    `json:"status,omitempty"`
	LifecycleStatus string    `json:"lifecycle_status,omitempty"`
	SendState       string    `json:"send_state,omitempty"`
	Message         string    `json:"message,omitempty"`
	AsOf            time.Time `json:"as_of"`
}

// OrderModifyResult reports the durable local and broker-send state of a gated
// modification attempt. Accepted does not imply broker acknowledgement.
type OrderModifyResult struct {
	Accepted        bool       `json:"accepted"`
	Mode            string     `json:"mode"`
	Account         string     `json:"account"`
	Endpoint        string     `json:"endpoint"`
	ClientID        int        `json:"client_id"`
	OrderRef        string     `json:"order_ref"`
	PreviewTokenID  string     `json:"preview_token_id"`
	ReservedOrderID int        `json:"reserved_order_id"`
	Draft           OrderDraft `json:"draft"`
	Status          string     `json:"status,omitempty"`
	LifecycleStatus string     `json:"lifecycle_status,omitempty"`
	SendState       string     `json:"send_state,omitempty"`
	Message         string     `json:"message,omitempty"`
	AsOf            time.Time  `json:"as_of"`
}

// OrderCancelResult reports the observed state after a cancellation request.
// Accepted does not imply the broker has confirmed cancellation.
type OrderCancelResult struct {
	Accepted        bool      `json:"accepted"`
	Order           OrderView `json:"order"`
	Status          string    `json:"status,omitempty"`
	LifecycleStatus string    `json:"lifecycle_status,omitempty"`
	SendState       string    `json:"send_state,omitempty"`
	Message         string    `json:"message,omitempty"`
	AsOf            time.Time `json:"as_of"`
}

// OrderEvent is the read-only lifecycle/audit row exposed from the private
// journal. It redacts full preview tokens and never implies a broker write
// unless Type/SendState explicitly say one was attempted.
type OrderEvent struct {
	AttachedStop     *AttachedStockStop `json:"attached_stop,omitempty"`
	EntryLink        *StockEntryLink    `json:"entry_link,omitempty"`
	FixedStopPrice   float64            `json:"fixed_stop_price,omitempty"`
	BrokerParentID   *int               `json:"broker_parent_id,omitempty"`
	EntryState       string             `json:"entry_state,omitempty"`
	Deactivated      *bool              `json:"deactivated,omitempty"`
	AlgoStrategy     string             `json:"algo_strategy,omitempty"`
	AlgoKnown        bool               `json:"algo_known,omitempty"`
	AdaptivePriority string             `json:"adaptive_priority,omitempty"`
	At               time.Time          `json:"at"`
	Type             string             `json:"type"`
	OrderRef         string             `json:"order_ref,omitempty"`
	PreviewTokenID   string             `json:"preview_token_id,omitempty"`
	ReservedOrderID  int                `json:"reserved_order_id,omitempty"`
	ClientID         int                `json:"client_id,omitempty"`
	PermID           int                `json:"perm_id,omitempty"`
	Account          string             `json:"account,omitempty"`
	Endpoint         string             `json:"endpoint,omitempty"`
	Mode             string             `json:"mode,omitempty"`
	Source           string             `json:"source,omitempty"`
	PurgeID          string             `json:"purge_id,omitempty"`
	LegID            string             `json:"leg_id,omitempty"`
	BypassPreview    bool               `json:"bypass_preview,omitempty"`
	Symbol           string             `json:"symbol,omitempty"`
	SecType          string             `json:"sec_type,omitempty"`
	ConID            int                `json:"con_id,omitempty"`
	Exchange         string             `json:"exchange,omitempty"`
	PrimaryExch      string             `json:"primary_exch,omitempty"`
	Currency         string             `json:"currency,omitempty"`
	LocalSymbol      string             `json:"local_symbol,omitempty"`
	TradingClass     string             `json:"trading_class,omitempty"`
	Expiry           string             `json:"expiry,omitempty"`
	Strike           float64            `json:"strike,omitempty"`
	Right            string             `json:"right,omitempty"`
	Multiplier       int                `json:"multiplier,omitempty"`
	Action           string             `json:"action,omitempty"`
	OrderType        string             `json:"order_type,omitempty"`
	TIF              string             `json:"tif,omitempty"`
	TriggerMethod    int                `json:"trigger_method,omitempty"`
	OutsideRTH       bool               `json:"outside_rth,omitempty"`
	Quantity         float64            `json:"quantity,omitempty"`
	LimitPrice       float64            `json:"limit_price,omitempty"`
	Trail            *OrderTrailSpec    `json:"trail,omitempty"`
	OpenClose        string             `json:"open_close,omitempty"`
	Status           string             `json:"status,omitempty"`
	LifecycleStatus  string             `json:"lifecycle_status,omitempty"`
	Filled           float64            `json:"filled,omitempty"`
	Remaining        float64            `json:"remaining,omitempty"`
	AvgFillPrice     float64            `json:"avg_fill_price,omitempty"`
	LastFillPrice    float64            `json:"last_fill_price,omitempty"`
	WhyHeld          string             `json:"why_held,omitempty"`
	MktCapPrice      float64            `json:"mkt_cap_price,omitempty"`
	ExecID           string             `json:"exec_id,omitempty"`
	ExecTime         string             `json:"exec_time,omitempty"`
	ErrorCode        int                `json:"error_code,omitempty"`
	SendState        string             `json:"send_state,omitempty"`
	Message          string             `json:"message,omitempty"`
	// Origin is the request origin journaled with this event (OrderOrigin*)
	// on a place, modify or cancel attempt. It is empty on broker callbacks
	// and daemon bookkeeping rows, which no request asked for.
	Origin string `json:"origin,omitempty"`
}

// OrderView is the daemon's read-only product state for one locally observed
// order intent. It is reduced from the append-only journal; broker callbacks
// remain authoritative for acknowledgement/fill/cancel status.
type OrderView struct {
	AttachedStop     *AttachedStockStop `json:"attached_stop,omitempty"`
	EntryLink        *StockEntryLink    `json:"entry_link,omitempty"`
	FixedStopPrice   float64            `json:"fixed_stop_price,omitempty"`
	BrokerParentID   *int               `json:"broker_parent_id,omitempty"`
	EntryState       string             `json:"entry_state,omitempty"`
	Deactivated      *bool              `json:"deactivated,omitempty"`
	AlgoStrategy     string             `json:"algo_strategy,omitempty"`
	AlgoKnown        bool               `json:"algo_known,omitempty"`
	AdaptivePriority string             `json:"adaptive_priority,omitempty"`
	OrderRef         string             `json:"order_ref,omitempty"`
	PreviewTokenID   string             `json:"preview_token_id,omitempty"`
	ReservedOrderID  int                `json:"reserved_order_id,omitempty"`
	ClientID         int                `json:"client_id,omitempty"`
	PermID           int                `json:"perm_id,omitempty"`
	Account          string             `json:"account,omitempty"`
	Endpoint         string             `json:"endpoint,omitempty"`
	Mode             string             `json:"mode,omitempty"`
	Source           string             `json:"source,omitempty"`
	PurgeID          string             `json:"purge_id,omitempty"`
	LegID            string             `json:"leg_id,omitempty"`
	BypassPreview    bool               `json:"bypass_preview,omitempty"`
	Symbol           string             `json:"symbol,omitempty"`
	SecType          string             `json:"sec_type,omitempty"`
	ConID            int                `json:"con_id,omitempty"`
	Instrument       InstrumentID       `json:"instrument,omitzero"`
	Exchange         string             `json:"exchange,omitempty"`
	PrimaryExch      string             `json:"primary_exch,omitempty"`
	Currency         string             `json:"currency,omitempty"`
	LocalSymbol      string             `json:"local_symbol,omitempty"`
	TradingClass     string             `json:"trading_class,omitempty"`
	Expiry           string             `json:"expiry,omitempty"`
	Strike           float64            `json:"strike,omitempty"`
	Right            string             `json:"right,omitempty"`
	Multiplier       int                `json:"multiplier,omitempty"`
	Action           string             `json:"action,omitempty"`
	OrderType        string             `json:"order_type,omitempty"`
	TIF              string             `json:"tif,omitempty"`
	TriggerMethod    int                `json:"trigger_method,omitempty"`
	OutsideRTH       bool               `json:"outside_rth,omitempty"`
	Quantity         float64            `json:"quantity,omitempty"`
	LimitPrice       float64            `json:"limit_price,omitempty"`
	Trail            *OrderTrailSpec    `json:"trail,omitempty"`
	OpenClose        string             `json:"open_close,omitempty"`
	// Combination says the order is a combination (BAG) and what it trades:
	// for one Canary placed, the strategy, operation, units and every leg as
	// journaled; for one placed elsewhere, the legs the broker reports.
	Combination *OrderCombination `json:"combination,omitempty"`
	// OCAGroup and OCAType are the order's broker one-cancels-all membership
	// as journaled when Canary sent it and as the broker reports it; see
	// OrderDraft. Empty and zero mean none.
	OCAGroup        string  `json:"oca_group,omitempty"`
	OCAType         int     `json:"oca_type,omitempty"`
	Status          string  `json:"status,omitempty"`
	LifecycleStatus string  `json:"lifecycle_status"`
	Filled          float64 `json:"filled,omitempty"`
	Remaining       float64 `json:"remaining,omitempty"`
	AvgFillPrice    float64 `json:"avg_fill_price,omitempty"`
	LastFillPrice   float64 `json:"last_fill_price,omitempty"`
	WhyHeld         string  `json:"why_held,omitempty"`
	MktCapPrice     float64 `json:"mkt_cap_price,omitempty"`
	SendState       string  `json:"send_state,omitempty"`
	LastEvent       string  `json:"last_event,omitempty"`
	// LastErrorCode is populated only when LastEvent is broker-error. It is
	// typed audit evidence; LastMessage remains untrusted display text.
	LastErrorCode       int    `json:"last_error_code,omitempty"`
	LastMessage         string `json:"last_message,omitempty"`
	ReconciliationState string `json:"reconciliation_state,omitempty"`
	// ReconciliationKind classifies a position_mismatch by consequence:
	// short_entry_full (no coverage left; triggering opens a fresh
	// opposite-direction position of the full remaining quantity) or
	// short_entry_excess (partial coverage; triggering closes the position
	// and opens the excess). Severity is always "critical" for both — the
	// damaging event is identical; the kinds differ only in the offered fix
	// (cancel vs reduce). ReduceToQuantity is set only for the excess kind:
	// the exact quantity a reduce-modify must target.
	ReconciliationKind     string    `json:"reconciliation_kind,omitempty"`
	ReconciliationSeverity string    `json:"reconciliation_severity,omitempty"`
	ShortRiskQuantity      float64   `json:"short_risk_quantity,omitempty"`
	ReduceToQuantity       float64   `json:"reduce_to_quantity,omitempty"`
	BrokerTruthAsOf        time.Time `json:"broker_truth_as_of,omitzero"`
	UpdatedAt              time.Time `json:"updated_at,omitzero"`
	Open                   bool      `json:"open"`
	ModifyEligible         bool      `json:"modify_eligible"`
	CancelEligible         bool      `json:"cancel_eligible"`
	// Origin is who asked Canary to place the order, as journaled with its
	// place attempt (OrderOrigin*). Empty means none: the journal holds no
	// place request for the row, as for a fill of an order placed outside
	// Canary, an untracked broker order, or a row journaled before origins
	// were recorded. Later modify and cancel origins stay on their events.
	Origin string `json:"origin,omitempty"`
}

// OrdersOpenResult is the daemon's locally reduced view of currently open
// orders. It is explicitly not a broker statement.
type OrdersOpenResult struct {
	Orders             []OrderView `json:"orders"`
	AsOf               time.Time   `json:"as_of"`
	Account            string      `json:"account,omitempty"`
	Mode               string      `json:"mode,omitempty"`
	LastLocalEventAt   time.Time   `json:"last_local_event_at,omitzero"`
	NotBrokerStatement string      `json:"not_broker_statement"`
	Limitations        []string    `json:"limitations"`
	// Untracked lists orders working at the broker in this account and mode
	// that the local journal does not track: placed by hand in TWS or by
	// another API client. They come from the daemon's complete all-client
	// open-order inventory and carry no origin. They are modify- or
	// cancel-eligible only while TWS order control is available
	// (UntrackedControl "available"): then MethodOrderTWSCancel and
	// MethodOrderTWSModify reach them over a client-0 connection. Only
	// UntrackedStatus "current" makes an empty list conclusive;
	// "unavailable" means the inventory could not be read.
	Untracked       []OrderView `json:"untracked,omitempty"`
	UntrackedStatus string      `json:"untracked_status,omitempty"`
	// UntrackedAsOf is when the broker inventory behind Untracked completed.
	UntrackedAsOf time.Time `json:"untracked_as_of,omitzero"`
	// UntrackedControl is the TWS order-control status for this mode
	// (TWSOrderControlStatus*, or the reason it cannot run).
	UntrackedControl string `json:"untracked_control,omitempty"`
}

// UntrackedStatus values for OrdersOpenResult.
const (
	// OrdersUntrackedCurrent means a complete, current broker open-order
	// inventory was read, so Untracked is conclusive.
	OrdersUntrackedCurrent = "current"
	// OrdersUntrackedUnavailable means no complete, current inventory was
	// available; Untracked is empty and proves nothing.
	OrdersUntrackedUnavailable = "unavailable"
)

// OrderStatusResult returns local product state and bounded audit events for one
// order identity. Found false leaves Order at its zero value.
type OrderStatusResult struct {
	AttachedStop       *OrderView   `json:"attached_stop,omitempty"`
	Found              bool         `json:"found"`
	Order              OrderView    `json:"order,omitzero"`
	Events             []OrderEvent `json:"events,omitempty"`
	AsOf               time.Time    `json:"as_of"`
	Account            string       `json:"account,omitempty"`
	Mode               string       `json:"mode,omitempty"`
	LastLocalEventAt   time.Time    `json:"last_local_event_at,omitzero"`
	NotBrokerStatement string       `json:"not_broker_statement"`
	Limitations        []string     `json:"limitations"`
}

// OrdersHistoryRow combines one reduced order with a bounded event window.
type OrdersHistoryRow struct {
	Order            OrderView    `json:"order"`
	Events           []OrderEvent `json:"events"`
	EventsCount      int          `json:"events_count"`
	TotalEventsCount int          `json:"total_events_count"`
	EventsTruncated  bool         `json:"events_truncated"`
}

// OrdersHistoryResult is a bounded local history query. Truncated and
// EventsTruncated disclose omitted rows and events; it is not a broker statement.
type OrdersHistoryResult struct {
	Orders             []OrdersHistoryRow `json:"orders"`
	AsOf               time.Time          `json:"as_of"`
	Since              time.Time          `json:"since"`
	Until              time.Time          `json:"until"`
	Account            string             `json:"account,omitempty"`
	Mode               string             `json:"mode,omitempty"`
	Count              int                `json:"count"`
	TotalCount         int                `json:"total_count"`
	EventsCount        int                `json:"events_count"`
	TotalEventsCount   int                `json:"total_events_count"`
	Limit              int                `json:"limit"`
	EventLimit         int                `json:"event_limit"`
	Truncated          bool               `json:"truncated"`
	EventsTruncated    bool               `json:"events_truncated"`
	NotBrokerStatement string             `json:"not_broker_statement"`
	Limitations        []string           `json:"limitations"`
}

// MembersHealth is the wire shape for the SPX-members surface
// rendered in canary status. Distinct from BreadthSPXResult: that
// carries the COMPUTED breadth value; this carries metadata about
// the constituent LIST.
//
// Source is "cache" when the daemon loaded the runtime-refreshed
// file, "embedded" when it fell back to the binary's compiled-in
// baseline. AsOf is the date the active list was generated.
// RefreshState is one of the spx.RefreshState constants ("healthy",
// "network_failed", "parse_failed", "disabled (config)", "disabled
// (env)"). Healthy is the steady-state; renderer omits the
// "refresh:" segment when healthy.
type MembersHealth struct {
	Source       string    `json:"source"`
	AsOf         time.Time `json:"as_of"`
	Count        int       `json:"count"`
	RefreshState string    `json:"refresh_state"`
}

// StrategyHealth is one register entry on canary status: its effective
// stage and, from the proposal engine's last generation, whether its row is
// served (with the order and its state) or why none is.
type StrategyHealth struct {
	ID     string `json:"id"`
	Sleeve string `json:"sleeve"`
	State  string `json:"state"`
	// Row is the served row, nil while none stands; Why the first reason
	// none is (or what blocks it), from the generation's status.
	Row *StrategyHealthRow `json:"row,omitempty"`
	Why string             `json:"why,omitempty"`
}

// StrategyHealthRow is a served strategy row in brief.
type StrategyHealthRow struct {
	Key       string `json:"key"`
	Action    string `json:"action"`
	Quantity  int    `json:"quantity"`
	Symbol    string `json:"symbol,omitempty"`
	Session   string `json:"session,omitempty"`
	State     string `json:"state"`
	Readiness string `json:"readiness,omitempty"`
}
