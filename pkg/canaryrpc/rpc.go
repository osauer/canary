// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canaryrpc

import "time"

// TradingBlocker explains one local reason an order write cannot proceed.
type TradingBlocker struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Action  string `json:"action,omitempty"`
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

// OrderAllowanceLimit is an allowance-limit draft's pricing: Pct beyond the
// touch, and the touch (the bid for a sale, the ask for a purchase) the
// limit was priced from. A preview sets Reference; the signed draft carries
// both, so the send and its receipt state the same terms.
type OrderAllowanceLimit struct {
	Pct       float64 `json:"pct"`
	Reference float64 `json:"reference,omitempty"`
}

// MarketExtendedHours are the windows US stocks trade in around one regular
// session. Overnight opens at 21:00 New York on the calendar day before the
// session date and is absent for dates before the night session existed.
type MarketExtendedHours struct {
	Overnight  *MarketWindow `json:"overnight,omitempty"`
	PreMarket  *MarketWindow `json:"pre_market,omitempty"`
	PostMarket *MarketWindow `json:"post_market,omitempty"`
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

// Fingerprint is a semantic identity for alert/dedupe surfaces. The Key is a
// stable sha256 over classified state, not raw prices, timestamps, or rendered
// prose. Monitors should use it to suppress duplicate alerts.
type Fingerprint struct {
	Version string `json:"version"`
	Key     string `json:"key"`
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

// MarketWindow is a scheduled interval with an inclusive open and exclusive
// close. Gaps between windows are not tradable under this calendar contract.
type MarketWindow struct {
	Open  time.Time `json:"open"`
	Close time.Time `json:"close"`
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
	// BuyBack is set by the daemon on a staged option buy it found to buy
	// back a staged sale of the same contract; nil otherwise.
	BuyBack *StagedBuyBack `json:"buy_back,omitempty"`
	// Roll is set by the daemon on a staged order that moves a held long
	// option into a later expiry; nil otherwise. Contract is then the
	// combination (BAG) and LimitPrice the net price paid per share.
	Roll *OptionRoll `json:"roll,omitempty"`
}

// OptionRoll is one order that sells a held long option and buys the same
// number of a later expiry on the same underlying, as one combination: the
// contract sold, the contract bought, and what the book held of each when the
// order was reviewed.
type OptionRoll struct {
	Sell StrategyOrderLeg `json:"sell"`
	Buy  StrategyOrderLeg `json:"buy"`
}

// Legs are the roll's two legs, the contract sold first.
func (r OptionRoll) Legs() []StrategyOrderLeg { return []StrategyOrderLeg{r.Sell, r.Buy} }

// StagedBuyBack is what a staged option buy replaces: the staged sale, the
// contracts that sale filled and how many of them could still be bought back
// when the order was reviewed.
type StagedBuyBack struct {
	SaleRef string  `json:"sale_ref"`
	Sold    float64 `json:"sold"`
	Left    float64 `json:"left"`
}
