// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
	positionstrategy "github.com/osauer/canary/v5/internal/strategy"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// orderCombinationFromGroup is what a strategy order Canary placed trades,
// from the group journaled with it: the shape its legs form as held (a
// close of a bull call spread is still a bull_call_spread), the operation,
// units and every leg with its side in this order.
func orderCombinationFromGroup(g *rpc.StrategyOrderDraft) *rpc.OrderCombination {
	if g == nil || len(g.Legs) == 0 {
		return nil
	}
	out := &rpc.OrderCombination{Source: rpc.OrderCombinationCanary, Operation: g.Operation, StrategyID: g.StrategyID, Units: g.Units}
	rows := make([]rpc.PositionView, 0, len(g.Legs))
	for _, leg := range g.Legs {
		c := leg.Contract
		out.Legs = append(out.Legs, orderCombinationLeg(leg))
		rows = append(rows, rpc.PositionView{Symbol: c.Symbol, SecType: "OPT", ConID: c.ConID, Currency: c.Currency, Quantity: float64(leg.Ratio),
			Multiplier: ContractMultiplier(c), Expiry: c.Expiry, Strike: c.Strike, Right: c.Right, TradingClass: c.TradingClass})
	}
	if inferred, _ := positionstrategy.InferStrategies(nil, rows); len(inferred) == 1 {
		out.Kind = inferred[0].Kind
		name := inferred[0].Name
		if strings.TrimSpace(name) == "" {
			name = inferred[0].Kind
		}
		out.Strategy = strings.ReplaceAll(name, " ", "_")
	}
	return out
}

// orderCombinationFromRoll is what a staged roll trades. It is no strategy:
// the kind and the operation are both "roll", and no strategy ID is given.
func orderCombinationFromRoll(r *rpc.OptionRoll) *rpc.OrderCombination {
	return &rpc.OrderCombination{Source: rpc.OrderCombinationCanary, Kind: rpc.OrderPositionEffectRoll, Operation: rpc.OrderPositionEffectRoll,
		Units: r.Sell.Quantity, Legs: []rpc.OrderCombinationLeg{orderCombinationLeg(r.Sell), orderCombinationLeg(r.Buy)}}
}

func orderCombinationLeg(leg rpc.StrategyOrderLeg) rpc.OrderCombinationLeg {
	c := leg.Contract
	return rpc.OrderCombinationLeg{Action: leg.Action, Ratio: AbsOrderRatio(leg.Ratio), Quantity: leg.Quantity, ConID: c.ConID,
		Symbol: c.Symbol, SecType: c.SecType, Expiry: c.Expiry, Strike: c.Strike, Right: c.Right, Multiplier: c.Multiplier, TradingClass: c.TradingClass, Exchange: c.Exchange}
}

// BrokerOrderCombination is a combination placed elsewhere, as the broker's
// open order reports its legs: each leg's ratio, contract ID and venue, and
// its side in this order (the broker states the combination's direction, so
// a sold combination sells each leg's stated side the other way). Nil for an
// order that is no combination.
func BrokerOrderCombination(order ibkrlib.OrderLifecycleEvent) *rpc.OrderCombination {
	if !strings.EqualFold(order.SecType, "BAG") {
		return nil
	}
	out := &rpc.OrderCombination{Source: rpc.OrderCombinationBroker, Legs: []rpc.OrderCombinationLeg{}}
	sold := strings.EqualFold(order.Action, rpc.OrderActionSell)
	for _, leg := range order.ComboLegs {
		action := strings.ToUpper(strings.TrimSpace(leg.Action))
		if sold {
			switch action {
			case rpc.OrderActionBuy:
				action = rpc.OrderActionSell
			case rpc.OrderActionSell:
				action = rpc.OrderActionBuy
			}
		}
		out.Legs = append(out.Legs, rpc.OrderCombinationLeg{Action: action, Ratio: leg.Ratio, ConID: leg.ConID, Exchange: leg.Exchange})
	}
	return out
}

// orderViewIsCombination reports whether the order is one order on a BAG
// contract.
func orderViewIsCombination(view rpc.OrderView) bool {
	return strings.EqualFold(strings.TrimSpace(view.SecType), "BAG")
}

// orderEventIsComboLegExecution reports whether ev is the broker's execution
// report for one leg of the combination order view: an execution (it has an
// execution ID) on a contract that is not the BAG. IBKR's execution message
// (ExecutionDetails.proto) is a contract and an execution, and the
// execution's cumQty and avgPrice belong to that contract; nothing in it
// counts units of the combination. Such a report is evidence about a leg.
// It never changes what the order is, how much of it has filled or whether
// it is done: those come from the broker's order status.
//
// A status callback is not one, even when an older journal stamped it with a
// leg's contract from a row the leg had overwritten: it has no execution ID,
// and its counts are the order's own.
func orderEventIsComboLegExecution(ev OrderJournalEvent, view rpc.OrderView) bool {
	return orderViewIsCombination(view) && ev.ExecID != "" && strings.TrimSpace(ev.SecType) != "" && !strings.EqualFold(strings.TrimSpace(ev.SecType), "BAG")
}

func AbsOrderRatio(value int) int {
	if value < 0 {
		return -value
	}
	return value
}

func ContractMultiplier(contract rpc.ContractParams) int {
	switch strings.ToUpper(strings.TrimSpace(contract.SecType)) {
	case "STK", "ETF":
		return 1
	case "OPT":
		if contract.Multiplier > 0 {
			return contract.Multiplier
		}
		return 100
	default:
		if contract.Multiplier > 0 {
			return contract.Multiplier
		}
		return 1
	}
}
