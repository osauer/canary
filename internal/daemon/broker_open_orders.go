// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// ordersOpenInventoryWait bounds how long orders.open waits for a broker
// open-order inventory refresh before it reports untracked orders
// unavailable. The refresh itself follows daemon lifetime and warms the
// shared cache for the next read.
const ordersOpenInventoryWait = 1500 * time.Millisecond

var (
	errBrokerOpenOrderInventoryUnavailable = errors.New("complete current broker open-order inventory is unavailable")
	// errBrokerOpenOrderInventoryUnbound and errBrokerOpenOrderInventoryChanged
	// narrow an unavailable inventory for callers with a code for each: no
	// concrete connected account session, or a session change during the read.
	errBrokerOpenOrderInventoryUnbound = errors.New("no concrete connected account session")
	errBrokerOpenOrderInventoryChanged = errors.New("the broker order session changed during the read")
)

// brokerOpenOrderInventory returns a complete, current all-client broker
// open-order snapshot for the connected session and the broker scope it
// belongs to. It reuses the Protection producer's single-flight cache unless
// fresh asks for a new reqAllOpenOrders round trip. An incomplete, stale or
// session-crossing snapshot is an error, never an empty inventory.
func (s *Server) brokerOpenOrderInventory(ctx context.Context, fresh bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
	if s == nil || ctx == nil {
		return ibkrlib.OpenOrderSnapshot{}, stateio.BrokerScope{}, errBrokerOpenOrderInventoryUnavailable
	}
	if s.testSeams.openOrderInventoryForTest != nil {
		return s.testSeams.openOrderInventoryForTest(ctx, fresh)
	}
	binding := s.currentProtectionOrderSnapshotBinding()
	if binding.connector == nil || !brokerScopeConcrete(binding.scope) {
		return ibkrlib.OpenOrderSnapshot{}, binding.scope, fmt.Errorf("%w: %w", errBrokerOpenOrderInventoryUnavailable, errBrokerOpenOrderInventoryUnbound)
	}
	var snapshot ibkrlib.OpenOrderSnapshot
	var err error
	if fresh {
		snapshot, err = s.snapshotOpenOrdersFrom(ctx, binding.connector)
	} else {
		snapshot, err = s.protectionSnapshotOpenOrders(ctx, binding)
	}
	if err != nil {
		return ibkrlib.OpenOrderSnapshot{}, binding.scope, fmt.Errorf("%w: %v", errBrokerOpenOrderInventoryUnavailable, err)
	}
	if !protectionOrderSnapshotUsable(snapshot, s.orderNow()) {
		return ibkrlib.OpenOrderSnapshot{}, binding.scope, fmt.Errorf("%w: the snapshot is incomplete or stale", errBrokerOpenOrderInventoryUnavailable)
	}
	receipt := binding
	receipt.session = snapshot.Session
	receipt.generation = snapshot.Generation
	if s.testSeams.orderSnapshotFn != nil && receipt.session == (ibkrlib.ConnectorSessionBinding{}) {
		// The in-process test seam has no socket token; production snapshots
		// always carry the exact session the Connector read them on.
		receipt.session = binding.session
	}
	if !s.protectionOrderSnapshotBindingCurrent(receipt) {
		return ibkrlib.OpenOrderSnapshot{}, binding.scope, fmt.Errorf("%w: %w", errBrokerOpenOrderInventoryUnavailable, errBrokerOpenOrderInventoryChanged)
	}
	return snapshot, binding.scope, nil
}

// brokerWorkingOrder is one order a complete broker open-order snapshot shows
// working in a scope, paired with the journal row that tracks it.
type brokerWorkingOrder struct {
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
func (w brokerWorkingOrder) Origin() string {
	if w.Journal == nil {
		return ""
	}
	return w.Journal.Origin
}

// brokerWorkingOrders lists the snapshot orders still working in scope,
// each matched to its journal row by the PermID-first identity rule the
// reconciliation sweep uses. What-if, terminal and fully filled orders are
// not working; an order that names another account is outside scope.
func brokerWorkingOrders(snapshot ibkrlib.OpenOrderSnapshot, views []rpc.OrderView, scope stateio.BrokerScope) []brokerWorkingOrder {
	var out []brokerWorkingOrder
	for _, order := range snapshot.Orders {
		if !brokerOrderWorking(order) {
			continue
		}
		if account := strings.TrimSpace(order.Account); account != "" && !strings.EqualFold(account, strings.TrimSpace(scope.Account)) {
			continue
		}
		row := brokerWorkingOrder{Order: order}
		for i := range views {
			if orderViewMatchesBrokerScope(views[i], scope) && openOrderSnapshotEventMatches(order, views[i]) {
				row.Journal = &views[i]
				break
			}
		}
		out = append(out, row)
	}
	return out
}

// brokerOrderWorking reports whether an open-order snapshot entry is still
// working at the broker. Unknown broker state counts as working: the
// callers use it to prove an absence, so doubt never reads as settled.
// Retained deactivated orders also block competing orders: they may be resumed
// externally. They do not count as executing protection.
func brokerOrderWorking(order ibkrlib.OrderLifecycleEvent) bool {
	if order.Type != ibkrlib.OrderLifecycleEventOpenOrder || order.WhatIf {
		return false
	}
	if order.Remaining <= 0 && order.TotalQuantity > 0 && order.TotalQuantity-order.Filled <= 1e-9 {
		return false
	}
	return !orderbook.OrderLifecycleStatusIsTerminal(orderbook.MapBrokerOrderLifecycleWithDeactivation(order.Status, order.Filled, order.Remaining, order.Deactivated))
}

// untrackedBrokerOrders lists the orders working at the broker in scope that
// the journal does not track. It reads the complete all-client inventory the
// Protection producer keeps current, waiting at most ordersOpenInventoryWait
// for a refresh, and reports unavailable, never an empty list, when no
// complete current inventory exists for scope.
func (s *Server) untrackedBrokerOrders(ctx context.Context, views []rpc.OrderView, scope stateio.BrokerScope) ([]rpc.OrderView, string, time.Time) {
	if ctx == nil || !brokerScopeConcrete(scope) {
		return nil, rpc.OrdersUntrackedUnavailable, time.Time{}
	}
	waitCtx, cancel := context.WithTimeout(ctx, ordersOpenInventoryWait)
	defer cancel()
	snapshot, inventoryScope, err := s.brokerOpenOrderInventory(waitCtx, false)
	if err != nil || !sameBrokerScope(inventoryScope, scope) {
		return nil, rpc.OrdersUntrackedUnavailable, time.Time{}
	}
	asOf := snapshot.AsOf.UTC()
	var untracked []rpc.OrderView
	for _, row := range brokerWorkingOrders(snapshot, views, scope) {
		if row.Journal == nil {
			untracked = append(untracked, untrackedOrderView(row.Order, scope, asOf))
		}
	}
	slices.SortStableFunc(untracked, func(a, b rpc.OrderView) int {
		if c := cmp.Compare(a.PermID, b.PermID); c != 0 {
			return c
		}
		return cmp.Compare(a.ReservedOrderID, b.ReservedOrderID)
	})
	// TWS order control, when the owner enabled it, is the one path that
	// reaches these rows; it lends them their eligibility.
	s.markTWSOrderControlEligibility(untracked, scope.Mode)
	return untracked, rpc.OrdersUntrackedCurrent, asOf
}

// untrackedOrderView projects a broker-working order the journal does not
// track onto the read row shape. It carries typed identity, contract and
// working state only: broker free text (the order reference a human typed,
// why-held, messages) stays out, the row has no origin, and nothing marks it
// modify- or cancel-eligible here, because the daemon never tracked it;
// markTWSOrderControlEligibility may lend that afterwards.
func untrackedOrderView(order ibkrlib.OrderLifecycleEvent, scope stateio.BrokerScope, asOf time.Time) rpc.OrderView {
	view := rpc.OrderView{
		Deactivated:     orderbook.CloneBoolPtr(order.Deactivated),
		ReservedOrderID: order.OrderID, PermID: order.PermID,
		Account: scope.Account, Mode: scope.Mode,
		Symbol: order.Symbol, SecType: order.SecType, ConID: order.ConID,
		Exchange: order.Exchange, Currency: order.Currency, LocalSymbol: order.LocalSymbol,
		TradingClass: order.TradingClass, Expiry: order.Expiry, Strike: order.Strike,
		Right: order.Right, Multiplier: order.Multiplier,
		Action: order.Action, OrderType: order.OrderType, TIF: order.TIF,
		TriggerMethod: order.TriggerMethod, OutsideRTH: order.OutsideRth,
		Quantity: order.TotalQuantity, LimitPrice: order.LimitPrice, Trail: orderbook.TrailSpecFromLifecycle(order),
		OCAGroup: order.OcaGroup, OCAType: order.OcaType,
		Status: order.Status, Filled: order.Filled, Remaining: order.Remaining,
		LifecycleStatus: orderbook.MapBrokerOrderLifecycleWithDeactivation(order.Status, order.Filled, order.Remaining, order.Deactivated),
		UpdatedAt:       asOf, Open: true,
	}
	if order.ClientIDPresent {
		view.ClientID = order.ClientID
	}
	view.Combination = orderbook.BrokerOrderCombination(order)
	setTrailStop(view.Trail, order, asOf)
	return view
}

// setTrailStop sets a trailing stop row's current stop from the broker's
// open-order report read at asOf. A report without a positive stop sets
// nothing: Canary never guesses where the broker's stop sits.
func setTrailStop(trail *rpc.OrderTrailSpec, order ibkrlib.OrderLifecycleEvent, asOf time.Time) {
	if trail == nil || !positiveFinite(order.TrailStopPrice) || asOf.IsZero() {
		return
	}
	trail.StopPrice, trail.StopPriceAt, trail.StopPriceSource = order.TrailStopPrice, asOf.UTC(), rpc.OrderTrailStopSourceBroker
}

// attachTrailStops sets the current stop of each tracked trailing-stop row
// from the broker's last complete open-order read (the Protection producer
// keeps it at most a minute old; it waits at most ordersOpenInventoryWait
// for one). A row the read does not show keeps no current stop.
func (s *Server) attachTrailStops(ctx context.Context, views []rpc.OrderView, scope stateio.BrokerScope) {
	if ctx == nil || !brokerScopeConcrete(scope) || !slices.ContainsFunc(views, func(v rpc.OrderView) bool { return v.Trail != nil && v.Open }) {
		return
	}
	waitCtx, cancel := context.WithTimeout(ctx, ordersOpenInventoryWait)
	defer cancel()
	snapshot, inventoryScope, err := s.brokerOpenOrderInventory(waitCtx, false)
	if err != nil || !sameBrokerScope(inventoryScope, scope) {
		return
	}
	for i := range views {
		v := &views[i]
		if v.Trail == nil || !v.Open {
			continue
		}
		for _, order := range snapshot.Orders {
			same := v.PermID != 0 && order.PermID == v.PermID ||
				v.PermID == 0 && v.ReservedOrderID != 0 && order.OrderID == v.ReservedOrderID && order.ClientIDPresent && order.ClientID == v.ClientID
			if same && order.ConID == v.ConID {
				v.Trail = orderbook.CloneTrailSpec(v.Trail)
				setTrailStop(v.Trail, order, snapshot.AsOf)
				break
			}
		}
	}
}
