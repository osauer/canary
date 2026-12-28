// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import "github.com/osauer/canary/v5/internal/rpc"

// OutsideExecutions are the journal's executions of orders that are not
// Canary's, by order. The broker reports such an order to the daemon by its
// executions alone: each names the contract and the side it traded, none names
// the order's action, and the order's row reads as the one that came last.
type OutsideExecutions map[executedOrder][]OrderJournalEvent

// executedOrder is an order an execution names: by its permanent ID, else by
// the client that placed it and that client's own order ID.
type executedOrder struct{ permID, clientID, orderID int }

func executedOrderOf(permID, clientID, orderID int) executedOrder {
	if permID != 0 {
		return executedOrder{permID: permID}
	}
	return executedOrder{clientID: clientID, orderID: orderID}
}

// Add keeps ev when it is such an execution.
func (x OutsideExecutions) Add(ev OrderJournalEvent) {
	if ev.ExecID == "" || ev.Action != "" {
		return
	}
	order := executedOrderOf(ev.PermID, ev.ClientID, ev.ReservedOrderID)
	x[order] = append(x[order], ev)
}

// Of is the executions of the order a row shows; none for Canary's own.
func (x OutsideExecutions) Of(view *rpc.OrderView) []OrderJournalEvent {
	return x[executedOrderOf(view.PermID, view.ClientID, view.ReservedOrderID)]
}
