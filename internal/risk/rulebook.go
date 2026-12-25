// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package risk

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// RuleStatusPass and the related constants are rule-row outcomes. Missing,
// pending, or partial inputs cannot produce a false pass.
const (
	RuleStatusPass         = "pass"
	RuleStatusInfo         = "info"
	RuleStatusWatch        = "watch"
	RuleStatusAct          = "act"
	RuleStatusUnknown      = "unknown"
	RuleStatusNotEvaluated = "not_evaluated"
)

// RuleModeOff, RuleModeTrack, and RuleModeAlert separate calculation from
// notification policy. Track rows stay visible in the Rulebook but cannot
// create alert episodes; off rows are not evaluated.
const (
	RuleModeOff   = "off"
	RuleModeTrack = "track"
	RuleModeAlert = "alert"
)

// These are the closed, policy-owned reasons that can make one canonical
// Rulebook row not applicable. Alert recovery accepts no free-form or future
// reason without an explicit policy change.
const (
	EarningsReasonTerminalNonReporting = "terminal_non_reporting"
	EarningsReasonBrokerNonIssuer      = "broker_nonissuer"
	EarningsReasonNonIssuerSecurity    = "nonissuer_security"
	EarningsReasonNotApplicable        = "earnings_not_applicable"
	RuleReasonOffSession               = "off_session"
	RuleReasonNoLongBook               = "no_long_book"
	RuleReasonPnLUnavailable           = "pnl_unavailable"
	RuleReasonRuleOff                  = "rule_off"
	// RuleReasonUnhedged marks rule 12 on a gross-long book with no
	// protection-classified position: coverage is 0%, below the band, a
	// watch (amendment 17). It replaced not_evaluated/no_index_protection.
	RuleReasonUnhedged = "unhedged"
	// RuleReasonNoLongOptions marks rule 3 on a book without a long option
	// leg: there is no premium to budget, which is not a pass.
	RuleReasonNoLongOptions = "no_long_options"
	// RuleReasonNoClusters marks rule 17 with no cluster declared in the
	// policy: nothing was asked, which is not a pass.
	RuleReasonNoClusters = "no_clusters"
	// RuleReasonRiskCapitalUnavailable marks rule 18 without the
	// constitution's effective risk capital; the evidence names the number.
	RuleReasonRiskCapitalUnavailable = "risk_capital_unavailable"
	// RuleReasonExcessLiquidityUnavailable marks rule 19 without the
	// broker's excess liquidity: headroom is unknown, never a pass.
	RuleReasonExcessLiquidityUnavailable = "excess_liquidity_unavailable"
)

// IndexPutRoleProtection and the related values describe the economic role
// assigned to a hedge-capable long index put for this evaluation.
const (
	IndexPutRoleProtection   = "protection"
	IndexPutRoleDirectional  = "directional"
	IndexPutRoleUnclassified = "unclassified"
)

// RuleSingleNameExposure and the related constants identify rules in stable
// display order.
const (
	RuleSingleNameExposure = "single_name_exposure"
	RuleOptionLinePremium  = "option_line_premium"
	RuleCashSellOnly       = "cash_sell_only"
	RuleExtrinsicBudget    = "extrinsic_budget"
	RuleExpiryRunway       = "expiry_runway"
	RuleCatalystCoverage   = "catalyst_coverage"
	RuleOverwriteEarnings  = "overwrite_earnings"
	RuleEarningsSizeFreeze = "earnings_size_freeze"
	RuleRedOnGreen         = "red_on_green"
	RuleWinnerTrim         = "winner_trim"
	RuleGreenDayAction     = "green_day_action"
	RuleHedgeIntegrity     = "hedge_integrity"
	RuleExitDiscipline     = "exit_discipline"
	RuleFXExposure         = "fx_exposure"
	RuleNetExposure        = "net_exposure"
	// RuleDeltaSwing, RuleClusterStress and RuleLossBudget are the three
	// concentration watches beside rule 1 (amendment 15). They watch and
	// never act, so they never enter act counts or drive a trim.
	RuleDeltaSwing    = "delta_swing"
	RuleClusterStress = "cluster_stress"
	RuleLossBudget    = "loss_budget"
	// RuleMarginHeadroom is rule 19 (amendment 18): the broker's excess
	// liquidity as a share of NLV, watched and acted on as it falls. It never
	// trims and drives no proposal bucket.
	RuleMarginHeadroom = "margin_headroom"
	// RuleEarningsPremiumFreeze is rule 20 (amendment 21): long option
	// premium at risk on a held name inside the earnings window. Rule 8
	// freezes only an issuer already at rule 1's watch level, so with a
	// perfect date it read pass while premium on a held name was added
	// two and three sessions before an earnings print. Any premium at
	// risk within earnings_freeze_sessions of the date acts.
	RuleEarningsPremiumFreeze = "earnings_premium_freeze"
)

// RuleIDs lists every Rulebook rule in rulebook order.
func RuleIDs() []string {
	return []string{
		RuleSingleNameExposure, RuleOptionLinePremium, RuleCashSellOnly, RuleExtrinsicBudget,
		RuleExpiryRunway, RuleCatalystCoverage, RuleOverwriteEarnings, RuleEarningsSizeFreeze,
		RuleRedOnGreen, RuleWinnerTrim, RuleGreenDayAction, RuleHedgeIntegrity,
		RuleExitDiscipline, RuleFXExposure, RuleNetExposure,
		RuleDeltaSwing, RuleClusterStress, RuleLossBudget,
		RuleMarginHeadroom, RuleEarningsPremiumFreeze,
	}
}

// WatchOnlyRule reports whether a rule can only watch: its status is never
// act, so it stays out of act counts and never drives a trim or proposal.
func WatchOnlyRule(id string) bool {
	switch id {
	case RuleDeltaSwing, RuleClusterStress, RuleLossBudget:
		return true
	default:
		return false
	}
}

// UnderlyingSourceGreeksTick and UnderlyingSourceStockLegMark identify how a
// LegInput obtained its underlying price. The empty value has greeks-tick
// semantics for compatibility.
const (
	UnderlyingSourceGreeksTick   = "greeks_tick"
	UnderlyingSourceStockLegMark = "stock_leg_mark"
)

// MarketValueBaseSourceSubstituted marks a leg whose MarketValueBase is the
// raw contract-currency figure rather than a converted one, because no FX rate
// was available. The number is only meaningful when the leg's currency IS the
// base currency; otherwise it is wrong by the exchange rate, in whichever
// direction the pair happens to run. Every threshold that reads MarketValueBase
// must therefore treat such a leg as unmeasured rather than compare it, because
// an understating pair silences the comparison instead of failing it. The empty
// value means the figure was converted and may be compared.
const MarketValueBaseSourceSubstituted = "substituted_unconverted"

// RuleOffender is one name or leg contributing to a breach, worst first.
type RuleOffender struct {
	Symbol     string  `json:"symbol"`
	Leg        string  `json:"leg,omitempty"`
	Observed   float64 `json:"observed"`
	ImpactBase float64 `json:"impact_base,omitempty"`
	Note       string  `json:"note,omitempty"`
	// Status is this offender's own band on a rule with watch and act levels
	// (rules 1, 2 and 13): act or watch, measured against the offender's own
	// limits (an illiquid issuer's bands, a protection line's tier), so a
	// second offender between the levels reads watch while the row reads act.
	// Offenders of the watch-only rules 16-18 read watch, and an offender
	// that could not be measured reads unknown. Absent on other rules.
	Status string `json:"status,omitempty"`
	// Issuer carries the netted worst-case loss behind a rule 1 offender and
	// the issuer rows of its watches: the lines and legs, which long options
	// were credited as protection, and which legs are unbounded.
	Issuer *IssuerExposure `json:"issuer,omitempty"`
}

// RuleRow is one rule's verdict.
type RuleRow struct {
	ID       string   `json:"id"`
	Number   int      `json:"number"`
	Title    string   `json:"title"`
	Mode     string   `json:"mode"`
	Status   string   `json:"status"`
	Observed *float64 `json:"observed,omitempty"`
	// Threshold is the one limit this verdict is measured against, and the
	// number its Evidence quotes. EvaluateRulebook sets it for every two-band
	// row from the status: act reports ActThreshold, every other status
	// WatchThreshold. A single-limit rule reports its one limit here.
	Threshold *float64 `json:"threshold,omitempty"`
	// WatchThreshold and ActThreshold are the two bands of a two-band rule,
	// from the policy set that produced the verdict (the regime set for rules
	// 4 and 12, the protection tier when it drives rule 2). Both are absent
	// on single-limit rules and on rows that never reached a comparison.
	// Rule 5 counts down (days to expiry); rule 12 is a range, so its watch
	// band is the edge the observed ratio is measured against — the top when
	// above the range, the bottom otherwise.
	WatchThreshold *float64       `json:"watch_threshold,omitempty"`
	ActThreshold   *float64       `json:"act_threshold,omitempty"`
	Unit           string         `json:"unit,omitempty"`
	Evidence       string         `json:"evidence"`
	Reason         string         `json:"reason,omitempty"`
	Offenders      []RuleOffender `json:"offenders,omitempty"`
	Exempt         []RuleOffender `json:"exempt,omitempty"`
	ImpactBase     float64        `json:"impact_base,omitempty"`
	Notes          []string       `json:"notes,omitempty"`
	// ObservedIsLowerBound marks Observed as a provable minimum computed
	// from partial inputs ("≥ X%"), not an exact measurement. Only breaches
	// may carry it — a lower bound can indict, never acquit.
	ObservedIsLowerBound bool `json:"observed_is_lower_bound,omitempty"`
	// RegimeSet names the regime threshold set (RegimeBucket*) whose bands
	// produced the verdict of a regime-conditional rule (3, 4, 12, 15): the
	// latched stage's set, calm when no stage was ever observed, and the
	// worse of the carried and calm sets for a carried stage. Absent on rows
	// that stopped before a comparison and on every other rule.
	RegimeSet string `json:"regime_set,omitempty"`
	// SellOnly marks a row that holds the buys working against it: rule 3
	// (option buys) or rule 15 (orders adding to the side it flags) at watch
	// or act (amendment 17, narrowed by amendment 20). Advisory; it never
	// changes submit eligibility.
	SellOnly bool `json:"sell_only,omitempty"`
	// RemainingRoom is the distance in Unit remaining before the active or next
	// threshold (> 0 before breach, 0 at threshold, < 0 past threshold). Nil
	// when the row is off, unknown, not evaluated, a two-sided range, or a
	// partial lower-bound observation (fail-closed: a lower bound never claims
	// remaining headroom).
	RemainingRoom *float64 `json:"remaining_room,omitempty"`
	// ConsumedPct is the percentage (0..100+) of the active upper cap consumed.
	// Present only on upper-bound budget/concentration rules with exact inputs.
	ConsumedPct *float64 `json:"consumed_pct,omitempty"`
}

// RuleSellOnly is the result-level hold fact (amendment 17): active while rule
// 3 (premium budget) or rule 15 (net exposure) is at watch or act, naming
// those rules in rulebook order. Since amendment 20 neither holds every buy:
// rule 3 holds buys that add option premium, rule 15 opening or adding orders
// that push the side it flags; closes and reductions are never held. Advisory
// by construction: order previews warn the orders that work against it, and
// nothing about submit eligibility changes. The field keeps its name for its
// readers.
type RuleSellOnly struct {
	Active bool     `json:"active"`
	Rules  []string `json:"rules,omitempty"`
}

// sellOnlyRule reports whether a rule's watch or act puts the Rulebook in
// sell-only.
func sellOnlyRule(id string) bool {
	return id == RuleCashSellOnly || id == RuleNetExposure
}

// SellOnlyFromRows derives the sell-only fact from evaluated rows. A rule
// the policy turned off is not_evaluated and never contributes.
func SellOnlyFromRows(rows []RuleRow) RuleSellOnly {
	var out RuleSellOnly
	for _, r := range rows {
		if sellOnlyRule(r.ID) && (r.Status == RuleStatusWatch || r.Status == RuleStatusAct) {
			out.Active = true
			out.Rules = append(out.Rules, r.ID)
		}
	}
	return out
}

// EarningsInput is the per-name earnings context mapped by the daemon.
type EarningsInput struct {
	Known bool
	// NotApplicable marks fresh exact broker identity proving that this held
	// contract is a nonissuer security. It is independent from reviewed
	// terminal/non-reporting issuer evidence.
	NotApplicable bool
	// NonIssuerSecurity marks a holding whose security type has no issuer
	// earnings at all — an index, future, fund, or cash instrument. It rests on
	// the position's own security type rather than an exact broker proof, so it
	// is a weaker authority than NotApplicable and stays a separate field: a
	// reader must never mistake a typed classification for a proven contract.
	NonIssuerSecurity bool
	// TerminalNonReporting marks reviewed exact-contract evidence that no
	// future issuer earnings event applies. It is neither a known date nor an
	// unknown: rules 6-8 disclose an exemption for the relevant name.
	TerminalNonReporting bool
	Date                 time.Time // ET calendar date (midnight ET)
	TimeOfDay            string    // "amc" | "bmo" | "" (unspecified)
	Estimated            bool
	Stale                bool
	// ReportedOn is the last published date that has passed when no next
	// date is published (Reason reported): the print is a kept fact, so the
	// rules name it instead of reading the gap as "not published". Known is
	// false: a past print never stands in for the next date.
	ReportedOn time.Time
	// SessionsUntil is the number of US equity sessions from today (ET) to
	// the earnings date inclusive, computed by the daemon via marketcal.
	// nil when unknown.
	SessionsUntil *int
	// Source is the daemon's closed provenance vocabulary. verified_terminal
	// means exact-contract authority was present; TerminalNonReporting is true
	// only when that authority is current, identity-matched, and conflict-free.
	Source string
	// Reason is a stable typed explanation for unknown/stale evidence. It is
	// disclosure only and never turns absence into a pass.
	Reason string
	// Expected is the window the next report is expected in when there is no
	// usable date. Known stays false beside it: an estimate may put an earnings
	// rule at watch, never at pass or act, and credits no hedge.
	Expected *ExpectedEarnings
}

// ExpectedEarnings is a window for a name's next report, estimated from its
// past ones.
type ExpectedEarnings struct {
	Around, From, To time.Time // ET calendar dates
	// SessionsUntilOpen counts the US equity sessions from today to From as
	// EarningsInput.SessionsUntil counts to a date; zero once the window is
	// open and nil when they cannot be counted.
	SessionsUntilOpen *int
	// Overdue is true when the filings read go past To without the report.
	Overdue bool
	// Irregular is true when the company's past reports do not keep to a
	// regular date.
	Irregular bool
}

// words describes the window in a phrase that stays the same from day to day
// while the window does.
func (x ExpectedEarnings) words() string {
	out := fmt.Sprintf("expected around %s, between %s and %s, from past reports; not announced",
		x.Around.Format("Jan 2"), x.From.Format("Jan 2"), x.To.Format("Jan 2"))
	if x.Overdue {
		out = fmt.Sprintf("expected by %s, no report on file yet", x.To.Format("Jan 2"))
	}
	if x.Irregular {
		out += "; its report dates vary"
	}
	return out
}

// near reports whether the window is open or opens within the given sessions.
func (x *ExpectedEarnings) near(sessions int) bool {
	return x != nil && x.SessionsUntilOpen != nil && *x.SessionsUntilOpen <= sessions
}

// LegInput is one option leg of a name.
type LegInput struct {
	Desc       string // "SYNTH 20260717 C 130"
	Right      string // C | P
	Strike     float64
	Expiry     time.Time // ET calendar date
	DTE        int
	Quantity   float64 // signed contracts
	Multiplier float64
	// TradingClass is the listed option class ("SPX", "SPXW"); two classes
	// of one symbol may expire on one date and settle on different prices.
	TradingClass string
	Mark         float64
	Underlying   *float64
	Delta        *float64
	// MarketValueBase is the signed base-currency mark value of the leg.
	MarketValueBase float64
	// MarketValueBaseSource discloses whether MarketValueBase was converted or
	// substituted: empty for a converted figure,
	// MarketValueBaseSourceSubstituted when no FX rate existed and the raw
	// contract-currency value stands in. Follows UnderlyingSource's shape.
	MarketValueBaseSource string
	// ExtrinsicBase is the base-currency extrinsic value for long legs;
	// nil when uncomputable (missing underlying or mark) — never zero it.
	ExtrinsicBase *float64
	// CostBasisBase is the base-currency premium paid for the leg (avg cost
	// is multiplier-inclusive on options — do not re-multiply); nil when the
	// gateway didn't deliver it.
	CostBasisBase *float64
	// FXToBase converts the leg's quote currency into base; nil when the FX
	// path is unknown (rule 1's lower bound then treats the leg as
	// unbounded).
	FXToBase *float64
	// UnderlyingSource discloses where Underlying came from: empty or
	// UnderlyingSourceGreeksTick for the per-leg model tick,
	// UnderlyingSourceStockLegMark for the same-name stock-leg join. Derived
	// spots support OTM-ness and extrinsic; they never classify hedge legs.
	UnderlyingSource string
	// HedgeListed marks the underlying as being on the policy hedge list.
	HedgeListed bool
	// IndexPutRole distinguishes portfolio protection from directional short
	// exposure. Product shape alone is not an economic intent.
	IndexPutRole string
	// Gamma is the broker's per-share gamma for the leg; nil when unavailable.
	// Rule 16 uses it only to say how much a 10% move bends the delta swing.
	Gamma *float64
}

// NameInput is the per-underlying aggregation the daemon maps from
// PositionGroup/UnderlyingExposure. ExposureBase must be the same value the
// canary's concentration check reads.
type NameInput struct {
	Symbol string
	// StockConID and StockSecType preserve the held underlying stock's broker
	// identity for exact-contract classifications. Zero means no stock leg or
	// no broker identity; symbol alone never activates such a classification.
	StockConID   int
	StockSecType string
	// UnderlyingSecType is the canonical security type of the held non-option
	// row for this name ("STOCK", "INDEX", "FUTURE", "FUND", ...). Unlike
	// StockSecType it is not narrowed to equities, because its job is to
	// recognize the types that have no issuer earnings. Empty for option-only
	// groups, which carry no such row and therefore no typed classification.
	UnderlyingSecType string
	// USListed is true for a holding quoted in USD on a US venue. A source keyed
	// by US ticker may be read only then: the same letters name another company
	// on another exchange.
	USListed bool
	// ExposureBase = stock + Σ delta×contracts×multiplier×spot, base ccy.
	ExposureBase float64
	// ExposureBaseComplete reports whether ExposureBase covers every leg the
	// aggregator saw (false when any priced leg was excluded: delta without
	// spot, markless stock, missing FX). Rule 1's lower bound refuses to
	// build on a partial sum — "proven ≥" must never overstate.
	ExposureBaseComplete bool
	// GreeksGapNotionalBase is |notional| of option legs missing delta —
	// exposure understatement risk.
	GreeksGapNotionalBase float64
	MarketValueBase       float64
	HasStockLeg           bool
	// StockQuantity is the stock leg's signed share count; zero without one.
	StockQuantity float64
	// StockMark is the stock leg's current mark in its quote currency; zero
	// when the account has no usable mark for it.
	StockMark float64
	// StockFXToBase converts the stock leg's quote currency into base; nil
	// when no rate exists, which leaves the leg unmeasured, never valued at 1.
	StockFXToBase *float64
	// AvgDailyVolume is the stock's 20-day average daily share volume; nil
	// when unavailable. Rule 1 uses it for days to exit only.
	AvgDailyVolume *float64
	// StockDayChangePct is the stock leg's quote-enriched day change; nil
	// for option-only names or when enrichment failed.
	StockDayChangePct *float64
	Legs              []LegInput
}

// SourceState is the mapped health of one input source.
type SourceState struct {
	Healthy bool
	Reason  string // positions_pending, account_unavailable, …
}

// RuleInputs is the full mapped snapshot for one evaluation.
type RuleInputs struct {
	AsOf         time.Time
	BaseCurrency string

	Positions SourceState
	Account   SourceState

	NLVBase  *float64
	CashBase *float64
	// AvailableFundsBase is broker-reported liquidity available without
	// closing a position. Rule 3 quotes it as context.
	AvailableFundsBase *float64
	DailyPnLBase       *float64
	// ExcessLiquidityBase is the broker's excess liquidity (equity with loan
	// value above maintenance margin), rule 19's measure; nil when the
	// account summary did not carry it, which reads unknown, never pass.
	// LookAheadExcessLiquidityBase is the broker's look-ahead excess
	// liquidity, after the next margin cycle; when reported and lower, rule
	// 19 judges it instead (amendment 19 R3). nil when not reported, which
	// leaves the current figure alone.
	// InitialMarginBase and MaintenanceMarginBase are the broker's margin
	// requirements, context on rule 19's evidence; nil when not reported.
	ExcessLiquidityBase          *float64
	LookAheadExcessLiquidityBase *float64
	InitialMarginBase            *float64
	MaintenanceMarginBase        *float64

	Names []NameInput

	// SessionOpen: US equity regular session per marketcal.
	SessionOpen bool
	// SPYDayChangePct is the market tape for rule 9; nil when unavailable.
	SPYDayChangePct *float64

	Earnings map[string]EarningsInput

	// RegimeStage is the bucketed regime lifecycle stage (RegimeBucket*);
	// empty when no stage has ever been observed. RegimeStageCarried marks a
	// stage older than the policy max age or restored from the persisted
	// store — carried stages evaluate worse-of(carried set, calm set).
	RegimeStage        string
	RegimeStageAsOf    time.Time
	RegimeStageCarried bool

	// NonBaseNLVBase is the base-currency net liquidation held in non-base
	// currencies (rule 14). nil = unavailable (absent currency report,
	// missing FX) — never zero it: an empty currency report on a book with
	// non-base legs is a data gap, not a base-only book.
	NonBaseNLVBase *float64
	// NonBaseCurrencies names the currencies behind NonBaseNLVBase.
	NonBaseCurrencies []string

	// RiskCapital is the constitution's effective risk capital for rule 18;
	// nil means the daemon supplied none, which reads unknown, never pass.
	RiskCapital *RiskCapitalInput

	// CashLike is cash and cash equivalents per currency for rule 14's
	// evidence, served while the cash sweep is enabled. It never changes the
	// rule's figure.
	CashLike []CurrencyCashLike
}

// RiskCapitalInput is the constitution's effective risk capital in base
// currency: min(declared risk capital, equity − protected floor).
type RiskCapitalInput struct {
	// EffectiveBase is nil when a number is missing; Missing then names it
	// ("capital.declared_risk_capital in risk-policy.toml", "a current equity
	// observation", …) so the row can say exactly what it needs.
	EffectiveBase *float64
	Missing       string
}

// Evaluation is the pure result: rows in rulebook order plus the
// hardest-first ranking (indexes into Rows) and the sell-only fact.
type Evaluation struct {
	Rows     []RuleRow
	Ranked   []int
	SellOnly RuleSellOnly
}

type ruleContext struct {
	in     RuleInputs
	pol    RulebookPolicy
	nlv    float64
	hasNLV bool
	// overHedged suppresses rule 5's hedge exemption (a "hedge" bigger than
	// the band protects nothing extra; it may be a directional bet).
	overHedged bool
	// issuerBooks memoizes the per-issuer netting that rules 1, 8, 16, 17
	// and 18 share, so every one of them reads the same measurement.
	issuerBooks []issuerEval
	issuersDone bool
}

// EvaluateRulebook computes all 20 rules. It never returns fewer than 20
// rows; degraded inputs degrade statuses, not row presence, and a rule
// turned off in the policy keeps its row, marked not evaluated.
func EvaluateRulebook(in RuleInputs, pol RulebookPolicy) Evaluation {
	ctx := newRuleContext(in, pol)
	pol = ctx.pol

	// Rule 12 runs first: its over-hedged verdict feeds rule 5's exemption
	// suppression. Rule 11 runs last: it reads the other rows' statuses
	// (including rules 13 and 14, already present in the slice).
	r12 := ctx.hedgeIntegrity()
	rows := []RuleRow{
		ctx.singleNameExposure(),
		ctx.optionLinePremium(),
		ctx.premiumBudget(),
		ctx.extrinsicBudget(),
		ctx.expiryRunway(),
		ctx.catalystCoverage(),
		ctx.overwriteEarnings(),
		ctx.earningsSizeFreeze(),
		ctx.redOnGreen(),
		ctx.winnerTrim(),
		{}, // rule 11 placeholder
		r12,
		ctx.exitDiscipline(),
		ctx.withCashLikeEvidence(ctx.fxExposure()),
		ctx.netExposure(),
		ctx.deltaSwing(),
		ctx.clusterStress(),
		ctx.lossBudget(),
		ctx.marginHeadroom(),
		ctx.earningsPremiumFreeze(),
	}
	rows[10] = ctx.greenDayAction(rows)
	for i := range rows {
		rows[i].Threshold = reportedThreshold(rows[i])
		rows[i].Mode = pol.ModeFor(rows[i].ID)
		if rows[i].Mode == RuleModeOff {
			// An off rule was never compared: a limit beside "turned off"
			// would read as a check that ran, so every measurement goes.
			rows[i].Status = RuleStatusNotEvaluated
			rows[i].Reason = RuleReasonRuleOff
			rows[i].Observed = nil
			rows[i].Threshold = nil
			rows[i].WatchThreshold = nil
			rows[i].ActThreshold = nil
			rows[i].Offenders = nil
			rows[i].Exempt = nil
			rows[i].ImpactBase = 0
			rows[i].Evidence = "Turned off in the Rulebook policy."
			rows[i].Notes = nil
			rows[i].RegimeSet = ""
			rows[i].RemainingRoom = nil
			rows[i].ConsumedPct = nil
			continue
		}
		rows[i].RemainingRoom, rows[i].ConsumedPct = ruleHeadroom(rows[i])
	}
	sellOnly := SellOnlyFromRows(rows)
	for i := range rows {
		rows[i].SellOnly = slices.Contains(sellOnly.Rules, rows[i].ID)
	}
	return Evaluation{Rows: rows, Ranked: rankRows(rows), SellOnly: sellOnly}
}

// reportedThreshold is the one place a row's Threshold is chosen. A two-band
// row reports the band its status sits in: act reports the act band, and every
// other status (watch, pass, unknown) reports the watch band, the next limit a
// passing reading would meet. A single-limit row keeps its one limit.
func reportedThreshold(r RuleRow) *float64 {
	switch {
	case r.Status == RuleStatusAct && r.ActThreshold != nil:
		return new(*r.ActThreshold)
	case r.WatchThreshold != nil:
		return new(*r.WatchThreshold)
	default:
		return r.Threshold
	}
}

// ruleHeadroom computes fail-closed pre-cliff headroom for an evaluated rule.
// Partial lower-bound readings, unknown/unassessed rows, and two-sided range
// Rule 12 return (nil, nil) so missing data never fabricates remaining room.
func ruleHeadroom(r RuleRow) (remaining *float64, consumedPct *float64) {
	if r.Mode == RuleModeOff || r.Status == RuleStatusUnknown || r.Status == RuleStatusNotEvaluated ||
		r.Observed == nil || r.Threshold == nil || r.ObservedIsLowerBound || r.ID == RuleHedgeIntegrity {
		return nil, nil
	}
	obs := *r.Observed
	if math.IsNaN(obs) || math.IsInf(obs, 0) {
		return nil, nil
	}
	switch r.ID {
	case RuleExpiryRunway, RuleEarningsSizeFreeze, RuleMarginHeadroom, RuleEarningsPremiumFreeze, RuleRedOnGreen:
		target := *r.Threshold
		if r.Status == RuleStatusWatch && r.ActThreshold != nil {
			target = *r.ActThreshold
		}
		rem := round1(obs - target)
		return &rem, nil
	default:
		target := *r.Threshold
		if r.Status == RuleStatusWatch && r.ActThreshold != nil {
			target = *r.ActThreshold
		}
		rem := round1(target - obs)
		var consumed *float64
		if target > 0 && obs >= 0 {
			c := round1((obs / target) * 100)
			consumed = &c
		}
		return &rem, consumed
	}
}

// setBands records a two-band rule's watch and act limits. Rules never set
// Threshold themselves once they have bands; reportedThreshold derives it.
func (r *RuleRow) setBands(watch, act float64) {
	r.WatchThreshold, r.ActThreshold = new(watch), new(act)
}

// bandStatus is the one comparison of every two-band rule whose reading grows
// worse as it rises: a reading at or above a band's limit is in that band
// (at or above for both watch and act).
func bandStatus(observed, watch, act float64) string {
	switch {
	case observed >= act:
		return RuleStatusAct
	case observed >= watch:
		return RuleStatusWatch
	default:
		return RuleStatusPass
	}
}

// countNoun writes a count with its noun in agreement: "1 long option
// position", "2 long option positions".
func countNoun(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// agree picks the verb form that agrees with a count.
func agree(n int, one, many string) string {
	if n == 1 {
		return one
	}
	return many
}

// limitText renders a policy limit exactly as configured: 7.5 stays 7.5 and
// 40 stays 40. Evidence quotes limits through it so the sentence and the
// row's Threshold always carry the same number.
func limitText(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// ClassifyIndexPutRoles shares the Rulebook's advisory classification with
// reduction planning. It uses the same observed book; fresh broker evidence
// remains a separate requirement before an order can be admitted.
func ClassifyIndexPutRoles(in RuleInputs, pol RulebookPolicy) RuleInputs {
	pol.Normalize()
	return classifyIndexPutRoles(in, pol)
}

// classifyIndexPutRoles reserves hedge treatment for positions that can
// plausibly protect the current long book. With no long book, or with short
// delta above the over-hedge multiple of the widest configured protection band, the position is
// ordinary directional short exposure. Borderline cases remain protection so
// rule 12 can report their sizing without guessing intent.
func classifyIndexPutRoles(in RuleInputs, pol RulebookPolicy) RuleInputs {
	in.Names = slices.Clone(in.Names)
	for i := range in.Names {
		in.Names[i].Legs = slices.Clone(in.Names[i].Legs)
	}
	grossLong := 0.0
	indexPutShort := make([]float64, len(in.Names))
	for ni, n := range in.Names {
		if n.ExposureBaseComplete && n.ExposureBase > 0 {
			grossLong += n.ExposureBase
		}
		shorts := indexPutShorts(n.Legs)
		for li, l := range n.Legs {
			if indexPutRoleEligible(l) {
				indexPutShort[ni] += shorts[li]
			}
		}
	}
	widestBand := math.Max(pol.RegimeCalm.HedgeBandMaxPct, math.Max(pol.RegimeEarlyWarning.HedgeBandMaxPct, pol.RegimeConfirmed.HedgeBandMaxPct))
	for ni := range in.Names {
		directional := grossLong <= 0 || pct(indexPutShort[ni], grossLong) > pol.OverhedgeMultiple*widestBand
		for li := range in.Names[ni].Legs {
			leg := &in.Names[ni].Legs[li]
			switch {
			case !indexPutRoleEligible(*leg):
				if leg.HedgeListed && isPut(leg.Right) && leg.Quantity > 0 {
					leg.IndexPutRole = IndexPutRoleUnclassified
				}
			case directional:
				leg.IndexPutRole = IndexPutRoleDirectional
			default:
				leg.IndexPutRole = IndexPutRoleProtection
			}
		}
	}
	return in
}

func indexPutRoleEligible(l LegInput) bool {
	return l.HedgeListed && isPut(l.Right) && l.Quantity > 0 && l.Delta != nil && l.Underlying != nil &&
		l.UnderlyingSource != UnderlyingSourceStockLegMark
}

// regimeEval runs a regime-conditional rule body (rules 3, 4, 12 and 15)
// under the applicable threshold set and records that set on the row. A
// never-seen stage uses the calm set; a carried (stale) stage evaluates both
// the carried set and the calm set and keeps the worse verdict, so stale
// regime data can hold or tighten a verdict, never relax it — in either band
// direction (a stale "confirmed" hedge band is wider than calm). The body
// receives the set's bucket name so evidence can name it.
func (c *ruleContext) regimeEval(eval func(set string, rt RegimeThresholds) RuleRow) RuleRow {
	stage := c.in.RegimeStage
	run := func(set string) RuleRow {
		row := eval(set, c.pol.SetForBucket(set))
		row.RegimeSet = set
		return row
	}
	switch {
	case stage == "":
		row := run(RegimeBucketCalm)
		row.Notes = append(row.Notes, "regime stage never observed — calm thresholds applied; a fresh regime read may tighten this verdict")
		return row
	case !c.in.RegimeStageCarried:
		row := run(regimeSetBucket(stage))
		note := fmt.Sprintf("thresholds: %s regime set (stage as of %s)", stage, c.in.RegimeStageAsOf.Format("Jan 2 15:04 MST"))
		if stage != RegimeBucketCalm && stage != RegimeBucketEarlyWarning && stage != RegimeBucketConfirmed {
			note = fmt.Sprintf("unrecognized regime stage %q — early-warning thresholds applied", stage)
		}
		row.Notes = append(row.Notes, note)
		return row
	default:
		carried := run(regimeSetBucket(stage))
		calm := run(RegimeBucketCalm)
		row := carried
		if statusWeight(calm.Status) > statusWeight(carried.Status) {
			row = calm
		}
		from := "carried from " + c.in.RegimeStageAsOf.Format("Jan 2 15:04 MST")
		if c.in.RegimeStageAsOf.IsZero() {
			from = "applied without a current regime read"
		}
		row.Notes = append(row.Notes, fmt.Sprintf("regime stage %s %s — worse of carried/calm thresholds applied", stage, from))
		return row
	}
}

// portfolioGate degrades a portfolio-dependent rule when positions or
// account inputs are unhealthy. Returns a non-nil row to emit instead.
func (c *ruleContext) portfolioGate(id string, num int, title string) *RuleRow {
	if !c.in.Positions.Healthy {
		return &RuleRow{ID: id, Number: num, Title: title, Status: RuleStatusUnknown,
			Reason:   nonEmpty(c.in.Positions.Reason, "positions_unavailable"),
			Evidence: "Canary does not have a current positions snapshot."}
	}
	if !c.in.Account.Healthy || !c.hasNLV {
		return &RuleRow{ID: id, Number: num, Title: title, Status: RuleStatusUnknown,
			Reason:   nonEmpty(c.in.Account.Reason, "account_unavailable"),
			Evidence: "Canary does not have a current account value."}
	}
	return nil
}

// nameExposureInterval bounds a name's signed delta-dollar exposure. Known
// legs are already summed into ExposureBase; each delta-less leg contributes a
// signed interval: a long call at least its intrinsic (delta·S ≥ C ≥
// intrinsic) and at most its notional; a long put between −notional and 0;
// shorts mirrored. Put intrinsic is NOT a bound on |delta·S| (deep-ITM K−S can
// exceed S) and is never used. Any delta-less leg missing underlying or FX
// makes the interval unbounded — nothing is provable.
func nameExposureInterval(n NameInput) (low, high float64, ok bool) {
	if !n.ExposureBaseComplete {
		return 0, 0, false // partial known sum — nothing is provable from it
	}
	low, high = n.ExposureBase, n.ExposureBase
	for _, l := range n.Legs {
		if l.Delta != nil || l.Quantity == 0 {
			continue
		}
		if l.Underlying == nil || l.FXToBase == nil {
			return 0, 0, false
		}
		qty := math.Abs(l.Quantity)
		notional := qty * l.Multiplier * *l.Underlying * *l.FXToBase
		callIntrinsic := 0.0
		if isCall(l.Right) {
			callIntrinsic = OptionIntrinsicPerShare(l.Right, *l.Underlying, l.Strike) * qty * l.Multiplier * *l.FXToBase
		}
		switch {
		case l.Quantity > 0 && isCall(l.Right):
			low += callIntrinsic
			high += notional
		case l.Quantity > 0 && isPut(l.Right):
			low -= notional
		case l.Quantity < 0 && isCall(l.Right):
			low -= notional
			high -= callIntrinsic
		case l.Quantity < 0 && isPut(l.Right):
			high += notional
		default:
			return 0, 0, false // unrecognized right — nothing provable
		}
	}
	return low, high, true
}

// optionLinePremium is rule 2: the premium at risk in any single long option
// line (or covered spread pair) as a share of NLV, with a separate tier for
// rule-12-classified hedge puts. Fail-closed: an unhealthy account or positions
// source, missing NLV, a substituted non-base FX value, or any long option leg
// whose premium at risk cannot be computed forces the row to unknown unless an
// act-level breach is already proven; an unclassifiable index put (missing
// delta or underlying) gets no hedge-tier relief.
func (c *ruleContext) optionLinePremium() RuleRow {
	row := RuleRow{ID: RuleOptionLinePremium, Number: 2, Title: "Premium at risk in one option position", Unit: "% NLV"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	watch, act := c.pol.OptionLineWatchPct, c.pol.OptionLineActPct
	hWatch, hAct := c.pol.HedgeLineWatchPct, c.pol.HedgeLineActPct
	row.setBands(watch, act)
	var normalOff, hedgeOff, unmeasured []RuleOffender
	worst, hedgeWorst := 0.0, 0.0
	for _, n := range c.in.Names {
		figures := PremiumAtRiskLegs(n.Legs)
		for i, l := range n.Legs {
			if l.Quantity <= 0 {
				continue
			}
			// A substituted base value is wrong by the exchange rate, and an
			// understating pair would simply keep the leg under the tier and
			// report a quiet pass on a line that breaches. This rule has no
			// unknown tier of its own — bandStatus returns pass, watch or act —
			// so an unmeasurable leg is collected and forces the row to unknown
			// below rather than being compared or silently skipped.
			if l.MarketValueBaseSource == MarketValueBaseSourceSubstituted {
				unmeasured = append(unmeasured, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Status: RuleStatusUnknown,
					Note: "premium not convertible to base — no FX rate for the leg's currency"})
				continue
			}
			if !figures[i].OK {
				unmeasured = append(unmeasured, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Status: RuleStatusUnknown,
					Note: figures[i].Why})
				continue
			}
			// A losing line counts at the price paid: its fall in value must
			// not free room to buy more of it. A gaining line counts at its
			// value, which is what it can still lose.
			atRisk, note := math.Abs(l.MarketValueBase), ""
			if l.CostBasisBase != nil && *l.CostBasisBase > atRisk {
				atRisk, note = *l.CostBasisBase, "counted at the price paid, above today's value"
			}
			// A spread counts at what the pair can lose, as in rule 3.
			if figures[i].OK && figures[i].Covered > 0 {
				atRisk, note = figures[i].AtRisk, figures[i].Note
			}
			p := pct(atRisk, c.nlv)
			// Hedge-classified legs measure against their own premium tier:
			// rule 12 owns the hedge's sizing; this tier only bounds how much
			// premium one hedge line puts at vol-crush risk. Unclassifiable
			// legs (no delta yet) stay on the normal tier — no relief without
			// classification.
			if rule12HedgeLeg(l) {
				hedgeWorst = math.Max(hedgeWorst, p)
				if p >= hWatch {
					hedgeOff = append(hedgeOff, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
						Observed: round1(p), ImpactBase: atRisk, Status: bandStatus(p, hWatch, hAct),
						Note: fmt.Sprintf("hedge-premium tier (watch %s%%/act %s%%) — sized by rule 12", limitText(hWatch), limitText(hAct))})
				}
				continue
			}
			worst = math.Max(worst, p)
			if p >= watch {
				normalOff = append(normalOff, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
					Observed: round1(p), ImpactBase: atRisk, Note: note, Status: bandStatus(p, watch, act)})
			}
		}
	}
	sortOffenders(normalOff)
	sortOffenders(hedgeOff)
	offenders := append(append([]RuleOffender{}, normalOff...), hedgeOff...)
	sortOffenders(offenders)
	row.Observed = new(round1(worst))
	row.Offenders = offenders
	normal := bandStatus(worst, watch, act)
	hedge := bandStatus(hedgeWorst, hWatch, hAct)
	status := normal
	hedgeWins := statusWeight(hedge) > statusWeight(normal)
	if hedgeWins {
		status = hedge
		// Observed and the bands are the generic renderer contract. When the
		// hedge tier drives the verdict, they must describe that tier rather
		// than the normal tier it outranked.
		row.Observed = new(round1(hedgeWorst))
		row.setBands(hWatch, hAct)
	}
	// No input condition may produce a pass by absence of data. A leg whose
	// premium could not be converted was never compared against either tier, so
	// a pass here would be asserted over a line nobody measured. Watch and act
	// stand: those were earned by legs that were measured, and a real breach
	// must not be downgraded to unknown by an unrelated leg's missing rate.
	// Disclosure is unconditional; only the status is conditional. Appending
	// these inside the pass branch would drop them on watch or act, so a row
	// naming a measured breach would silently omit a leg nobody could measure —
	// the same suppression as the floor above, reached through a conditional
	// instead of a threshold. They carry no ImpactBase, so the impact sum below
	// is unchanged and an unmeasurable leg claims no weight it cannot prove.
	row.Offenders = append(offenders, unmeasured...)
	if len(unmeasured) > 0 && status == RuleStatusPass {
		status = RuleStatusUnknown
		row.Reason = "premium_unconvertible"
	}
	row.Status = status
	// The headline names the offender of the tier that produced the status,
	// with that tier's cap — an impact-sorted offenders[0] could caption the
	// hedge line with the speculative 5% cap, misdirecting the operator to
	// cut the hedge (the exact confusion the tier split exists to end).
	switch {
	case status == RuleStatusUnknown:
		// Must precede the tier cases: with every leg unconvertible both
		// offender slices are empty, and they are what those cases index.
		row.Evidence = fmt.Sprintf("Canary could not measure premium for %d option position(s) because an FX rate is missing.", len(unmeasured))
	case status == RuleStatusPass:
		row.Evidence = fmt.Sprintf("The largest option position puts %.1f%% of NLV at risk, below %s%%.", round1(worst), limitText(watch))
	case hedgeWins:
		row.Evidence = fmt.Sprintf("%s holds %.1f%% of NLV in protection premium; watch starts at %s%% and act at %s%%.", hedgeOff[0].Leg, hedgeOff[0].Observed, limitText(hWatch), limitText(hAct))
	default:
		row.Evidence = fmt.Sprintf("%s puts %.1f%% of NLV at risk; watch starts at %s%% and act at %s%%.", normalOff[0].Leg, normalOff[0].Observed, limitText(watch), limitText(act))
	}
	if hedgeWorst > 0 {
		row.Notes = append(row.Notes, fmt.Sprintf("largest hedge line %.1f%% of NLV against the %s%%/%s%% hedge tier", round1(hedgeWorst), limitText(hWatch), limitText(hAct)))
	}
	for _, o := range row.Offenders {
		row.ImpactBase += o.ImpactBase
	}
	return row
}

// premiumBudget is rule 3 (amendment 17): the premium at risk in every long
// option leg not classified as protection — the higher of price paid and
// current value, the per-leg figure rule 2 and the budget governor use —
// summed and taken as a share of NLV, against regime-banded watch and act
// levels. The stable id cash_sell_only is kept for history and alerts. On a
// book of long options without a margin loan or short options, the former
// available-funds reserve read the same constraint the other way round and
// relaxed as the calls lost, so this measures the premium directly. Protection
// legs count at their premium like every other bought option. Their share is
// disclosed in a note; rule 2's hedge tier and rule 12 still govern the
// hedge's own band.
func (c *ruleContext) premiumBudget() RuleRow {
	row := RuleRow{ID: RuleCashSellOnly, Number: 3, Title: "Premium budget", Unit: "% NLV"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	total, hedgeTotal := 0.0, 0.0
	longLegs := 0
	var offenders, unmeasured []RuleOffender
	for _, n := range c.in.Names {
		figures := PremiumAtRiskLegs(n.Legs)
		for i, l := range n.Legs {
			if l.Quantity <= 0 {
				continue
			}
			longLegs++
			// The same per-leg figure as rule 2 and the premium gate
			// (PremiumAtRiskLegs): a losing leg counts at the price paid, a
			// gaining leg at its value, a spread at what the pair can lose.
			// A substituted base value is wrong by the exchange rate, and a
			// leg with neither a cost nor a value is simply not known: zero
			// would be a quiet pass.
			atRisk, note, ok, why := figures[i].AtRisk, figures[i].Note, figures[i].OK, figures[i].Why
			if !ok {
				unmeasured = append(unmeasured, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Status: RuleStatusUnknown, Note: why})
				continue
			}
			// Protection counts in the budget; its share is named below.
			if rule12HedgeLeg(l) {
				hedgeTotal += atRisk
			}
			total += atRisk
			offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
				Observed: round1(pct(atRisk, c.nlv)), ImpactBase: atRisk, Note: note})
		}
	}
	if longLegs == 0 {
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonNoLongOptions
		row.Evidence = "No long option position is open, so there is no premium to budget."
		return row
	}
	if len(unmeasured) > 0 {
		row.Status = RuleStatusUnknown
		row.Reason = "premium_unmeasured"
		row.Offenders = unmeasured
		row.Evidence = fmt.Sprintf("Canary could not measure the premium at risk of %d long option position(s): a base value or price paid is missing.", len(unmeasured))
		return row
	}
	p := pct(total, c.nlv)
	row.Observed = new(round1(p))
	row.ImpactBase = total
	sortOffenders(offenders)
	if len(offenders) > 3 {
		offenders = offenders[:3]
	}
	row.Offenders = offenders
	if hedgeTotal > 0 {
		row.Notes = append(row.Notes, fmt.Sprintf("of which protection premium %.1f%% of NLV, counted in this budget (rule 2 hedge tier / rule 12 govern the hedge's own band)", round1(pct(hedgeTotal, c.nlv))))
	}
	// Context only: on a long-premium book without a margin loan, available
	// funds are roughly NLV less this premium, so the owner sees both.
	funds := ""
	if c.in.AvailableFundsBase != nil {
		funds = fmt.Sprintf(" Available funds are %.1f%% of NLV.", round1(pct(*c.in.AvailableFundsBase, c.nlv)))
	}
	return c.regimeEval(func(set string, rt RegimeThresholds) RuleRow {
		r := row
		watch, act := rt.PremiumBudgetWatchPct, rt.PremiumBudgetActPct
		r.setBands(watch, act)
		r.Status = bandStatus(p, watch, act)
		name := RegimeSetWords(set)
		switch r.Status {
		case RuleStatusAct:
			r.Evidence = fmt.Sprintf("Option premium at risk is %.1f%% of NLV, at or above the %s set's %s%% act level (budget %s%%); option buys are held until it is back under the budget.%s", round1(p), name, limitText(act), limitText(watch), funds)
		case RuleStatusWatch:
			r.Evidence = fmt.Sprintf("Option premium at risk is %.1f%% of NLV, at or above the %s set's %s%% budget (act at %s%%); option buys are held until it is back under the budget.%s", round1(p), name, limitText(watch), limitText(act), funds)
		default:
			r.Evidence = fmt.Sprintf("Option premium at risk is %.1f%% of NLV, under the %s set's %s%% budget.%s", round1(p), name, limitText(watch), funds)
		}
		return r
	})
}

// extrinsicBudget is rule 4: paid speculative option time value across the book
// as a share of NLV against regime-dependent bands. Fail-closed: an unhealthy
// account or positions source, missing NLV, a substituted base currency value,
// or missing extrinsic value on any material long option leg reads unknown,
// never pass; an unclassifiable index put (missing delta) receives no hedge
// exclusion and counts toward the budget, and a stale or unseen regime stage
// takes the worse of the carried and calm bands.
func (c *ruleContext) extrinsicBudget() RuleRow {
	row := RuleRow{ID: RuleExtrinsicBudget, Number: 4, Title: "Option time value at risk", Unit: "% NLV"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	total, hedgeTotal := 0.0, 0.0
	var offenders, unknowns []RuleOffender
	for _, n := range c.in.Names {
		for _, l := range n.Legs {
			if l.Quantity <= 0 {
				continue
			}
			if l.ExtrinsicBase == nil {
				// The materiality floor decides whether an uncomputable leg is
				// disclosed at all. A substituted base value cannot be measured
				// against it: an understating currency pair drops the leg below
				// the floor and suppresses the very disclosure this branch
				// exists to make. Such a leg is therefore always listed.
				if l.MarketValueBaseSource == MarketValueBaseSourceSubstituted ||
					pct(math.Abs(l.MarketValueBase), c.nlv) >= c.pol.GreeksGapFloorPctNLV {
					unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
						Note: "extrinsic uncomputable (missing underlying or mark)"})
				}
				continue
			}
			// The budget bounds speculative decay; the hedge's premium is
			// governed by rule 2's hedge tier and rule 12's band. An
			// unclassifiable leg (no delta yet) counts against the budget —
			// no relief without classification.
			if rule12HedgeLeg(l) {
				hedgeTotal += *l.ExtrinsicBase
				continue
			}
			total += *l.ExtrinsicBase
			offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
				Observed: round1(pct(*l.ExtrinsicBase, c.nlv)), ImpactBase: *l.ExtrinsicBase})
		}
	}
	p := pct(total, c.nlv)
	row.Observed = new(round1(p))
	row.ImpactBase = total
	if len(unknowns) > 0 {
		row.Status = RuleStatusUnknown
		row.Reason = "extrinsic_uncomputable"
		row.Offenders = unknowns
		row.Evidence = fmt.Sprintf("Canary could not calculate time value for %d material option position(s).", len(unknowns))
		c.offSessionGreeksNote(&row)
		return row
	}
	sortOffenders(offenders)
	if len(offenders) > 3 {
		offenders = offenders[:3]
	}
	row.Offenders = offenders
	if hedgeTotal > 0 {
		row.Notes = append(row.Notes, fmt.Sprintf("hedge extrinsic %.1f%% of NLV excluded from this budget (rule 2 hedge tier / rule 12 govern the hedge)", round1(pct(hedgeTotal, c.nlv))))
	}
	return c.regimeEval(func(_ string, rt RegimeThresholds) RuleRow {
		r := row
		watch, act := rt.ExtrinsicWatchPct, rt.ExtrinsicActPct
		r.setBands(watch, act)
		r.Status = bandStatus(p, watch, act)
		switch r.Status {
		case RuleStatusAct:
			r.Evidence = fmt.Sprintf("Paid option time value is %.1f%% of NLV, at or above the %s%% act level; the budget is %s%%.", round1(p), limitText(act), limitText(watch))
		case RuleStatusWatch:
			r.Evidence = fmt.Sprintf("Paid option time value is %.1f%% of NLV, at or above the %s%% budget; act at %s%%.", round1(p), limitText(watch), limitText(act))
		default:
			r.Evidence = fmt.Sprintf("Paid option time value is %.1f%% of NLV, below the %s%% budget.", round1(p), limitText(watch))
		}
		return r
	})
}

// expiryRunway is rule 5: long options at or within watch/act DTE without an
// ITM or active-hedge exemption. Fail-closed: an unhealthy account or
// positions source or missing NLV reads unknown; unavailable option delta
// withholds the ITM exemption and flags the leg conservatively, and breaching
// rule 12's upper hedge band under any evaluated regime set suppresses the
// hedge exemption.
func (c *ruleContext) expiryRunway() RuleRow {
	row := RuleRow{ID: RuleExpiryRunway, Number: 5, Title: "Options nearing expiry", Unit: "DTE"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	watchDTE, actDTE := c.pol.RunwayWatchDTE, c.pol.RunwayActDTE
	// The runway counts down: fewer days is worse. It triggers when it
	// reaches a limit (amendment 14): watch at
	// watchDTE days or fewer, act at actDTE days or fewer.
	row.setBands(float64(watchDTE), float64(actDTE))
	var offenders, exempt []RuleOffender
	worstStatus := RuleStatusPass
	for _, n := range c.in.Names {
		for _, l := range n.Legs {
			if l.Quantity <= 0 || l.DTE > watchDTE {
				continue
			}
			if l.Delta != nil && math.Abs(*l.Delta) >= c.pol.RunwayITMDeltaFloor {
				exempt = append(exempt, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Observed: float64(l.DTE),
					Note: fmt.Sprintf("ITM exemption (|delta| %.2f)", math.Abs(*l.Delta))})
				continue
			}
			if l.HedgeListed && isPut(l.Right) {
				if c.overHedged {
					offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Observed: float64(l.DTE),
						ImpactBase: math.Abs(l.MarketValueBase), Note: "hedge exemption suppressed: hedge band breached high"})
					worstStatus = worseRunway(worstStatus, l.DTE, actDTE)
					continue
				}
				exempt = append(exempt, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Observed: float64(l.DTE), Note: "hedge leg"})
				continue
			}
			note := ""
			if l.Delta == nil {
				note = "delta unavailable — ITM exemption not assessable, flagged conservatively"
			}
			offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Observed: float64(l.DTE),
				ImpactBase: math.Abs(l.MarketValueBase), Note: note})
			worstStatus = worseRunway(worstStatus, l.DTE, actDTE)
		}
	}
	sort.Slice(offenders, func(i, j int) bool { return offenders[i].Observed < offenders[j].Observed })
	row.Offenders = offenders
	row.Exempt = exempt
	for _, o := range offenders {
		row.ImpactBase += o.ImpactBase
	}
	if len(offenders) == 0 {
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("No long option expires in %d days or fewer without an exemption.", watchDTE)
		return row
	}
	// Observed is the nearest offending expiry; an exempt leg's shorter
	// runway would otherwise read as a breach the verdict never counted.
	row.Observed = new(offenders[0].Observed)
	row.Status = worstStatus
	if worstStatus == RuleStatusAct {
		inside := 0
		for _, o := range offenders {
			if o.Observed <= float64(actDTE) {
				inside++
			}
		}
		row.Evidence = fmt.Sprintf("%s %s in %d days or fewer, the act level; %d in %d days or fewer.", countNoun(inside, "long option position"), agree(inside, "expires", "expire"), actDTE, len(offenders), watchDTE)
		return row
	}
	row.Evidence = fmt.Sprintf("%s %s in %d days or fewer.", countNoun(len(offenders), "long option position"), agree(len(offenders), "expires", "expire"), watchDTE)
	return row
}

// Earnings window verdicts: whether a held name's usable earnings date falls
// inside the pre-earnings window (zero through EarningsFreezeSessions US
// sessions, inclusive). An unknown, stale or uncomputable date has no verdict.
const (
	EarningsWindowInside  = "inside"
	EarningsWindowOutside = "outside"
)

// EarningsWindow is the one window test rules 8 and 20 and the per-name
// earnings row share, so the row and the rules cannot disagree. It returns
// "" when the date is unknown, stale or its session distance uncomputable.
func EarningsWindow(e EarningsInput, freezeSessions int) string {
	if !e.Known || e.Stale || e.SessionsUntil == nil {
		return ""
	}
	if *e.SessionsUntil >= 0 && *e.SessionsUntil <= freezeSessions {
		return EarningsWindowInside
	}
	return EarningsWindowOutside
}

// earningsFor resolves usable earnings context for a name; ok=false means
// unknown/stale and the caller must degrade, not pass.
func (c *ruleContext) earningsFor(sym string) (EarningsInput, bool) {
	e, found := c.in.Earnings[sym]
	if !found || !e.Known || e.Stale {
		return e, false
	}
	return e, true
}

func (c *ruleContext) terminalEarningsFor(sym string) (EarningsInput, bool) {
	e, found := c.in.Earnings[sym]
	if !found || !e.TerminalNonReporting || e.Stale || e.Source != "verified_terminal" || e.Reason == "" {
		return e, false
	}
	return e, true
}

// nonIssuerSecurityEarningsFor recognizes a holding whose security type has no
// issuer earnings concept. The daemon classifies the type; this only accepts
// its closed vocabulary. Unlike the broker-identity path it needs no exact
// contract, because an index or a fund has no issuer to report at any conID.
func (c *ruleContext) nonIssuerSecurityEarningsFor(sym string) (EarningsInput, bool) {
	e, found := c.in.Earnings[sym]
	if !found || !e.NonIssuerSecurity || e.Stale || e.Source != "security_type" {
		return e, false
	}
	return e, true
}

func (c *ruleContext) brokerNonIssuerEarningsFor(name NameInput) (EarningsInput, bool) {
	e, found := c.in.Earnings[name.Symbol]
	// The broker proof identifies the held stock contract only. Without each
	// option leg's exact underlying ConID, a mixed symbol group must use the
	// ordinary issuer-event evidence path.
	if len(name.Legs) != 0 || !found || !e.NotApplicable || e.Stale || e.Source != "broker_identity" || e.Reason != EarningsReasonBrokerNonIssuer {
		return e, false
	}
	return e, true
}

// unresolvedTerminalEarningsFor identifies exact-contract terminal authority
// that was present but could not grant the exemption (expired, stale, identity
// conflict, or date-source conflict). The daemon's Source vocabulary is the
// typed boundary; these states must fail closed before option-side or size
// relevance can turn absence into a pass.
func (c *ruleContext) unresolvedTerminalEarningsFor(sym string) (EarningsInput, bool) {
	e, found := c.in.Earnings[sym]
	if !found || e.Source != "verified_terminal" {
		return e, false
	}
	if _, accepted := c.terminalEarningsFor(sym); accepted {
		return e, false
	}
	return e, true
}

func (c *ruleContext) unresolvedBrokerEarningsFor(name NameInput) (EarningsInput, bool) {
	e, found := c.in.Earnings[name.Symbol]
	if !found || e.Source != "broker_identity" {
		return e, false
	}
	if _, accepted := c.brokerNonIssuerEarningsFor(name); accepted {
		return e, false
	}
	return e, true
}

func unresolvedTerminalEarningsOffender(sym string) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "exact-contract terminal authority is unresolved; no date or exemption is usable"}
}

func unresolvedBrokerEarningsOffender(sym string) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "exact-contract broker identity authority is unresolved; no date or exemption is usable"}
}

func unresolvedIssuerEarningsOffender(sym string, e EarningsInput) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "ordinary issuer earnings date " + earningsGapWord(e)}
}

func terminalEarningsExemption(sym string) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "exact contract is verified terminal/non-reporting; no future issuer earnings event applies"}
}

func brokerNonIssuerEarningsExemption(sym string) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "exact broker identity proves a nonissuer security; issuer earnings do not apply"}
}

func nonIssuerSecurityEarningsExemption(sym string) RuleOffender {
	return RuleOffender{Symbol: sym, Note: "security type has no issuer earnings; issuer earnings do not apply"}
}

// earningsExemptionReason names the exemption class when exactly one kind of
// authority produced every exempt row. A mix stays the generic not-applicable
// reason so a reader cannot infer a single authority from a mixed set.
func earningsExemptionReason(terminal, broker, secType int) string {
	switch {
	case broker > 0 && terminal == 0 && secType == 0:
		return EarningsReasonBrokerNonIssuer
	case terminal > 0 && broker == 0 && secType == 0:
		return EarningsReasonTerminalNonReporting
	case secType > 0 && terminal == 0 && broker == 0:
		return EarningsReasonNonIssuerSecurity
	default:
		return EarningsReasonNotApplicable
	}
}

// earningsApplicability tracks non-issuer exemptions and unresolved
// non-issuer/terminal classifications in the canonical precedence order shared
// by rules 6, 7, 8, and 20.
type earningsApplicability struct {
	exempt                    []RuleOffender
	terminal, broker, secType int
}

func (a *earningsApplicability) checkExemptOrUnresolved(c *ruleContext, n NameInput) (handled bool, unknown *RuleOffender) {
	if _, terminal := c.terminalEarningsFor(n.Symbol); terminal {
		a.exempt = append(a.exempt, terminalEarningsExemption(n.Symbol))
		a.terminal++
		return true, nil
	}
	if _, nonissuer := c.brokerNonIssuerEarningsFor(n); nonissuer {
		a.exempt = append(a.exempt, brokerNonIssuerEarningsExemption(n.Symbol))
		a.broker++
		return true, nil
	}
	if _, nonissuer := c.nonIssuerSecurityEarningsFor(n.Symbol); nonissuer {
		a.exempt = append(a.exempt, nonIssuerSecurityEarningsExemption(n.Symbol))
		a.secType++
		return true, nil
	}
	if _, unresolved := c.unresolvedTerminalEarningsFor(n.Symbol); unresolved {
		o := unresolvedTerminalEarningsOffender(n.Symbol)
		return true, &o
	}
	if _, unresolved := c.unresolvedBrokerEarningsFor(n); unresolved {
		o := unresolvedBrokerEarningsOffender(n.Symbol)
		return true, &o
	}
	return false, nil
}

func (a *earningsApplicability) reason() string {
	return earningsExemptionReason(a.terminal, a.broker, a.secType)
}

// catalystCoverage is rule 6: out-of-the-money long options expiring before
// the issuer's next earnings announcement. Fail-closed: an unhealthy account
// or positions source, missing NLV, an unknown/stale/conflicting/withdrawn
// earnings date on an ordinary issuer, unresolved terminal or broker non-issuer
// evidence, or a missing underlying price (OTM-ness unassessable) reads
// unknown when no measured breach is present, never pass.
func (c *ruleContext) catalystCoverage() RuleRow {
	row := RuleRow{ID: RuleCatalystCoverage, Number: 6, Title: "Earnings timing"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	var offenders, expected, unknowns []RuleOffender
	var app earningsApplicability
	earningsDrove := false
	assessed := 0
	for _, n := range c.in.Names {
		if handled, unknown := app.checkExemptOrUnresolved(c, n); handled {
			if unknown != nil {
				earningsDrove = true
				unknowns = append(unknowns, *unknown)
			}
			continue
		}
		if e, ok := c.earningsFor(n.Symbol); !ok {
			if possible := expectedCatalystOffenders(n, e.Expected); len(possible) > 0 {
				expected = append(expected, possible...)
				continue
			}
			// Unknown ordinary issuers are unresolved before option relevance.
			// Absence of a long option is not evidence that earnings do not
			// apply to the held name.
			earningsDrove = true
			unknowns = append(unknowns, unresolvedIssuerEarningsOffender(n.Symbol, e))
			continue
		}
		hasLong := false
		for _, l := range n.Legs {
			if l.Quantity > 0 {
				hasLong = true
				break
			}
		}
		if !hasLong {
			continue
		}
		assessed++
		var otmLegs []LegInput
		unassessable := 0
		for _, l := range n.Legs {
			if l.Quantity <= 0 {
				continue
			}
			if l.Underlying == nil {
				// OTM-ness unassessable — a named unknown, never a silent
				// skip: skipping here once produced a false pass on a leg
				// that expired before its earnings date.
				unassessable++
				continue
			}
			if OptionIntrinsicPerShare(l.Right, *l.Underlying, l.Strike) > 0 {
				continue
			}
			otmLegs = append(otmLegs, l)
		}
		if unassessable > 0 {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol,
				Note: fmt.Sprintf("%d long leg(s) with underlying unavailable — OTM-ness unassessable", unassessable)})
		}
		if len(otmLegs) == 0 {
			continue
		}
		e, ok := c.earningsFor(n.Symbol)
		if !ok {
			earningsDrove = true
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol,
				Note: fmt.Sprintf("%d OTM long leg(s), earnings date %s", len(otmLegs), earningsGapWord(e))})
			continue
		}
		for _, l := range otmLegs {
			if expiresBeforeCatalyst(l.Expiry, e) {
				offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
					Observed: float64(l.DTE), ImpactBase: math.Abs(l.MarketValueBase),
					Note: fmt.Sprintf("expires %s, earnings %s%s", l.Expiry.Format("Jan 2"), e.Date.Format("Jan 2"), estNote(e))})
			}
		}
	}
	sortOffenders(offenders)
	sortOffenders(expected)
	row.Offenders = slices.Concat(offenders, expected)
	row.Exempt = app.exempt
	for _, o := range row.Offenders {
		row.ImpactBase += o.ImpactBase
	}
	switch {
	case len(offenders) > 0:
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%s %s before the next earnings announcement.", countNoun(len(offenders), "out-of-the-money long option"), agree(len(offenders), "expires", "expire"))
		row.Offenders = append(row.Offenders, unknowns...)
	case len(expected) > 0:
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%s may expire before the next earnings announcement, whose date is expected but not published.", countNoun(len(expected), "out-of-the-money long option"))
		row.Offenders = append(row.Offenders, unknowns...)
	case len(unknowns) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "underlying_unavailable"
		if earningsDrove {
			row.Reason = "earnings_unknown"
		}
		row.Offenders = unknowns
		row.Evidence = fmt.Sprintf("Canary needs an earnings date or underlying price for %d position(s).", len(unknowns))
	case assessed == 0 && len(app.exempt) > 0:
		row.Status = RuleStatusNotEvaluated
		row.Reason = app.reason()
		row.Evidence = fmt.Sprintf("Issuer earnings do not apply to %d contract(s).", len(app.exempt))
	default:
		row.Status = RuleStatusPass
		row.Evidence = "No out-of-the-money long option expires before the next earnings announcement."
	}
	return row
}

// overwriteEarnings is rule 7: short options open across an issuer's next
// earnings gap, rising to act on short calls or when short-put assignment
// notional breaches the line or issuer NLV cap. Fail-closed: missing portfolio
// gates, unresolved or missing ordinary-issuer earnings, or unknown print
// time-of-day on boundary expiries never pass (ambiguous timing flags
// conservatively; missing FX on a spanning short put stays at watch with
// assignment notional disclosed as unassessable).
func (c *ruleContext) overwriteEarnings() RuleRow {
	row := RuleRow{ID: RuleOverwriteEarnings, Number: 7, Title: "Short options held through earnings"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	var actOffenders, watchOffenders, expected, unknowns []RuleOffender
	var app earningsApplicability
	assessed := 0
	for _, n := range c.in.Names {
		if handled, unknown := app.checkExemptOrUnresolved(c, n); handled {
			if unknown != nil {
				unknowns = append(unknowns, *unknown)
			}
			continue
		}
		if e, ok := c.earningsFor(n.Symbol); !ok {
			if possible := expectedOverwriteOffenders(n, e.Expected); len(possible) > 0 {
				expected = append(expected, possible...)
				continue
			}
			// Resolve ordinary issuer applicability before short-option
			// relevance so a stock-only name cannot pass by omission.
			unknowns = append(unknowns, unresolvedIssuerEarningsOffender(n.Symbol, e))
			continue
		}
		hasShort := false
		for _, l := range n.Legs {
			if l.Quantity < 0 {
				hasShort = true
				break
			}
		}
		if !hasShort {
			continue
		}
		assessed++
		var shortCalls, shortPuts []LegInput
		for _, l := range n.Legs {
			switch {
			case l.Quantity < 0 && isCall(l.Right):
				shortCalls = append(shortCalls, l)
			case l.Quantity < 0 && isPut(l.Right):
				shortPuts = append(shortPuts, l)
			}
		}
		if len(shortCalls) == 0 && len(shortPuts) == 0 {
			continue
		}
		e, ok := c.earningsFor(n.Symbol)
		if !ok {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol,
				Note: fmt.Sprintf("%d short option leg(s), earnings date %s", len(shortCalls)+len(shortPuts), earningsGapWord(e))})
			continue
		}
		for _, l := range shortCalls {
			spans, ambiguous := spansEarningsGap(c.in.AsOf, l.Expiry, e)
			if !spans {
				continue
			}
			note := fmt.Sprintf("short through earnings %s%s", e.Date.Format("Jan 2"), estNote(e))
			if ambiguous {
				note += "; time-of-day unknown, flagged conservatively"
			}
			actOffenders = append(actOffenders, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
				ImpactBase: math.Abs(l.MarketValueBase), Note: note})
		}
		// Short puts spanning the print: watch by default, act when the
		// assignment notional would move the book (a gap through the strike
		// is a forced size-up on earnings day). FX unknown ⇒ the notional
		// tier is unassessable — stay at watch, disclosed, never quietly
		// escalate or drop.
		var namePutOffenders []RuleOffender
		namePutPct, nameTierKnown := 0.0, true
		for _, l := range shortPuts {
			spans, ambiguous := spansEarningsGap(c.in.AsOf, l.Expiry, e)
			if !spans {
				continue
			}
			note := fmt.Sprintf("short put through earnings %s%s", e.Date.Format("Jan 2"), estNote(e))
			if ambiguous {
				note += "; time-of-day unknown, flagged conservatively"
			}
			o := RuleOffender{Symbol: n.Symbol, Leg: l.Desc, ImpactBase: math.Abs(l.MarketValueBase)}
			if l.FXToBase == nil {
				nameTierKnown = false
				o.Note = note + "; assignment notional unassessable (FX unknown)"
				namePutOffenders = append(namePutOffenders, o)
				continue
			}
			assignBase := l.Strike * l.Multiplier * math.Abs(l.Quantity) * *l.FXToBase
			linePct := pct(assignBase, c.nlv)
			namePutPct += linePct
			o.Observed = round1(linePct)
			o.Note = note + fmt.Sprintf("; assignment %.1f%% of NLV", round1(linePct))
			if linePct >= c.pol.ShortPutActLinePctNLV {
				actOffenders = append(actOffenders, o)
			} else {
				namePutOffenders = append(namePutOffenders, o)
			}
		}
		if nameTierKnown && namePutPct >= c.pol.ShortPutActNamePctNLV {
			actOffenders = append(actOffenders, namePutOffenders...)
		} else {
			watchOffenders = append(watchOffenders, namePutOffenders...)
		}
	}
	sortOffenders(actOffenders)
	sortOffenders(watchOffenders)
	sortOffenders(expected)
	offenders := slices.Concat(actOffenders, watchOffenders, expected)
	row.Offenders = offenders
	row.Exempt = app.exempt
	for _, o := range offenders {
		row.ImpactBase += o.ImpactBase
	}
	switch {
	case len(actOffenders) > 0:
		row.Status = RuleStatusAct
		row.Evidence = fmt.Sprintf("%s %s open through earnings and %s the assignment-exposure limit.", countNoun(len(actOffenders), "short option position"), agree(len(actOffenders), "remains", "remain"), agree(len(actOffenders), "exceeds", "exceed"))
		row.Offenders = append(offenders, unknowns...)
	case len(watchOffenders) > 0:
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%s %s open through the next earnings announcement.", countNoun(len(watchOffenders), "short option position"), agree(len(watchOffenders), "remains", "remain"))
		row.Offenders = append(offenders, unknowns...)
	case len(expected) > 0:
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%s may be open through the next earnings announcement, whose date is expected but not published.", countNoun(len(expected), "short option position"))
		row.Offenders = append(offenders, unknowns...)
	case len(unknowns) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "earnings_unknown"
		row.Offenders = unknowns
		row.Evidence = fmt.Sprintf("Canary needs a current earnings date for %d position(s).", len(unknowns))
	case assessed == 0 && len(app.exempt) > 0:
		row.Status = RuleStatusNotEvaluated
		row.Reason = app.reason()
		row.Evidence = fmt.Sprintf("Issuer earnings do not apply to %d contract(s).", len(app.exempt))
	default:
		row.Status = RuleStatusPass
		row.Evidence = "No short option remains open through a known earnings announcement."
	}
	return row
}

// earningsSizeFreeze is rule 8: holdings within earnings_freeze_sessions of
// earnings while the issuer breaches rule 1. Fail-closed: missing portfolio
// gates, unresolved or missing ordinary-issuer earnings, or an unmeasured
// rule-1 issuer loss when earnings are inside or not provably outside the
// freeze window reads unknown, never pass.
func (c *ruleContext) earningsSizeFreeze() RuleRow {
	row := RuleRow{ID: RuleEarningsSizeFreeze, Number: 8, Title: "Position size near earnings", Unit: "sessions"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	freeze := c.pol.EarningsFreezeSessions
	row.Threshold = new(float64(freeze))
	var offenders, expected, unknowns []RuleOffender
	var app earningsApplicability
	assessed := 0
	for _, n := range c.in.Names {
		if handled, unknown := app.checkExemptOrUnresolved(c, n); handled {
			if unknown != nil {
				unknowns = append(unknowns, *unknown)
			}
			continue
		}
		if e, ok := c.earningsFor(n.Symbol); !ok {
			if issuer, found := c.issuerFor(n.Symbol); found && e.Expected.near(freeze) &&
				(issuer.status == RuleStatusWatch || issuer.status == RuleStatusAct) {
				expected = append(expected, RuleOffender{Symbol: n.Symbol, ImpactBase: issuer.exposure.WorstCaseLossBase,
					Note: fmt.Sprintf("issuer %s can lose %.1f%% of NLV at worst, earnings %s",
						issuer.exposure.Issuer, round1(issuer.exposure.WorstCaseLossPct), e.Expected.words())})
				continue
			}
			// Resolve ordinary issuer applicability before the size threshold.
			// A small holding is not proof that issuer earnings do not apply.
			unknowns = append(unknowns, unresolvedIssuerEarningsOffender(n.Symbol, e))
			continue
		}
		assessed++
		// "While rule 1 is breached": the size test is rule 1's own verdict on
		// the name's issuer, so the two rules cannot disagree about size.
		issuer, found := c.issuerFor(n.Symbol)
		if !found || issuer.status == RuleStatusUnknown {
			// Size not assessable — the freeze cannot be ruled out unless the
			// earnings date is provably outside the window.
			if e, _ := c.earningsFor(n.Symbol); EarningsWindow(e, freeze) == EarningsWindowOutside {
				continue
			}
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol,
				Note: "size not assessable (worst-case loss not measured) with earnings unknown or near — freeze window can't be ruled out"})
			continue
		}
		if issuer.status != RuleStatusWatch && issuer.status != RuleStatusAct {
			continue
		}
		p := issuer.exposure.WorstCaseLossPct
		e, ok := c.earningsFor(n.Symbol)
		if !ok {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, Observed: round1(p),
				Note: "oversized with earnings date " + earningsGapWord(e)})
			continue
		}
		if e.SessionsUntil == nil {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, Observed: round1(p), Note: "session distance uncomputable"})
			continue
		}
		if EarningsWindow(e, freeze) == EarningsWindowInside {
			offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Observed: float64(*e.SessionsUntil),
				ImpactBase: issuer.exposure.WorstCaseLossBase,
				Note: fmt.Sprintf("issuer %s can lose %.1f%% of NLV at worst, earnings %s%s in %d session(s)",
					issuer.exposure.Issuer, round1(p), e.Date.Format("Jan 2"), estNote(e), *e.SessionsUntil)})
		}
	}
	sortOffenders(offenders)
	sortOffenders(expected)
	row.Offenders = slices.Concat(offenders, expected)
	row.Exempt = app.exempt
	for _, o := range row.Offenders {
		row.ImpactBase += o.ImpactBase
	}
	switch {
	case len(offenders) > 0:
		row.Status = RuleStatusAct
		row.Evidence = fmt.Sprintf("%d position(s) on an issuer at or above rule 1's watch level are within %d trading sessions of earnings.", len(offenders), freeze)
		row.Offenders = append(row.Offenders, unknowns...)
	case len(expected) > 0:
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%d position(s) on an issuer at or above rule 1's watch level may be within %d trading sessions of earnings, whose date is expected but not published.", len(expected), freeze)
		row.Offenders = append(row.Offenders, unknowns...)
	case len(unknowns) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "earnings_unknown"
		row.Offenders = unknowns
		// Each offender note names what failed — the earnings date, the delta,
		// or the exposure measurement — so the sentence stays neutral.
		row.Evidence = fmt.Sprintf("Canary needs a current earnings date or complete exposure for %d position(s).", len(unknowns))
	case assessed == 0 && len(app.exempt) > 0:
		row.Status = RuleStatusNotEvaluated
		row.Reason = app.reason()
		row.Evidence = fmt.Sprintf("Issuer earnings do not apply to %d contract(s).", len(app.exempt))
	default:
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("No position on an issuer at or above rule 1's watch level is within %d trading sessions of earnings.", freeze)
	}
	return row
}

// earningsPremiumFreeze: rule 20 — any long option premium at risk on a
// held name inside the earnings window acts, whatever the issuer's size.
// Only names carrying premium are assessed, so a stock-only name is rule
// 8's; the exemptions and the unknown handling are rule 8's own, and a name
// whose date is unknown, stale, withdrawn or past (reported, next date not
// published) keeps the row from passing while it carries premium.
func (c *ruleContext) earningsPremiumFreeze() RuleRow {
	row := RuleRow{ID: RuleEarningsPremiumFreeze, Number: 20, Title: "Premium at risk near earnings", Unit: "sessions"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	freeze := c.pol.EarningsFreezeSessions
	row.Threshold = new(float64(freeze))
	var offenders, expected, unknowns []RuleOffender
	var app earningsApplicability
	assessed, withPremium := 0, 0
	for _, n := range c.in.Names {
		premium, legs, measured := 0.0, 0, true
		figures := PremiumAtRiskLegs(n.Legs)
		for i, l := range n.Legs {
			if l.Quantity <= 0 {
				continue
			}
			legs++
			atRisk, ok := figures[i].AtRisk, figures[i].OK
			if !ok {
				// The premium is there; only its size is unknown. The name is
				// assessed and the figure disclosed as a lower bound.
				measured = false
				continue
			}
			premium += atRisk
		}
		if legs == 0 {
			continue
		}
		withPremium++
		if handled, unknown := app.checkExemptOrUnresolved(c, n); handled {
			if unknown != nil {
				unknowns = append(unknowns, *unknown)
			}
			continue
		}
		size := fmt.Sprintf("%.1f%% of NLV", round1(pct(premium, c.nlv)))
		if !measured {
			size = "at least " + size + ", a leg unmeasured"
		}
		e, ok := c.earningsFor(n.Symbol)
		if !ok && e.Expected.near(freeze) {
			expected = append(expected, RuleOffender{Symbol: n.Symbol, ImpactBase: premium,
				Note: fmt.Sprintf("%s with %s of premium at risk, earnings %s", countNoun(legs, "long option position"), size, e.Expected.words())})
			continue
		}
		if !ok {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, ImpactBase: premium,
				Note: "premium at risk with earnings date " + earningsGapWord(e)})
			continue
		}
		if e.SessionsUntil == nil {
			unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, ImpactBase: premium, Note: "session distance uncomputable"})
			continue
		}
		assessed++
		if EarningsWindow(e, freeze) != EarningsWindowInside {
			continue
		}
		offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Observed: float64(*e.SessionsUntil), ImpactBase: premium,
			Note: fmt.Sprintf("%s with %s of premium at risk, earnings %s%s in %d session(s)",
				countNoun(legs, "long option position"), size, e.Date.Format("Jan 2"), estNote(e), *e.SessionsUntil)})
	}
	sortOffenders(offenders)
	sortOffenders(expected)
	row.Offenders = slices.Concat(offenders, expected)
	row.Exempt = app.exempt
	for _, o := range row.Offenders {
		row.ImpactBase += o.ImpactBase
	}
	switch {
	case len(offenders) > 0:
		row.Status = RuleStatusAct
		row.Offenders = append(row.Offenders, unknowns...)
		row.Evidence = fmt.Sprintf("%s %s premium at risk within %d trading sessions of earnings.",
			countNoun(len(offenders), "held name"), agree(len(offenders), "carries", "carry"), freeze)
	case len(expected) > 0:
		row.Status = RuleStatusWatch
		row.Offenders = append(row.Offenders, unknowns...)
		row.Evidence = fmt.Sprintf("%s %s premium at risk and may be within %d trading sessions of earnings, whose date is expected but not published.",
			countNoun(len(expected), "held name"), agree(len(expected), "carries", "carry"), freeze)
	case len(unknowns) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "earnings_unknown"
		row.Offenders = unknowns
		row.Evidence = fmt.Sprintf("Canary needs a current earnings date for %d name(s) carrying premium at risk.", len(unknowns))
	case withPremium == 0:
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonNoLongOptions
		row.Evidence = "No long option position is open, so no premium is at risk into earnings."
	case assessed == 0 && len(app.exempt) > 0:
		row.Status = RuleStatusNotEvaluated
		row.Reason = app.reason()
		row.Evidence = fmt.Sprintf("Issuer earnings do not apply to %d contract(s).", len(app.exempt))
	default:
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("No held name carries premium at risk within %d trading sessions of earnings.", freeze)
	}
	return row
}

// redOnGreen is rule 9: stock-holding names down past red_on_green_name_drop_pct
// while SPY is up at least red_on_green_spy_up_pct during the US regular
// session. Off-session evaluates as not_evaluated. Fail-closed on portfolio
// gates and market tape: missing or non-finite SPY day change reads unknown;
// per-name missing or non-finite stock day change is not screened (fail-open
// per name, with option-only names disclosed in Notes).
func (c *ruleContext) redOnGreen() RuleRow {
	row := RuleRow{ID: RuleRedOnGreen, Number: 9, Title: "Holding falls while the market rises", Unit: "% day"}
	if !c.in.SessionOpen {
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonOffSession
		row.Evidence = "Tape rules evaluate during the US regular session only."
		return row
	}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	if c.in.SPYDayChangePct == nil || math.IsNaN(*c.in.SPYDayChangePct) || math.IsInf(*c.in.SPYDayChangePct, 0) {
		row.Status = RuleStatusUnknown
		row.Reason = "no_spy_tape"
		row.Evidence = "SPY day change unavailable — market tape not assessable."
		return row
	}
	spy := *c.in.SPYDayChangePct
	row.Threshold = new(c.pol.RedOnGreenNameDropPct)
	if spy < c.pol.RedOnGreenSPYUpPct {
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("Tape not green (SPY %+.1f%%) — the %s%% relative-weakness screen is idle.", spy, limitText(c.pol.RedOnGreenNameDropPct))
		return row
	}
	var offenders []RuleOffender
	skipped := 0
	for _, n := range c.in.Names {
		if n.StockDayChangePct == nil || math.IsNaN(*n.StockDayChangePct) || math.IsInf(*n.StockDayChangePct, 0) {
			if !n.HasStockLeg {
				skipped++
			}
			continue
		}
		if *n.StockDayChangePct <= c.pol.RedOnGreenNameDropPct {
			offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Observed: round1(*n.StockDayChangePct),
				ImpactBase: math.Abs(n.ExposureBase),
				Note:       fmt.Sprintf("%+.1f%% against SPY %+.1f%%", round1(*n.StockDayChangePct), round1(spy))})
		}
	}
	sortOffenders(offenders)
	row.Offenders = offenders
	if skipped > 0 {
		row.Notes = append(row.Notes, fmt.Sprintf("%d option-only name(s) have no stock-leg tape and were not screened.", skipped))
	}
	if len(offenders) > 0 {
		row.Status = RuleStatusWatch
		row.Evidence = fmt.Sprintf("%d name(s) at or below %s%% on a green tape — the market is naming your exits.", len(offenders), limitText(c.pol.RedOnGreenNameDropPct))
		for _, o := range offenders {
			row.ImpactBase += o.ImpactBase
		}
	} else {
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("No held name at or below %s%% on a green tape.", limitText(c.pol.RedOnGreenNameDropPct))
	}
	return row
}

// winnerTrim is rule 10: stock-holding names up at least winner_trim_day_up_pct
// with exposure at least winner_trim_min_expo_pct of NLV during the US regular
// session. Off-session evaluates as not_evaluated. Fail-closed on portfolio
// gates and on exposure measurement once a name's day gain triggers (incomplete
// base exposure reads unknown rather than under the size floor); missing or
// non-finite per-name stock day change is skipped (fail-open per name).
func (c *ruleContext) winnerTrim() RuleRow {
	row := RuleRow{ID: RuleWinnerTrim, Number: 10, Title: "Large winner today", Unit: "% day"}
	if !c.in.SessionOpen {
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonOffSession
		row.Evidence = "Tape rules evaluate during the US regular session only."
		return row
	}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	row.Threshold = new(c.pol.WinnerTrimDayUpPct)
	var offenders, unmeasured []RuleOffender
	for _, n := range c.in.Names {
		if n.StockDayChangePct == nil || math.IsNaN(*n.StockDayChangePct) || math.IsInf(*n.StockDayChangePct, 0) {
			continue
		}
		if *n.StockDayChangePct < c.pol.WinnerTrimDayUpPct {
			// Not up past the trigger — a true negative on the measured tape,
			// whatever the name's size.
			continue
		}
		// The name is up past the trigger, so the size floor decides. A name
		// whose exposure was never fully measured (missing FX or price, no
		// greeks gap to catch it) degrades to a sum under the floor by
		// construction — comparing it silently skips a winner the rule may
		// exist to trim. Disclosed unknown, never exposure 0.
		if !n.ExposureBaseComplete && !c.greeksGapMaterial(n) {
			unmeasured = append(unmeasured, RuleOffender{Symbol: n.Symbol, Observed: round1(*n.StockDayChangePct),
				Note: fmt.Sprintf("+%.1f%% today with exposure not fully measured — the %.0f%% NLV trim floor can't be ruled out", round1(*n.StockDayChangePct), c.pol.WinnerTrimMinExpoPct)})
			continue
		}
		expo := pct(math.Abs(n.ExposureBase), c.nlv)
		if expo >= c.pol.WinnerTrimMinExpoPct {
			offenders = append(offenders, RuleOffender{Symbol: n.Symbol, Observed: round1(*n.StockDayChangePct),
				ImpactBase: math.Abs(n.ExposureBase),
				Note:       fmt.Sprintf("+%.1f%% today at %.1f%% of NLV — someone is paying up", round1(*n.StockDayChangePct), round1(expo))})
		}
	}
	sortOffenders(offenders)
	switch {
	case len(offenders) > 0:
		row.Status = RuleStatusWatch
		// A measured breach stands; the unmeasured winners stay disclosed on
		// the same row with no ImpactBase — no weight they cannot prove.
		row.Offenders = append(offenders, unmeasured...)
		row.Evidence = fmt.Sprintf("%d oversized name(s) up %s%% or more today — sell strength while the bid is there.", len(offenders), limitText(c.pol.WinnerTrimDayUpPct))
		for _, o := range offenders {
			row.ImpactBase += o.ImpactBase
		}
	case len(unmeasured) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "exposure_incomplete"
		row.Offenders = unmeasured
		row.Evidence = fmt.Sprintf("%d name(s) up %s%% or more today with unmeasured exposure — the %s%% NLV floor can't be ruled out.", len(unmeasured), limitText(c.pol.WinnerTrimDayUpPct), limitText(c.pol.WinnerTrimMinExpoPct))
	default:
		row.Status = RuleStatusPass
		row.Offenders = offenders
		row.Evidence = fmt.Sprintf("No oversized name up %s%% or more today.", limitText(c.pol.WinnerTrimDayUpPct))
	}
	return row
}

// greenDayAction is rule 11: an informational nudge when portfolio daily P&L
// is positive while at least one other rule is at act severity. Fail-open /
// idle by design when daily P&L is unavailable, non-finite, or the account
// source is unhealthy: returns not_evaluated (pnl_unavailable), never blocking
// or masking the underlying act-severity rules themselves.
func (c *ruleContext) greenDayAction(rows []RuleRow) RuleRow {
	row := RuleRow{ID: RuleGreenDayAction, Number: 11, Title: "Positive day with urgent risks open"}
	if !c.in.Account.Healthy || c.in.DailyPnLBase == nil ||
		math.IsNaN(*c.in.DailyPnLBase) || math.IsInf(*c.in.DailyPnLBase, 0) {
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonPnLUnavailable
		row.Evidence = "Daily P&L unavailable — nudge idle."
		return row
	}
	actOpen := 0
	for _, r := range rows {
		if r.Status == RuleStatusAct {
			actOpen++
		}
	}
	if *c.in.DailyPnLBase > 0 && actOpen > 0 {
		row.Status = RuleStatusInfo
		row.Evidence = fmt.Sprintf("Portfolio green today with %d act-severity rule(s) open — run the de-risk list now, not on a hypothetical better day.", actOpen)
	} else {
		row.Status = RuleStatusPass
		row.Evidence = "No green-day nudge: either the tape is red or nothing is at act severity."
	}
	return row
}

// rule12HedgeLeg reports whether rule 12 sizes this leg as a hedge: a long
// put on a hedge-listed underlying with delta and underlying present that the
// index-put role pass classified as protection. Rules 2, 3, 4, 13 and 16 use
// the same predicate for their hedge tiers and exemptions, so nothing is
// treated as a hedge that rule 12 cannot size. A derived underlying
// (stock-leg join) never classifies a hedge: pairing a greeks-tick delta
// with a different-source spot is the apples-and-oranges sizing the join
// exists to avoid.
func rule12HedgeLeg(l LegInput) bool {
	return RulebookHedgeLeg(l)
}

// RulebookHedgeLeg exposes the policy-owned hedge classification outside
// the package without duplicating rule 12's predicate. Callers map their
// typed position row into LegInput and receive the exact classification used
// by rules 2, 3, 4, 12, 13 and 16.
func RulebookHedgeLeg(l LegInput) bool {
	return indexPutRoleEligible(l) && l.IndexPutRole == IndexPutRoleProtection
}

// hedgeIntegrity is rule 12: protection-classified index-put short delta as a
// share of gross long delta against regime-dependent bands. Fail-closed:
// missing portfolio gates, missing option delta on any material leg, or
// incomplete base exposure on any held name poisons the ratio and reads
// unknown, never pass; a stale or unseen regime stage takes the worse verdict.
func (c *ruleContext) hedgeIntegrity() RuleRow {
	row := RuleRow{ID: RuleHedgeIntegrity, Number: 12, Title: "Index protection size", Unit: "% gross long"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	grossLong, hedgeShort := 0.0, 0.0
	var gaps, unmeasured []RuleOffender
	var hedgeLegs, directionalLegs []RuleOffender
	for _, n := range c.in.Names {
		if c.greeksGapMaterial(n) {
			gaps = append(gaps, RuleOffender{Symbol: n.Symbol, Note: "delta unavailable on material legs"})
			continue
		}
		// A name whose base exposure was never fully measured (missing FX or
		// price, no greeks gap to catch it) contributes a degraded or zero
		// sum. Dropping it from grossLong shrinks the ratio's denominator, so
		// an under-hedged book reads adequately hedged — the quiet direction.
		// Like a delta gap, it poisons the ratio itself: whole row unknown.
		if !n.ExposureBaseComplete {
			unmeasured = append(unmeasured, RuleOffender{Symbol: n.Symbol,
				Note: "exposure not fully measured (FX or price missing) — gross long exposure cannot be trusted"})
			continue
		}
		if n.ExposureBase > 0 {
			grossLong += n.ExposureBase
		}
		shorts := indexPutShorts(n.Legs)
		for li, l := range n.Legs {
			if rule12HedgeLeg(l) {
				short := shorts[li]
				hedgeShort += short
				hedgeLegs = append(hedgeLegs, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Observed: round1(short), Note: "portfolio protection"})
			} else if l.IndexPutRole == IndexPutRoleDirectional {
				directionalLegs = append(directionalLegs, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Note: "directional index short"})
			}
		}
	}
	if len(gaps) > 0 || len(unmeasured) > 0 {
		row.Status = RuleStatusUnknown
		row.Offenders = append(gaps, unmeasured...)
		switch {
		case len(gaps) == 0:
			row.Reason = "exposure_incomplete"
			row.Evidence = "Canary cannot calculate protection size because an exposure is incomplete."
		case len(unmeasured) == 0:
			row.Reason = "greeks_gap"
			row.Evidence = "Canary cannot calculate protection size because option delta is missing."
		default:
			row.Reason = "greeks_gap"
			row.Evidence = "Canary cannot calculate protection size because exposure and option delta are incomplete."
		}
		if len(gaps) > 0 {
			c.offSessionGreeksNote(&row)
		}
		return row
	}
	if grossLong <= 0 {
		row.Status = RuleStatusNotEvaluated
		row.Reason = RuleReasonNoLongBook
		row.Evidence = "No net-long exposure to hedge."
		return row
	}
	if hedgeShort == 0 {
		// A gross-long book with no protection is covered 0%, below every
		// band's bottom: a watch, like any under-hedged book (amendment 17).
		// Act stays the over-hedge tier only.
		row.Observed = new(0.0)
		row.Reason = RuleReasonUnhedged
		for _, leg := range directionalLegs {
			label := strings.TrimSpace(leg.Leg)
			if label == "" {
				label = leg.Symbol
			}
			row.Notes = append(row.Notes, label+" is directional short exposure, not protection")
		}
		return c.regimeEval(func(set string, rt RegimeThresholds) RuleRow {
			r := row
			r.setBands(rt.HedgeBandMinPct, c.pol.OverhedgeMultiple*rt.HedgeBandMaxPct)
			r.Status = RuleStatusWatch
			prefix := "No index protection is open"
			if len(directionalLegs) > 0 {
				prefix = "No index protection is open (the open index puts are directional short exposure)"
			}
			r.Evidence = fmt.Sprintf("%s; the %s band asks for %s–%s%% of gross long exposure.", prefix, RegimeSetWords(set), limitText(rt.HedgeBandMinPct), limitText(rt.HedgeBandMaxPct))
			return r
		})
	}
	ratio := pct(hedgeShort, grossLong)
	row.Observed = new(round1(ratio))
	row.Exempt = hedgeLegs
	return c.regimeEval(func(_ string, rt RegimeThresholds) RuleRow {
		r := row
		minB, maxB := rt.HedgeBandMinPct, rt.HedgeBandMaxPct
		actB := c.pol.OverhedgeMultiple * maxB
		// A range, not a rising pair: both edges belong to the range, the
		// watch limit is the edge on the ratio's side, and act sits above
		// the over-hedge multiple of the top. The owner's at-or-above
		// decision is not applied to these edges, which also
		// bound the protection/directional classification.
		edge := minB
		if ratio > maxB {
			edge = maxB
			// Set for every applicable threshold set: rule 5's hedge
			// exemption stays suppressed if the book is over-band under ANY
			// set the worse-of evaluation consulted.
			c.overHedged = true
		}
		r.setBands(edge, actB)
		rangeText := limitText(minB) + "–" + limitText(maxB)
		switch {
		case ratio > actB:
			r.Status = RuleStatusAct
			r.Evidence = fmt.Sprintf("Protection short delta is %.1f%% of gross long exposure, above the %s%% act level (%s× the %s%% range top).", round1(ratio), limitText(actB), limitText(c.pol.OverhedgeMultiple), limitText(maxB))
		case ratio > maxB:
			r.Status = RuleStatusWatch
			r.Evidence = fmt.Sprintf("Protection short delta is %.1f%% of gross long exposure, above the %s%% range.", round1(ratio), rangeText)
		case ratio < minB:
			r.Status = RuleStatusWatch
			r.Evidence = fmt.Sprintf("Protection short delta is %.1f%% of gross long exposure, below the %s%% range.", round1(ratio), rangeText)
		default:
			r.Status = RuleStatusPass
			r.Evidence = fmt.Sprintf("Protection short delta is %.1f%% of gross long exposure, within the %s%% range.", round1(ratio), rangeText)
		}
		return r
	})
}

// exitDiscipline is rule 13: unrealized loss on non-hedge long options as a
// share of cost basis. Fail-closed: missing portfolio gates, a substituted
// non-base FX value, or missing/non-positive cost basis on any material long
// option leg reads unknown unless a measured watch/act breach already governs;
// an unclassifiable index put gets no hedge exemption.
func (c *ruleContext) exitDiscipline() RuleRow {
	row := RuleRow{ID: RuleExitDiscipline, Number: 13, Title: "Long option loss limit", Unit: "% premium lost"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	watch, act := c.pol.ExitWatchLossPct, c.pol.ExitActLossPct
	row.setBands(watch, act)
	var actOff, watchOff, unknowns, exempt []RuleOffender
	worst := 0.0
	for _, n := range c.in.Names {
		for _, l := range n.Legs {
			if l.Quantity <= 0 {
				continue
			}
			if rule12HedgeLeg(l) {
				exempt = append(exempt, RuleOffender{Symbol: n.Symbol, Leg: l.Desc,
					Note: "hedge leg — decay is the cost of protection; rule 12 sizes it"})
				continue
			}
			if l.CostBasisBase == nil || *l.CostBasisBase <= 0 {
				// Same materiality floor, same reason it cannot be trusted on a
				// substituted base value: an understating pair would drop the leg
				// below the floor and hide an unassessable position.
				if l.MarketValueBaseSource == MarketValueBaseSourceSubstituted ||
					pct(math.Abs(l.MarketValueBase), c.nlv) >= c.pol.GreeksGapFloorPctNLV {
					unknowns = append(unknowns, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Status: RuleStatusUnknown,
						Note: "cost basis unavailable — loss not assessable"})
				}
				continue
			}
			loss := pct(*l.CostBasisBase-l.MarketValueBase, *l.CostBasisBase)
			band := bandStatus(loss, watch, act)
			if band == RuleStatusPass {
				continue
			}
			worst = math.Max(worst, loss)
			o := RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Observed: round1(loss),
				ImpactBase: math.Abs(l.MarketValueBase), Status: band,
				Note: fmt.Sprintf("-%.0f%% of premium paid; %.1f%% of NLV still salvageable", round1(loss), round1(pct(math.Abs(l.MarketValueBase), c.nlv)))}
			if band == RuleStatusAct {
				actOff = append(actOff, o)
			} else {
				watchOff = append(watchOff, o)
			}
		}
	}
	sortOffenders(actOff)
	sortOffenders(watchOff)
	offenders := append(actOff, watchOff...)
	row.Offenders = offenders
	row.Exempt = exempt
	for _, o := range offenders {
		row.ImpactBase += o.ImpactBase
	}
	switch {
	case len(actOff) > 0:
		row.Status = RuleStatusAct
		row.Observed = new(round1(worst))
		row.Evidence = fmt.Sprintf("%s %s lost at least %s%% of premium paid.", countNoun(len(actOff), "long option position"), agree(len(actOff), "has", "have"), limitText(act))
		row.Offenders = append(offenders, unknowns...)
	case len(watchOff) > 0:
		row.Status = RuleStatusWatch
		row.Observed = new(round1(worst))
		row.Evidence = fmt.Sprintf("%s %s lost at least %s%% of premium paid.", countNoun(len(watchOff), "long option position"), agree(len(watchOff), "has", "have"), limitText(watch))
		row.Offenders = append(offenders, unknowns...)
	case len(unknowns) > 0:
		row.Status = RuleStatusUnknown
		row.Reason = "cost_basis_unavailable"
		row.Offenders = unknowns
		row.Evidence = fmt.Sprintf("Canary needs cost basis for %d material long option position(s).", len(unknowns))
	default:
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("No long option position has lost %s%% of premium paid.", limitText(watch))
	}
	return row
}

// fxExposure is rule 14: non-base-currency NLV as a share of NLV (watch-only).
// Fail-closed: an unhealthy account source, missing NLV, or missing/non-finite
// NonBaseNLVBase reads unknown, never pass.
func (c *ruleContext) fxExposure() RuleRow {
	row := RuleRow{ID: RuleFXExposure, Number: 14, Title: "Foreign-currency exposure", Unit: "% NLV"}
	if !c.in.Account.Healthy || !c.hasNLV {
		row.Status = RuleStatusUnknown
		row.Reason = nonEmpty(c.in.Account.Reason, "account_unavailable")
		row.Evidence = "Canary does not have a current account value."
		return row
	}
	if c.in.NonBaseNLVBase == nil || math.IsNaN(*c.in.NonBaseNLVBase) || math.IsInf(*c.in.NonBaseNLVBase, 0) {
		row.Status = RuleStatusUnknown
		row.Reason = "fx_unavailable"
		row.Evidence = "Canary could not calculate foreign-currency exposure from the current positions."
		return row
	}
	watch := c.pol.FXExposureWatchPct
	p := pct(math.Abs(*c.in.NonBaseNLVBase), c.nlv)
	row.Observed = new(round1(p))
	row.Threshold = new(watch)
	ccys := strings.Join(c.in.NonBaseCurrencies, ", ")
	if ccys == "" {
		ccys = "non-base currencies"
	}
	if p >= watch {
		// Watch-only by design: at structurally high non-base exposure a
		// permanent act would be pure alarm fatigue. The rule exists to make
		// the exposure explicit — hedge it or accept it, on purpose.
		row.Status = RuleStatusWatch
		row.ImpactBase = math.Abs(*c.in.NonBaseNLVBase)
		row.Evidence = fmt.Sprintf("%.1f%% of NLV is exposed to %s. The tracking level is %s%%; a 1%% currency move changes NLV by about %.1f%%.", round1(p), ccys, limitText(watch), round1(p/100))
	} else {
		row.Status = RuleStatusPass
		row.Evidence = fmt.Sprintf("%.1f%% of NLV in non-base currencies, under the %s%% threshold.", round1(p), limitText(watch))
	}
	return row
}

// netExposure is rule 15: the signed stock-equivalent exposure of the whole
// book, hedges included, as a share of NLV. It answers how far the book moves
// with the market, which premium and cash figures do not. Names with missing
// delta contribute an interval; partial data may indict, never acquit. The
// bands are regime-conditional (amendment 17), and the stress read consumes
// this verdict as its only net-exposure definition.
func (c *ruleContext) netExposure() RuleRow {
	row := RuleRow{ID: RuleNetExposure, Number: 15, Title: "Net market exposure", Unit: "% NLV"}
	if g := c.portfolioGate(row.ID, row.Number, row.Title); g != nil {
		return *g
	}
	low, high, grossLong, grossShort := 0.0, 0.0, 0.0, 0.0
	var contributors, gaps []RuleOffender
	exact, bounded := true, true
	for _, n := range c.in.Names {
		if n.ExposureBaseComplete && !c.greeksGapMaterial(n) {
			low += n.ExposureBase
			high += n.ExposureBase
			if n.ExposureBase > 0 {
				grossLong += n.ExposureBase
			} else {
				grossShort -= n.ExposureBase
			}
			if n.ExposureBase != 0 {
				contributors = append(contributors, RuleOffender{Symbol: n.Symbol,
					Observed: round1(pct(n.ExposureBase, c.nlv)), ImpactBase: math.Abs(n.ExposureBase)})
			}
			continue
		}
		exact = false
		lo, hi, ok := nameExposureInterval(n)
		if !ok {
			bounded = false
			gaps = append(gaps, RuleOffender{Symbol: n.Symbol, Note: "exposure not measurable (delta, price or FX missing)"})
			continue
		}
		low += lo
		high += hi
		gaps = append(gaps, RuleOffender{Symbol: n.Symbol, Note: "delta missing on material legs; bounded, not measured"})
	}
	sortOffenders(contributors)
	net := low
	proven := 0.0
	switch {
	case exact:
		proven = math.Abs(net)
	case bounded && low > 0:
		proven, net = low, low
	case bounded && high < 0:
		proven, net = -high, high
	}
	p := pct(proven, c.nlv)
	direction := "long"
	if net < 0 {
		direction = "short"
	}
	bound := ""
	if !exact {
		bound = " at least"
	}
	return c.regimeEval(func(set string, rt RegimeThresholds) RuleRow {
		r := row
		watch, act := rt.NetExposureWatchPct, rt.NetExposureActPct
		r.setBands(watch, act)
		status := bandStatus(p, watch, act)
		name := RegimeSetWords(set)
		if !exact && (!bounded || status == RuleStatusPass) {
			r.Status = RuleStatusUnknown
			r.Reason = "greeks_gap"
			r.Offenders = gaps
			r.Evidence = fmt.Sprintf("Canary could not measure net exposure: %d underlying(s) lack option delta, a price or an FX rate.", len(gaps))
			c.offSessionGreeksNote(&r)
			return r
		}
		if exact && net == 0 {
			r.Status = RuleStatusPass
			r.Observed = new(0.0)
			r.Evidence = fmt.Sprintf("The book carries no net market exposure; the %s set's watch starts at %s%% of NLV.", name, limitText(watch))
			return r
		}
		r.Status = status
		r.Observed = new(round1(p))
		r.ObservedIsLowerBound = !exact
		r.ImpactBase = proven
		switch status {
		case RuleStatusAct:
			r.Evidence = fmt.Sprintf("The book is net %s%s %.1f%% of NLV, at or above the %s set's %s%% act level; orders that add to the net %s are held until it is back under %s%%.", direction, bound, round1(p), name, limitText(act), direction, limitText(watch))
		case RuleStatusWatch:
			r.Evidence = fmt.Sprintf("The book is net %s%s %.1f%% of NLV; the %s set's watch starts at %s%% and act at %s%%. Orders that add to the net %s are held until it is back under the watch level.", direction, bound, round1(p), name, limitText(watch), limitText(act), direction)
		default:
			r.Evidence = fmt.Sprintf("The book is net %s %.1f%% of NLV, under the %s set's %s%% watch level.", direction, round1(p), name, limitText(watch))
		}
		if status != RuleStatusPass {
			r.Offenders = nil
			for _, o := range contributors {
				if (net > 0) == (o.Observed > 0) {
					r.Offenders = append(r.Offenders, o)
				}
			}
			r.Offenders = append(r.Offenders, gaps...)
		}
		if exact {
			r.Notes = append(slices.Clone(r.Notes), fmt.Sprintf("gross long %.1f%%, gross short %.1f%% of NLV, hedges included", round1(pct(grossLong, c.nlv)), round1(pct(grossShort, c.nlv))))
		}
		return r
	})
}

func (c *ruleContext) greeksGapMaterial(n NameInput) bool {
	return c.hasNLV && pct(n.GreeksGapNotionalBase, c.nlv) >= c.pol.GreeksGapFloorPctNLV
}

// offSessionGreeksNote marks a greeks-driven unknown reached while the
// regular session is closed: the broker's model ticks pause off-session, so
// the gap is the expected closed-market state rather than a data fault. The
// status stays unknown — expected is still not clean — but the note lets a
// consumer defer action until the open instead of treating it as broken.
func (c *ruleContext) offSessionGreeksNote(row *RuleRow) {
	if c.in.SessionOpen {
		return
	}
	row.Notes = append(row.Notes, "off-session: option greeks pause outside the regular session; this unknown is expected to fill at the open")
}

// expectedCatalystOffenders is rule 6 on a name without a usable date: its
// out-of-the-money long options that expire before the expected window ends,
// so possibly before the report.
func expectedCatalystOffenders(n NameInput, x *ExpectedEarnings) []RuleOffender {
	if x == nil || x.Overdue {
		return nil
	}
	var out []RuleOffender
	for _, l := range n.Legs {
		if l.Quantity <= 0 || l.Underlying == nil || OptionIntrinsicPerShare(l.Right, *l.Underlying, l.Strike) > 0 || dateOnly(l.Expiry).After(dateOnly(x.To)) {
			continue
		}
		out = append(out, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, Observed: float64(l.DTE), ImpactBase: math.Abs(l.MarketValueBase),
			Note: fmt.Sprintf("expires %s, earnings %s", l.Expiry.Format("Jan 2"), x.words())})
	}
	return out
}

// expectedOverwriteOffenders is rule 7 on a name without a usable date: its
// short options still open when the expected window opens.
func expectedOverwriteOffenders(n NameInput, x *ExpectedEarnings) []RuleOffender {
	if x == nil {
		return nil
	}
	var out []RuleOffender
	for _, l := range n.Legs {
		if l.Quantity >= 0 || dateOnly(l.Expiry).Before(dateOnly(x.From)) {
			continue
		}
		out = append(out, RuleOffender{Symbol: n.Symbol, Leg: l.Desc, ImpactBase: math.Abs(l.MarketValueBase),
			Note: "short with earnings " + x.words()})
	}
	return out
}

// expiresBeforeCatalyst: rule 6 — an OTM long that dies before its name's
// earnings gap. AMC on expiry day: the option expires at the close, the gap
// happens after → dies before the catalyst → true. BMO on expiry day: the
// gap happened pre-open → option lived through it → false. Unknown time of
// day on expiry day is conservative (true, disclosed by caller).
func expiresBeforeCatalyst(expiry time.Time, e EarningsInput) bool {
	ed, xd := dateOnly(e.Date), dateOnly(expiry)
	if xd.Before(ed) {
		return true
	}
	if xd.Equal(ed) {
		switch e.TimeOfDay {
		case "bmo":
			return false
		default: // amc or unknown → gap is after the close
			return true
		}
	}
	return false
}

// spansEarningsGap: rule 7 — a short call alive through the earnings gap.
// ambiguous=true when the verdict hinged on an unknown time-of-day.
func spansEarningsGap(now, expiry time.Time, e EarningsInput) (spans, ambiguous bool) {
	ed, xd, today := dateOnly(e.Date), dateOnly(expiry), dateOnly(now)
	if ed.Before(today) || xd.Before(ed) {
		return false, false
	}
	if xd.Equal(ed) {
		switch e.TimeOfDay {
		case "amc":
			return false, false // dies at the close, gap is after
		case "bmo":
			return true, false
		default:
			return true, true // conservative
		}
	}
	return true, false
}

// statusWeight orders rule statuses by severity for ranking and worse-of
// comparisons (regime worse-of, rule 2's two tiers).
func statusWeight(s string) int {
	switch s {
	case RuleStatusAct:
		return 5
	case RuleStatusWatch:
		return 4
	case RuleStatusUnknown:
		return 3
	case RuleStatusInfo:
		return 2
	case RuleStatusNotEvaluated:
		return 1
	default:
		return 0
	}
}

func rankRows(rows []RuleRow) []int {
	idx := make([]int, 0, len(rows))
	for i := range rows {
		idx = append(idx, i)
	}
	sort.SliceStable(idx, func(a, b int) bool {
		ra, rb := rows[idx[a]], rows[idx[b]]
		if ruleModeWeight(ra.Mode) != ruleModeWeight(rb.Mode) {
			return ruleModeWeight(ra.Mode) > ruleModeWeight(rb.Mode)
		}
		if statusWeight(ra.Status) != statusWeight(rb.Status) {
			return statusWeight(ra.Status) > statusWeight(rb.Status)
		}
		if ra.ImpactBase != rb.ImpactBase {
			return ra.ImpactBase > rb.ImpactBase
		}
		return ra.Number < rb.Number
	})
	return idx
}

func ruleModeWeight(mode string) int {
	switch mode {
	case RuleModeAlert:
		return 3
	case RuleModeTrack:
		return 2
	default:
		return 1
	}
}

// worseRunway folds one offending leg into the row's status: a leg at the
// act horizon or inside it acts (at or within).
func worseRunway(current string, dte, actDTE int) string {
	if dte <= actDTE {
		return RuleStatusAct
	}
	if current != RuleStatusAct {
		return RuleStatusWatch
	}
	return current
}

func sortOffenders(o []RuleOffender) {
	sort.SliceStable(o, func(i, j int) bool {
		if o[i].ImpactBase != o[j].ImpactBase {
			return o[i].ImpactBase > o[j].ImpactBase
		}
		return math.Abs(o[i].Observed) > math.Abs(o[j].Observed)
	})
}

func earningsGapWord(e EarningsInput) string {
	if e.Expected != nil {
		return e.Expected.words()
	}
	if e.Known && e.Stale {
		return "stale (" + earningsReasonWords(e.Reason) + ")"
	}
	if !e.Known && !e.ReportedOn.IsZero() {
		return "last reported on " + e.ReportedOn.Format("Jan 2") + ", next date not yet published"
	}
	if e.Reason != "" {
		return earningsReasonWords(e.Reason)
	}
	return "unknown"
}

func earningsReasonWords(reason string) string {
	switch reason {
	case "no_date_published":
		return "not published by the provider"
	case "unsupported_security":
		return "unsupported by the provider"
	case "format_change":
		return "unreadable after a provider format change"
	case "transport_failure":
		return "unavailable after a provider transport failure"
	case "conflicting_sources":
		return "conflicting across providers"
	case "not_observed":
		return "not checked yet"
	case "retained_last_good":
		return "retained from the last good provider result"
	case "single_source":
		return "confirmed by only one provider"
	case "date_elapsed":
		return "elapsed without a newly published date"
	case "date_withdrawn":
		return "withdrawn by the provider before the day"
	case "reported":
		return "reported, next date not yet published"
	default:
		return "unknown"
	}
}

func estNote(e EarningsInput) string {
	if e.Estimated {
		return " (estimated)"
	}
	return ""
}

func isPut(right string) bool  { return right == "P" || right == "PUT" || right == "p" }
func isCall(right string) bool { return right == "C" || right == "CALL" || right == "c" }

func dateOnly(t time.Time) time.Time {
	return time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, t.Location())
}

func pct(v, base float64) float64 {
	if base == 0 {
		return 0
	}
	return v / base * 100
}

func round1(v float64) float64 { return math.Round(v*10) / 10 }

func nonEmpty(s, fallback string) string {
	if s != "" {
		return s
	}
	return fallback
}
