// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// Quote is [canaryrpc.Quote].
type Quote = canaryrpc.Quote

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

// IsStock reports whether the row is a stock or ETF. A row without a security
// type is a stock from before rows carried one; an explicit future, index or
// option row never makes stock-borrow evidence relevant to a decision.
func (p PositionView) IsStock() bool {
	secType := strings.ToUpper(strings.TrimSpace(p.SecType))
	return secType == "" || secType == SecTypeStock || secType == "STK" || secType == "ETF"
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
	// (internal-docs/design/bond-orders.md, phase 1); nil when none is held.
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
// Authority.Fields says which amounts the broker sent. In JSON an amount it did
// not send is null ([AccountResult.MarshalJSON]); in Go its float64 is zero, so
// read Authority.Fields before a zero is taken for an amount.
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
