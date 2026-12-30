// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const (
	// orderStagingKind is the daemon.db state document that keeps the staging
	// switch, the account staging is tied to and the staged orders.
	orderStagingKind       = "order_staging"
	orderStagingDocVersion = 1
	// orderStagingWindow is the window both staging caps count within. A staged
	// order
	// older than it no longer counts as waiting: TWS does not report an
	// untransmitted order, so Canary cannot tell a line that still waits from
	// one the person deleted.
	orderStagingWindow = 24 * time.Hour
	// stagedOrderFollowFor is how long a staged order's broker reports are
	// followed: a day order staged late and transmitted the next session
	// ends within it.
	stagedOrderFollowFor = 3 * orderStagingWindow
	// orderStagingKeep bounds the record; the oldest orders leave first.
	orderStagingKeep = 1200
)

var _ = corestore.StoredAs[orderStagingData](orderStagingKind)

// orderStagingData is the stored document. Staging is on unless Disabled:
// on from the start, switchable from the CLI and from MCP.
type orderStagingData struct {
	Version    int       `json:"version"`
	Disabled   bool      `json:"disabled,omitempty"`
	SwitchedAt time.Time `json:"switched_at,omitzero"`
	SwitchedBy string    `json:"switched_by,omitempty"`
	// PinAccount is the account staging is tied to when config.toml does not
	// enable trading: the account of the broker session at the first staged
	// order, or at the last time staging was turned on; the pin stays once set.
	PinAccount string            `json:"pin_account,omitempty"`
	PinnedAt   time.Time         `json:"pinned_at,omitzero"`
	PinnedBy   string            `json:"pinned_by,omitempty"`
	Orders     []rpc.StagedOrder `json:"orders,omitempty"`
}

func (d orderStagingData) clone() orderStagingData {
	d.Orders = append([]rpc.StagedOrder(nil), d.Orders...)
	return d
}

// counts reports the staged orders inside the window for account: those not
// yet seen transmitted, and all of them. When account is concrete, orders
// staged on another account (e.g. a prior paper session) are not counted
// against this account's caps.
func (d orderStagingData) counts(account string, now time.Time) (waiting, today int) {
	scope := stateio.BrokerScope{Account: strings.TrimSpace(account)}
	for _, o := range d.Orders {
		if stateio.BrokerScopeAccountConcrete(scope.Account) && !brokerScopedAccountMatches(o.Account, scope) {
			continue
		}
		if o.StagedAt.IsZero() || now.Sub(o.StagedAt) >= orderStagingWindow {
			continue
		}
		today++
		if o.State == rpc.StagedOrderWaiting {
			waiting++
		}
	}
	return waiting, today
}

// ordersForAccount returns the recorded staged orders belonging to account, or
// every recorded order when account is not concrete.
func (d orderStagingData) ordersForAccount(account string) []rpc.StagedOrder {
	scope := stateio.BrokerScope{Account: strings.TrimSpace(account)}
	if !stateio.BrokerScopeAccountConcrete(scope.Account) {
		return d.Orders
	}
	var out []rpc.StagedOrder
	for _, o := range d.Orders {
		if brokerScopedAccountMatches(o.Account, scope) {
			out = append(out, o)
		}
	}
	return out
}

// waitingFor returns the order that waits inside the window on an
// underlying: the stock, or an option's underlying, in a currency, on the
// account (an order staged on another account, the daemon since switched
// between sessions, is not this account's). A staged
// option and a staged stock order on one name share the key
// (errStagedSameUnderlying).
func (d orderStagingData) waitingFor(symbol, currency, account string, now time.Time) (rpc.StagedOrder, bool) {
	scope := stateio.BrokerScope{Account: strings.TrimSpace(account)}
	for _, o := range d.Orders {
		if stateio.BrokerScopeAccountConcrete(scope.Account) && !brokerScopedAccountMatches(o.Account, scope) {
			continue
		}
		if o.State == rpc.StagedOrderWaiting && !o.StagedAt.IsZero() && now.Sub(o.StagedAt) < orderStagingWindow &&
			strings.EqualFold(o.Symbol, symbol) && strings.EqualFold(o.Currency, currency) {
			return o, true
		}
	}
	return rpc.StagedOrder{}, false
}

// orderStagingStore owns the staging document. Without a bound store (unit
// tests) it keeps the document in memory only.
type orderStagingStore struct {
	mu sync.Mutex
	// unreadable is why the stored record could not be read at start.
	// Staging then refuses and the rest of the daemon runs.
	unreadable error
	core       *corestore.Store
	revision   int64
	data       orderStagingData
}

// unreadableRefusal refuses staging while the stored record could not be
// read at start.
func (m *orderStagingStore) unreadableRefusal() error {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unreadable == nil {
		return nil
	}
	return fmt.Errorf("%w: Canary cannot read its record of staged orders (%v); nothing is staged until that is repaired", errStagingRefused, m.unreadable)
}

func (m *orderStagingStore) snapshot() orderStagingData {
	if m == nil {
		return orderStagingData{Version: orderStagingDocVersion}
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data.clone()
}

func loadOrderStaging(ctx context.Context, core *corestore.Store) (orderStagingData, int64, error) {
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, orderStagingKind)
	if err != nil || !ok {
		return orderStagingData{Version: orderStagingDocVersion}, 0, err
	}
	var data orderStagingData
	if err := json.Unmarshal(doc.JSON, &data); err != nil {
		return orderStagingData{}, 0, fmt.Errorf("decode staging record: %w", err)
	}
	if data.Version > orderStagingDocVersion {
		// A newer build wrote it; reading it as this version could turn a
		// switch it does not know into "on".
		return orderStagingData{}, 0, fmt.Errorf("staging record has version %d, this build reads %d", data.Version, orderStagingDocVersion)
	}
	data.Version = orderStagingDocVersion
	return data, doc.Revision, nil
}

// bindCore attaches daemon.db and takes the staging record it holds. A record
// this build cannot read stops staging, not the daemon: the store keeps the
// error, refuses from then on, and never guesses the switch.
func (m *orderStagingStore) bindCore(ctx context.Context, core *corestore.Store) error {
	data, revision, err := loadOrderStaging(ctx, core)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		m.unreadable = err
		return err
	}
	m.core, m.revision, m.data = core, revision, data
	return nil
}

// update applies change to the current document and stores the result. A
// change that returns an error stores nothing. On a concurrent write the
// change is applied again to the stored document.
func (m *orderStagingStore) update(ctx context.Context, change func(*orderStagingData) error) (orderStagingData, error) {
	if m == nil {
		return orderStagingData{}, errors.New("staging store is unavailable")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.unreadable != nil {
		return orderStagingData{}, fmt.Errorf("%w: Canary cannot read its record of staged orders (%v)", errStagingRefused, m.unreadable)
	}
	for range 3 {
		next := m.data.clone()
		next.Version = orderStagingDocVersion
		if err := change(&next); err != nil {
			return orderStagingData{}, err
		}
		if over := len(next.Orders) - orderStagingKeep; over > 0 {
			next.Orders = append([]rpc.StagedOrder(nil), next.Orders[over:]...)
		}
		if m.core == nil {
			m.data = next
			return next.clone(), nil
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return orderStagingData{}, err
		}
		doc, err := m.core.SaveStateDocument(ctx, time.Time{}, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: orderStagingKind, ExpectedRevision: m.revision, JSON: raw})
		if err == nil {
			m.revision, m.data = doc.Revision, next
			return next.clone(), nil
		}
		if _, conflict := errors.AsType[*corestore.RevisionConflictError](err); !conflict {
			return orderStagingData{}, err
		}
		stored, revision, err := loadOrderStaging(ctx, m.core)
		if err != nil {
			return orderStagingData{}, err
		}
		m.data, m.revision = stored, revision
	}
	return orderStagingData{}, errors.New("staging record kept changing during the write")
}

// noteStagedOrderLifecycle follows a staged order once a person has
// transmitted it. The order journal holds no row for a staged order, so it
// drops these callbacks; the staging record claims the ones that name one of
// its orders. An openOrder names the order by reference and order ID; a later
// orderStatus carries no reference and is accepted only for an order an
// openOrder has already identified.
func (s *Server) noteStagedOrderLifecycle(ev ibkrlib.OrderLifecycleEvent, account string) (named bool) {
	if s == nil || s.orders.orderStaging == nil || ev.OrderID <= 0 {
		return false
	}
	refusal := ev.Type == ibkrlib.OrderLifecycleEventError && stagedOrderErrorRefuses(ev.ErrorCode)
	if ev.Type != ibkrlib.OrderLifecycleEventOpenOrder && ev.Type != ibkrlib.OrderLifecycleEventStatus && !refusal {
		return false
	}
	now := s.orderNow()
	matches := func(o rpc.StagedOrder) bool {
		// Order IDs repeat after a TWS ID reset: a record older than a day
		// order can live is never matched again.
		if o.OrderID != ev.OrderID || ev.ClientIDPresent && o.ClientID != ev.ClientID || now.Sub(o.StagedAt) > stagedOrderFollowFor {
			return false
		}
		if a := strings.TrimSpace(nonEmptyString(ev.Account, account)); a != "" && !strings.EqualFold(a, o.Account) {
			return false
		}
		if ref := strings.TrimSpace(ev.OrderRef); ref != "" {
			return ref == o.OrderRef
		}
		if refusal {
			// An error names the order by ID alone. It is accepted for an
			// order the broker has already reported by its reference, and
			// for a waiting one only when the connector knows the ID as one
			// it staged in this session: an ID alone could otherwise be
			// another client's order.
			return o.State == rpc.StagedOrderTransmitted || ev.Staged && o.State == rpc.StagedOrderWaiting
		}
		return ev.Type == ibkrlib.OrderLifecycleEventStatus && o.State == rpc.StagedOrderTransmitted
	}
	next := func(o rpc.StagedOrder) string {
		status := strings.ToLower(strings.TrimSpace(ev.Status))
		switch {
		case refusal:
			return rpc.StagedOrderEnded
		case status == "filled" || o.Quantity > 0 && ev.Filled >= float64(o.Quantity):
			return rpc.StagedOrderFilled
		case status == "cancelled" || status == "apicancelled" || status == "inactive":
			return rpc.StagedOrderEnded
		}
		return rpc.StagedOrderTransmitted
	}
	found := false
	for _, o := range s.orders.orderStaging.snapshot().Orders {
		if !matches(o) {
			continue
		}
		// The broker's own report of the order, by its reference: a person
		// transmitted it, so it is a broker order from here on.
		named = named || ev.Type == ibkrlib.OrderLifecycleEventOpenOrder && strings.TrimSpace(ev.OrderRef) != ""
		if o.State != rpc.StagedOrderFilled && o.State != rpc.StagedOrderEnded &&
			(refusal || o.State != next(o) || o.BrokerStatus != strings.TrimSpace(ev.Status)) {
			found = true
		}
	}
	if !found {
		return named
	}
	if _, err := s.orders.orderStaging.update(context.Background(), func(d *orderStagingData) error {
		for i, o := range d.Orders {
			if !matches(o) || o.State == rpc.StagedOrderFilled || o.State == rpc.StagedOrderEnded {
				continue
			}
			d.Orders[i].State = next(o)
			if status := strings.TrimSpace(ev.Status); status != "" {
				d.Orders[i].BrokerStatus = status
			}
			if refusal {
				// The broker's own text is untrusted prose; the code says
				// enough to look it up in TWS.
				d.Orders[i].BrokerStatus = fmt.Sprintf(orderbook.StagedOrderRefusedPrefix+" (code %d)", ev.ErrorCode)
			}
			d.Orders[i].SeenAt = now
		}
		return nil
	}); err != nil {
		s.warnf("staged order %d: record broker status: %v", ev.OrderID, err)
	}
	return named
}

// stagedOrderErrorRefuses reports whether a broker error for an order means
// the order is not working: the codes the connector itself reads as a
// rejection or a cancel (103, 110, 201, 202), an unknown contract (200) and
// a request TWS would not take, its Read-Only API setting among the causes
// (321). Any other code, a notice or a warning among them, leaves the record
// as it is: a record ended in error would free its place under the caps
// while the line may still wait in TWS.
func stagedOrderErrorRefuses(code int) bool {
	switch code {
	case 103, 110, 200, 201, 202, 321:
		return true
	}
	return false
}

// recordStagedOrderID writes the broker order ID into a staged order's
// record. The sender calls it through the wire guard, before the frame, so
// a broker answer that arrives at once finds the record.
func (s *Server) recordStagedOrderID(orderRef string, orderID int) error {
	if orderID <= 0 {
		return nil
	}
	_, err := s.orders.orderStaging.update(context.Background(), func(d *orderStagingData) error {
		for i, o := range d.Orders {
			if o.OrderRef == orderRef {
				d.Orders[i].OrderID = orderID
			}
		}
		return nil
	})
	return err
}

// stagedOrderIDFloor is the highest order ID any recorded staged order
// holds. No age bound: nothing shows TWS drops a held line after a time, and
// a floor that is higher than needed only leaves a gap in the IDs.
func (s *Server) stagedOrderIDFloor() int {
	if s == nil || s.orders.orderStaging == nil {
		return 0
	}
	floor := 0
	for _, o := range s.orders.orderStaging.snapshot().Orders {
		floor = max(floor, o.OrderID)
	}
	return floor
}

// waitingStagedOrders is what waits in TWS and no other commitment reader
// sees: a staged order whose record reads waiting inside the staging window
// (the window the caps count in), for the book's account, that is not the
// order being judged (exclude, its reference) and that the broker's open
// orders or an open journal row do not already list by its reference
// (listed). A waiting order is in neither, yet a person can transmit it at
// any moment, so the premium limits and stock-entry admission count it as
// they count a working order. A record for another concrete account is not
// this book's; one the scope cannot place is returned. An unreadable record
// is an error: what waits is then unknown, and the caller fails closed.
func (s *Server) waitingStagedOrders(scope stateio.BrokerScope, exclude string, listed map[string]bool) ([]rpc.StagedOrder, error) {
	if s == nil || s.orders.orderStaging == nil {
		return nil, nil
	}
	if s.orders.orderStaging.unreadableRefusal() != nil {
		return nil, errors.New("the record of staged orders waiting in TWS cannot be read")
	}
	now := s.orderNow()
	exclude = strings.TrimSpace(exclude)
	var out []rpc.StagedOrder
	for _, o := range s.orders.orderStaging.snapshot().Orders {
		if o.State != rpc.StagedOrderWaiting || o.StagedAt.IsZero() || now.Sub(o.StagedAt) >= orderStagingWindow {
			continue
		}
		if ref := strings.TrimSpace(o.OrderRef); ref != "" && (ref == exclude || listed[ref]) {
			continue
		}
		if stateio.BrokerScopeAccountConcrete(scope.Account) && !brokerScopedAccountMatches(o.Account, scope) {
			continue
		}
		out = append(out, o)
	}
	return out, nil
}

// stagedOrderListedRefs are the references the broker's open orders and the
// journal's open rows already carry: an order a person transmitted is
// counted there, once.
func stagedOrderListedRefs(orders []ibkrlib.OrderLifecycleEvent, views []rpc.OrderView) map[string]bool {
	listed := map[string]bool{}
	for _, o := range orders {
		if orderbook.BrokerOrderWorking(o) {
			listed[strings.TrimSpace(o.OrderRef)] = true
		}
	}
	for _, v := range views {
		if v.Open {
			listed[strings.TrimSpace(v.OrderRef)] = true
		}
	}
	delete(listed, "")
	return listed
}
