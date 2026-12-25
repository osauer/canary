// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// mandateArmedStops reads the stops that bound the held share lines from
// the open-order inventory: every working STP, STP LMT, TRAIL or TRAIL LIMIT
// on the reducing side of a line, keyed by the leg's ID. It returns the
// reason instead when no complete current inventory exists for the scope;
// every share line then reads as unstopped (the measure counts nothing for
// it) and the verdict says so.
func (s *Server) mandateArmedStops(ctx context.Context, pos *rpc.PositionsResult, scope stateio.BrokerScope) (map[string][]mandatebook.ArmedStop, string) {
	if s == nil || ctx == nil || pos == nil {
		return nil, "the open orders cannot be read"
	}
	snapshot, inventoryScope, err := s.brokerOpenOrderInventory(ctx, false)
	switch {
	case err != nil:
		return nil, "the open orders cannot be read (" + openOrderInventoryFailure(err) + ")"
	case !sameBrokerScope(inventoryScope, scope):
		return nil, "the open orders belong to another account than the selected one"
	}
	// Attached children require the durable parent-fill/child-activation
	// proof used by protection coverage. An unavailable journal proves no
	// child active; standalone broker stops can still be measured.
	views, _ := s.loadOrderViewList()
	working := orderbook.WorkingOrders(snapshot, views, scope)
	// An OCA member on another contract, or a non-stop member, can remove
	// this line's protection too. Group the complete inventory before filtering.
	groups := map[string][]orderbook.WorkingOrder{}
	for _, candidate := range working {
		if group := strings.TrimSpace(candidate.Order.OcaGroup); group != "" {
			groups[group] = append(groups[group], candidate)
		}
	}
	out := map[string][]mandatebook.ArmedStop{}
	for _, row := range pos.Stocks {
		if row.Quantity == 0 || row.ConID <= 0 {
			continue
		}
		seen := map[string]bool{}
		for _, candidate := range working {
			var stop mandatebook.ArmedStop
			var ok bool
			if group := strings.TrimSpace(candidate.Order.OcaGroup); group != "" {
				if seen[group] {
					continue
				}
				seen[group] = true
				stop, ok = mandateOCAStop(groups[group], row)
			} else if candidate.Order.OcaType == 0 {
				stop, ok = mandateStopForPosition(candidate, row)
			}
			if ok {
				id := mandatebook.LegID(row)
				out[id] = append(out[id], stop)
			}
		}
	}
	return out, ""
}

func mandateStopForPosition(candidate orderbook.WorkingOrder, row rpc.PositionView) (mandatebook.ArmedStop, bool) {
	order := candidate.Order
	if order.ConID != row.ConID || !mandateStopEffective(candidate) || !strings.EqualFold(order.Action, mandateAction(row)) || !mandateConditionalOrder(order.OrderType) {
		return mandatebook.ArmedStop{}, false
	}
	stop := mandatebook.ArmedStop{StopPrice: mandateStopPrice(order), Quantity: orderbook.BrokerOrderRemaining(order)}
	return stop, positiveFinite(stop.StopPrice) && positiveFinite(stop.Quantity)
}

// mandateOCAStop is the coverage the whole group can prove, not the sum of
// mutually exclusive orders. With block, whichever same-line stop fills can
// cancel or reduce its peers: only the smallest remaining quantity is common
// coverage, and the worst trigger bounds its measured loss. Partial fills do
// not grant the cancelled/reduced peers another full allocation of shares.
// Other contracts, non-stops, unconfirmed members or inconsistent types leave
// no provable stop coverage. Multiple non-blocking members can overfill and
// change the net position, so they cannot prove this line remains protected.
func mandateOCAStop(group []orderbook.WorkingOrder, row rpc.PositionView) (mandatebook.ArmedStop, bool) {
	if len(group) == 0 {
		return mandatebook.ArmedStop{}, false
	}
	typ := group[0].Order.OcaType
	if typ < ibkrlib.OcaTypeCancelWithBlock || typ > ibkrlib.OcaTypeReduceNonBlock || len(group) > 1 && typ == ibkrlib.OcaTypeReduceNonBlock {
		return mandatebook.ArmedStop{}, false
	}
	var combined mandatebook.ArmedStop
	for i, candidate := range group {
		stop, ok := mandateStopForPosition(candidate, row)
		if !ok || candidate.Order.OcaType != typ {
			return mandatebook.ArmedStop{}, false
		}
		if i == 0 {
			combined = stop
			continue
		}
		combined.Quantity = min(combined.Quantity, stop.Quantity)
		if row.Quantity > 0 {
			combined.StopPrice = min(combined.StopPrice, stop.StopPrice)
		} else {
			combined.StopPrice = max(combined.StopPrice, stop.StopPrice)
		}
	}
	return combined, true
}

// mandateStopEffective distinguishes executable protection from an order
// retained to block competing orders. A held child is not protection for an
// existing holding, even when its broker status reads PreSubmitted.
func mandateStopEffective(candidate orderbook.WorkingOrder) bool {
	order := candidate.Order
	if order.Deactivated != nil && *order.Deactivated || strings.TrimSpace(order.WhyHeld) != "" {
		return false
	}
	if order.Status != "Submitted" && order.Status != "PreSubmitted" {
		return false
	}
	view := candidate.Journal
	if order.ParentID != nil && *order.ParentID > 0 || view != nil && view.EntryLink != nil {
		return view != nil && view.EntryLink != nil && view.EntryState == "active" &&
			order.ParentID != nil && *order.ParentID == view.EntryLink.ParentID
	}
	return true
}

// mandateStopPrice is the price a working stop or trail triggers at: the
// trail's current stop price, or a stop's aux price. Zero when the broker
// reports none.
func mandateStopPrice(order ibkrlib.OrderLifecycleEvent) float64 {
	switch strings.ToUpper(strings.TrimSpace(order.OrderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return order.TrailStopPrice
	}
	return order.AuxPrice
}
