// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// BrokerOrderWorking reports whether an open-order snapshot entry is still
// working at the broker. Unknown broker state counts as working: the
// callers use it to prove an absence, so doubt never reads as settled.
// Retained deactivated orders also block competing orders: they may be resumed
// externally. They do not count as executing protection.
func BrokerOrderWorking(order ibkrlib.OrderLifecycleEvent) bool {
	if order.Type != ibkrlib.OrderLifecycleEventOpenOrder || order.WhatIf {
		return false
	}
	if order.Remaining <= 0 && order.TotalQuantity > 0 && order.TotalQuantity-order.Filled <= 1e-9 {
		return false
	}
	return !OrderLifecycleStatusIsTerminal(mapBrokerOrderLifecycleWithDeactivation(order.Status, order.Filled, order.Remaining, order.Deactivated))
}

// BrokerOrderMatchesView pairs a snapshot row with its journal row:
// by PermID when both carry one, else by the session order id and client id
// for an identical intent only (brokerOrderSameIntent), so a row the broker
// already stamped pairs with a journal row that has not seen that status
// event yet while a reused session id never pairs a different order.
func BrokerOrderMatchesView(order ibkrlib.OrderLifecycleEvent, view rpc.OrderView) bool {
	if view.PermID != 0 && order.PermID != 0 {
		return order.PermID == view.PermID
	}
	if view.ReservedOrderID <= 0 || order.OrderID != view.ReservedOrderID || !order.ClientIDPresent || order.ClientID != view.ClientID {
		return false
	}
	return brokerOrderSameIntent(order, view)
}

// brokerOrderSameIntent reports whether a snapshot row and a journal row name
// the same order: the same contract (ConID, or symbol and security type when
// either side has none), the same action and the same quantity.
func brokerOrderSameIntent(order ibkrlib.OrderLifecycleEvent, view rpc.OrderView) bool {
	if order.ConID > 0 && view.ConID > 0 {
		if order.ConID != view.ConID {
			return false
		}
	} else if !strings.EqualFold(strings.TrimSpace(order.Symbol), strings.TrimSpace(view.Symbol)) ||
		!strings.EqualFold(strings.TrimSpace(order.SecType), strings.TrimSpace(view.SecType)) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(order.Action), strings.TrimSpace(view.Action)) &&
		math.Abs(order.TotalQuantity-view.Quantity) < 1e-9
}

// BrokerOrderRemaining is the quantity a working broker order can still fill.
func BrokerOrderRemaining(order ibkrlib.OrderLifecycleEvent) float64 {
	if order.Remaining > 0 {
		return order.Remaining
	}
	if order.TotalQuantity > order.Filled {
		return order.TotalQuantity - order.Filled
	}
	return 0
}

// ParseExecTime accepts "YYYYMMDD HH:MM:SS Zone" and the UTC form
// "YYYYMMDD-HH:MM:SS". A bare local time without a zone is ambiguous and is
// rejected.
func ParseExecTime(raw string) (time.Time, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return time.Time{}, false
	}
	if at, err := time.Parse("20060102-15:04:05", raw); err == nil {
		return at.UTC(), true
	}
	fields := strings.Fields(raw)
	if len(fields) != 3 {
		return time.Time{}, false
	}
	loc, err := time.LoadLocation(fields[2])
	if err != nil {
		return time.Time{}, false
	}
	at, err := time.ParseInLocation("20060102 15:04:05", fields[0]+" "+fields[1], loc)
	if err != nil {
		return time.Time{}, false
	}
	return at.UTC(), true
}
