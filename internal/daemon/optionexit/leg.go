// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionexit

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

const QuoteTimeout = 4 * time.Second

// Book is what every option's exit is judged against: the owner's
// declared intents, which legs belong to a strategy or an ambiguous
// underlying and so exit as one unit, and one measurement of the whole book.
type Book struct {
	Rulebook    risk.RulebookPolicy
	Intents     map[int]policyfiles.DirectionalIntent
	Legs        map[int]bool
	Ambiguous   map[string]bool
	Units       []Unit
	UnitCovered map[int]bool
	Evidence    Evidence
}

// Leg is one held option as an exit reads it: what it is held for,
// whether it stands alone, and its part of the book's measurement.
type Leg struct {
	Row          rpc.PositionView
	Purpose      string
	Standalone   bool
	RoleAllowed  bool
	EconomicRole string
	Evidence     Evidence
	// MeasuredDirectional says the book's measurement overruled the standing
	// index-put default.
	MeasuredDirectional bool
}

// LegRow judges one option at its exact quote and writes its row;
// ok is false when no rule applies and nothing is missing. highWater is the
// profit trail's carried high-water mark, and minTick, asked for a trail
// only, the contract's own price step.
func LegRow(in proposalrow.Inputs, book Book, leg Leg, exactRow rpc.PositionView, quoteRequested bool, quoteFailure string, highWater func(key string) risk.OptionExitHighWater, minTick func(rpc.PositionView) float64) (rpc.TradeProposal, risk.OptionExitDecision, bool) {
	cfg, row := in.Policy.Buckets.TrailingStop.Options, leg.Row
	// The expiry window reads moneyness from this refresh's exact book
	// evidence only, and the profit trail resumes from the high water its
	// last published row carried.
	decision := Evaluate(cfg, exactRow, in.Now, RowContext{
		DirectionalIntent: leg.Purpose == "directional", Standalone: leg.Standalone, RoleAllowed: leg.RoleAllowed, quoteSkipped: !quoteRequested,
		LossExitPct: book.Rulebook.ExitActLossPct, ExpiryCloseDTE: book.Rulebook.RunwayActDTE,
		underlying: evidenceUnderlying(leg.Evidence, row.ConID), highWater: highWater(trailKey(row)),
	})
	if decision.Action == "" && len(decision.Blockers) == 0 {
		return rpc.TradeProposal{}, decision, false
	}
	tick := 0.0
	if decision.Action == risk.OptionExitActionProfitTrail {
		tick = minTick(exactRow)
	}
	p, ok := ExitRow(in.Policy, in.Status, exactRow, in.Sources, in.Now, decision, leg.EconomicRole, tick, book.Rulebook)
	if !ok {
		return rpc.TradeProposal{}, decision, false
	}
	leg.explain(&p, cfg, book.Intents[row.ConID], quoteFailure, in.Now)
	return p, decision, true
}

// explain writes on the row what the option is held for and on whose word,
// which evidence it was judged on, and how its exit is managed.
func (leg Leg) explain(p *rpc.TradeProposal, cfg policyfiles.TrailOption, intent policyfiles.DirectionalIntent, quoteFailure string, now time.Time) {
	directional := leg.Purpose == "directional"
	p.OptionExit.Intent = leg.Purpose
	if leg.MeasuredDirectional {
		p.Details = append(p.Details, "Standing policy treats this index put as protection; current complete portfolio evidence classifies it as directional, which applies. Exact-contract quote, risk, and broker-write checks still apply.")
	} else if directional && intentState(cfg, leg.Row.ConID, now) != "directional" {
		p.Details = append(p.Details, "Standing policy classifies this ordinary long call as directional; exact-contract quote, risk, and broker-write checks still apply.")
	}
	ExplainEconomicBlocker(p, leg.Evidence)
	leadWithQuoteFailure(p, quoteFailure, cfg)
	if leg.Evidence.Fingerprint != "" {
		p.OptionExit.EconomicEvidence = &rpc.OptionExitEconomicEvidence{Scope: leg.Evidence.Scope, Fingerprint: leg.Evidence.Fingerprint, AsOf: leg.Evidence.AsOf, PortfolioGeneration: leg.Evidence.Generation, TerminalFingerprint: leg.Evidence.TerminalFingerprint}
	}
	p.OptionExit.ExitManagement = "standalone"
	if !leg.Standalone {
		p.OptionExit.ExitManagement = "grouped_or_unresolved"
	} else if directional && intent.IndependentExit {
		p.OptionExit.ExitManagement = "independent"
		p.Details = append(p.Details, "Operator-approved independent exit for this exact contract; underlying exposure remains combined for review.")
	}
}

// ExitRow turns one exact-contract decision into its row. The loss
// exit, the expiry close and the profit take are full DAY patient limit
// closes; the profit trail is a DAY TRAIL LIMIT measured from its high water;
// anything unmeasured or held back is a blocked review row. The Rulebook
// supplies the loss line and the expiry act level.
func ExitRow(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, row rpc.PositionView, sources rpc.TradeProposalSourceFingerprints, now time.Time, decision risk.OptionExitDecision, economicRole string, minTick float64, rulebook risk.RulebookPolicy) (rpc.TradeProposal, bool) {
	if !strings.EqualFold(row.SecType, "OPTION") && !strings.EqualFold(row.SecType, "OPT") || row.Quantity == 0 {
		return rpc.TradeProposal{}, false
	}
	cfg := policy.Buckets.TrailingStop.Options
	lossExitPct := rulebook.ExitActLossPct
	dte := rowDTE(row, now)
	qty, remainder := 0, 0.0
	if !math.IsNaN(row.Quantity) && !math.IsInf(row.Quantity, 0) {
		qty, remainder = orderbook.CloseQuantity(row.Quantity)
	}
	bucket, reason := rpc.TradeProposalBucketOptionExitReview,
		"option exit needs review; current intent or exact-contract evidence is incomplete"
	switch decision.Action {
	case risk.OptionExitActionLoss:
		bucket = rpc.TradeProposalBucketOptionLossExit
		reason = fmt.Sprintf("fresh executable bid is %.1f%% below cost; Rulebook exits the full directional option at %.1f%% loss", math.Abs(decision.ReturnPct), lossExitPct)
	case risk.OptionExitActionExpiryClose:
		bucket = rpc.TradeProposalBucketOptionExpiryClose
		reason = fmt.Sprintf("in-the-money long option, %d days to expiry; closing avoids exercise at expiry", dte)
	case risk.OptionExitActionProfitTrail:
		bucket = rpc.TradeProposalBucketTrailingStop
		reason = fmt.Sprintf("directional option gained %.1f%% versus cost; profit trail armed at %.1f%%", decision.ReturnPct, cfg.ProfitArmGainPct)
		if decision.HighWater > decision.ReferencePrice {
			reason += fmt.Sprintf(" trails from its high water of %.2f", decision.HighWater)
		}
	case risk.OptionExitActionProfitTake:
		// The take shares the trail's bucket and key, so the next refresh
		// carries the same high water whichever of the two was published.
		bucket = rpc.TradeProposalBucketTrailingStop
		reason = fmt.Sprintf("profit trail from the high water of %.2f was hit", decision.HighWater)
	default:
		if decision.Measured {
			reason = heldReason(decision, cfg, dte)
		}
	}
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}
	p := proposalrow.New(policy, status, sources, now, bucket, row, action, qty, rpc.OrderPositionEffectClose, reason)
	p.Contract.MinTick = minTick
	p.TIF = cfg.EffectiveTIF()
	p.LimitPrice = nil
	p.Score = math.Abs(row.MarketValue)
	p.OptionExit = &rpc.TradeProposalOptionExit{
		Kind: nonEmptyString(decision.Action, "review"), Intent: intentState(cfg, row.ConID, now), EconomicRole: economicRole,
		DTE: dte, MinDTE: cfg.MinDTE, ExpiryCloseDTE: rulebook.RunwayActDTE, LossExitPct: lossExitPct, ProfitArmGainPct: cfg.ProfitArmGainPct,
		LockedGainPct: cfg.LockedGainPct, ProfitTrailPct: cfg.DefaultPct, MinTrailPct: cfg.MinPct,
		MaxTrailPct: cfg.MaxPct, MaxSpreadPctOfMid: cfg.MaxSpreadPctOfMid, MinTrailAbs: cfg.MinTrailAbs,
		SpreadMultiple: cfg.SpreadMultiple, Method: "fresh_bid_vs_multiplier_adjusted_cost",
	}
	if positiveFinite(decision.CostPremium) {
		p.OptionExit.CostBasisPremium = cloneFloat64Ptr(&decision.CostPremium)
	}
	if positiveFinite(decision.ReferencePrice) {
		p.OptionExit.ReferencePrice = cloneFloat64Ptr(&decision.ReferencePrice)
		// A held row was measured; only an unmeasured one has no return.
		if decision.Action != "" || decision.Measured {
			p.OptionExit.ReturnPct = cloneFloat64Ptr(&decision.ReturnPct)
		}
	}
	if positiveFinite(decision.Underlying) {
		p.OptionExit.UnderlyingPrice = cloneFloat64Ptr(&decision.Underlying)
	}
	if positiveFinite(decision.HighWater) {
		p.OptionExit.HighWaterPerShare = cloneFloat64Ptr(&decision.HighWater)
	}
	if remainder > 0 || qty <= 0 {
		block(&p, "whole_contract_quantity_required", "option exits require a positive whole-contract position quantity")
	}
	for _, code := range decision.Blockers {
		block(&p, code, blockerMessage(code, cfg))
	}
	if decision.Action == "" {
		// A measured row held back by a later rule names that rule; only an
		// unmeasured row reports incomplete evidence.
		if !decision.Measured {
			block(&p, "option_exit_measurement_unavailable", "exact-contract option exit evidence is incomplete; no threshold or order may be inferred")
		}
		p.LimitPrice = nil
		return p, true
	}
	switch decision.Action {
	case risk.OptionExitActionLoss:
		p.Details = append(p.Details,
			fmt.Sprintf("rulebook_loss_exit=%.1f%% from multiplier-adjusted cost on fresh bid", lossExitPct),
			"order=DAY patient midpoint limit; may remain unfilled; no resting loss stop and no overnight loss guarantee")
		return p, true
	case risk.OptionExitActionExpiryClose:
		right := "call"
		if strings.EqualFold(strings.TrimSpace(row.Right), "P") {
			right = "put"
		}
		p.Details = append(p.Details,
			fmt.Sprintf("expiry_close: %s strike %g, underlying %.2f from the exact-contract risk receipt; %d DTE, at or below the Rulebook expiry act level of %d", right, row.Strike, decision.Underlying, dte, rulebook.RunwayActDTE),
			"order=DAY patient midpoint limit; may remain unfilled, and an unfilled in-the-money option can still be exercised at expiry")
		return p, true
	case risk.OptionExitActionProfitTake:
		p.Details = append(p.Details,
			fmt.Sprintf("profit_trail: high_water=%.2f trail=%.2f (%.1f%%) stop=%.2f locks %+.1f%% over cost; the fresh bid %.2f is at or below the stop", decision.HighWater, decision.TrailAmount, decision.TrailPct, decision.InitialStop, decision.InitialLockPct, decision.ReferencePrice),
			"order=DAY patient midpoint limit close, because a broker trail placed now would trigger on arrival; may remain unfilled")
		return p, true
	}

	// The trail's distance, native percentage and initial stop are measured
	// from its high water, the fresh bid unless a higher mark was carried.
	trailRef := decision.HighWater
	if !positiveFinite(trailRef) {
		trailRef = decision.ReferencePrice
	}
	trailAmount := orderprice.CeilToTick(decision.TrailAmount, orderprice.StopTick(p.Contract, trailRef))
	chosenPct := 0.0
	if trailRef > 0 {
		chosenPct = trailAmount / trailRef * 100
	}
	orderprice.ApplyPercentTrail(&p, cfg.OrderType, chosenPct, trailAmount, trailRef, rpc.OrderActionSell, cfg.LimitOffsetAbs)
	initialLockPct := 0.0
	if decision.CostPremium > 0 && p.Trail != nil {
		initialLockPct = (p.Trail.InitialStopPrice/decision.CostPremium - 1) * 100
		p.OptionExit.InitialLockedGainPct = cloneFloat64Ptr(&initialLockPct)
	}
	if p.Trail == nil || !risk.OptionExitLockedGainMet(decision.CostPremium, p.Trail.InitialStopPrice, cfg.LockedGainPct) {
		block(&p, "option_trail_locked_gain_not_met", fmt.Sprintf("rounded initial stop must retain at least %.1f%% over cost; wider spread/tick floors cannot weaken that invariant", cfg.LockedGainPct))
	}
	if !risk.OptionExitTrailPctWithinBounds(trailRef, trailAmount, cfg.MinPct, cfg.MaxPct) {
		block(&p, "option_trail_outside_policy_bounds", fmt.Sprintf("rounded premium trail must stay within the %.1f%% to %.1f%% approved range", cfg.MinPct, cfg.MaxPct))
	}
	referenceSource := "bid"
	if trailRef > decision.ReferencePrice {
		referenceSource = "high_water"
	}
	p.TrailSizing = &rpc.TradeProposalTrailSizing{
		Method: "option-profit-lock-v1", Version: "option-profit-lock-v1", SelectedBy: trailSelectedBy(cfg, decision),
		ReferencePrice: cloneFloat64Ptr(&trailRef), ReferenceSource: referenceSource, ReferenceAsOf: row.PriceAt,
		PolicyMinPct: cfg.MinPct, PolicyDefaultPct: cfg.DefaultPct, PolicyMaxPct: cfg.MaxPct,
		ChosenPct: chosenPct, ChosenAmount: cloneFloat64Ptr(&trailAmount), InitialStopPrice: cloneFloat64Ptr(&p.Trail.InitialStopPrice),
		SpreadPct: cloneFloat64Ptr(&decision.SpreadPctOfMid), SpreadMultiplier: cloneFloat64Ptr(&cfg.SpreadMultiple), AsOf: now,
	}
	p.Details = append(p.Details,
		orderprice.PremiumTrailDetail(chosenPct, p.Trail, p.Contract.Currency),
		fmt.Sprintf("profit_arm=+%.1f%% locked_gain>=+%.1f%% initial=+%.1f%%", cfg.ProfitArmGainPct, cfg.LockedGainPct, initialLockPct),
		orderprice.TIFDetail(p.TIF, true))
	if referenceSource == "high_water" {
		p.Details = append(p.Details, fmt.Sprintf("high_water=%.2f carried from the last published row (fresh bid %.2f); it resets when the cost basis or quantity changes, when a refresh cannot measure this option, and on a daemon restart", trailRef, decision.ReferencePrice))
	}
	return p, true
}

// heldReason explains a measured row that a later rule holds back:
// the profit trail below its DTE floor, or an expiry window whose moneyness
// cannot be read.
func heldReason(decision risk.OptionExitDecision, cfg policyfiles.TrailOption, dte int) string {
	switch {
	case slices.Contains(decision.Blockers, "option_expiry_underlying_unavailable"):
		return fmt.Sprintf("option is %d days from expiry and its underlying price is unavailable; Canary cannot tell whether it is in the money", dte)
	case slices.Contains(decision.Blockers, "option_exit_min_dte"):
		return fmt.Sprintf("directional option is %+.1f%% versus cost; the profit trail needs at least %d DTE (%d left) while the loss exit still applies until expiry", decision.ReturnPct, cfg.MinDTE, dte)
	default:
		return "option exit needs review; current intent or exact-contract evidence is incomplete"
	}
}

// Blocker codes for an exact option quote that was requested and never read.
// They lead the quote requirements the failure leaves unmet, so a broker
// outage does not read as a missing market.
const (
	QuoteBrokerUnavailable = "option_quote_broker_unavailable"
	QuoteRequestFailed     = "option_quote_request_failed"
)

// leadWithQuoteFailure puts the reason no quote was read ahead of every
// other blocker. The quote requirements it leaves unmet stay in the payload
// for adapters that classify on them.
func leadWithQuoteFailure(p *rpc.TradeProposal, code string, cfg policyfiles.TrailOption) {
	if p == nil || code == "" {
		return
	}
	p.State = rpc.TradeProposalStateBlocked
	p.Blockers = slices.Insert(p.Blockers, 0, rpc.TradingBlocker{Code: code, Message: blockerMessage(code, cfg), Action: blockerAction(code)})
}

// WithoutQuote is a row whose exact quote was not read.
func WithoutQuote(row rpc.PositionView) rpc.PositionView {
	row.OptionBid = nil
	row.OptionAsk = nil
	row.DataType = ""
	row.PriceAt = time.Time{}
	row.PriceAsOf = ""
	row.Stale = true
	row.StaleReason = "exact option quote unavailable"
	row.SessionContext = nil
	return row
}

// RowContext is what one row's evaluation needs beyond the position:
// its resolved purpose, grouping and role, whether a quote was requested, the
// Rulebook's loss line and expiry act level, the fresh underlying price from
// this refresh's exact evidence and the profit trail's carried high water.
type RowContext struct {
	DirectionalIntent bool
	Standalone        bool
	RoleAllowed       bool
	// quoteSkipped means the engine requested no broker quote for this row.
	quoteSkipped   bool
	LossExitPct    float64
	ExpiryCloseDTE int
	underlying     float64
	highWater      risk.OptionExitHighWater
}

// Evaluate applies the exit rules to one option.
func Evaluate(cfg policyfiles.TrailOption, row rpc.PositionView, now time.Time, rc RowContext) risk.OptionExitDecision {
	dte := rowDTE(row, now)
	sessionOpen := marketcal.USOptionsOpen(now)
	if row.SessionContext != nil {
		sessionOpen = row.SessionContext.IsOpen
	}
	in := risk.OptionExitInput{
		ConID: row.ConID, Quantity: row.Quantity, Multiplier: row.Multiplier, AvgCost: row.AvgCost,
		DTE: dte, DirectionalIntent: rc.DirectionalIntent, Standalone: rc.Standalone, EconomicRoleAllowed: rc.RoleAllowed,
		QuoteLive: rpc.IsLiveDataType(row.DataType), QuoteFresh: !row.Stale && !row.PriceAt.IsZero(),
		SessionOpen: sessionOpen, QuoteSkipped: rc.quoteSkipped,
		Right: row.Right, Strike: row.Strike, Underlying: rc.underlying, CarriedHighWater: rc.highWater,
	}
	if row.OptionBid != nil {
		in.Bid = *row.OptionBid
	}
	if row.OptionAsk != nil {
		in.Ask = *row.OptionAsk
	}
	return risk.EvaluateOptionExit(in, risk.OptionExitPolicy{
		MinDTE: cfg.MinDTE, LossExitPct: rc.LossExitPct, ProfitArmGainPct: cfg.ProfitArmGainPct,
		ProfitTrailPct: cfg.DefaultPct, LockedGainPct: cfg.LockedGainPct, MinTrailPct: cfg.MinPct,
		MaxTrailPct: cfg.MaxPct, MaxSpreadPctOfMid: cfg.MaxSpreadPctOfMid,
		MinTrailAbs: cfg.MinTrailAbs, SpreadMultiple: cfg.SpreadMultiple, ExpiryCloseDTE: rc.ExpiryCloseDTE,
	})
}

// trailKey is the key a long leg's profit trail and profit take
// publish under: the trailing-stop bucket's sell close of the exact contract.
func trailKey(row rpc.PositionView) string {
	return proposalrow.Key(rpc.TradeProposalBucketTrailingStop, orderbook.HeldContract(row, orderbook.WireSecType(row.SecType)), rpc.OrderActionSell)
}

func block(p *rpc.TradeProposal, code, message string) {
	proposalrow.Block(p, code, message)
	for i := range p.Blockers {
		if p.Blockers[i].Code == code {
			p.Blockers[i].Action = blockerAction(code)
		}
	}
}

func blockerAction(code string) string {
	switch code {
	case "directional_intent_required":
		return "Operator: confirm whether this exact option is a directional trade or portfolio protection; record directional intent only if that is its actual purpose."
	case "standalone_option_required":
		return "Operator: review the legs together. Only current independent-exit declarations for both exact long legs can resolve an inferred pair; confirmed strategy lineage and unresolved grouping still require the strategy workflow."
	case "directional_role_not_confirmed":
		return "Canary needs fresh broker Greeks tied to each exact contract and a complete portfolio exposure check. Shared Greeks or another intent approval cannot clear this blocker."
	case "long_option_required":
		return "Review this short option through the strategy or short-position workflow; the approved option exit policy covers long positions only."
	case "exact_contract_required", "whole_contract_quantity_required", "option_cost_basis_unavailable", "option_numeric_input_invalid":
		return "Refresh broker positions and resolve the missing or invalid contract, quantity or cost evidence before considering an exit."
	case QuoteBrokerUnavailable:
		return "This says nothing about the contract's market. Canary reads the quote again on its next refresh once the broker connection is ready; `canary status` shows the connection."
	case QuoteRequestFailed:
		return "Canary requests the quote again on its next refresh. If this repeats while the options session is open, check `canary status` and the options market-data subscription; a contract without a two-sided market stays blocked."
	case "live_option_quote_required", "fresh_option_quote_required", "two_sided_option_quote_required", "option_spread_too_wide":
		return "Once intent is current, refresh during the listed-options session with live two-sided quotes for this exact contract. Canary must verify freshness and spread."
	case "option_rth_closed":
		return "Re-evaluate when the regular listed-options session opens; a closed-market review does not establish an executable exit."
	case "option_exit_min_dte":
		return "Nothing to fix: the profit trail needs its approved minimum DTE, and the loss exit still applies until expiry. Close the position yourself if you want to keep the gain now."
	case "option_expiry_underlying_unavailable":
		return "Canary reads the underlying price from the exact-contract risk data it collects for the whole book during the options session; refresh once that data is complete. Until then, check yourself whether the option is in the money before it expires."
	case "option_trail_outside_policy_bounds", "option_trail_locked_gain_not_met":
		return "Review an alternative exit. Current spread and tick constraints cannot produce the approved profit trail; do not widen its limits automatically."
	case "option_exit_policy_invalid":
		return "Correct the invalid option policy before refreshing proposals; do not substitute unapproved numeric defaults."
	default:
		return "Resolve the specific blockers above and refresh proposals. This review row is not a measured action, a working stop or permission to trade."
	}
}

func blockerMessage(code string, cfg policyfiles.TrailOption) string {
	switch code {
	case "exact_contract_required":
		return "option exits require a positive exact broker contract id"
	case "directional_intent_required":
		return "option purpose is not confirmed by a current exact-contract directional declaration (missing, future or expired)"
	case "standalone_option_required":
		return "option belongs to or may belong to a multi-leg strategy; close it through the strategy workflow"
	case "directional_role_not_confirmed":
		return "exact-contract risk evidence has not confirmed directional exposure; current shared Greeks cannot establish this role, and declared intent alone cannot authorize removing possible protection"
	case "long_option_required":
		return "option exit V1 supports long option positions only"
	case "whole_contract_quantity_required":
		return "option exits require a positive whole-contract position quantity"
	case "option_exit_min_dte":
		return fmt.Sprintf("the profit trail requires at least %d calendar DTE; the loss exit still applies up to and including expiry day", cfg.MinDTE)
	case "option_expiry_underlying_unavailable":
		return "the option is inside the Rulebook expiry window, but no fresh underlying price from this refresh's exact-contract evidence shows whether it is in the money"
	case "option_cost_basis_unavailable":
		return "option exit requires positive multiplier-adjusted broker cost basis"
	case QuoteBrokerUnavailable:
		return "no option quote was read: the broker connection changed or was not ready"
	case QuoteRequestFailed:
		return fmt.Sprintf("no option quote was read: the exact-contract request failed or no two-sided quote arrived within %s", QuoteTimeout)
	case "live_option_quote_required":
		return "option exit requires live option market data"
	case "fresh_option_quote_required":
		return "option exit requires a fresh timestamped option quote"
	case "option_rth_closed":
		return "option exit proposals require the regular listed-options session to be open"
	case "two_sided_option_quote_required":
		return "option exit requires a positive two-sided option bid/ask"
	case "option_spread_too_wide":
		return fmt.Sprintf("option spread exceeds the %.1f%% of mid outer data-quality limit", cfg.MaxSpreadPctOfMid)
	case "option_trail_outside_policy_bounds":
		return fmt.Sprintf("computed premium trail falls outside the %.1f%% to %.1f%% policy bounds", cfg.MinPct, cfg.MaxPct)
	case "option_trail_locked_gain_not_met":
		return fmt.Sprintf("initial trail stop must retain at least %.1f%% over cost after spread and tick floors", cfg.LockedGainPct)
	case "option_numeric_input_invalid":
		return "option exit received a non-finite position, cost, or quote value and is blocked"
	case "option_exit_policy_invalid":
		return "option exit policy contains a non-finite numeric value and is blocked"
	default:
		return "option exit policy requirement is not satisfied"
	}
}

func trailSelectedBy(cfg policyfiles.TrailOption, decision risk.OptionExitDecision) string {
	const eps = 1e-9
	reference := decision.HighWater
	if !positiveFinite(reference) {
		reference = decision.ReferencePrice
	}
	defaultAmount := reference * cfg.DefaultPct / 100
	spreadFloor := cfg.SpreadMultiple * decision.SpreadAbs
	if spreadFloor > defaultAmount+eps && spreadFloor >= cfg.MinTrailAbs-eps {
		return "spread_floor"
	}
	if cfg.MinTrailAbs > defaultAmount+eps && cfg.MinTrailAbs >= spreadFloor-eps {
		return "absolute_floor"
	}
	return "policy_default"
}
