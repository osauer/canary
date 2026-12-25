// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// ViewInScope reports whether an order row belongs to the account and mode of scope.
func ViewInScope(view rpc.OrderView, scope stateio.BrokerScope) bool {
	return scope.AccountMatches(view.Account) &&
		stateio.BrokerScopedModeMatches(view.Mode, scope.Mode)
}

// WorkingOrder is one order a complete broker open-order snapshot shows
// working in a scope, paired with the journal row that tracks it.
type WorkingOrder struct {
	Order ibkrlib.OrderLifecycleEvent
	// Journal is the journal row for the order; nil when the journal does
	// not track it (placed by hand in TWS or by another API client).
	Journal *rpc.OrderView
	// Unseen marks a row the snapshot did not show, built from Canary's own
	// open journal row sent inside the snapshot's cache window
	// (journalUnseenWorkingSales). It counts as a working sale and is never
	// acted on.
	Unseen bool
}

// Origin is the journaled request origin of the order, "" when the journal
// does not track it or recorded none.
func (w WorkingOrder) Origin() string {
	if w.Journal == nil {
		return ""
	}
	return w.Journal.Origin
}

// WorkingOrders lists the snapshot orders still working in scope,
// each matched to its journal row by the PermID-first identity rule the
// reconciliation sweep uses. What-if, terminal and fully filled orders are
// not working; an order that names another account is outside scope.
func WorkingOrders(snapshot ibkrlib.OpenOrderSnapshot, views []rpc.OrderView, scope stateio.BrokerScope) []WorkingOrder {
	var out []WorkingOrder
	for _, order := range snapshot.Orders {
		if !BrokerOrderWorking(order) {
			continue
		}
		if account := strings.TrimSpace(order.Account); account != "" && !strings.EqualFold(account, strings.TrimSpace(scope.Account)) {
			continue
		}
		row := WorkingOrder{Order: order}
		for i := range views {
			if ViewInScope(views[i], scope) && BrokerOrderMatchesView(order, views[i]) {
				row.Journal = &views[i]
				break
			}
		}
		out = append(out, row)
	}
	return out
}

// UntrackedView projects a broker-working order the journal does not
// track onto the read row shape. It carries typed identity, contract and
// working state only: broker free text (the order reference a human typed,
// why-held, messages) stays out, the row has no origin, and nothing marks it
// modify- or cancel-eligible here, because the daemon never tracked it;
// markTWSOrderControlEligibility may lend that afterwards.
func UntrackedView(order ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, asOf time.Time) rpc.OrderView {
	view := rpc.OrderView{
		Deactivated:     CloneBoolPtr(order.Deactivated),
		ReservedOrderID: order.OrderID, PermID: order.PermID,
		Account: scope.Account, Mode: scope.Mode,
		Symbol: order.Symbol, SecType: order.SecType, ConID: order.ConID,
		Exchange: order.Exchange, Currency: order.Currency, LocalSymbol: order.LocalSymbol,
		TradingClass: order.TradingClass, Expiry: order.Expiry, Strike: order.Strike,
		Right: order.Right, Multiplier: order.Multiplier,
		Action: order.Action, OrderType: order.OrderType, TIF: order.TIF,
		TriggerMethod: order.TriggerMethod, OutsideRTH: order.OutsideRth,
		Quantity: order.TotalQuantity, LimitPrice: order.LimitPrice, Trail: TrailSpecFromLifecycle(order),
		OCAGroup: order.OcaGroup, OCAType: order.OcaType,
		Status: order.Status, Filled: order.Filled, Remaining: order.Remaining,
		LifecycleStatus: MapBrokerOrderLifecycleWithDeactivation(order.Status, order.Filled, order.Remaining, order.Deactivated),
		UpdatedAt:       asOf, Open: true,
	}
	if order.ClientIDPresent {
		view.ClientID = order.ClientID
	}
	view.Combination = BrokerOrderCombination(order)
	SetTrailStop(view.Trail, order, asOf)
	return view
}

// SetTrailStop sets a trailing stop row's current stop from the broker's
// open-order report read at asOf. A report without a positive stop sets
// nothing: Canary never guesses where the broker's stop sits.
func SetTrailStop(trail *rpc.OrderTrailSpec, order ibkrlib.OrderLifecycleEvent, asOf time.Time) {
	if trail == nil || !positiveFinite(order.TrailStopPrice) || asOf.IsZero() {
		return
	}
	trail.StopPrice, trail.StopPriceAt, trail.StopPriceSource = order.TrailStopPrice, asOf.UTC(), rpc.OrderTrailStopSourceBroker
}
