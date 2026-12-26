// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// Daemon method names are stable wire identifiers shared by every adapter.
const (
	MethodAccountSummary          = "account.summary"
	MethodPositionsList           = "positions.list"
	MethodPositionsRisk           = "positions.risk"
	MethodQuoteSnapshot           = "quote.snapshot"
	MethodQuoteSubscribe          = "quote.subscribe"
	MethodDisplaySubscribe        = "display.subscribe"
	MethodRevisionsSubscribe      = "revisions.subscribe"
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
	// CodeTradingDisabled means a broker write was refused; Error.Reason and
	// Error.Blockers say by what. A build without trading refuses them all.
	CodeTradingDisabled = "trading_disabled"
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
// gates. Those must go through the calendar-backed authority
// (marketcal.USOptionsOpen), which models holidays, early closes, and the 16:15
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
	// Reason says why within Code, for a program: a refused order carries the
	// code of its first blocker, or a reason of its own such as
	// preview_token_expired. Empty when Code says it all.
	Reason string `json:"reason,omitempty"`
	// Blockers are the gates that refused, first the one Message reports.
	Blockers []TradingBlocker `json:"blockers,omitempty"`
}

// Fingerprint is [canaryrpc.Fingerprint].
type Fingerprint = canaryrpc.Fingerprint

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

// BadRequest is the refusal of a request as it was asked: the daemon answers it
// with CodeBadRequest and Message as it stands.
type BadRequest struct{ Message string }

func (e *BadRequest) Error() string { return e.Message }

// ContractParams is [canaryrpc.ContractParams].
type ContractParams = canaryrpc.ContractParams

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

// MarketWindow is [canaryrpc.MarketWindow].
type MarketWindow = canaryrpc.MarketWindow

// MarketSession is [canaryrpc.MarketSession].
type MarketSession = canaryrpc.MarketSession

// MarketExtendedHours is [canaryrpc.MarketExtendedHours].
type MarketExtendedHours = canaryrpc.MarketExtendedHours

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
