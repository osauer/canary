// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func ViewWithBrokerOrder(view rpc.OrderView, order ibkrlib.OrderLifecycleEvent, asOf time.Time) rpc.OrderView {
	out := view
	if order.ParentID != nil {
		out.BrokerParentID = new(*order.ParentID)
	}
	if out.EntryLink != nil && (out.BrokerParentID == nil || *out.BrokerParentID != out.EntryLink.ParentID) {
		out.EntryState = "relationship_unknown"
	}
	if order.OrderType == "STP" && order.AuxPrice > 0 {
		out.FixedStopPrice = order.AuxPrice
	}
	if order.OrderID > 0 {
		out.ReservedOrderID = order.OrderID
	}
	if order.PermID > 0 {
		out.PermID = order.PermID
	}
	if order.ClientIDPresent {
		out.ClientID = order.ClientID
	}
	if order.ConID > 0 {
		out.ConID = order.ConID
	}
	if order.Symbol != "" {
		out.Symbol = order.Symbol
	}
	if order.SecType != "" {
		out.SecType = order.SecType
	}
	if order.Expiry != "" {
		out.Expiry = order.Expiry
	}
	if order.Strike > 0 {
		out.Strike = order.Strike
	}
	if order.Right != "" {
		out.Right = order.Right
	}
	if order.Multiplier > 0 {
		out.Multiplier = order.Multiplier
	}
	if order.Exchange != "" {
		out.Exchange = order.Exchange
	}
	if order.Currency != "" {
		out.Currency = order.Currency
	}
	if order.LocalSymbol != "" {
		out.LocalSymbol = order.LocalSymbol
	}
	if order.TradingClass != "" {
		out.TradingClass = order.TradingClass
	}
	if order.Action != "" {
		out.Action = order.Action
	}
	if order.OrderType != "" {
		out.OrderType = order.OrderType
	}
	if order.TIF != "" {
		out.TIF = order.TIF
	}
	if order.TotalQuantity > 0 {
		out.Quantity = order.TotalQuantity
	}
	if order.Deactivated != nil {
		out.Deactivated = cloneBoolPtr(order.Deactivated)
	}
	if order.Status != "" {
		out.Status = order.Status
	}
	if order.Status != "" || order.Deactivated != nil {
		out.LifecycleStatus = mapBrokerOrderLifecycleWithDeactivation(out.Status, order.Filled, order.Remaining, out.Deactivated)
	}
	out.Filled = order.Filled
	if order.Remaining > 0 {
		out.Remaining = order.Remaining
	}
	out.SendState = OrderSendStateBrokerAcknowledged
	out.Open = !OrderLifecycleStatusIsTerminal(out.LifecycleStatus)
	out.BrokerTruthAsOf = asOf.UTC()
	out.UpdatedAt = asOf.UTC()
	if trail := trailSpecFromLifecycle(order); trail != nil {
		out.Trail = trail
	}
	if view.EntryLink != nil {
		// A snapshot may disprove activation; only durable ordered callbacks
		// can prove it. Do not substitute local intent for missing broker terms.
		out.ModifyEligible = false
		if order.ParentID == nil || *order.ParentID != view.EntryLink.ParentID || order.OrderID != view.ReservedOrderID || order.ConID != view.ConID || order.Action != "SELL" || order.OrderType != "STP" || order.TIF != "GTC" || order.TriggerMethod != 2 || order.OutsideRth || order.AuxPrice != view.FixedStopPrice || order.TotalQuantity != view.Quantity {
			out.EntryState = "relationship_unknown"
		} else if order.WhyHeld != "" || (order.Deactivated != nil && *order.Deactivated) || (order.Status != "Submitted" && order.Status != "PreSubmitted") {
			out.EntryState = "activation_pending"
		}
		out.ModifyEligible = orderViewModifyEligible(out)
	}
	return out
}
