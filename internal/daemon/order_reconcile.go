// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// errOrderJournalHeadUnstable distinguishes "the journal kept advancing under
// the reload" from real read failures: the former is a liveness race worth a
// bounded retry, never evidence the journal is unreadable.
var errOrderJournalHeadUnstable = errors.New("order journal changed during reconciliation reload")

const (
	// orderReconcileGrace keeps the sweep away from rows with recent journal
	// activity so it never races an in-flight place, modify, or cancel.
	orderReconcileGrace = 10 * time.Minute
	// orderReconcileSnapshotWait bounds the reqAllOpenOrders round trip; on
	// expiry the snapshot is incomplete and the sweep proves nothing.
	orderReconcileSnapshotWait = 15 * time.Second
	// orderReconcileConnectDelay lets the gateway's own post-connect order
	// re-binds land (and refresh journal rows) before the first sweep.
	orderReconcileConnectDelay = 45 * time.Second
	// orderReconcileInterval paces the standing sweep while open rows exist.
	orderReconcileInterval = 30 * time.Minute
)

// reconcileOrderJournalWithBroker closes journal rows the broker no longer
// reports. IBKR does not replay missed terminal callbacks (a cancel that
// landed while the daemon was offline is gone for good), so absence from a
// COMPLETE open-order snapshot is the only broker-truth signal a stale row
// will ever get. The sweep is read-only at the broker: its single wire
// interaction is the snapshot request; rows are closed by appending terminal
// reconciled-absent events to the append-only journal, never by rewriting.
// Fail-safe rules: no complete snapshot → no action; only rows in the
// current concrete account/mode scope; never rows with journal activity
// inside the grace window, except that a row with a PermID skips the grace
// after a lifecycle callback failed to persist (a clean commit then clears
// that latch); the commit binds to the journal head and broker evidence the
// snapshot was read against. A row without a PermID (the broker never
// acknowledged it, or its acknowledgement was lost) is swept too: the
// snapshot's own openOrder callbacks, journaled before openOrderEnd, bind it
// by reference when the broker holds it; one the complete snapshot still
// does not contain is closed, so no record stays open forever.
func (s *Server) reconcileOrderJournalWithBroker(ctx context.Context) {
	if s == nil || s.orders.orderJournal == nil {
		return
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		// An unfiltered scope matches every journal row; sweeping against a
		// single connection's snapshot would close other accounts' rows.
		return
	}
	views, err := s.loadOrderViewList()
	if err != nil {
		s.warnf("order reconcile: load order views: %v", err)
		return
	}
	now := s.orderNow()
	candidates := orderReconcileCandidates(views, scope, now)
	persistenceUncertain := s.orders.orderLifecyclePersistenceUncertain.Load()
	if len(candidates) == 0 && !persistenceUncertain {
		return
	}

	s.mu.Lock()
	connector, connectorEpoch := s.connector, s.connectorEpoch
	s.mu.Unlock()
	initialSession := ibkrlib.ConnectorSessionBinding{}
	if connector != nil {
		initialSession, _ = connector.CaptureSession()
	}
	failureStart := s.orders.orderLifecyclePersistenceFailures.Load()
	snap, err := s.snapshotOpenOrdersFrom(ctx, connector)
	if err != nil && !snap.Complete {
		s.warnf("order reconcile: open-order snapshot unavailable: %v", err)
		return
	}
	if !snap.Complete {
		s.warnf("order reconcile: open-order snapshot incomplete; skipping sweep")
		return
	}

	// Snapshot callbacks are journaled synchronously before openOrderEnd. Reload
	// the heads after completion, and bind a compare-and-append to the exact
	// event frontier so a later local intent/modify cannot be closed from the
	// pre-snapshot view.
	currentViews, head, err := s.loadOrderViewListAtStableHead()
	if err != nil {
		s.warnf("order reconcile: reload current order heads: %v", err)
		return
	}
	now = s.orderNow()
	events := s.orderReconcileAbsentEvents(currentViews, snap, scope, now, persistenceUncertain)
	receiptSession := snap.Session
	if s.testSeams.orderSnapshotFn != nil && receiptSession == (ibkrlib.ConnectorSessionBinding{}) {
		receiptSession = initialSession
	}
	commit := func() error {
		if err := s.appendOrderReconcileAtHead(events, head); err != nil {
			return err
		}
		if persistenceUncertain {
			s.clearOrderPersistenceUncertainty(failureStart)
		}
		return nil
	}
	if s.testSeams.orderReconcileBeforeCommit != nil {
		s.testSeams.orderReconcileBeforeCommit()
	}
	if connector != nil {
		brokerBinding, ok := s.orderReconcileBrokerBinding(connector, receiptSession, snap)
		if !ok {
			return
		}
		committed, commitErr := s.withStableBrokerEvidence(daemonBrokerEvidenceBinding{
			scope: scope, connector: connector, connectorEpoch: connectorEpoch, broker: brokerBinding,
		}, commit)
		if commitErr != nil {
			s.warnf("order reconcile: append reconciled-absent events: %v", commitErr)
			return
		}
		if !committed {
			return
		}
	} else {
		// Test-only snapshot seams do not carry a live Connector barrier. Keep
		// the production path strict while retaining deterministic store tests.
		if s.testSeams.orderSnapshotFn == nil || !sameBrokerScope(scope, s.currentBrokerStateScope()) {
			return
		}
		if err := commit(); err != nil {
			s.warnf("order reconcile: append reconciled-absent events: %v", err)
			return
		}
	}
	s.infof("order reconcile: closed %d journal row(s) absent from a complete broker open-order snapshot (%d snapshot orders, %d candidates)", len(events), len(snap.Orders), len(candidates))
}

// orderReconcileCandidates are the open rows in scope old enough to be
// closed, the reason to ask the broker at all.
func orderReconcileCandidates(views []rpc.OrderView, scope stateio.BrokerScope, now time.Time) []rpc.OrderView {
	var candidates []rpc.OrderView
	for _, v := range views {
		if !v.Open || !orderViewMatchesBrokerScope(v, scope) || v.PermID == 0 && !orderReconcileUnacknowledgedCandidate(v, now) {
			continue
		}
		if v.UpdatedAt.IsZero() || now.Sub(v.UpdatedAt) < orderReconcileGrace {
			continue
		}
		candidates = append(candidates, v)
	}
	return candidates
}

// orderReconcileAbsentEvents closes the open rows in scope the complete
// snapshot does not contain. A row inside the grace window is left alone,
// unless a lifecycle callback failed to persist and the row has a PermID.
func (s *Server) orderReconcileAbsentEvents(views []rpc.OrderView, snap ibkrlib.OpenOrderSnapshot, scope stateio.BrokerScope, now time.Time, persistenceUncertain bool) []orderJournalEvent {
	var events []orderJournalEvent
	for _, v := range views {
		if !v.Open || !orderViewMatchesBrokerScope(v, scope) || v.PermID == 0 && !orderReconcileUnacknowledgedCandidate(v, now) {
			continue
		}
		if !persistenceUncertain && (v.UpdatedAt.IsZero() || now.Sub(v.UpdatedAt) < orderReconcileGrace) {
			continue
		}
		if openOrderSnapshotContains(snap, v) {
			continue
		}
		ev := orderJournalEventFromView(v, orderJournalEventReconciledAbsent, s.orderNow())
		// orderJournalEventFromView copies neither PermID nor a clean Status:
		// carry the PermID as the row's stable identity key, and carry no
		// broker Status so the sticky earlier Status stays visibly last-known
		// while the reconciled-absent lifecycle branch closes the row.
		ev.PermID = v.PermID
		ev.Status = ""
		ev.SendState = orderSendStateTerminal
		ev.Message = "broker open-order snapshot did not include this order; closed by reconciliation. Final broker state unknown (cancelled or filled outside daemon view) — confirm against broker statements."
		if v.PermID == 0 {
			ev.Message = "the broker never acknowledged this order and its complete open-order snapshot does not include it; closed by reconciliation. Final broker state unknown (most likely never accepted; a fill outside daemon view is not excluded) — confirm against broker statements."
		}
		events = append(events, ev)
	}
	return events
}

// appendOrderReconcileAtHead appends the closing events only while the
// journal still ends where the rows were read. With nothing to close it
// checks the same, because a clean sweep may clear the persistence latch.
func (s *Server) appendOrderReconcileAtHead(events []orderJournalEvent, head int64) error {
	if len(events) > 0 {
		return s.orders.orderJournal.AppendAllAtHead(events, head)
	}
	currentHead, err := s.orders.orderJournal.AuthorityHead()
	if err != nil {
		return err
	}
	if currentHead.LastEventSeq != head {
		return fmt.Errorf("order journal head changed from %d to %d", head, currentHead.LastEventSeq)
	}
	return nil
}

// clearOrderPersistenceUncertainty drops the latch a failed lifecycle write
// set, unless another write has failed since failureStart was read.
func (s *Server) clearOrderPersistenceUncertainty(failureStart uint64) {
	if s.orders.orderLifecyclePersistenceFailures.Load() != failureStart {
		return
	}
	if s.testSeams.orderReconcileBeforeLatchClear != nil {
		s.testSeams.orderReconcileBeforeLatchClear()
	}
	s.orders.orderLifecyclePersistenceUncertain.Store(false)
	// A callback failure publishes generation first, then the latch. If
	// it raced the clear above, the generation recheck restores the latch;
	// if it starts afterward, its own Store(true) wins.
	if s.orders.orderLifecyclePersistenceFailures.Load() != failureStart {
		s.orders.orderLifecyclePersistenceUncertain.Store(true)
	}
}

// orderReconcileBrokerBinding is the broker evidence the sweep commits
// against: the live connector's, and only while its session and order
// lifecycle are still the snapshot's.
func (s *Server) orderReconcileBrokerBinding(connector *ibkrlib.Connector, receiptSession ibkrlib.ConnectorSessionBinding, snap ibkrlib.OpenOrderSnapshot) (ibkrlib.BrokerEvidenceBinding, bool) {
	if s.testSeams.orderSnapshotFn != nil && s.testSeams.stableBrokerEvidenceForTest != nil {
		// Deterministic tests can model a complete receipt from the current
		// publication without constructing pkg/ibkr's opaque socket token.
		// Production never installs either seam and must capture the exact
		// live Connector frontier below.
		return ibkrlib.BrokerEvidenceBinding{Session: receiptSession, OrderLifecycleGeneration: snap.Generation}, true
	}
	binding, ok := connector.CaptureBrokerEvidence()
	if !ok || binding.Session != receiptSession || binding.OrderLifecycleGeneration != snap.Generation {
		return ibkrlib.BrokerEvidenceBinding{}, false
	}
	return binding, true
}

// orderReconcileUnacknowledgedCandidate reports whether a row without a
// PermID may be swept: past the grace, and its last event is either a send
// that flushed cleanly (a placement, or the cancel that withdrew it) or a
// broker error with its code, so the broker saw the order. Every other row
// keeps its uncertainty: a send whose transport failed (send-error), one
// with no outcome at all (the process died mid-send), or one restart
// recovery marked unknown may have reached the broker and filled unseen, so
// absence never resolves it; it stays unknown and keeps blocking another
// order until someone reconciles it.
func orderReconcileUnacknowledgedCandidate(v rpc.OrderView, now time.Time) bool {
	if v.UpdatedAt.IsZero() || now.Sub(v.UpdatedAt) < orderReconcileGrace {
		return false
	}
	return v.LastEvent == orderJournalEventSendCompleted || v.LastEvent == orderJournalEventBrokerError && v.LastErrorCode != 0
}

// orderJournalHeadSettle is how long a stable-head reload waits before
// rereading after it caught the journal mid-write. Back-to-back rereads race
// the same event burst they just observed; one beat of patience makes the
// second attempt meaningful while staying negligible against every caller's
// request budget.
const orderJournalHeadSettle = 25 * time.Millisecond

func (s *Server) loadOrderViewsAtStableHead() ([]rpc.OrderView, map[string][]rpc.OrderEvent, int64, error) {
	var views []rpc.OrderView
	var eventsByKey map[string][]rpc.OrderEvent
	head, err := s.readAtStableOrderHead(func() (err error) {
		views, eventsByKey, err = s.loadOrderViews()
		return err
	})
	if err != nil {
		return nil, nil, 0, err
	}
	return views, eventsByKey, head, nil
}

// loadOrderViewListAtStableHead is loadOrderViewsAtStableHead for a reader
// that never looks at the events (see loadOrderViewList).
func (s *Server) loadOrderViewListAtStableHead() ([]rpc.OrderView, int64, error) {
	var views []rpc.OrderView
	head, err := s.readAtStableOrderHead(func() (err error) {
		views, err = s.loadOrderViewList()
		return err
	})
	if err != nil {
		return nil, 0, err
	}
	return views, head, nil
}

// readAtStableOrderHead runs read until the journal head is the same before
// and after it, and returns that head.
func (s *Server) readAtStableOrderHead(read func() error) (int64, error) {
	for attempt := range 3 {
		if attempt > 0 {
			time.Sleep(orderJournalHeadSettle)
		}
		before, err := s.orders.orderJournal.AuthorityHead()
		if err != nil {
			return 0, err
		}
		if err := read(); err != nil {
			return 0, err
		}
		after, err := s.orders.orderJournal.AuthorityHead()
		if err != nil {
			return 0, err
		}
		if before.LastEventSeq == after.LastEventSeq {
			return after.LastEventSeq, nil
		}
	}
	return 0, errOrderJournalHeadUnstable
}

func (s *Server) snapshotOpenOrdersFrom(ctx context.Context, c *ibkrlib.Connector) (ibkrlib.OpenOrderSnapshot, error) {
	if s.testSeams.orderSnapshotFn != nil {
		return s.testSeams.orderSnapshotFn(ctx)
	}
	if c == nil || !c.IsConnected() {
		return ibkrlib.OpenOrderSnapshot{}, ibkrlib.ErrIBKRUnavailable
	}
	snapCtx, cancel := context.WithTimeout(ctx, orderReconcileSnapshotWait)
	defer cancel()
	return c.SnapshotOpenOrders(snapCtx)
}

// openOrderSnapshotContains reports whether the snapshot still carries the
// journal row's broker order. When both sides carry a PermID, that
// account-wide authority must match exactly. Otherwise the client-local
// session order id plus the exact client ID (including valid client 0) pairs
// them, but only for an identical intent: the same contract, action and
// quantity. Session ids repeat after a TWS id reset, and a still-open journal
// row without a PermID (an unacknowledged send) must never pair with another
// order that reused its id.
func openOrderSnapshotContains(snap ibkrlib.OpenOrderSnapshot, view rpc.OrderView) bool {
	_, _, ok := openOrderSnapshotMatch(snap, view)
	return ok
}

func openOrderSnapshotMatch(snap ibkrlib.OpenOrderSnapshot, view rpc.OrderView) (int, ibkrlib.OrderLifecycleEvent, bool) {
	for i, order := range snap.Orders {
		if openOrderSnapshotEventMatches(order, view) {
			return i, order, true
		}
	}
	return -1, ibkrlib.OrderLifecycleEvent{}, false
}

// openOrderSnapshotEventMatches pairs a snapshot row with its journal row:
// by PermID when both carry one, else by the session order id and client id
// for an identical intent only (openOrderSameIntent), so a row the broker
// already stamped pairs with a journal row that has not seen that status
// event yet while a reused session id never pairs a different order.
func openOrderSnapshotEventMatches(order ibkrlib.OrderLifecycleEvent, view rpc.OrderView) bool {
	if view.PermID != 0 && order.PermID != 0 {
		return order.PermID == view.PermID
	}
	if view.ReservedOrderID <= 0 || order.OrderID != view.ReservedOrderID || !order.ClientIDPresent || order.ClientID != view.ClientID {
		return false
	}
	return openOrderSameIntent(order, view)
}

// openOrderSameIntent reports whether a snapshot row and a journal row name
// the same order: the same contract (ConID, or symbol and security type when
// either side has none), the same action and the same quantity.
func openOrderSameIntent(order ibkrlib.OrderLifecycleEvent, view rpc.OrderView) bool {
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

// runOrderReconcileLoop is the standing sweep, launched once per daemon
// lifetime from postConnectSetup. The per-connect settle-delay one-shots are
// scheduled separately on every successful (re)connect.
func (s *Server) runOrderReconcileLoop(ctx context.Context) {
	ticker := time.NewTicker(orderReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reconcileOrderJournalWithBroker(ctx)
		}
	}
}
