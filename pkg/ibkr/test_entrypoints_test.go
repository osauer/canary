// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"time"
)

// Short forms of production entry points that only tests call. They live
// here so the shipped package holds nothing production cannot reach.

// Ordinary subscriptions retain their lease until their cancellation is sent.
// End marks a snapshot cutoff, but does not end an IBKR subscription.
func (s *accountSummarySchedule) enterOrdinary(ctx context.Context, reqID int, epoch uint64) error {
	return s.enterOrdinaryWithin(ctx, reqID, epoch, 0)
}

func (c *Connection) observeNextValidOrderID(id int) {
	if id <= 0 || id > maxProtoInt32 {
		return
	}
	c.reqIDMu.Lock()
	c.observeNextValidOrderIDLocked(id)
	c.reqIDMu.Unlock()
}

// awaitAccountSummarySnapshot blocks until the gateway emits
// accountSummaryEnd for reqID (or timeout elapses) and returns only the
// rows that arrived for that request. The isolation matters: the shared
// accountSummary map is also fed by the streaming reqAccountUpdates
// subscription, so unrelated updates cannot overwrite this request snapshot.
func (c *Connection) awaitAccountSummarySnapshot(reqID int, timeout time.Duration) (map[string]string, AccountSettlementObservation, error) {
	return c.awaitAccountSummarySnapshotContext(context.Background(), reqID, timeout)
}

// handleAccountSummary processes account summary updates from IBKR
func (c *Connection) handleAccountSummary(fields []string) {
	unlockEvidence := c.lockBrokerScopeChange()
	defer unlockEvidence()
	c.handleAccountSummaryUnderBrokerScopeLease(fields)
}

func (c *Connection) lockBrokerScopeChange() func() {
	if c == nil {
		return func() {}
	}
	if c.publicationBarrier != nil {
		c.publicationBarrier.Lock()
	}
	if c.evidenceBarrier != nil {
		c.evidenceBarrier.RLock()
	}
	return func() {
		if c.evidenceBarrier != nil {
			c.evidenceBarrier.RUnlock()
		}
		if c.publicationBarrier != nil {
			c.publicationBarrier.Unlock()
		}
	}
}

// snapshotHandlers returns a copy of the legacy (non-epoch) handlers for a
// message ID. The copy is built under the read lock so callers can run it
// without racing handler removal from callbacks running under other locks.
func (c *Connection) snapshotHandlers(msgID int) []func([]string) {
	c.handlersMu.RLock()
	defer c.handlersMu.RUnlock()
	entries := c.msgHandlers[msgID]
	if len(entries) == 0 {
		return nil
	}
	fns := make([]func([]string), 0, len(entries))
	for _, entry := range entries {
		if entry.fn != nil {
			fns = append(fns, entry.fn)
		}
	}
	return fns
}

func (c *Connection) sendExerciseOptionsFrame(req OptionExerciseRequest, epoch uint64) error {
	return c.sendExerciseOptionsFrameGuarded(context.Background(), req, epoch, nil)
}

func (c *Connector) dispatchOrderLifecycle(ev OrderLifecycleEvent) {
	c.mu.RLock()
	conn := c.conn
	c.mu.RUnlock()
	epoch := uint64(0)
	if conn != nil {
		epoch = conn.BrokerSessionEpoch()
	}
	c.dispatchOrderLifecycleFrom(ConnectorSessionBinding{connector: c, connection: conn, epoch: epoch}, ev)
}

func (c *Connector) dispatchOrderLifecycleFrom(origin ConnectorSessionBinding, ev OrderLifecycleEvent) {
	c.publicationBarrier.RLock()
	defer c.publicationBarrier.RUnlock()
	defer c.rlockEvidenceForOrderFrame(ev.Type)()
	c.dispatchOrderLifecycleUnderBarrier(origin, ev, c.SessionReceiptCurrent(origin))
}

// forceResubscribeDailyPnL tears down and re-issues the account and per-position
// daily-P&L subscriptions, preserving the same account/conId set. Unlike the
// idempotent SubscribeAccountPnL / SubscribePositionDailyPnL, it revives a
// stream the gateway has stopped feeding: the cache identity is cleared first so
// the idempotency guards re-arm, then the old wire subscriptions are cancelled
// and fresh ones requested. Inbound frames from the cancelled reqIDs are ignored
// by handlePnL (reqID mismatch), so no stale frame races the rebuild.
func (c *Connector) forceResubscribeDailyPnL() {
	origin, ok := c.CaptureSession()
	if ok {
		c.forceResubscribeDailyPnLForSession(origin)
	}
}
