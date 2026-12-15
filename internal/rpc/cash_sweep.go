// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"slices"
	"time"

	"github.com/osauer/canary/v3/internal/risk"
)

// The cash sweep (internal-docs/design/cash-sweep.md) puts idle cash to work
// in same-currency bills and never converts. It is the first bucket whose
// rows buy; every other bucket stays close-or-reduce only. Phase B resolves
// and quotes the bill a row names and orders it: an active row is an
// ordinary proposal, previewed and submitted as a BOND LMT DAY order under
// every existing gate and the owner's approval.
const (
	CashSweepPriorityUSDFirst = "usd_first"
	CashSweepPriorityBalanced = "balanced"
	CashSweepPriorityEURFirst = "eur_first"
	// TradeProposalBucketCashSweep invests free cash above keep_cash into a
	// vocabulary bill of the same currency, or redeems the nearest maturity
	// when cash falls below keep_cash.
	TradeProposalBucketCashSweep = "cash_sweep"

	// CashSweepModeShadow and CashSweepModeActive are the two sweep modes.
	// Shadow is the policy default.
	CashSweepModeShadow = "shadow"
	CashSweepModeActive = "active"

	// CashSweepSideInvest and CashSweepSideRedeem name what a row does.
	CashSweepSideInvest = "invest"
	CashSweepSideRedeem = "redeem"

	// CashSweepQuantityPosition says a redemption's quantity counts the held
	// position's own unit. An invest row's quantity counts its bill's order
	// unit, named by a BondQuantityUnit* value (face_1000 or face_1).
	CashSweepQuantityPosition = "position"
)

// Cash sweep states, one per currency. The first three are the band verdict;
// no_instrument is a currency without a declared instrument; the next four
// are the unknown posture, in the order they are checked, and generate
// nothing. The last two replace invest when no bill can be named:
// universe_unavailable (no candidate list: TreasuryDirect unreachable for
// USD, no owner-listed isins elsewhere) and instrument_unresolved (no
// candidate confirmed by contract details and a quote).
const (
	CashSweepStateInvest                  = "invest"
	CashSweepStateRedeem                  = "redeem"
	CashSweepStateHold                    = "hold"
	CashSweepStateNoInstrument            = "no_instrument"
	CashSweepStateCashUnavailable         = "cash_unavailable"
	CashSweepStateSettlementUnknown       = "settlement_unknown"
	CashSweepStateEquivalentsUnclassified = "equivalents_unclassified"
	CashSweepStateNeedsYourNumber         = "needs_your_number"
	CashSweepStateUniverseUnavailable     = "universe_unavailable"
	CashSweepStateInstrumentUnresolved    = "instrument_unresolved"
)

// CashSweepTaxUnreviewedDetail is the detail line every row carries while
// the policy has no tax_reviewed_at. It is advisory (owner decision
// 2026-09-30 12:35 CEST): the owner's approval of each order is the gate.
const CashSweepTaxUnreviewedDetail = "tax treatment not yet confirmed (tax_reviewed_at unset)"

// Settled-cash sources on a currency's status. Live planning requires the
// broker's per-currency SettledCash observation. The journal label is kept
// for compatibility with older recorded snapshots and synthetic fixtures;
// a journal estimate does not currently authorise a sweep.
const (
	CashSweepSettledSourceBroker  = "broker"
	CashSweepSettledSourceJournal = "journal"
)

// Where a bill candidate came from.
const (
	CashSweepBillSourceTreasuryDirect = "treasurydirect"
	CashSweepBillSourcePolicyISINs    = "policy_isins"
)

// Maturity provenance remains separate from the broker's raw contract fields.
const (
	CashSweepMaturitySourceGermanIssuer         = "german_finance_agency"
	CashSweepMaturitySourceBroker               = "broker"
	CashSweepMaturitySourceBrokerTreasuryDirect = "broker_and_treasurydirect"
	CashSweepMaturitySourceTreasuryDirect       = "treasurydirect"
)

// Cash sweep blocker codes a row can carry. Each stops an order that could
// not be priced or sized, not a decision: the owner's approval of each order
// is the gate.
const (
	// CashSweepBlockerFreshQuote is on an invest row whose bill quote is not
	// a live bid or ask, and on a redemption whose position mark is stale.
	CashSweepBlockerFreshQuote = "fresh_bill_quote_required"
	// CashSweepBlockerBillRules is on a redemption whose held bill's contract
	// details carry no minimum size or minimum tick.
	CashSweepBlockerBillRules = "bill_contract_rules_unavailable"
	// CashSweepBlockerBelowMinimum is on a redemption whose sale cannot meet
	// the bill's minimum size or size step within the position.
	CashSweepBlockerBelowMinimum = "below_minimum_increment"
	// CashSweepBlockerBillUnitMismatch is on an invest row whose last preview's
	// broker WhatIf initial-margin change, divided by the order's expected
	// value at the assumed quantity unit, fell outside [0.005, 1.2]
	// (reviewer decisions 2026-09-30 15:25 and 15:45 CEST): the unit may be
	// wrong. It holds every submit of the currency's instrument until a
	// preview checks clean.
	CashSweepBlockerBillUnitMismatch = "bill_unit_mismatch"
	// CashSweepBlockerNoNetGain: the buy's conservative benefit over the
	// cash it replaces is at or below zero (owner decision 2026-10-23).
	CashSweepBlockerNoNetGain = "cash_sweep_no_net_gain"
	// CashSweepBlockerCurrencyBorrowed is on every invest row, in every
	// currency, while no_buy_while_borrowed is true and a currency's cash is
	// negative beyond CashSweepBorrowedToleranceUnits (owner decision
	// 2026-10-05 21:24 CEST): a margin loan costs more than a bill earns.
	// Redemptions are not blocked.
	CashSweepBlockerCurrencyBorrowed = "currency_borrowed"
	// CashSweepBlockerBorrowingUnknown is on every invest row while
	// no_buy_while_borrowed is true and some currency's cash is unknown, so
	// the sweep cannot prove nothing is borrowed (fail closed).
	CashSweepBlockerBorrowingUnknown = "borrowing_unknown"
)

// Borrowing states on the sweep status: clear (every listed currency's cash
// is known and none is negative beyond the tolerance), borrowed (at least
// one is) and unknown (none is proven borrowed, but some currency's cash is
// unknown).
const (
	CashSweepBorrowingClear    = "clear"
	CashSweepBorrowingBorrowed = "borrowed"
	CashSweepBorrowingUnknown  = "unknown"
)

// CashSweepBorrowedToleranceUnits is the debit, in a currency's own unit,
// below which a negative balance does not count as borrowed (rounding and
// fee dust).
const CashSweepBorrowedToleranceUnits = 1.0

// CashSweepBorrowing is the account's borrowing as the sweep reads it from
// the broker's per-currency ledger cash (the same source as each currency's
// cash). HoldsBuys is true when no_buy_while_borrowed is true and State is
// borrowed or unknown: every invest row then carries currency_borrowed or
// borrowing_unknown. Field names are stable for Desk.
type CashSweepBorrowing struct {
	State string `json:"state"`
	// NoBuyWhileBorrowed is the policy key in force; nil while it is not
	// written (the sweep then holds at needs_your_number).
	NoBuyWhileBorrowed *bool                       `json:"no_buy_while_borrowed,omitempty"`
	HoldsBuys          bool                        `json:"holds_buys"`
	ToleranceUnits     float64                     `json:"tolerance_units"`
	Borrowed           []CashSweepBorrowedCurrency `json:"borrowed,omitempty"`
	Unknown            []CashSweepUnknownCash      `json:"unknown,omitempty"`
	// Message says the state in words; Action is what the owner can do
	// (Canary never converts).
	Message string `json:"message"`
	Action  string `json:"action,omitempty"`
}

// CashSweepBorrowedCurrency is one currency with a negative cash balance:
// Cash is the balance (negative) and Borrowed its absolute value, both in
// the currency's own unit; BorrowedBase is it at the ledger rate, nil when
// the rate is unknown. SettledOnly is true when the trade-date cash alone is
// within the tolerance and the settled cash makes the currency borrowed (a
// sale has not settled yet).
type CashSweepBorrowedCurrency struct {
	Currency     string   `json:"currency"`
	Cash         float64  `json:"cash"`
	Borrowed     float64  `json:"borrowed"`
	BorrowedBase *float64 `json:"borrowed_base,omitempty"`
	SettledOnly  bool     `json:"settled_only,omitempty"`
}

// CashSweepUnknownCash is one currency whose cash cannot be read, and why.
type CashSweepUnknownCash struct {
	Currency string `json:"currency"`
	Reason   string `json:"reason"`
}

// CloneCashSweepBorrowing deep-copies borrowing; nil stays nil.
func CloneCashSweepBorrowing(in *CashSweepBorrowing) *CashSweepBorrowing {
	if in == nil {
		return nil
	}
	out := *in
	if in.NoBuyWhileBorrowed != nil {
		out.NoBuyWhileBorrowed = new(*in.NoBuyWhileBorrowed)
	}
	out.Borrowed = slices.Clone(in.Borrowed)
	for i := range out.Borrowed {
		out.Borrowed[i].BorrowedBase = cloneCashSweepFloat(out.Borrowed[i].BorrowedBase)
	}
	out.Unknown = slices.Clone(in.Unknown)
	return &out
}

// Bond session sources: the line's liquid or trading hours from its
// contract details. Assumed labels remain readable in historical snapshots,
// but cannot provide execution authority.
const (
	BondSessionSourceLiquidHours  = "liquid_hours"
	BondSessionSourceTradingHours = "trading_hours"
	BondSessionSourceAssumed      = "assumed"
)

// TradeProposalCashSweepStatus is the sweep's account of one generation: the
// policy numbers and, per currency, the band figures and the state. Money is
// in each currency's own unit except MaxOrderNotionalBase; nil means
// unavailable, never zero. Absent from the snapshot while the bucket is not
// enabled.
type TradeProposalCashSweepStatus struct {
	OperationalFunding      *CashSweepOperationalObservation `json:"operational_funding,omitempty"`
	CalibrationStudies      []CashSweepCalibrationStudy      `json:"calibration_studies,omitempty"`
	AccountReceiptAt        time.Time                        `json:"account_receipt_at,omitzero"`
	PositionsReceiptAt      time.Time                        `json:"positions_receipt_at,omitzero"`
	FundingAsOf             time.Time                        `json:"funding_as_of,omitzero"`
	FundingValidUntil       time.Time                        `json:"funding_valid_until,omitzero"`
	ScenarioFingerprint     string                           `json:"scenario_fingerprint,omitempty"`
	PlanningSessionEpoch    uint64                           `json:"planning_session_epoch,omitempty"`
	PlanningDaemonStartedAt time.Time                        `json:"planning_daemon_started_at,omitzero"`
	CurrencyPriority        string                           `json:"currency_priority,omitempty"`
	CurrencyPrioritySource  string                           `json:"currency_priority_source,omitempty"`
	ReserveCushionEUR       *float64                         `json:"reserve_cushion_eur,omitempty"`
	ReserveState            string                           `json:"reserve_state,omitempty"`
	ReserveReason           string                           `json:"reserve_reason,omitempty"`
	DecisionTrace           []CashSweepDecisionTrace         `json:"decision_trace,omitempty"`
	TraceState              string                           `json:"trace_state,omitempty"`
	Mode                    string                           `json:"mode"`
	Shadow                  bool                             `json:"shadow"`
	// Reason explains an account-level gap (no current currency ledger);
	// each currency then reads cash_unavailable.
	Reason string `json:"reason,omitempty"`
	// BaseCurrency is the account base; MaxOrderNotionalBase is the order cap
	// in it, nil until the owner writes max_order_notional.
	BaseCurrency         string   `json:"base_currency,omitempty"`
	MaxOrderNotionalBase *float64 `json:"max_order_notional_base,omitempty"`
	MinOrderNotionalBase float64  `json:"min_order_notional_base,omitempty"`
	MinNetGainBase       float64  `json:"min_net_gain_base,omitempty"`
	// TaxReviewedAt is the date the owner recorded; TaxReviewed is false
	// while it is unset, and every row then carries an advisory detail line.
	TaxReviewedAt string `json:"tax_reviewed_at,omitempty"`
	TaxReviewed   bool   `json:"tax_reviewed"`
	// NeedsYourNumber lists the bucket-level numbers only the owner can
	// write and the file lacks (max_order_notional, max_order_pct_nlv,
	// min_order_notional, reserve_floor_base, reserve_pct_nlv); the sweep
	// holds until each is written.
	NeedsYourNumber []string `json:"needs_your_number,omitempty"`
	// Sizing is the reserve and the order bounds in force this generation;
	// nil while a number is missing or net liquidation value is unreadable.
	Sizing *CashSweepSizing `json:"sizing,omitempty"`
	// Borrowing is whether any currency is borrowed (negative cash) and
	// whether no_buy_while_borrowed holds the sweep's buys; nil while the
	// sweep is not enabled.
	Borrowing  *CashSweepBorrowing              `json:"borrowing,omitempty"`
	Currencies []TradeProposalCashSweepCurrency `json:"currencies"`
	// Rows counts the proposals the sweep emitted in this generation.
	Rows int `json:"rows"`
}

// Which term bound the reserve and the largest order (the policy key that
// supplied the figure in force).
const (
	CashSweepReserveBoundFloor        = "reserve_floor_base"
	CashSweepReserveBoundPctNLV       = "reserve_pct_nlv"
	CashSweepReserveBoundPlannedNeeds = "planned_needs"
	CashSweepMaxOrderBoundNotional    = "max_order_notional"
	CashSweepMaxOrderBoundPctNLV      = "max_order_pct_nlv"
)

// CashSweepSizing is the sweep's sizing for one generation, in the account's
// base currency (BaseCurrency). The reserve is kept as cash and never
// invested: the largest of ReserveFloorBase, ReservePctNLV percent of
// NetLiquidationBase, and PlannedNeedsBase; ReserveBound names which. It is
// held in the base currency first; ReserveShortfallBase is the part base cash
// cannot hold, kept in the other currencies before they invest. A buy is at
// least MinOrderBase and at most MaxOrderBase, the larger of
// MaxOrderNotionalBase and MaxOrderPctNLV percent of NetLiquidationBase
// (MaxOrderBound names which); a redemption is never held to MinOrderBase.
// Every order is sized on the OrderStepBase grid. Field names are stable for
// Desk.
type CashSweepSizing struct {
	BaseCurrency       string   `json:"base_currency"`
	NetLiquidationBase *float64 `json:"net_liquidation_base,omitempty"`
	ReserveBase        float64  `json:"reserve_base"`
	ReserveBound       string   `json:"reserve_bound"`
	ReserveFloorBase   float64  `json:"reserve_floor_base"`
	ReservePctNLV      float64  `json:"reserve_pct_nlv"`
	ReservePctNLVBase  float64  `json:"reserve_pct_nlv_base"`
	// PlannedNeedsBase is cash Canary knows planned exercises or withdrawals
	// need; with PlannedNeedsKnown false it is 0 and PlannedNeedsReason says why.
	PlannedNeedsBase     float64 `json:"planned_needs_base"`
	PlannedNeedsKnown    bool    `json:"planned_needs_known"`
	PlannedNeedsReason   string  `json:"planned_needs_reason,omitempty"`
	ReserveShortfallBase float64 `json:"reserve_shortfall_base,omitempty"`
	MinOrderBase         float64 `json:"min_order_base"`
	MaxOrderBase         float64 `json:"max_order_base"`
	MaxOrderBound        string  `json:"max_order_bound"`
	MaxOrderNotionalBase float64 `json:"max_order_notional_base"`
	MaxOrderPctNLV       float64 `json:"max_order_pct_nlv"`
	// OrderStepBase is the order grid: a buy rounds down to it, a redemption up.
	OrderStepBase float64 `json:"order_step_base"`
	// TradingMaxNotionalExempt is the policy's
	// bills_exempt_from_trading_max_notional: a same-currency sweep bill order
	// may pass the order cap in force ([order_limits]) up to MaxOrderBase,
	// never beyond.
	TradingMaxNotionalExempt bool `json:"trading_max_notional_exempt"`
}

// CloneCashSweepSizing copies sizing; nil stays nil.
func CloneCashSweepSizing(in *CashSweepSizing) *CashSweepSizing {
	if in == nil {
		return nil
	}
	out := *in
	out.NetLiquidationBase = cloneCashSweepFloat(in.NetLiquidationBase)
	return &out
}

// CashSweepEconomics is optional advice for one exact broker preview. It
// cannot authorize, block or resize an order. Native cash fields use Currency;
// gain and its advisory benchmark use BaseCurrency. Nil means unavailable.
type CashSweepEconomics struct {
	State               string    `json:"state"`
	Message             string    `json:"message"`
	Currency            string    `json:"currency,omitempty"`
	BaseCurrency        string    `json:"base_currency,omitempty"`
	FeeReserve          *float64  `json:"fee_reserve,omitempty"`
	NetProceeds         *float64  `json:"net_proceeds,omitempty"`
	RemainingGap        *float64  `json:"remaining_gap,omitempty"`
	IncrementalGainBase *float64  `json:"incremental_gain_base,omitempty"`
	MinNetGainBase      float64   `json:"min_net_gain_base,omitempty"`
	AsOf                time.Time `json:"as_of"`
}

// TradeProposalCashSweepCurrency is one currency's band. Cash is the lower of
// trade-date and settled cash; Committed is working buy orders plus armed
// queued buys; Free is Cash − Committed − KeepCash. PendingRedemptions is
// unsettled sale proceeds of cash equivalents, which count toward keep_cash
// so a redemption is not repeated before it settles.
type TradeProposalCashSweepCurrency struct {
	WebCashOriginalAsOf time.Time `json:"web_cash_original_as_of,omitzero"`
	SettledSourceKind   string    `json:"settled_source_kind,omitempty"`
	PriorityRank        int       `json:"priority_rank,omitempty"`
	BufferAllocation    *float64  `json:"buffer_allocation,omitempty"`
	FundingNeed         *float64  `json:"funding_need,omitempty"`
	EffectiveReserve    *float64  `json:"effective_reserve,omitempty"`
	Currency            string    `json:"currency"`
	State               string    `json:"state"`
	Reason              string    `json:"reason,omitempty"`
	// SettlementProjection is separately labelled historical Flex evidence and
	// an unverified estimate. It never supplies SettledCash or spend authority.
	SettlementProjection *CashSweepSettlementProjection `json:"settlement_projection,omitempty"`
	// Instruments and Fallback are the resolved declaration for the currency
	// (the owner's table, else Canary's compiled default).
	Instruments []string `json:"instruments"`
	Fallback    string   `json:"fallback,omitempty"`
	// NeedsYourNumber names the currency keys only the owner can write. The
	// EUR fallback ETF's symbol is listed here while bills still plan.
	NeedsYourNumber []string `json:"needs_your_number,omitempty"`
	// KeepCash is the settlement float in force (the file's keep_cash, or the
	// calibrated reserve when that design is on); MinTranche is the retired
	// native minimum, 0 unless the file still writes it.
	KeepCash   float64 `json:"keep_cash"`
	MinTranche float64 `json:"min_tranche"`
	// ReserveHeld is the part of the base-currency reserve (Sizing) kept in
	// this currency, in its own unit: the whole reserve less keep_cash's
	// overlap for the base currency, the carried shortfall elsewhere.
	ReserveHeld     *float64 `json:"reserve_held,omitempty"`
	MinMaturityDays int      `json:"min_maturity_days"`
	MaxMaturityDays int      `json:"max_maturity_days"`
	LadderRungs     int      `json:"ladder_rungs"`
	// ExchangeRate is the ledger rate (base units per unit of this currency)
	// the order cap is converted at.
	ExchangeRate  *float64 `json:"exchange_rate,omitempty"`
	TradeDateCash *float64 `json:"trade_date_cash,omitempty"`
	SettledCash   *float64 `json:"settled_cash,omitempty"`
	// SettledCashSource is broker for an observed per-currency balance;
	// empty while settled cash is unknown. Journal is a legacy snapshot label,
	// not a current live-planning source of settled-cash authority.
	SettledCashSource  string   `json:"settled_cash_source,omitempty"`
	Cash               *float64 `json:"cash,omitempty"`
	Committed          *float64 `json:"committed,omitempty"`
	PendingRedemptions *float64 `json:"pending_redemptions,omitempty"`
	Free               *float64 `json:"free,omitempty"`
	// CashEquivalents is the broker market value of classified cash
	// equivalents in this currency; nil while a holding cannot be classified.
	CashEquivalents *float64 `json:"cash_equivalents,omitempty"`
	// CashLike is Cash plus CashEquivalents, present only when both are.
	CashLike *float64                     `json:"cash_like,omitempty"`
	Rungs    []TradeProposalCashSweepRung `json:"rungs,omitempty"`
	// Bill is the bill an invest row names, confirmed by contract details
	// and a quote. Evidence lists what each candidate check found when no
	// bill could be named (universe_unavailable, instrument_unresolved).
	Bill     *TradeProposalCashSweepBill `json:"bill,omitempty"`
	Evidence []string                    `json:"evidence,omitempty"`
	// Blockers are the typed reasons this currency's buy holds while its
	// row is still listed (currency_borrowed, borrowing_unknown); the row
	// carries the same blockers.
	Blockers []TradingBlocker `json:"blockers,omitempty"`
}

// CashSweepSettlementProjection explains the Flex-based settlement route.
// Estimates are diagnostic only while baseline obligations, intraday activity
// and fee coverage are unverified. Nil money means unavailable, never zero.
type CashSweepSettlementProjection struct {
	State             string `json:"state"`
	Reason            string `json:"reason"`
	Source            string `json:"source"`
	QueryFingerprint  string `json:"query_fingerprint,omitempty"`
	ReportFingerprint string `json:"report_fingerprint,omitempty"`
	StatementDate     string `json:"statement_date,omitempty"`
	// GeneratedLabel is the original timezone-less statement ordering label.
	// AcceptedAt is the latest local inventory acceptance, not initial receipt.
	GeneratedLabel      string    `json:"generated_label,omitempty"`
	AcceptedAt          time.Time `json:"accepted_at,omitzero"`
	ActivityFrom        time.Time `json:"activity_from,omitzero"`
	BaselineCash        *float64  `json:"baseline_cash,omitempty"`
	BaselineSettledCash *float64  `json:"baseline_settled_cash,omitempty"`
	// KnownPurchases is observed fill principal; exact fees remain a coverage gap.
	KnownPurchases     *float64 `json:"known_purchases,omitempty"`
	KnownExcludedSales *float64 `json:"known_excluded_sales,omitempty"`
	EstimatedCash      *float64 `json:"estimated_cash,omitempty"`
	EstimatedFree      *float64 `json:"estimated_free,omitempty"`
	// CoverageGaps names missing evidence, including pre-baseline obligations;
	// equal or improving cash values cannot clear any of these gaps.
	CoverageGaps []string `json:"coverage_gaps"`
}

// CloneCashSweepSettlementProjection isolates a diagnostic projection.
func CloneCashSweepSettlementProjection(in *CashSweepSettlementProjection) *CashSweepSettlementProjection {
	if in == nil {
		return nil
	}
	out := *in
	out.BaselineCash = cloneCashSweepFloat(in.BaselineCash)
	out.BaselineSettledCash = cloneCashSweepFloat(in.BaselineSettledCash)
	out.KnownPurchases = cloneCashSweepFloat(in.KnownPurchases)
	out.KnownExcludedSales = cloneCashSweepFloat(in.KnownExcludedSales)
	out.EstimatedCash = cloneCashSweepFloat(in.EstimatedCash)
	out.EstimatedFree = cloneCashSweepFloat(in.EstimatedFree)
	out.CoverageGaps = slices.Clone(in.CoverageGaps)
	return &out
}

// TradeProposalCashSweepBill is a resolved bill: its identifiers, maturity
// and the quote it was confirmed with. Price is per 100 of face (the ask,
// else the last, else the bid, else the close; PriceSource says which).
// QuantityUnit and PriceConvention are Canary's assumed broker conventions
// for the instrument (A5); the order sizes and prices by them. MinSize,
// SizeIncrement (order units) and MinTick come from the line's contract
// details and bound every order; Session is when a DAY order can fill.
type TradeProposalCashSweepBill struct {
	// request_bound: issuer ISIN and currency belong to the exact resolution
	// request, rather than identifiers reported in the broker frame.
	ResolutionSource string `json:"resolution_source,omitempty"`
	Instrument       string `json:"instrument"`
	Source           string `json:"source"`
	ConID            int    `json:"con_id"`
	// SecType is the IBKR security type the bill resolved as (BILL or
	// BOND); the row's order carries it.
	SecType  string `json:"sec_type,omitempty"`
	Symbol   string `json:"symbol,omitempty"`
	ISIN     string `json:"isin,omitempty"`
	CUSIP    string `json:"cusip,omitempty"`
	Maturity string `json:"maturity"`
	// MaturitySource identifies who supplied or confirmed the date. The public
	// timestamp is present for a TreasuryDirect date, including broker matches.
	MaturitySource     string       `json:"maturity_source,omitempty"`
	MaturitySourceAsOf time.Time    `json:"maturity_source_as_of,omitzero"`
	DaysToMaturity     int          `json:"days_to_maturity"`
	MinSize            *float64     `json:"min_size,omitempty"`
	SizeIncrement      *float64     `json:"size_increment,omitempty"`
	MinTick            *float64     `json:"min_tick,omitempty"`
	Price              *float64     `json:"price,omitempty"`
	PriceSource        string       `json:"price_source,omitempty"`
	Quote              *BondQuote   `json:"quote,omitempty"`
	QuoteFresh         bool         `json:"quote_fresh"`
	QuantityUnit       string       `json:"quantity_unit"`
	PriceConvention    string       `json:"price_convention"`
	Session            *BondSession `json:"session,omitempty"`
}

// CloneCashSweepBill deep-copies a resolved bill; nil stays nil.
func CloneCashSweepBill(in *TradeProposalCashSweepBill) *TradeProposalCashSweepBill {
	if in == nil {
		return nil
	}
	out := *in
	out.MinSize = cloneCashSweepFloat(in.MinSize)
	out.SizeIncrement = cloneCashSweepFloat(in.SizeIncrement)
	out.MinTick = cloneCashSweepFloat(in.MinTick)
	out.Price = cloneCashSweepFloat(in.Price)
	out.Quote = CloneBondQuote(in.Quote)
	out.Session = CloneBondSession(in.Session)
	return &out
}

// BondSession is when a bond line's DAY order can fill: windows in UTC,
// open inclusive and close exclusive, from the line's liquid or trading
// hours, else the instrument's assumed hours on weekdays (holidays are then
// not modelled). Label names the session for a reader.
type BondSession struct {
	Source   string              `json:"source"`
	Label    string              `json:"label,omitempty"`
	TimeZone string              `json:"time_zone,omitempty"`
	Windows  []BondSessionWindow `json:"windows,omitempty"`
}

// BondSessionWindow is one trading interval of a bond session.
type BondSessionWindow struct {
	Open  time.Time `json:"open"`
	Close time.Time `json:"close"`
}

// CloneBondSession deep-copies a bond session; nil stays nil.
func CloneBondSession(in *BondSession) *BondSession {
	if in == nil {
		return nil
	}
	out := *in
	out.Windows = slices.Clone(in.Windows)
	return &out
}

// TradeProposalCashSweepRung is one ladder rung: its target maturity in days
// and the face value of classified bills held on it.
type TradeProposalCashSweepRung struct {
	Rung       int     `json:"rung"`
	TargetDays int     `json:"target_days"`
	FaceValue  float64 `json:"face_value"`
}

// TradeProposalCashSweep is one sweep row's arithmetic, in the row's
// currency. An invest row names the rung and the maturity window the bill
// must fall in; a redemption names the gap it covers and the maturity it
// sells.
type TradeProposalCashSweep struct {
	PriorityRank int    `json:"priority_rank,omitempty"`
	Mode         string `json:"mode"`
	Side         string `json:"side"`
	Currency     string `json:"currency"`
	Instrument   string `json:"instrument"`
	// QuantityUnit says what the proposal quantity counts: the bill's order
	// unit on an invest row (BondQuantityUnit*), the held position's unit on
	// a redemption (CashSweepQuantityPosition).
	QuantityUnit string `json:"quantity_unit"`
	// FaceValue is an invest order's face value (quantity × the unit's
	// face); EstimatedCost is that face at the bill's quoted price.
	FaceValue     float64 `json:"face_value,omitempty"`
	EstimatedCost float64 `json:"estimated_cost,omitempty"`
	// OrderAmount is the cash the order puts to work (invest) or the gap it
	// covers (redeem), before rounding to whole units.
	OrderAmount          float64 `json:"order_amount"`
	Cash                 float64 `json:"cash"`
	Committed            float64 `json:"committed"`
	KeepCash             float64 `json:"keep_cash"`
	Free                 float64 `json:"free"`
	MinTranche           float64 `json:"min_tranche"`
	MinOrderNotionalBase float64 `json:"min_order_notional_base,omitempty"`
	MinNetGainBase       float64 `json:"min_net_gain_base,omitempty"`
	// CashInterest is the broker's credit rate on this currency's cash (the
	// account read's CashInterestRates.Credit): what an invest row's benefit
	// estimate forgoes. Unavailable carries the reason and the estimate reads
	// unavailable; it is never an entered or assumed number.
	CashInterest *CashInterestSide `json:"cash_interest,omitempty"`
	// RedemptionTarget is the liquidity shortfall. A capped sale may restore part,
	// while still meeting the gross whole-order minimum; fees reduce net proceeds.
	RedemptionTarget float64 `json:"redemption_target,omitempty"`
	// SettlementDays and SettlementExchange are the route in force: the
	// policy's override, or Canary's maintained default when SettlementSource
	// is default. SettlementValidThrough is the policy's optional end date.
	SettlementDays         *int   `json:"settlement_days,omitempty"`
	SettlementExchange     string `json:"settlement_exchange,omitempty"`
	SettlementValidThrough string `json:"settlement_valid_through,omitempty"`
	SettlementSource       string `json:"settlement_source,omitempty"`
	// Invest: the rung the tranche goes to, its target, and the window
	// [MinMaturityDays, MaxMaturityDays] the bill must mature in.
	Rung            int `json:"rung,omitempty"`
	TargetDays      int `json:"target_days,omitempty"`
	MinMaturityDays int `json:"min_maturity_days,omitempty"`
	MaxMaturityDays int `json:"max_maturity_days,omitempty"`
	// HeldToCap marks an order the cap held below what the band asked for;
	// MaxOrderNotionalBase is the cap in force (Sizing.MaxOrderBase) and
	// ExchangeRate the ledger rate it is converted at.
	HeldToCap            bool    `json:"held_to_cap,omitempty"`
	MaxOrderNotionalBase float64 `json:"max_order_notional_base,omitempty"`
	ExchangeRate         float64 `json:"exchange_rate,omitempty"`
	// ReserveHeld is the part of the reserve this currency keeps (see the
	// currency status); Sizing is the generation's reserve and order bounds.
	ReserveHeld float64          `json:"reserve_held,omitempty"`
	Sizing      *CashSweepSizing `json:"sizing,omitempty"`
	// Redeem: the maturity sold (YYYY-MM-DD; empty for the ETF).
	MaturityDate       string    `json:"maturity_date,omitempty"`
	MaturitySource     string    `json:"maturity_source,omitempty"`
	MaturitySourceAsOf time.Time `json:"maturity_source_as_of,omitzero"`
	CUSIP              string    `json:"cusip,omitempty"`
	ISIN               string    `json:"isin,omitempty"`
	ResolutionSource   string    `json:"resolution_source,omitempty"`
	// Bill is the resolved bill an invest row names.
	Bill *TradeProposalCashSweepBill `json:"bill,omitempty"`
	// Session is when the row's order can fill: the bill's session on an
	// invest row, the held bill's on a redemption; nil for the ETF, which
	// follows its exchange calendar.
	Session *BondSession `json:"session,omitempty"`
}

// CloneCashSweepStatus deep-copies a sweep status; nil stays nil.
func CloneCashSweepStatus(in *TradeProposalCashSweepStatus) *TradeProposalCashSweepStatus {
	if in == nil {
		return nil
	}
	out := *in
	out.OperationalFunding = risk.CloneCashSweepOperationalObservation(in.OperationalFunding)
	out.CalibrationStudies = risk.CloneCashSweepCalibrationStudies(in.CalibrationStudies)
	out.ReserveCushionEUR = cloneCashSweepFloat(in.ReserveCushionEUR)
	out.DecisionTrace = CloneCashSweepDecisionTrace(in.DecisionTrace)
	out.MaxOrderNotionalBase = cloneCashSweepFloat(in.MaxOrderNotionalBase)
	out.NeedsYourNumber = slices.Clone(in.NeedsYourNumber)
	out.Sizing = CloneCashSweepSizing(in.Sizing)
	out.Borrowing = CloneCashSweepBorrowing(in.Borrowing)
	out.Currencies = slices.Clone(in.Currencies)
	for i := range out.Currencies {
		c := &out.Currencies[i]
		c.BufferAllocation = cloneCashSweepFloat(c.BufferAllocation)
		c.FundingNeed = cloneCashSweepFloat(c.FundingNeed)
		c.EffectiveReserve = cloneCashSweepFloat(c.EffectiveReserve)
		c.ReserveHeld = cloneCashSweepFloat(c.ReserveHeld)
		c.Instruments = slices.Clone(c.Instruments)
		c.NeedsYourNumber = slices.Clone(c.NeedsYourNumber)
		c.ExchangeRate = cloneCashSweepFloat(c.ExchangeRate)
		c.TradeDateCash = cloneCashSweepFloat(c.TradeDateCash)
		c.SettledCash = cloneCashSweepFloat(c.SettledCash)
		c.SettlementProjection = CloneCashSweepSettlementProjection(c.SettlementProjection)
		c.Cash = cloneCashSweepFloat(c.Cash)
		c.Committed = cloneCashSweepFloat(c.Committed)
		c.PendingRedemptions = cloneCashSweepFloat(c.PendingRedemptions)
		c.Free = cloneCashSweepFloat(c.Free)
		c.CashEquivalents = cloneCashSweepFloat(c.CashEquivalents)
		c.CashLike = cloneCashSweepFloat(c.CashLike)
		c.Rungs = slices.Clone(c.Rungs)
		c.Bill = CloneCashSweepBill(c.Bill)
		c.Evidence = slices.Clone(c.Evidence)
		c.Blockers = slices.Clone(c.Blockers)
	}
	return &out
}

// Where a sweep row's settlement route came from.
const (
	CashSweepSettlementSourcePolicy  = "policy"
	CashSweepSettlementSourceDefault = "default"
)

// CloneProposalCashSweep copies a row's sweep block; nil stays nil.
func CloneProposalCashSweep(in *TradeProposalCashSweep) *TradeProposalCashSweep {
	if in == nil {
		return nil
	}
	out := *in
	out.Bill = CloneCashSweepBill(in.Bill)
	out.CashInterest = CloneCashInterestSide(in.CashInterest)
	if in.SettlementDays != nil {
		out.SettlementDays = new(*in.SettlementDays)
	}
	out.Session = CloneBondSession(in.Session)
	out.Sizing = CloneCashSweepSizing(in.Sizing)
	return &out
}

func cloneCashSweepFloat(in *float64) *float64 {
	if in == nil {
		return nil
	}
	return new(*in)
}

// BriefCashRow is the Ready movement's cash-like row: cash and classified cash
// equivalents per currency, present while the cash sweep is enabled. Nil
// figures are unavailable, never zero.
type BriefCashRow struct {
	BriefRowState
	Currencies []BriefCashCurrency `json:"currencies"`
}

// BriefCashCurrency is one currency's cash-like figures in its own unit.
// CashLike is the sum, nil when either part is unavailable.
type BriefCashCurrency struct {
	Currency        string   `json:"currency"`
	Cash            *float64 `json:"cash,omitempty"`
	CashEquivalents *float64 `json:"cash_equivalents,omitempty"`
	CashLike        *float64 `json:"cash_like,omitempty"`
}

// BriefReadyRowCash is the Ready row key of the cash-like row.
const BriefReadyRowCash = "cash"

// CloneBriefCashRow deep-copies the brief's cash row; nil stays nil.
func CloneBriefCashRow(in *BriefCashRow) *BriefCashRow {
	if in == nil {
		return nil
	}
	out := *in
	out.Currencies = slices.Clone(in.Currencies)
	for i := range out.Currencies {
		c := &out.Currencies[i]
		c.Cash = cloneCashSweepFloat(c.Cash)
		c.CashEquivalents = cloneCashSweepFloat(c.CashEquivalents)
		c.CashLike = cloneCashSweepFloat(c.CashLike)
	}
	return &out
}
