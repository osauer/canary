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

	"github.com/osauer/canary/v3/internal/daemon/corestore"
	"github.com/osauer/canary/v3/internal/rpc"
	ibkrlib "github.com/osauer/canary/v3/pkg/ibkr"
)

const (
	// orderStagingKind is the daemon.db state document that keeps the staging
	// switch, the account staging is tied to and the staged orders.
	orderStagingKind       = "order_staging"
	orderStagingDocVersion = 1
	// orderStagingWindow is the window both staging caps count within (owner
	// decision 2026-12-15 09:43 CET, "5 waiting, 20 a day"). A staged order
	// older than it no longer counts as waiting: TWS does not report an
	// untransmitted order, so Canary cannot tell a line that still waits from
	// one the person deleted.
	orderStagingWindow = 24 * time.Hour
	// orderStagingKeep bounds the record; the oldest orders leave first.
	orderStagingKeep = 200
)

// orderStagingData is the stored document. Staging is on unless Disabled
// (owner decision 2026-12-15 09:39 CET: on from the start, switchable from
// the CLI and from MCP).
type orderStagingData struct {
	Version    int       `json:"version"`
	Disabled   bool      `json:"disabled,omitempty"`
	SwitchedAt time.Time `json:"switched_at,omitzero"`
	SwitchedBy string    `json:"switched_by,omitempty"`
	// PinAccount is the account staging is tied to when config.toml does not
	// enable trading: the account of the broker session at the first staged
	// order, or at the last time staging was turned on (owner decision
	// 2026-12-15 11:48 CET, the account pin stays, set once on first use).
	PinAccount string            `json:"pin_account,omitempty"`
	PinnedAt   time.Time         `json:"pinned_at,omitzero"`
	PinnedBy   string            `json:"pinned_by,omitempty"`
	Orders     []rpc.StagedOrder `json:"orders,omitempty"`
}

func (d orderStagingData) clone() orderStagingData {
	d.Orders = append([]rpc.StagedOrder(nil), d.Orders...)
	return d
}

// counts reports the staged orders inside the window: those not yet seen
// transmitted, and all of them.
func (d orderStagingData) counts(now time.Time) (waiting, today int) {
	for _, o := range d.Orders {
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

// orderStagingStore owns the staging document. Without a bound store (unit
// tests) it keeps the document in memory only.
type orderStagingStore struct {
	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	data     orderStagingData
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
	doc, ok, err := core.GetStateDocument(ctx, daemonStateScope, orderStagingKind)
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

func (m *orderStagingStore) bindCore(ctx context.Context, core *corestore.Store) error {
	if core == nil {
		return errors.New("staging store is not attached")
	}
	data, revision, err := loadOrderStaging(ctx, core)
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.core, m.revision, m.data = core, revision, data
	m.mu.Unlock()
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
		doc, err := m.core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{ScopeKey: daemonStateScope, Kind: orderStagingKind, ExpectedRevision: m.revision, JSON: raw})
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
func (s *Server) noteStagedOrderLifecycle(ev ibkrlib.OrderLifecycleEvent, account string) {
	if s == nil || s.orderStaging == nil || ev.OrderID <= 0 {
		return
	}
	if ev.Type != ibkrlib.OrderLifecycleEventOpenOrder && ev.Type != ibkrlib.OrderLifecycleEventStatus {
		return
	}
	matches := func(o rpc.StagedOrder) bool {
		if o.OrderID != ev.OrderID || ev.ClientIDPresent && o.ClientID != ev.ClientID {
			return false
		}
		if a := strings.TrimSpace(nonEmptyString(ev.Account, account)); a != "" && !strings.EqualFold(a, o.Account) {
			return false
		}
		if ref := strings.TrimSpace(ev.OrderRef); ref != "" {
			return ref == o.OrderRef
		}
		return ev.Type == ibkrlib.OrderLifecycleEventStatus && o.State == rpc.StagedOrderTransmitted
	}
	next := func(o rpc.StagedOrder) string {
		status := strings.ToLower(strings.TrimSpace(ev.Status))
		switch {
		case status == "filled" || o.Quantity > 0 && ev.Filled >= float64(o.Quantity):
			return rpc.StagedOrderFilled
		case status == "cancelled" || status == "apicancelled" || status == "inactive":
			return rpc.StagedOrderEnded
		}
		return rpc.StagedOrderTransmitted
	}
	found := false
	for _, o := range s.orderStaging.snapshot().Orders {
		if matches(o) && (o.State != next(o) || o.BrokerStatus != strings.TrimSpace(ev.Status)) {
			found = true
			break
		}
	}
	if !found {
		return
	}
	now := s.orderNow()
	if _, err := s.orderStaging.update(context.Background(), func(d *orderStagingData) error {
		for i, o := range d.Orders {
			if !matches(o) || o.State == rpc.StagedOrderFilled || o.State == rpc.StagedOrderEnded {
				continue
			}
			d.Orders[i].State = next(o)
			if status := strings.TrimSpace(ev.Status); status != "" {
				d.Orders[i].BrokerStatus = status
			}
			d.Orders[i].SeenAt = now
		}
		return nil
	}); err != nil {
		s.warnf("staged order %d: record broker status: %v", ev.OrderID, err)
	}
}
