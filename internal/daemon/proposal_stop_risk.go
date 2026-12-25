// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/rpc"
)

// enrichProposalPositionContext attaches holding-level decision context to a
// single-position proposal: the full position market value, its share of NLV,
// and today's P&L move. This is what a human needs to weigh the action — the
// exposure being acted on and whether the name is up or down today — separate
// from the order size in the proposal head.
func enrichProposalPositionContext(prop *rpc.TradeProposal, row rpc.PositionView, acct *rpc.AccountResult) {
	if prop == nil {
		return
	}
	prop.PositionMarketValue = row.MarketValue
	if prop.MarketValuePctNLV == nil && acct != nil && acct.NetLiquidation > 0 && row.MarketValueBase != nil {
		pct := *row.MarketValueBase / acct.NetLiquidation * 100
		prop.MarketValuePctNLV = &pct
	}
	prop.PositionDayChangeMoney = cloneFloat64Ptr(row.DayChangeMoney)
	prop.PositionDayChangePct = cloneFloat64Ptr(row.DayChangePct)
	prop.PositionDayChangeCurrency = nonEmptyString(row.Currency, prop.Contract.Currency)
}

// enrichRiskReductionContext is the group-level analogue: a risk-reduction
// proposal acts on a whole single-name group (stock + its options), so the
// decision context is the group's total market value and today's group P&L,
// not one leg. MarketValuePctNLV is already set from the group; this fills the
// market value and today's move (reported in base currency, the only currency
// the daemon aggregates group P&L in).
func enrichRiskReductionContext(prop *rpc.TradeProposal, group rpc.PositionGroup, acct *rpc.AccountResult) {
	if prop == nil {
		return
	}
	prop.PositionMarketValue = group.GroupMarketValue
	if group.GroupDailyPnLBase != nil {
		prop.PositionDayChangeMoney = cloneFloat64Ptr(group.GroupDailyPnLBase)
		if acct != nil {
			prop.PositionDayChangeCurrency = strings.ToUpper(strings.TrimSpace(acct.BaseCurrency))
		}
		if group.GroupMarketValueBase != nil && *group.GroupMarketValueBase != 0 {
			pct := *group.GroupDailyPnLBase / *group.GroupMarketValueBase * 100
			prop.PositionDayChangePct = &pct
		}
	}
}

func enrichProtectiveStopProposal(prop *rpc.TradeProposal, row rpc.PositionView, acct *rpc.AccountResult) {
	if prop == nil || prop.Trail == nil || !orderprice.IsTrail(prop.OrderType) {
		return
	}
	reference, source, refAt := orderprice.PositionStopReference(row, prop.Action)
	prop.ExecutionSemantics = buildProposalExecutionSemantics(*prop, source, reference, refAt)
	prop.StopRisk = orderprice.StopRisk(*prop, row, acct, reference)
	prop.StopLadder = orderprice.StopLadder(*prop, row, acct, reference)
}

func buildProposalExecutionSemantics(prop rpc.TradeProposal, referenceSide string, reference float64, refAt time.Time) *rpc.TradeProposalExecutionSemantics {
	out := &rpc.TradeProposalExecutionSemantics{
		ReferenceSide:      strings.TrimSpace(referenceSide),
		TriggerMethod:      proposalTriggerMethod(prop),
		TriggerMethodLabel: orderTriggerMethodLabel(proposalTriggerMethod(prop)),
		TriggerSource:      orderTriggerMethodSource(proposalTriggerMethod(prop)),
	}
	if reference > 0 {
		out.ReferencePrice = cloneFloat64Ptr(&reference)
	}
	if !refAt.IsZero() {
		out.ReferenceAsOf = refAt
	}
	switch strings.ToUpper(strings.TrimSpace(prop.OrderType)) {
	case rpc.OrderTypeTRAILLIMIT:
		out.TriggerEffect = "limit_order_when_triggered"
		out.PriceGuarantee = "stop_limit_can_leave_position_unfilled"
	case rpc.OrderTypeTRAIL:
		out.TriggerEffect = "market_order_when_triggered"
		out.PriceGuarantee = "stop_price_is_not_execution_price"
	default:
		out.TriggerEffect = "order_when_triggered"
	}
	return out
}

func orderTriggerMethodLabel(method int) string {
	switch method {
	case rpc.OrderTriggerMethodDoubleBidAsk:
		return "double bid/ask"
	case rpc.OrderTriggerMethodLast:
		return "last"
	case rpc.OrderTriggerMethodDoubleLast:
		return "double last"
	case rpc.OrderTriggerMethodBidAsk:
		return "bid/ask"
	case rpc.OrderTriggerMethodLastOrBidAsk:
		return "last or bid/ask"
	case rpc.OrderTriggerMethodMidpoint:
		return "midpoint"
	case rpc.OrderTriggerMethodDefault:
		return "broker default"
	default:
		return "unknown"
	}
}

func orderTriggerMethodSource(method int) string {
	switch method {
	case rpc.OrderTriggerMethodDoubleBidAsk, rpc.OrderTriggerMethodBidAsk:
		return "bid_ask"
	case rpc.OrderTriggerMethodLast, rpc.OrderTriggerMethodDoubleLast:
		return "last"
	case rpc.OrderTriggerMethodLastOrBidAsk:
		return "last_or_bid_ask"
	case rpc.OrderTriggerMethodMidpoint:
		return "midpoint"
	case rpc.OrderTriggerMethodDefault:
		return "broker_default"
	default:
		return "unknown"
	}
}
