// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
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
	for _, row := range orderbook.WorkingOrders(snapshot, views, scope) {
		if row.Journal == nil {
			untracked = append(untracked, orderbook.UntrackedView(row.Order, scope, asOf))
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
				orderbook.SetTrailStop(v.Trail, order, snapshot.AsOf)
				break
			}
		}
	}
}
