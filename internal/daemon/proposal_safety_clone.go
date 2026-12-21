// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

func proposalOrderPreviewParams(prop rpc.TradeProposal, qty, timeoutMs int) rpc.OrderPreviewParams {
	orderType := strings.ToUpper(strings.TrimSpace(prop.OrderType))
	if orderType == "" {
		orderType = rpc.OrderTypeLMT
	}
	strategy := rpc.OrderStrategyPatientLimit
	if orderType == rpc.OrderTypeTRAIL || orderType == rpc.OrderTypeTRAILLIMIT {
		strategy = rpc.OrderStrategyBrokerTrail
	}
	trail := cloneTrailSpec(prop.Trail)
	params := rpc.OrderPreviewParams{Action: prop.Action, Contract: prop.Contract, Quantity: qty, OrderType: orderType, Trail: trail, TriggerMethod: proposalTriggerMethod(prop), Strategy: strategy, TIF: proposalTIF(prop), OutsideRTH: prop.OutsideRTH, TimeoutMs: timeoutMs, Source: proposalOrderSource,
		Bond: cashSweepOrderTerms(prop), FX: currencyLevelingOrderTerms(prop)}
	if prop.Bucket == rpc.TradeProposalBucketStrategyRebalance && prop.Core != nil {
		// The entry's own row: the mandate gate places its units in the
		// entry's sleeve (strategy_placement.go), never by contract alone.
		params.RegisterEntry = prop.Core.Strategy
	}
	if isIndexFutureContract(prop.Contract) {
		// The reduction's close of the hedge: at the ask, the mirror of the
		// sale at the bid, and the only way the future's path prices a limit.
		params.Strategy, params.Allowance = rpc.OrderStrategyAllowanceLimit, &rpc.OrderAllowanceLimit{}
	}
	return params
}

// proposalTIF normalizes a proposal's TIF for preview params and the
// drift gate; proposals persisted before the field existed mean DAY.
func proposalTIF(prop rpc.TradeProposal) string {
	tif := strings.ToUpper(strings.TrimSpace(prop.TIF))
	if tif == "" {
		return rpc.OrderTIFDay
	}
	return tif
}

func proposalTriggerMethod(prop rpc.TradeProposal) int {
	if prop.TriggerMethod != rpc.OrderTriggerMethodDefault {
		return prop.TriggerMethod
	}
	if isTrailOrderType(prop.OrderType) && trailTriggerDefaultsToLast(prop.Contract) {
		return rpc.OrderTriggerMethodLast
	}
	return rpc.OrderTriggerMethodDefault
}

// trailingStopTIFDetail spells out the lifetime consequence of the bucket
// TIF on the proposal itself, where the operator reviews it.
func trailingStopTIFDetail(tif string, optionPremiumTrail bool) string {
	if strings.EqualFold(tif, rpc.OrderTIFGTC) {
		if optionPremiumTrail {
			return "tif=GTC: stop persists until filled or cancelled; theta decay alone walks the premium into the stop eventually"
		}
		return "tif=GTC: stop persists across sessions until filled or cancelled"
	}
	if optionPremiumTrail {
		return "tif=DAY: option trail expires at the session close and provides no overnight order; GTC is unsupported in option-exit V1"
	}
	return "tif=DAY: stop expires at the session close and does not cover overnight gaps; set tif = \"GTC\" in [buckets.trailing_stop] to persist"
}

func selectedProposalQty(prop rpc.TradeProposal, requested int) int {
	if requested <= 0 {
		return prop.Quantity
	}
	return max(1, min(requested, prop.MaxQuantity))
}

// cashAdmission is a cash row's typed bounds, checked against its preview.
type cashAdmission interface {
	previewBlockers(preview *rpc.OrderPreviewResult) []rpc.TradingBlocker
}

// cashAuthorityAdmission returns the typed bounds the [cash] authority admits
// prop under: a currency_leveling conversion, whose effect on the pair says
// nothing about a currency balance, or a cash_sweep bill buy, which still
// spends cash when it covers a short, so its reserve and fee checks always
// run. Anything else is not a cash admission.
func cashAuthorityAdmission(prop rpc.TradeProposal) (cashAdmission, bool) {
	if x, ok := currencyLevelingReduceException(prop); ok {
		return x, true
	}
	if x, ok := cashSweepOpenException(prop); ok {
		return x, true
	}
	return nil, false
}

// closeReduceBlockers is protection's check: the row and its preview close or
// reduce a position, and a conversion is never protection.
func closeReduceBlockers(prop rpc.TradeProposal, preview *rpc.OrderPreviewResult) []rpc.TradingBlocker {
	var out []rpc.TradingBlocker
	if !proposalCloseReduceEffect(prop.PositionEffect) {
		out = append(out, rpc.TradingBlocker{Code: "proposal_effect_not_close_reduce", Message: fmt.Sprintf("proposal effect %q is not close/reduce", prop.PositionEffect), Action: "Refresh proposals so the daemon can rebuild a close/reduce-only recommendation."})
	}
	switch {
	case strings.EqualFold(preview.Draft.Contract.SecType, "CASH") || strings.EqualFold(prop.SecType, "CASH"):
		out = append(out, rpc.TradingBlocker{Code: "preview_effect_not_close_reduce", Message: "a conversion passes only as a currency_leveling row inside its bounds, under the [cash] authority", Action: "Refresh proposals and preview a currency_leveling row."})
	case proposalCloseReduceEffect(preview.Position.Effect):
	default:
		out = append(out, rpc.TradingBlocker{Code: "preview_effect_not_close_reduce", Message: fmt.Sprintf("preview effect %q is not close/reduce", preview.Position.Effect), Action: "Refresh positions and preview again; proposal submit cannot open, increase, or flip exposure."})
	}
	return out
}

func proposalPreviewSafetyBlockers(prop rpc.TradeProposal, preview *rpc.OrderPreviewResult) []rpc.TradingBlocker {
	var blockers []rpc.TradingBlocker
	add := func(code, message, action string) {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{Code: code, Message: message, Action: action})
	}
	if preview == nil {
		add("proposal_preview_missing", "proposal preview result is unavailable", "Refresh and preview the proposal again before submit.")
		return blockers
	}
	// Protection is close-or-reduce only. A cash row the [cash] authority
	// admits, the sweep's bill buy (decision O1) or a leveling conversion,
	// is judged by its own typed
	// bounds instead (cash_sweep_orders.go, currency_leveling_orders.go),
	// and so is the core sleeve's buy of its own contract within its sized
	// quantity (core_rebalance.go, core-sleeve.md review S4); everything
	// else, a sweep redemption and a core sale included, by close/reduce.
	if admitted, ok := cashAuthorityAdmission(prop); ok {
		for _, b := range admitted.previewBlockers(preview) {
			add(b.Code, b.Message, b.Action)
		}
	} else if x, ok := coreOpenExceptionFor(prop); ok {
		for _, b := range x.previewBlockers(preview) {
			add(b.Code, b.Message, b.Action)
		}
	} else {
		for _, b := range closeReduceBlockers(prop, preview) {
			add(b.Code, b.Message, b.Action)
		}
	}
	// BOND is admitted for a cash_sweep row's own bill only, and a bill buy
	// only while the broker's WhatIf agrees with its assumed unit.
	if !(proposalSupportedSecType(prop.SecType) && proposalSupportedSecType(preview.Draft.Contract.SecType)) && !hedgeCloseAdmitted(prop, preview) && !cashSweepBondAdmitted(prop, preview) && !currencyLevelingAdmitted(prop, preview) {
		add("unsupported_security_type", "protection proposals support single-leg STK/ETF/OPT orders, BOND only for a cash_sweep row's own bill, CASH only for a currency_leveling row's own conversion and FUT only for the mandate reduction's buy-back of the index hedge", "Use a manual workflow for unsupported instruments.")
	}
	if b, mismatch, _ := cashSweepBillUnitCheck(prop, preview); mismatch {
		add(b.Code, b.Message, b.Action)
	}
	for _, b := range cashSweepPreviewNotionalBlockers(prop, preview) {
		add(b.Code, b.Message, b.Action)
	}
	for _, b := range cashSweepEconomicsBlockers(prop, preview) {
		add(b.Code, b.Message, b.Action)
	}
	if !proposalSupportedOrderType(preview.Draft.OrderType) {
		add("unsupported_order_type", fmt.Sprintf("proposal order type %q is not supported", preview.Draft.OrderType), "Refresh proposals and preview a supported close/reduce order.")
	}
	previewTIF := strings.ToUpper(strings.TrimSpace(preview.Draft.TIF))
	switch {
	case previewTIF != rpc.OrderTIFDay && previewTIF != rpc.OrderTIFGTC:
		add("unsupported_tif", fmt.Sprintf("proposal time-in-force %q is not DAY or GTC", preview.Draft.TIF), "Refresh proposals and preview a supported time-in-force.")
	case previewTIF != proposalTIF(prop):
		add("tif_drift", fmt.Sprintf("preview time-in-force %q does not match proposal time-in-force %q", preview.Draft.TIF, proposalTIF(prop)), "Refresh proposals and preview again.")
	}
	if strings.EqualFold(preview.Draft.Contract.SecType, "OPT") && preview.Draft.OutsideRTH {
		add("option_outside_rth", "option protection proposals must not request outside_rth", "Refresh proposals and preview during the supported option session.")
	}
	if preview.Draft.Quantity <= 0 || preview.Draft.Quantity > prop.MaxQuantity {
		add("quantity_outside_position", fmt.Sprintf("proposal preview quantity %d exceeds close/reduce cap %d", preview.Draft.Quantity, prop.MaxQuantity), "Refresh positions and preview a quantity within the current position.")
	}
	if prop.OptionExit != nil && preview.Draft.Quantity != prop.MaxQuantity {
		add("option_exit_full_quantity_required", fmt.Sprintf("option exit preview quantity %d does not equal the full exact-contract quantity %d", preview.Draft.Quantity, prop.MaxQuantity), "Refresh positions and preview the full exact-contract option exit.")
	}
	if prop.OptionExit != nil {
		before := preview.Position.Before
		full := !math.IsNaN(before) && !math.IsInf(before, 0) && before > 0 &&
			math.Abs(before-math.Round(before)) <= 1e-9 && int(math.Round(before)) == preview.Draft.Quantity &&
			preview.Draft.Quantity == prop.MaxQuantity && preview.Position.Effect == rpc.OrderPositionEffectClose
		if !full {
			add("option_exit_fresh_full_close_required", "fresh preview evidence does not prove a full close of the current long exact-contract position", "Refresh positions and preview the full exact-contract close again.")
		}
		if !sameOptionExitContract(prop.Contract, preview.Draft.Contract) {
			add("option_exit_contract_drift", "preview exact contract does not match the option-exit proposal", "Refresh proposals and preview the exact contract again.")
		}
		for _, blocker := range optionExitPreviewDecisionBlockers(prop, preview) {
			add(blocker.Code, blocker.Message, blocker.Action)
		}
	}
	if !strings.EqualFold(preview.Draft.Action, prop.Action) {
		add("action_drift", fmt.Sprintf("preview action %q does not match proposal action %q", preview.Draft.Action, prop.Action), "Refresh proposals and preview again.")
	}
	expectedTriggerMethod := proposalTriggerMethod(prop)
	if preview.Draft.TriggerMethod != expectedTriggerMethod {
		add("trigger_method_drift", fmt.Sprintf("preview trigger_method %d does not match proposal trigger_method %d", preview.Draft.TriggerMethod, expectedTriggerMethod), "Refresh proposals and preview again.")
	}
	propOrderType := strings.ToUpper(strings.TrimSpace(prop.OrderType))
	if propOrderType == "" {
		propOrderType = rpc.OrderTypeLMT
	}
	if strings.ToUpper(strings.TrimSpace(preview.Draft.OrderType)) != propOrderType {
		add("order_type_drift", fmt.Sprintf("preview order type %q does not match proposal order type %q", preview.Draft.OrderType, prop.OrderType), "Refresh proposals and preview again.")
	}
	if isTrailOrderType(preview.Draft.OrderType) {
		switch {
		case prop.Trail == nil:
			add("proposal_trail_missing", "proposal is missing broker-side trail fields", "Refresh proposals and preview again.")
		case preview.Draft.Trail == nil:
			add("trail_missing", "proposal preview is missing broker-side trail fields", "Refresh proposals and preview again.")
		default:
			for _, blocker := range proposalTrailDriftBlockers(prop.Trail, preview.Draft.Trail) {
				add(blocker.Code, blocker.Message, blocker.Action)
			}
		}
	}
	if strings.TrimSpace(preview.Draft.Source) != proposalOrderSource {
		add("source_drift", "proposal preview source does not match the protection proposal engine", "Refresh proposals and preview again.")
	}
	return blockers
}

func optionExitPreviewDecisionBlockers(prop rpc.TradeProposal, preview *rpc.OrderPreviewResult) []rpc.TradingBlocker {
	if prop.OptionExit == nil || preview == nil {
		return nil
	}
	var blockers []rpc.TradingBlocker
	add := func(code, message string) {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{
			Code: code, Message: message,
			Action: "Refresh proposals and preview again from current exact-contract evidence.",
		})
	}
	exit := prop.OptionExit
	quote := preview.Quote
	quantity := preview.Position.Before
	multiplier := preview.Position.Multiplier
	costPremium := 0.0
	if multiplier > 0 && preview.Position.AverageCost > 0 &&
		!math.IsNaN(preview.Position.AverageCost) && !math.IsInf(preview.Position.AverageCost, 0) {
		costPremium = preview.Position.AverageCost / float64(multiplier)
	}
	sessionOpen := quote.SessionContext != nil && quote.SessionContext.IsOpen
	// The newer quote and position are re-evaluated against the moneyness
	// evidence and the high water the proposal was generated with; a changed
	// cost basis or quantity drops that high water, as at generation.
	in := risk.OptionExitInput{
		ConID: preview.Draft.Contract.ConID, Quantity: quantity, Multiplier: multiplier,
		AvgCost: preview.Position.AverageCost, DTE: exit.DTE,
		DirectionalIntent: true, Standalone: true, EconomicRoleAllowed: true,
		QuoteLive: rpc.IsLiveDataType(quote.DataType), QuoteFresh: !quote.Stale && !quote.PriceAt.IsZero(),
		SessionOpen: sessionOpen, Right: preview.Draft.Contract.Right, Strike: preview.Draft.Contract.Strike,
	}
	if quote.Bid != nil {
		in.Bid = *quote.Bid
	}
	if quote.Ask != nil {
		in.Ask = *quote.Ask
	}
	if exit.UnderlyingPrice != nil {
		in.Underlying = *exit.UnderlyingPrice
	}
	if exit.HighWaterPerShare != nil && exit.CostBasisPremium != nil {
		in.CarriedHighWater = risk.OptionExitHighWater{PerShare: *exit.HighWaterPerShare, CostPremium: *exit.CostBasisPremium, Quantity: prop.PositionQuantity}
	}
	decision := risk.EvaluateOptionExit(in, risk.OptionExitPolicy{
		MinDTE: exit.MinDTE, LossExitPct: exit.LossExitPct, ProfitArmGainPct: exit.ProfitArmGainPct,
		ProfitTrailPct: exit.ProfitTrailPct, LockedGainPct: exit.LockedGainPct,
		MinTrailPct: exit.MinTrailPct, MaxTrailPct: exit.MaxTrailPct,
		MaxSpreadPctOfMid: exit.MaxSpreadPctOfMid, MinTrailAbs: exit.MinTrailAbs,
		SpreadMultiple: exit.SpreadMultiple, ExpiryCloseDTE: exit.ExpiryCloseDTE,
	})
	if exit.CostBasisPremium == nil || !floatEqual(*exit.CostBasisPremium, costPremium) {
		add("option_exit_cost_basis_changed", "fresh exact-contract average cost no longer matches the proposal")
		return blockers
	}
	if len(decision.Blockers) > 0 {
		add("option_exit_preview_policy_blocked", "fresh preview quote or position no longer satisfies option-exit policy")
		return blockers
	}
	if decision.Action != exit.Kind {
		add("option_exit_threshold_changed", "fresh preview evidence no longer selects the proposal's option-exit action")
		return blockers
	}
	if decision.Action != risk.OptionExitActionProfitTrail {
		return blockers
	}
	if preview.Draft.Trail == nil || preview.Draft.Trail.TrailingPercent == nil || preview.Draft.Trail.TrailingAmount != nil {
		add("option_exit_preview_trail_missing", "fresh preview is missing the approved native percentage premium trail")
		return blockers
	}
	// The trail is measured from its high water, as at generation.
	trailRef := decision.HighWater
	tick := trailMinimumTick(preview.Draft.Contract, trailRef)
	expectedAmount := ceilPriceToTick(decision.TrailAmount, tick)
	expectedPct := expectedAmount / trailRef * 100
	expectedStop := trailingStopInitialPriceForContract(prop.Action, trailRef, expectedAmount, preview.Draft.Contract)
	if !risk.OptionExitTrailPctWithinBounds(trailRef, expectedAmount, exit.MinTrailPct, exit.MaxTrailPct) {
		add("option_trail_outside_policy_bounds", "fresh rounded broker trail is outside the approved percentage range")
	}
	if !risk.OptionExitLockedGainMet(decision.CostPremium, expectedStop, exit.LockedGainPct) {
		add("option_trail_locked_gain_not_met", "fresh rounded broker trail no longer preserves the approved locked gain")
	}
	if !floatEqual(*preview.Draft.Trail.TrailingPercent, expectedPct) ||
		!floatEqual(preview.Draft.Trail.InitialStopPrice, expectedStop) {
		add("option_exit_quote_drift", "fresh exact-contract quote changes the approved trail percentage or initial stop")
	}
	return blockers
}

func proposalTrailDriftBlockers(proposal, preview *rpc.OrderTrailSpec) []rpc.TradingBlocker {
	var blockers []rpc.TradingBlocker
	add := func(code, message string) {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{
			Code:    code,
			Message: message,
			Action:  "Refresh proposals and preview again before submitting a broker-managed stop.",
		})
	}
	if !strings.EqualFold(strings.TrimSpace(proposal.OffsetType), strings.TrimSpace(preview.OffsetType)) {
		add("trail_offset_type_drift", fmt.Sprintf("preview trail offset type %q does not match proposal offset type %q", preview.OffsetType, proposal.OffsetType))
	}
	if !floatPtrEqual(proposal.TrailingPercent, preview.TrailingPercent) {
		add("trail_percent_drift", "preview trailing_percent does not match proposal trailing_percent")
	}
	if !floatPtrEqual(proposal.TrailingAmount, preview.TrailingAmount) {
		add("trail_amount_drift", "preview trailing_amount does not match proposal trailing_amount")
	}
	if !floatPtrEqual(proposal.LimitOffset, preview.LimitOffset) {
		add("trail_limit_offset_drift", "preview limit_offset does not match proposal limit_offset")
	}
	if !floatEqual(proposal.InitialStopPrice, preview.InitialStopPrice) {
		add("trail_initial_stop_drift", "preview initial_stop_price does not match proposal initial_stop_price")
	}
	return blockers
}

func floatPtrEqual(a, b *float64) bool {
	switch {
	case a == nil && b == nil:
		return true
	case a == nil || b == nil:
		return false
	default:
		return math.Abs(*a-*b) < 1e-9
	}
}

func floatEqual(a, b float64) bool {
	return math.Abs(a-b) < 1e-9
}

func proposalSupportedOrderType(orderType string) bool {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeLMT, rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return true
	default:
		return false
	}
}

func isTrailOrderType(orderType string) bool {
	switch strings.ToUpper(strings.TrimSpace(orderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return true
	default:
		return false
	}
}

func cloneTrailSpec(in *rpc.OrderTrailSpec) *rpc.OrderTrailSpec {
	if in == nil {
		return nil
	}
	out := *in
	out.TrailingPercent = cloneFloat64Ptr(in.TrailingPercent)
	out.TrailingAmount = cloneFloat64Ptr(in.TrailingAmount)
	out.LimitOffset = cloneFloat64Ptr(in.LimitOffset)
	return &out
}

func cloneTrailSizing(in *rpc.TradeProposalTrailSizing) *rpc.TradeProposalTrailSizing {
	if in == nil {
		return nil
	}
	out := *in
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	out.ChosenAmount = cloneFloat64Ptr(in.ChosenAmount)
	out.InitialStopPrice = cloneFloat64Ptr(in.InitialStopPrice)
	out.ATR14 = cloneFloat64Ptr(in.ATR14)
	out.ATRPct = cloneFloat64Ptr(in.ATRPct)
	out.ATRMultiplier = cloneFloat64Ptr(in.ATRMultiplier)
	out.ATRCandidatePct = cloneFloat64Ptr(in.ATRCandidatePct)
	out.SpreadPct = cloneFloat64Ptr(in.SpreadPct)
	out.SpreadMultiplier = cloneFloat64Ptr(in.SpreadMultiplier)
	out.SpreadFloorPct = cloneFloat64Ptr(in.SpreadFloorPct)
	out.MissingReasons = append([]string(nil), in.MissingReasons...)
	return &out
}

func cloneOptionExit(in *rpc.TradeProposalOptionExit) *rpc.TradeProposalOptionExit {
	if in == nil {
		return nil
	}
	out := *in
	if in.EconomicEvidence != nil {
		out.EconomicEvidence = new(*in.EconomicEvidence)
	}
	out.CostBasisPremium = cloneFloat64Ptr(in.CostBasisPremium)
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	out.ReturnPct = cloneFloat64Ptr(in.ReturnPct)
	out.InitialLockedGainPct = cloneFloat64Ptr(in.InitialLockedGainPct)
	out.UnderlyingPrice = cloneFloat64Ptr(in.UnderlyingPrice)
	out.HighWaterPerShare = cloneFloat64Ptr(in.HighWaterPerShare)
	return &out
}

func cloneExecutionSemantics(in *rpc.TradeProposalExecutionSemantics) *rpc.TradeProposalExecutionSemantics {
	if in == nil {
		return nil
	}
	out := *in
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	return &out
}

func cloneProposalBudget(in *rpc.TradeProposalBudget) *rpc.TradeProposalBudget {
	if in == nil {
		return nil
	}
	out := *in
	out.LineExcessBase = cloneFloat64Ptr(in.LineExcessBase)
	out.TotalExcessBase = cloneFloat64Ptr(in.TotalExcessBase)
	out.PremiumExcessBase = cloneFloat64Ptr(in.PremiumExcessBase)
	out.UnrealizedPnLBase = cloneFloat64Ptr(in.UnrealizedPnLBase)
	return &out
}

func cloneBudgetStatus(in *rpc.TradeProposalBudgetStatus) *rpc.TradeProposalBudgetStatus {
	if in == nil {
		return nil
	}
	out := *in
	out.DeclaredRiskCapitalBase = cloneFloat64Ptr(in.DeclaredRiskCapitalBase)
	out.MeasuredPremiumBase = cloneFloat64Ptr(in.MeasuredPremiumBase)
	out.MeasuredPctOfRiskCapital = cloneFloat64Ptr(in.MeasuredPctOfRiskCapital)
	out.TotalExcessBase = cloneFloat64Ptr(in.TotalExcessBase)
	out.PremiumPctOfNLV = cloneFloat64Ptr(in.PremiumPctOfNLV)
	out.NLVBase = cloneFloat64Ptr(in.NLVBase)
	out.AvailableFundsBase = cloneFloat64Ptr(in.AvailableFundsBase)
	out.PremiumExcessBase = cloneFloat64Ptr(in.PremiumExcessBase)
	out.Candidates, out.Plan = cloneBudgetCandidates(in.Candidates), slices.Clone(in.Plan)
	return &out
}

func cloneStopRisk(in *rpc.TradeProposalStopRisk) *rpc.TradeProposalStopRisk {
	if in == nil {
		return nil
	}
	out := *in
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	out.StopPrice = cloneFloat64Ptr(in.StopPrice)
	out.Distance = cloneFloat64Ptr(in.Distance)
	out.DistancePct = cloneFloat64Ptr(in.DistancePct)
	out.EstimatedLoss = cloneFloat64Ptr(in.EstimatedLoss)
	out.EstimatedLossBase = cloneFloat64Ptr(in.EstimatedLossBase)
	out.EstimatedLossPctNLV = cloneFloat64Ptr(in.EstimatedLossPctNLV)
	out.WarningCodes = append([]string(nil), in.WarningCodes...)
	if in.GapScenario != nil {
		gap := *in.GapScenario
		gap.AssumedExecutionPrice = cloneFloat64Ptr(in.GapScenario.AssumedExecutionPrice)
		gap.EstimatedLoss = cloneFloat64Ptr(in.GapScenario.EstimatedLoss)
		gap.EstimatedLossBase = cloneFloat64Ptr(in.GapScenario.EstimatedLossBase)
		gap.EstimatedLossPctNLV = cloneFloat64Ptr(in.GapScenario.EstimatedLossPctNLV)
		out.GapScenario = &gap
	}
	return &out
}

func cloneStopLadder(in []rpc.TradeProposalStopLadderStep) []rpc.TradeProposalStopLadderStep {
	out := append([]rpc.TradeProposalStopLadderStep(nil), in...)
	for i := range out {
		out[i].Percent = cloneFloat64Ptr(in[i].Percent)
		out[i].StopPrice = cloneFloat64Ptr(in[i].StopPrice)
		out[i].EstimatedLoss = cloneFloat64Ptr(in[i].EstimatedLoss)
		out[i].EstimatedLossBase = cloneFloat64Ptr(in[i].EstimatedLossBase)
		out[i].EstimatedLossPctNLV = cloneFloat64Ptr(in[i].EstimatedLossPctNLV)
		out[i].ReferencePrice = cloneFloat64Ptr(in[i].ReferencePrice)
	}
	return out
}

func mergeTradingBlockers(first, second []rpc.TradingBlocker) []rpc.TradingBlocker {
	out := append([]rpc.TradingBlocker(nil), first...)
	for _, blocker := range second {
		out = appendTradingBlockerOnce(out, blocker)
	}
	return out
}

func proposalCloseReduceEffect(effect string) bool {
	switch effect {
	case rpc.OrderPositionEffectClose, rpc.OrderPositionEffectReduce:
		return true
	default:
		return false
	}
}

func sanitizeProposalPreviewForProposal(in *rpc.OrderPreviewResult, prop rpc.TradeProposal) *rpc.TradeProposalOrderPreview {
	if in == nil {
		return nil
	}
	return &rpc.TradeProposalOrderPreview{PreviewTokenID: in.PreviewTokenID, PreviewTokenScope: in.PreviewTokenScope, PreviewTokenExpiresAt: in.PreviewTokenExpiresAt, TokenMinted: in.TokenMinted, SubmitEligible: in.SubmitEligible, Mode: in.Mode, Account: in.Account, Endpoint: in.Endpoint, ClientID: in.ClientID, Draft: in.Draft, Quote: in.Quote, Position: in.Position, ExecutionSemantics: cloneExecutionSemantics(prop.ExecutionSemantics), StopRisk: cloneStopRisk(prop.StopRisk), CashSweepEconomics: cashSweepEconomicsAdvisory(prop, in), Notional: in.Notional, MaxNotional: in.MaxNotional, WhatIf: in.WhatIf, Warnings: append([]rpc.DataWarning(nil), in.Warnings...), AsOf: in.AsOf}
}
