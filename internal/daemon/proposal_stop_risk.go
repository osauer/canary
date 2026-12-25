// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/rpc"
)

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
