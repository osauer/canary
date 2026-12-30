// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"time"

	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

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
	// stops no larger than the long stock position, and the change or the new
	// stop that puts one back after the sale it made room for failed. The
	// write gate accepts it only under a grant for that exact order and
	// change; every other gate applies unchanged.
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
	// OrderPositionEffectRoll closes one held long option and opens or
	// increases a later one in the same order. It is neither a close nor a
	// reduction: the order adds the net price paid. Before and After are the
	// contract sold; the draft's Roll has both.
	OrderPositionEffectRoll = "roll"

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
	// BuyBackOf names the staged sale (its order_ref) whose filled contracts
	// this staged option buy buys back. The daemon checks the claim itself;
	// it is refused without Stage.
	BuyBackOf string `json:"buy_back_of,omitempty"`
	// Roll names the two options of a staged roll. Action is then BUY,
	// Contract the combination (sec_type BAG) on the underlying and
	// LimitPrice the net price paid per share. The daemon resolves the
	// contracts and checks the roll itself; it is refused without Stage.
	Roll *OptionRollContracts `json:"roll,omitempty"`
	// HandPlaced is daemon-internal: the order.preview handler sets it for an
	// order the owner places by hand, which is never allowed to take the
	// cover from a short option. The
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

// StagedBuyBack is [canaryrpc.StagedBuyBack].
type StagedBuyBack = canaryrpc.StagedBuyBack

// OptionRoll is [canaryrpc.OptionRoll].
type OptionRoll = canaryrpc.OptionRoll

// OptionRollContracts are the option a roll sells, held long, and the later
// one it buys.
type OptionRollContracts struct {
	Sell ContractParams `json:"sell"`
	Buy  ContractParams `json:"buy"`
}

// RollPassesBrakeCode is the warning of a staged roll the drawdown brake
// would have refused as an ordinary purchase; the message says why it passes.
const RollPassesBrakeCode = "roll_passes_brake"

// OrderAllowanceLimit is [canaryrpc.OrderAllowanceLimit].
type OrderAllowanceLimit = canaryrpc.OrderAllowanceLimit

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

// StrategyOrderDraft is [canaryrpc.StrategyOrderDraft].
type StrategyOrderDraft = canaryrpc.StrategyOrderDraft

// StrategyOrderLeg is [canaryrpc.StrategyOrderLeg].
type StrategyOrderLeg = canaryrpc.StrategyOrderLeg

// OrderDraft is [canaryrpc.OrderDraft].
type OrderDraft = canaryrpc.OrderDraft

// OrderTrailSpec is [canaryrpc.OrderTrailSpec].
type OrderTrailSpec = canaryrpc.OrderTrailSpec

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
	// stock. They were added with single-leg option staging: additive, the
	// document version is unchanged. A roll (sec_type BAG) has no ConID: Roll
	// names its two contracts and Multiplier is theirs.
	ConID        int     `json:"con_id,omitempty"`
	SecType      string  `json:"sec_type,omitempty"`
	Expiry       string  `json:"expiry,omitempty"` // YYYYMMDD
	Strike       float64 `json:"strike,omitempty"`
	Right        string  `json:"right,omitempty"` // C | P
	TradingClass string  `json:"trading_class,omitempty"`
	LocalSymbol  string  `json:"local_symbol,omitempty"`
	Multiplier   int     `json:"multiplier,omitempty"`
	// Roll is a staged roll's contract sold and contract bought; additive.
	Roll *OptionRoll `json:"roll,omitempty"`
	// LimitPrice is per share; for an option, the premium per share, and for
	// a roll the net premium paid per share.
	LimitPrice float64 `json:"limit_price"`
	// FeeUpper is the broker's commission bound from the review's WhatIf,
	// in the order's currency; absent when the broker gave none. A waiting
	// buy commits it with its cost (stock-entry admission).
	FeeUpper *float64 `json:"fee_upper,omitempty"`
	// PositionBefore is the position in the contract when a sale of an option
	// was admitted, and BuyBackOf the reference of the sale an option buy
	// buys back. Both are additive; a sale without PositionBefore supports no
	// buy-back.
	PositionBefore *float64  `json:"position_before,omitempty"`
	BuyBackOf      string    `json:"buy_back_of,omitempty"`
	TIF            string    `json:"tif"`
	Origin         string    `json:"origin,omitempty"`
	StagedAt       time.Time `json:"staged_at"`
	State          string    `json:"state"`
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

// OrderEvent is [canaryrpc.OrderEvent].
type OrderEvent = canaryrpc.OrderEvent

// OrderView is [canaryrpc.OrderView].
type OrderView = canaryrpc.OrderView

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

// OrderStatusResult is [canaryrpc.OrderStatusResult].
type OrderStatusResult = canaryrpc.OrderStatusResult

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
