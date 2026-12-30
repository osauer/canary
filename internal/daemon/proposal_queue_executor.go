// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The queued executor sends what the owner armed (proposal_queue.go). It runs
// in the proposal loop after every refresh, and the loop also wakes at the
// next send time. Nothing happens before not_before; a record expires at
// not_after. Inside the window every send revalidates like a manual submit,
// by key rather than revision, and a record the gates refuse is held while
// the refusal is one the send can wait out, else cancelled.

// Hold reasons of the settling rule for a queued record. Neither names an
// order, symbol or account.
const (
	queuedHoldHandOrderReason  = "an order placed outside Canary's gate after the owner signed, or modified since, is still working at the broker; this sends once it fills or is cancelled, inside the window"
	queuedHoldUnverifiedReason = "the broker's open-order inventory is unavailable, so a new or modified hand order cannot be ruled out; this sends once it can, inside the window"
	queuedHoldBrokerLinkReason = "the broker link to IBKR Gateway/TWS is not ready"
	queuedHoldUnscopedReason   = "the broker session has no concrete account and paper/live mode yet"
	queuedHoldSessionReason    = "the regular session is not open"
	queuedMinWake              = time.Second
	// queuedSendingStale is how long a record may stay sending in this
	// process before its outcome write is taken as lost and the order journal
	// decides, as after a restart. The executor sends synchronously, so
	// nothing is in flight between cycles.
	queuedSendingStale = queuedSubmitTimeout + time.Minute
	// queuedHoldConfigPaused holds sends while config.toml runs parts of the
	// automation sections on Canary's defaults.
	queuedHoldConfigPaused = "config_automation_paused"
)

// queuedWriteGrant is the request-scoped fact the broker-write gate checks
// for the daemon-owner-queued origin: which record the executor is sending
// right now. It exists only while the executor holds brokerWriteMu.
type queuedWriteGrant struct {
	QueueID string
	Key     string
	Bucket  string
	// CancelOrderRef is the one order a triggered trail may cancel: its own
	// plan's first sale, still working at the broker. Empty for a send.
	CancelOrderRef string
}

// Refusal codes a send can wait out, beyond the readiness groups: transient
// failures of the preview's own broker stages and of local evidence.
var (
	queuedTransientCodes = []string{previewContractUnresolvedCode, previewPositionUnavailableCode, previewNotionalUnavailableCode,
		previewWhatIfFailedCode, previewTokenUnavailableCode, previewGenericFailureCode, "order_journal_unavailable",
		"journal_authority_unavailable", "submit_intent_not_persisted", "proposal_refresh_failed", proposalrow.OrderUnavailableCode,
		"protective_order_evidence_unavailable"}
	queuedHandOrderCodes = []string{proposalrow.OrderExistingCode, proposalrow.OrderUnknownCode}
)

// queuedDisposition says what a refusal means for a waiting record: hold it
// under a hold code, or cancel it under a reason code. A refusal the send
// cannot wait out wins over one it can.
func queuedDisposition(blockers []rpc.TradingBlocker) (hold bool, code, reason string) {
	holdCode, holdReason := "", ""
	for _, b := range blockers {
		c := strings.TrimSpace(b.Code)
		if c == "" {
			continue
		}
		var group string
		switch {
		case slices.Contains(readinessFrozenCodes, c):
			group = rpc.ReadinessTradingFrozen
		case slices.Contains(readinessBrokerCodes, c), slices.Contains(queuedTransientCodes, c):
			group = rpc.ReadinessBrokerUnavailable
		case slices.Contains(readinessHaltCodes, c):
			group = rpc.ReadinessHalted
		case slices.Contains(readinessSessionCodes, c):
			group = rpc.ReadinessMarketClosed
		case slices.Contains(readinessSpreadCodes, c):
			group = rpc.ReadinessSpreadTooWide
		case slices.Contains(readinessQuoteCodes, c):
			group = rpc.ReadinessQuoteUnusable
		case slices.Contains(queuedHandOrderCodes, c):
			group = queuedHoldHandOrder
		case c == previewBoundedWorstCode:
			group = queuedHoldWorstPrice
		case c == "preview_not_submit_eligible":
			return false, queuedReasonWhatIfRefused, nonEmptyString(b.Message, "broker WhatIf did not accept the order")
		default:
			return false, c, nonEmptyString(b.Message, c)
		}
		if holdCode == "" {
			holdCode, holdReason = group, nonEmptyString(b.Message, c)
		}
	}
	if holdCode == "" {
		return false, "", ""
	}
	return true, holdCode, holdReason
}

// runQueuedCycle is one pass of the executor: resolve sends a previous
// process left in flight, expire what can no longer send, follow sent orders
// to their outcome, then send or hold what is due.
func (e *proposalEngine) runQueuedCycle(ctx context.Context) {
	e.runQueuedCycleFor(ctx, nil)
}

// runQueuedCycleFor is runQueuedCycle executing only the waiting records
// that only accepts (all when nil); the bookkeeping before it always runs. The
// exit plan's trail tick runs its plans' records alone, so every other
// record keeps the loop's own cadence.
func (e *proposalEngine) runQueuedCycleFor(ctx context.Context, only func(queuedAuthRecord) bool) {
	if e == nil || !e.queued.attached() || ctx == nil || ctx.Err() != nil {
		return
	}
	if e.passDone != nil {
		defer e.passDone()
	}
	e.endUnreadableQueued(ctx)
	e.recoverQueuedAfterRestart(ctx)
	e.endFlatProtectionQueues(ctx)
	e.expireQueued(ctx)
	e.followQueuedSent(ctx)
	e.settleCarriedTrailSales(ctx)
	e.repriceTrailSales(ctx)
	now := e.clock()
	records := e.queued.list()
	// An exit plan's trail goes before its first sale: a trail that fires
	// this cycle withdraws the sale before it could send.
	slices.SortStableFunc(records, func(a, b queuedAuthRecord) int {
		return boolRank(!queuedPlanTrail(a.Terms)) - boolRank(!queuedPlanTrail(b.Terms))
	})
	for _, rec := range records {
		if only != nil && !only(rec) {
			continue
		}
		if !rec.waiting() || now.Before(rec.Terms.NotBefore) || (!ownerQueueProtection(rec.Terms) && !now.Before(rec.Terms.NotAfter)) {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		e.executeQueued(ctx, rec)
	}
}

// queuedWake is how long Run may wait before the executor next has something
// to do: a send window opening, an arm deadline or a window end. ok is false
// when nothing waits.
func (e *proposalEngine) queuedWake(now time.Time) (time.Duration, bool) {
	if e == nil || !e.queued.attached() {
		return 0, false
	}
	var next time.Time
	consider := func(at time.Time) {
		if at.After(now) && (next.IsZero() || at.Before(next)) {
			next = at
		}
	}
	for _, rec := range e.queued.list() {
		switch {
		case rec.State == rpc.QueuedAuthPrepared:
			consider(rec.Terms.ArmDeadline)
		case rec.waiting():
			consider(rec.Terms.NotBefore)
			consider(rec.Terms.NotAfter)
		}
		if queuedPlanTrail(rec.Terms) && (rec.waiting() || rec.State == rpc.QueuedAuthSent) {
			// A carry-over trail wakes when its next session's watch starts,
			// a sale left from an earlier session included.
			consider(e.trailSessionAt(rec, now).next)
		}
	}
	if next.IsZero() {
		return 0, false
	}
	return max(next.Sub(now), queuedMinWake), true
}

// expireQueued ends the records that can no longer send: prepared and never
// armed within ten minutes, or waiting when the window ends.
func (e *proposalEngine) expireQueued(ctx context.Context) {
	now := e.clock()
	var ended []queuedAuthRecord
	err := e.queued.update(ctx, now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		var events []queuedAuthEvent
		for _, r := range records {
			switch {
			case r.State == rpc.QueuedAuthPrepared && !now.Before(r.Terms.ArmDeadline):
				events = append(events, r.resolve(queuedEventExpired, rpc.QueuedAuthExpired, queuedReasonNotArmed, "the owner's signature did not arrive within ten minutes", now))
			case r.waiting() && !ownerQueueProtection(r.Terms) && !now.Before(r.Terms.NotAfter):
				code, reason := queuedReasonWindowEnded, "the send window ended before every gate passed"
				if queuedPlanTrail(r.Terms) {
					// A trail's window is its plan's validity: say how the plan
					// ended, not that a send was refused.
					code, reason = e.planEndReason(*r)
				}
				if betweenSessions := queuedPlanTrail(r.Terms) && (r.HoldCode == rpc.ReadinessMarketClosed || r.HoldCode == rpc.ReadinessOpeningWindow); r.HoldReason != "" && !betweenSessions {
					reason += "; it was held: " + r.HoldReason
				}
				ev := r.resolve(queuedEventExpired, rpc.QueuedAuthExpired, code, boundedQueuedReason(reason), now)
				ev.ExecutorTickAt = now
				events = append(events, ev)
				ended = append(ended, *r)
			}
		}
		return events
	})
	if err != nil {
		e.server.warnf("queued authorisations: record expiry: %v", err)
		return
	}
	for _, r := range ended {
		e.server.warnf("queued authorisation %s for %s expired unsent: %s", r.Terms.QueueID, r.Terms.Key, r.Reason)
		e.recordQueuedOutcome(r, decisionExpired, r.ReasonCode, r.Reason)
	}
}

// followQueuedSent follows each sent order in the order journal to its
// outcome: fill progress while it works, then filled, partially filled or
// expired unfilled once it is done.
func (e *proposalEngine) followQueuedSent(ctx context.Context) {
	var sent []queuedAuthRecord
	for _, rec := range e.queued.list() {
		if (rec.State == rpc.QueuedAuthSent || queuedFollowsHeldAttempt(rec.Terms) && rec.State == rpc.QueuedAuthHeld) && rec.OrderRef != "" {
			sent = append(sent, rec)
		}
	}
	if len(sent) == 0 || e.server == nil {
		return
	}
	views, err := e.server.loadOrderViewList()
	if err != nil {
		return
	}
	byRef := make(map[string]rpc.OrderView, len(views))
	for _, v := range views {
		if v.OrderRef != "" {
			byRef[v.OrderRef] = v
		}
	}
	now := e.clock()
	var done []queuedAuthRecord
	err = e.queued.update(ctx, now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		var events []queuedAuthEvent
		for _, s := range sent {
			r := records[s.Terms.QueueID]
			if r == nil || (r.State != rpc.QueuedAuthSent && !(queuedFollowsHeldAttempt(r.Terms) && r.State == rpc.QueuedAuthHeld)) {
				continue
			}
			v, ok := byRef[r.OrderRef]
			if !ok || !orderbook.ViewInScope(v, r.scope()) || queuedOwnerOrder(r.Terms) && (v.ConID != r.Terms.Contract.ConID || v.PreviewTokenID != r.PreviewTokenID) {
				continue
			}
			if queuedPlanTrail(r.Terms) {
				// A trail's sale is followed attempt by attempt: it ends the
				// record only when the line is sold or the window is over.
				if ev, ok := trailSaleProgress(r, v, now, e.planEndReason); ok {
					events = append(events, ev)
					if r.final() {
						done = append(done, *r)
					}
				}
				continue
			}
			if ownerQueueProtection(r.Terms) && r.BrokerAcceptedAt.IsZero() {
				switch v.LifecycleStatus {
				case rpc.OrderLifecycleSubmitted, rpc.OrderLifecyclePreSubmitted, rpc.OrderLifecycleFilled:
					r.BrokerAcceptedAt = now
					if r.State == rpc.QueuedAuthHeld {
						events = append(events, r.transition(queuedEventSent, rpc.QueuedAuthSent, now))
					}
					events = append(events, r.note("broker_accepted", r.State, now))
				case rpc.OrderLifecycleRejected:
					if r.BrokerAcceptedAt.IsZero() {
						// Rejected includes duplicate-ID and ambiguous callbacks.
						// Retain the attempt identity; absence of fills is not proof
						// that a new order is safe. Only definitely-unsent attempts
						// in the shared send path may retry automatically.
						r.HeldAt, r.HoldCode, r.HoldReason = now, "broker_rejection_unconfirmed", "The broker rejected the stop. It remains queued; its attempt must be reconciled before retrying."
						if r.State != rpc.QueuedAuthHeld {
							events = append(events, r.transition(queuedEventHeld, rpc.QueuedAuthHeld, now))
						}
						continue
					}
				}
			}
			progressed := v.Filled != r.FilledQuantity || v.PermID != r.PermID && v.PermID != 0
			r.FilledQuantity, r.AvgFillPrice = v.Filled, v.AvgFillPrice
			if v.PermID != 0 {
				r.PermID = v.PermID
			}
			var ev queuedAuthEvent
			if eventType, state, code, reason, done := queuedRecordOrderResolution(v, *r); done {
				ev = r.resolve(eventType, state, code, reason, now)
			} else if progressed && r.FilledQuantity > 0 {
				ev = r.note(queuedEventPartiallyFilled, r.State, now)
			} else {
				continue
			}
			ev.PermID, ev.FillQty, ev.AvgPrice = r.PermID, r.FilledQuantity, r.AvgFillPrice
			events = append(events, ev)
			if r.final() {
				done = append(done, *r)
			}
		}
		return events
	})
	if err != nil {
		e.server.warnf("queued authorisations: record order outcome: %v", err)
		return
	}
	for _, r := range done {
		e.server.infof("queued authorisation %s for %s %s (%g of %d)", r.Terms.QueueID, r.Terms.Key, r.State, r.FilledQuantity, r.QuantitySent)
		e.recordQueuedOutcome(r, r.State, r.ReasonCode, r.Reason)
	}
}

// A full-position mandate can resize the broker order after placement. Its
// original QuantitySent is audit evidence, not the current completion target.
func queuedRecordOrderResolution(v rpc.OrderView, r queuedAuthRecord) (eventType, state, code, reason string, done bool) {
	qty := r.QuantitySent
	if ownerQueueProtection(r.Terms) {
		if !positiveFinite(v.Quantity) || math.Trunc(v.Quantity) != v.Quantity || v.Quantity > 1000000 {
			if orderbook.OrderLifecycleStatusIsTerminal(v.LifecycleStatus) {
				return queuedEventFailed, rpc.QueuedAuthFailed, "fill_unconfirmed", "the final stop quantity could not be verified; check the position", true
			}
			return "", "", "", "", false
		}
		qty = int(v.Quantity)
	}
	return queuedOrderResolution(v, qty)
}

// queuedOrderResolution classifies a sent order's broker view once it has
// ended: filled, partly filled, unfilled, or, when the broker reconciled it
// as gone without a recorded end, failed with its fill unconfirmed (never
// called unfilled). done is false while the order works.
func queuedOrderResolution(v rpc.OrderView, qtySent int) (eventType, state, code, reason string, done bool) {
	if !orderbook.OrderLifecycleStatusIsTerminal(v.LifecycleStatus) {
		return "", "", "", "", false
	}
	switch {
	case qtySent > 0 && v.Filled+1e-9 >= float64(qtySent):
		return queuedEventFilled, rpc.QueuedAuthFilled, "", "filled at the broker", true
	case v.LifecycleStatus == rpc.OrderLifecycleClosedReconciled:
		return queuedEventFailed, rpc.QueuedAuthFailed, "fill_unconfirmed", "the order closed at the broker without a recorded end, so its fill is not confirmed; check the position before any further action", true
	case v.Filled > 0:
		return queuedEventPartiallyFilled, rpc.QueuedAuthPartiallyFilled, v.LifecycleStatus, "the order ended partly filled: " + queuedOrderEnd(v), true
	default:
		return queuedEventExpiredUnfilled, rpc.QueuedAuthExpiredUnfilled, v.LifecycleStatus, "the order ended unfilled: " + queuedOrderEnd(v), true
	}
}

func queuedOrderEnd(v rpc.OrderView) string {
	if msg := strings.TrimSpace(v.LastMessage); msg != "" {
		return v.LifecycleStatus + " (" + truncateBlockerCause(msg) + ")"
	}
	return v.LifecycleStatus
}

// endUnreadableQueued ends the records this build cannot fully read
// (queuedRecordProblem) before anything else runs: an unsent one is
// cancelled, and one caught sending, sent or in an unknown state fails for
// the owner to confirm against the order journal. None is ever sent.
func (e *proposalEngine) endUnreadableQueued(ctx context.Context) {
	now := e.clock()
	var ended []queuedAuthRecord
	err := e.queued.update(ctx, now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		var events []queuedAuthEvent
		for _, r := range records {
			problem := queuedRecordProblem(*r)
			if problem == "" || r.final() && slices.Contains(queuedKnownStates, r.State) {
				continue
			}
			r.problem = ""
			var ev queuedAuthEvent
			switch r.State {
			case rpc.QueuedAuthPrepared, rpc.QueuedAuthArmed, rpc.QueuedAuthHeld:
				ev = r.resolve(queuedEventCancelled, rpc.QueuedAuthCancelled, queuedReasonRecordUnreadable, problem+"; nothing was sent", now)
			case rpc.QueuedAuthSent:
				ev = r.resolve(queuedEventFailed, rpc.QueuedAuthFailed, queuedReasonRecordUnreadable, problem+"; the order reached the broker, so follow it in the order journal", now)
			default:
				ev = r.resolve(queuedEventFailed, rpc.QueuedAuthFailed, queuedReasonRecordUnreadable, problem+"; confirm against the order journal and broker statements; not resent", now)
			}
			ev.ExecutorTickAt = now
			events = append(events, ev)
			ended = append(ended, *r)
		}
		return events
	})
	if err != nil {
		e.server.warnf("queued authorisations: ending unreadable records: %v", err)
		return
	}
	for _, r := range ended {
		e.server.warnf("queued authorisation %s for %s ended unreadable: %s", r.Terms.QueueID, r.Terms.Key, r.Reason)
		e.recordQueuedOutcome(r, r.State, r.ReasonCode, r.Reason)
	}
}

// recoverQueuedAfterRestart resolves records a previous process left in
// sending. The intent was persisted before the broker call and the order
// journal stages its send attempt before the first frame, so the journal
// decides: a journaled send is sent, a staged attempt without an outcome is
// unclear and never resent, and no trace at all proves nothing went out, so
// the record waits again for a send inside its window, or ends cancelled if
// the owner cancelled it meanwhile. A record this process left sending
// because its outcome write failed is resolved the same way once stale.
func (e *proposalEngine) recoverQueuedAfterRestart(ctx context.Context) {
	var stuck []queuedAuthRecord
	now := e.clock()
	for _, rec := range e.queued.list() {
		if rec.State == rpc.QueuedAuthSending && (rec.SendingAt.Before(e.startedAt) || now.Sub(rec.SendingAt) > queuedSendingStale) {
			stuck = append(stuck, rec)
		}
	}
	if len(stuck) == 0 || e.server == nil || e.server.orders.orderJournal == nil {
		return
	}
	journal, err := e.server.orders.orderJournal.LoadEvents(0)
	if err != nil {
		e.server.warnf("queued authorisations: restart recovery cannot read the order journal: %v", err)
		return
	}
	var recovered []queuedAuthRecord
	err = e.queued.update(ctx, now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		var events []queuedAuthEvent
		for _, s := range stuck {
			r := records[s.Terms.QueueID]
			if r == nil || r.State != rpc.QueuedAuthSending {
				continue
			}
			outcome, orderRef := queuedJournalSendOutcome(journal, *r)
			if orderRef != "" {
				r.OrderRef = orderRef
			}
			across := "across the restart"
			if !r.SendingAt.Before(e.startedAt) {
				across = "because its outcome was not recorded"
			}
			var ev queuedAuthEvent
			switch {
			case outcome == orderbook.OrderSendReached:
				r.SentAt = now
				ev = r.transition(queuedEventRecovered, rpc.QueuedAuthSent, now)
				ev.Reason = "the order reached the broker; confirmed from the order journal " + across
			case outcome == orderbook.OrderSendUnclear:
				if queuedFollowsHeldAttempt(r.Terms) {
					r.HoldCode, r.HoldReason = queuedReasonSendUnclear, "Broker acceptance is unconfirmed; checking the existing attempt, never resending it."
					ev = r.transition(queuedEventHeld, rpc.QueuedAuthHeld, now)
					break
				}
				ev = r.resolve(queuedEventRecovered, rpc.QueuedAuthFailed, queuedReasonSendUnclear, "the broker send outcome is unknown "+across+"; confirm against the order journal and broker statements; not resent", now)
			case r.CancelRequested:
				ev = r.resolve(queuedEventCancelled, rpc.QueuedAuthCancelled, queuedReasonOwnerCancelled, "cancelled by the owner while the order was being placed; the order journal shows the attempt never reached the broker, so nothing was sent", now)
			default:
				r.SendingAt, r.PreviewTokenID, r.OrderRef, r.QuantitySent, r.LimitPrice, r.SendQuote, r.Late = time.Time{}, "", "", 0, 0, nil, false
				ev = r.transition(queuedEventRecovered, rpc.QueuedAuthArmed, now)
				ev.ReasonCode, ev.Reason = queuedReasonRestartBeforeSend, "the send stopped "+across+" before it reached the broker; nothing was sent, and the send is retried inside the window after full revalidation"
			}
			ev.DaemonStartedAt, ev.ExecutorTickAt = e.startedAt, now
			events = append(events, ev)
			recovered = append(recovered, *r)
		}
		return events
	})
	if err != nil {
		e.server.warnf("queued authorisations: restart recovery: %v", err)
		return
	}
	for _, r := range recovered {
		e.server.warnf("queued authorisation %s for %s recovered after restart: %s", r.Terms.QueueID, r.Terms.Key, r.State)
	}
}

// executeQueued revalidates one waiting record inside its window and sends
// it, or holds or cancels it.
func (e *proposalEngine) executeQueued(ctx context.Context, rec queuedAuthRecord) {
	s := e.server
	if s == nil {
		return
	}
	if queuedOwnerOrder(rec.Terms) && rec.OrderRef != "" {
		return
	}
	now := e.clock()
	if problem := queuedRecordProblem(rec); problem != "" {
		e.cancelQueued(ctx, rec, queuedReasonRecordUnreadable, problem)
		return
	}
	scope := e.currentScope()
	switch {
	case !brokerScopeConcrete(scope):
		e.holdQueued(ctx, rec, rpc.ReadinessBrokerUnavailable, queuedHoldUnscopedReason)
		return
	case !sameBrokerScope(scope, rec.scope()):
		if ownerQueueProtection(rec.Terms) {
			e.holdQueued(ctx, rec, queuedReasonAccountChanged, "Protection waits for its original account and mode.")
			return
		}
		e.cancelQueued(ctx, rec, queuedReasonAccountChanged, "the connected account or paper/live mode changed after the owner signed")
		return
	}
	// An exit plan's trail watches the stock (under a freeze too) and sells
	// only once it fires; its first sale stands aside once it has.
	if queuedPlanOf(rec.Terms) != nil {
		var proceed bool
		if rec, proceed = e.advanceExitPlan(ctx, rec); !proceed {
			return
		}
	}
	if s.tradingFrozen() {
		e.holdQueued(ctx, rec, rpc.ReadinessTradingFrozen, tradingFrozenBlockerMessage)
		return
	}
	if paused, sections := s.configPausesAutomation(); paused {
		e.holdQueued(ctx, rec, queuedHoldConfigPaused, fmt.Sprintf("config.toml [%s] runs on Canary's defaults; the send waits inside its window until the file is fixed and Canary restarted", strings.Join(sections, "], [")))
		return
	}
	if !s.tradingGatewayReady() {
		e.holdQueued(ctx, rec, rpc.ReadinessBrokerUnavailable, queuedHoldBrokerLinkReason)
		return
	}
	if session, ok := s.previewSession(marketcal.Market(rec.Terms.Market), now); !ownerQueueProtection(rec.Terms) && ok && session.State != marketcal.StateUnknown && !session.IsOpen {
		e.holdQueued(ctx, rec, rpc.ReadinessMarketClosed, nonEmptyString(sessionClosedPhrase(session), queuedHoldSessionReason))
		return
	}
	if rec.Terms.Version == 1 && !s.cfg.AutoTrade.WithDefaults().FastPathEnabledResolved() {
		e.cancelQueued(ctx, rec, "fast_path_disabled", "proposal submit was disabled by [auto_trade].fast_path_enabled after the owner signed")
		return
	}
	prop, blockers, code, reason := e.queuedResolve(ctx, rec)
	if code != "" {
		e.cancelQueued(ctx, rec, code, reason)
		return
	}
	if len(blockers) > 0 {
		e.settleQueuedRefusal(ctx, rec, blockers)
		return
	}
	book := e.automaticSettlingBook(ctx, scope, true)
	settling := book.holdSince(rec.ArmedAt, rec.SettlingBaseline, rec.SettlingBaselineKnown)
	if queuedPlanOf(rec.Terms) != nil {
		// An exit plan's sale is held only by hand orders on its own option.
		settling = book.holdSinceOn(rec.Terms.Contract, rec.ArmedAt, rec.SettlingBaseline, rec.SettlingBaselineKnown)
	}
	switch settling {
	case "":
	case automaticHoldUnavailable:
		e.holdQueued(ctx, rec, rpc.ReadinessBrokerUnavailable, queuedHoldUnverifiedReason)
		return
	default:
		e.holdQueued(ctx, rec, queuedHoldHandOrder, queuedHoldHandOrderReason)
		return
	}
	// A fired trail whose next price step would repeat the ended attempt's
	// limit on the same quote moves to the following step at once.
	for range len(trailSaleSteps) {
		if !e.sendQueued(ctx, rec, prop) {
			break
		}
	}
}

// queuedResolve revalidates a record's row by key, not revision: the row
// must still exist with the signed row terms, position and policy. Revision
// churn never cancels. It returns the current row and the blockers it
// carries, or the reason code and reason to cancel with.
func (e *proposalEngine) queuedResolve(ctx context.Context, rec queuedAuthRecord) (rpc.TradeProposal, []rpc.TradingBlocker, string, string) {
	if queuedOwnerOrder(rec.Terms) {
		return e.resolveOwnerQueue(ctx, rec)
	}
	var snap rpc.TradeProposalSnapshot
	var err error
	if e.queuedRefreshForTest != nil {
		snap, err = e.queuedRefreshForTest(ctx)
	} else {
		snap, err = e.Refresh(ctx, false)
	}
	if err != nil {
		// A failed refresh may leave an older snapshot; the send waits for a
		// current one rather than revalidating against it.
		blockers := snap.Blockers
		if len(blockers) == 0 || len(snap.Proposals) > 0 {
			blockers = []rpc.TradingBlocker{{Code: "proposal_refresh_failed", Message: err.Error()}}
		}
		return rpc.TradeProposal{}, blockers, "", ""
	}
	if len(snap.Blockers) > 0 && len(snap.Proposals) == 0 {
		return rpc.TradeProposal{}, snap.Blockers, "", ""
	}
	if len(snap.AutoTrade.Blockers) > 0 {
		return rpc.TradeProposal{}, snap.AutoTrade.Blockers, "", ""
	}
	if !sameBrokerScope(stateio.RecordScope(snap.Broker, snap.AccountID, snap.AccountMode), rec.scope()) {
		return rpc.TradeProposal{}, nil, queuedReasonAccountChanged, "the proposals now belong to a different account or paper/live mode"
	}
	i := slices.IndexFunc(snap.Proposals, func(p rpc.TradeProposal) bool { return p.Key == rec.Terms.Key })
	if i < 0 {
		return rpc.TradeProposal{}, nil, queuedReasonRowGone, "the rule no longer proposes this reduction"
	}
	prop := snap.Proposals[i]
	switch {
	case queuedRowTermsDigest(prop) != rec.Terms.RowTermsDigest:
		return prop, nil, queuedReasonRowTermsChanged, "the proposal's contract, side or effect changed after the owner signed"
	case snap.EffectivePolicyFingerprint != rec.Terms.PolicyFingerprint:
		return prop, nil, queuedReasonPolicyChanged, "the protection policy changed after the owner signed"
	case prop.SourceFingerprints.EffectiveRulebook != rec.Terms.RulebookFingerprint:
		return prop, nil, queuedReasonPolicyChanged, "the Rulebook changed after the owner signed"
	case math.Abs(prop.PositionQuantity-rec.Terms.PositionQuantity) > 1e-9:
		return prop, nil, queuedReasonPositionChanged, fmt.Sprintf("the position changed from %g to %g after the owner signed", rec.Terms.PositionQuantity, prop.PositionQuantity)
	}
	return prop, proposalrow.MergeBlockers(snap.Blockers, prop.Blockers), "", ""
}

// settleQueuedRefusal holds or cancels a record on a refusal that sent
// nothing.
func (e *proposalEngine) settleQueuedRefusal(ctx context.Context, rec queuedAuthRecord, blockers []rpc.TradingBlocker) {
	hold, code, reason := queuedDisposition(blockers)
	if queuedOwnerOrder(rec.Terms) && code != "" {
		hold = true
	}
	switch {
	case hold:
		e.holdQueued(ctx, rec, code, reason)
	case code != "":
		e.cancelQueued(ctx, rec, code, reason)
	}
}

// holdQueued records what a waiting record waits for, once per hold code.
func (e *proposalEngine) holdQueued(ctx context.Context, rec queuedAuthRecord, code, reason string) {
	now := e.clock()
	reason = boundedQueuedReason(reason)
	changed := false
	err := e.queued.update(ctx, now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		r := records[rec.Terms.QueueID]
		if r == nil || !r.waiting() || r.State == rpc.QueuedAuthHeld && r.HoldCode == code {
			return nil
		}
		if r.HeldAt.IsZero() {
			r.HeldAt = now.UTC()
		}
		r.HoldCode, r.HoldReason = code, reason
		ev := r.transition(queuedEventHeld, rpc.QueuedAuthHeld, now)
		ev.ReasonCode, ev.Reason, ev.ExecutorTickAt = code, reason, now
		changed = true
		return []queuedAuthEvent{ev}
	})
	if err != nil {
		e.server.warnf("queued authorisation %s: record hold: %v", rec.Terms.QueueID, err)
		return
	}
	if changed {
		e.server.infof("queued authorisation %s for %s held (%s): %s", rec.Terms.QueueID, rec.Terms.Key, code, reason)
		e.recordQueuedOutcome(rec, decisionHeld, code, reason)
	}
}

// cancelQueued ends a waiting record the gates refused for good.
func (e *proposalEngine) cancelQueued(ctx context.Context, rec queuedAuthRecord, code, reason string) {
	now := e.clock()
	changed := false
	err := e.queued.update(ctx, now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		r := records[rec.Terms.QueueID]
		if r == nil || !r.waiting() {
			return nil
		}
		ev := r.resolve(queuedEventCancelled, rpc.QueuedAuthCancelled, code, reason, now)
		ev.ExecutorTickAt = now
		changed = true
		return []queuedAuthEvent{ev}
	})
	if err != nil {
		e.server.warnf("queued authorisation %s: record cancel: %v", rec.Terms.QueueID, err)
		return
	}
	if changed {
		e.server.warnf("queued authorisation %s for %s cancelled unsent (%s): %s", rec.Terms.QueueID, rec.Terms.Key, code, reason)
		e.recordQueuedOutcome(rec, decisionCancelled, code, reason)
	}
}

// sendQueued performs one send under brokerWriteMu and the record's grant.
// The intent (state sending, preview token id, price and quote) is persisted
// after the bounded preview passes every gate and before the broker call, so
// a crash in between is resolved from the order journal and never produces a
// second order.
// queuedSendRun carries one autonomous queued-authorisation attempt from
// signed-term verification and durable QueuedAuthSending staging through
// post-send journal outcome resolution and final record persistence.
type queuedSendRun struct {
	id      string
	current queuedAuthRecord
	terms   rpc.QueuedAuthTerms
	prop    rpc.TradeProposal
	params  rpc.TradeProposalSubmitParams

	// mismatch and problem end the record: the draft cannot sit inside the
	// signed terms, or the record cannot be read as signed. outside means the
	// window ended before staging; expiry ends the record.
	staged      bool
	stagedToken string
	mismatch    string
	problem     string
	outside     bool
	planStop    bool
	planBusy    bool
	stepSkip    bool
	placeErr    error

	res        rpc.TradeProposalSubmitResult
	err        error
	finish     time.Time
	outcome    orderbook.OrderSendOutcome
	journalRef string
}

func (e *proposalEngine) sendQueued(ctx context.Context, rec queuedAuthRecord, prop rpc.TradeProposal) (skipped bool) {
	s := e.server
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	id := rec.Terms.QueueID
	current, ok := e.queued.get(id)
	if !ok || !current.waiting() {
		// A cancel landed between the list and the lock.
		return
	}
	s.brokerWrites.queuedGrant.Store(&queuedWriteGrant{QueueID: id, Key: current.Terms.Key, Bucket: current.Terms.Bucket})
	defer s.brokerWrites.queuedGrant.Store(nil)
	terms := current.Terms
	if queuedOwnerOrder(terms) {
		fresh, blockers, code, reason := e.resolveOwnerQueue(ctx, current)
		if code != "" {
			e.cancelQueued(ctx, current, code, reason)
			return
		}
		if len(blockers) > 0 {
			e.settleQueuedRefusal(ctx, current, blockers)
			return
		}
		prop = fresh
	}
	qs := &queuedSendRun{
		id:      id,
		current: current,
		terms:   terms,
		prop:    prop,
		params: rpc.TradeProposalSubmitParams{
			Key: prop.Key, Revision: prop.Revision, Quantity: min(terms.MaxQuantity, prop.Quantity), FastPath: true,
			Origin: rpc.OrderOriginDaemonOwnerQueued, TimeoutMs: int(queuedSubmitTimeout.Milliseconds()),
		},
	}
	submit := func(opts proposalSubmitOptions) (rpc.TradeProposalSubmitResult, error) {
		if queuedOwnerOrder(qs.terms) {
			return e.submitOwnerQueue(ctx, qs.current, qs.prop, opts)
		}
		return e.submit(ctx, qs.params, opts)
	}
	qs.res, qs.err = submit(proposalSubmitOptions{
		queued:       &qs.current,
		resolved:     &qs.prop,
		bounded:      &rpc.OrderBoundedLimit{Concession: terms.Concession, WorstPrice: terms.WorstPrice, MaxSpreadPctOfMid: terms.MaxSpreadPctOfMid},
		placeRefused: func(err error) { qs.placeErr = err },
		beforePlace: func(_ rpc.TradeProposal, preview *rpc.OrderPreviewResult) error {
			if err := qs.checkSignedTerms(preview); err != nil {
				return err
			}
			return e.queuedSendStageIntent(ctx, qs, preview)
		},
	})
	qs.finish = e.clock()
	if !qs.staged {
		return e.queuedSendHandleUnstaged(ctx, qs)
	}
	e.queuedSendResolveOutcome(qs)
	return e.queuedSendCommitAndLog(ctx, qs)
}

// checkSignedTerms verifies that the previewed draft still sits inside the
// owner-signed contract, side, quantity, trail/coverage, and worst-price bounds
// and does not repeat an ended trail step on the same quote.
func (qs *queuedSendRun) checkSignedTerms(preview *rpc.OrderPreviewResult) error {
	terms := qs.terms
	// The row and the preview are both reduce-only (the submit
	// path's safety gate); the draft must also sit inside the signed
	// contract, side, quantity and price.
	switch {
	case preview.Draft.Contract.ConID != terms.Contract.ConID || !strings.EqualFold(preview.Draft.Action, terms.Action):
		qs.mismatch = "the preview does not describe the signed contract and side"
	case preview.Draft.Quantity <= 0 || !ownerQueueProtection(terms) && !queuedPlanTrail(terms) && preview.Draft.Quantity > terms.MaxQuantity:
		qs.mismatch = "the preview quantity is outside the signed maximum"
	case ownerQueueProtection(terms) && (float64(preview.Draft.Quantity) != preview.Position.Before || !orderbook.TrailSpecsEquivalent(preview.Draft.Trail, terms.OwnerOrder.Trail)):
		qs.mismatch = "the preview changed full-position coverage or the approved trail"
	case queuedPlanTrail(terms):
		// A trail sells what is held, never more, at a positive limit
		// and with no minimum price.
		if float64(preview.Draft.Quantity) > preview.Position.Before || preview.Draft.Quantity > trailLineCap(qs.current)-qs.current.Watch.SaleFilled || !positiveFinite(preview.Draft.LimitPrice) {
			qs.mismatch = "the preview would sell more than is held, or without a price"
		}
	case queuedOwnerOrder(terms) && !ownerQueueProtection(terms) && preview.Draft.Quantity != terms.MaxQuantity:
		qs.mismatch = "the preview changed the approved quantity"
	case queuedPlanFirstSale(terms) && terms.WorstPrice == 0:
		if !positiveFinite(preview.Draft.LimitPrice) {
			qs.mismatch = "the preview carries no price"
		}
	case !ownerQueueProtection(terms) && !queuedLimitInside(terms.Action, preview.Draft.LimitPrice, terms.WorstPrice):
		qs.mismatch = "the preview limit is beyond the signed worst price"
	}
	if qs.mismatch != "" {
		return errors.New(qs.mismatch)
	}
	if trailStepRepeats(qs.current, preview) {
		qs.stepSkip = true
		return errors.New("the price step would repeat the ended attempt's limit on the same quote")
	}
	return nil
}

// queuedSendStageIntent re-reads the signed record inside e.queued.update,
// verifies the time window and exit-plan conflict latch, transitions the record
// to QueuedAuthSending, and confirms ownership of the preview token before any
// broker send is attempted.
func (e *proposalEngine) queuedSendStageIntent(ctx context.Context, qs *queuedSendRun, preview *rpc.OrderPreviewResult) error {
	at := e.clock()
	stageErr := e.queued.update(ctx, at, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		r := records[qs.id]
		if r == nil || !r.waiting() {
			return nil
		}
		// The stored terms are read again as signed, and the send stays
		// inside the window, at the moment the intent is staged.
		if qs.problem = queuedRecordProblem(*r); qs.problem != "" {
			return nil
		}
		if at.Before(r.Terms.NotBefore) || !ownerQueueProtection(r.Terms) && !at.Before(r.Terms.NotAfter) {
			qs.outside = true
			return nil
		}
		// The plan is read again at the moment the intent is staged,
		// in the store update the trail latches in too: a first sale
		// never stages once its trail fired, and a trail never stages
		// beside a first sale that is live or working.
		if qs.planStop, qs.planBusy = queuedPlanStageConflict(records, r); qs.planStop || qs.planBusy {
			return nil
		}
		var events []queuedAuthEvent
		if r.State == rpc.QueuedAuthHeld {
			r.HeldAt, r.HoldCode, r.HoldReason = time.Time{}, "", ""
			events = append(events, r.transition(queuedEventResumed, rpc.QueuedAuthArmed, at))
		}
		r.SendingAt, r.PreviewTokenID, r.OrderRef = at.UTC(), preview.PreviewTokenID, preview.Draft.OrderRef
		if queuedPlanTrail(r.Terms) {
			r.Watch.SaleAttempts++
		}
		r.QuantitySent, r.LimitPrice, r.SendQuote = preview.Draft.Quantity, preview.Draft.LimitPrice, queuedSendQuote(preview.Quote)
		lateFrom := r.Terms.NotBefore
		if !r.Watch.TriggeredAt.IsZero() {
			lateFrom = r.Watch.TriggeredAt
		}
		r.Late = at.Sub(lateFrom) > queuedLateAfter
		ev := r.transition(queuedEventSending, rpc.QueuedAuthSending, at)
		ev.QtySent, ev.Limit, ev.Quote, ev.Late, ev.Origin = r.QuantitySent, r.LimitPrice, r.SendQuote, r.Late, rpc.OrderOriginDaemonOwnerQueued
		if queuedPlanTrail(r.Terms) {
			ev.SaleStep = trailSaleSteps[trailStep(r.Watch.SaleStep)].name
		}
		ev.DaemonStartedAt, ev.ExecutorTickAt = e.startedAt, at
		return append(events, ev)
	})
	if stageErr != nil {
		return fmt.Errorf("persist queued send intent: %w", stageErr)
	}
	// Only the attempt whose token the intent names may send.
	if got, ok := e.queued.get(qs.id); !ok || got.State != rpc.QueuedAuthSending || got.PreviewTokenID != preview.PreviewTokenID {
		return errors.New("the queued authorisation was cancelled or taken before the broker call")
	}
	qs.staged, qs.stagedToken = true, preview.PreviewTokenID
	return nil
}

// queuedSendHandleUnstaged settles a send attempt that stopped before staging
// QueuedAuthSending, cancelling on terminal mismatches, holding on transient
// plan/WhatIf blockers, or advancing a repeated trail step.
func (e *proposalEngine) queuedSendHandleUnstaged(ctx context.Context, qs *queuedSendRun) bool {
	switch {
	case qs.mismatch != "":
		e.cancelQueued(ctx, qs.current, queuedReasonSendRefused, qs.mismatch+"; nothing was sent")
		return false
	case qs.problem != "":
		e.cancelQueued(ctx, qs.current, queuedReasonRecordUnreadable, qs.problem)
		return false
	case qs.outside:
		return false
	case qs.planStop:
		e.cancelQueued(ctx, qs.current, queuedReasonPlanStopTriggered, "the plan's trail fired before this sale was sent; it was withdrawn unsent")
		return false
	case qs.planBusy:
		e.holdQueued(ctx, qs.current, queuedHoldFirstSaleCancelling, "the plan's first sale is live or working at the broker; the trail sells what is held once it has ended")
		return false
	case qs.stepSkip:
		return e.skipTrailStep(ctx, qs.current)
	}
	if qs.err == nil && len(qs.res.Blockers) == 0 {
		return false
	}
	blockers := slices.Clone(qs.res.Blockers)
	if len(blockers) == 0 {
		blockers = previewFailureBlockers(qs.err)
	}
	// WhatIf that the broker never answered is not a refusal: only a
	// rejected WhatIf cancels the record.
	if qs.res.Preview != nil && qs.res.Preview.WhatIf.Status != rpc.OrderWhatIfStatusRejected {
		for i := range blockers {
			if blockers[i].Code == "preview_not_submit_eligible" {
				blockers[i].Code = previewWhatIfFailedCode
			}
		}
	}
	e.settleQueuedRefusal(ctx, qs.current, blockers)
	return false
}

// queuedSendResolveOutcome determines whether a staged QueuedAuthSending
// attempt reached the broker, was refused before any wire write (such as by the
// trading freeze), or ended with an unconfirmed journal disposition.
func (e *proposalEngine) queuedSendResolveOutcome(qs *queuedSendRun) {
	qs.outcome, qs.journalRef = orderbook.OrderSendReached, ""
	if qs.err == nil && qs.res.Accepted {
		return
	}
	// A staged send that did not return accepted may still have reached
	// the broker; the order journal says what went out. The freeze's
	// typed refusal proves by itself that nothing did.
	qs.outcome = orderbook.OrderSendUnclear
	if automaticFrozenRefusal(qs.res, qs.err, qs.placeErr) {
		qs.outcome = orderbook.OrderSendNone
		return
	}
	if e.server.orders.orderJournal != nil {
		if journal, loadErr := e.server.orders.orderJournal.LoadEvents(0); loadErr == nil {
			qs.outcome, qs.journalRef = queuedJournalSendOutcome(journal, queuedAuthRecord{Terms: qs.terms, PreviewTokenID: qs.stagedToken})
		}
	}
}

// queuedSendCommitAndLog records the final post-send record transition (Sent,
// Cancelled, Held, or Failed) and emits the corresponding audit log and
// decision telemetry.
func (e *proposalEngine) queuedSendCommitAndLog(ctx context.Context, qs *queuedSendRun) bool {
	s := e.server
	var final queuedAuthRecord
	outcomeErr := e.queued.update(ctx, qs.finish, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		r := records[qs.id]
		if r == nil || r.State != rpc.QueuedAuthSending {
			return nil
		}
		var ev queuedAuthEvent
		switch qs.outcome {
		case orderbook.OrderSendReached:
			r.SentAt, r.OrderRef = qs.finish.UTC(), nonEmptyString(qs.res.OrderRef, nonEmptyString(qs.journalRef, r.OrderRef))
			ev = r.transition(queuedEventSent, rpc.QueuedAuthSent, qs.finish)
			ev.QtySent, ev.Limit, ev.Late, ev.Origin = r.QuantitySent, r.LimitPrice, r.Late, rpc.OrderOriginDaemonOwnerQueued
		case orderbook.OrderSendNone, orderbook.OrderSendFailedUnsent:
			// Nothing reached the broker: the freeze or a gate refused the
			// place before its first frame, or before it staged anything.
			// The record waits again with its spent token proven unsent; the
			// next attempt revalidates and previews afresh inside the window.
			// An owner cancel that arrived meanwhile ends it instead.
			if r.CancelRequested {
				ev = r.resolve(queuedEventCancelled, rpc.QueuedAuthCancelled, queuedReasonOwnerCancelled, "cancelled by the owner while the order was being placed; the attempt never reached the broker, so nothing was sent", qs.finish)
				break
			}
			code, reason := rpc.ReadinessBrokerUnavailable, "the send was refused before it reached the broker ("+automaticOutcomeReason(qs.res, qs.err)+"); it is retried inside the window"
			if automaticFrozenRefusal(qs.res, qs.err, qs.placeErr) {
				code, reason = rpc.ReadinessTradingFrozen, tradingFrozenBlockerMessage
			}
			r.SendingAt, r.PreviewTokenID, r.OrderRef, r.QuantitySent, r.LimitPrice, r.SendQuote, r.Late = time.Time{}, "", "", 0, 0, nil, false
			r.HeldAt, r.HoldCode, r.HoldReason = qs.finish.UTC(), code, boundedQueuedReason(reason)
			ev = r.transition(queuedEventHeld, rpc.QueuedAuthHeld, qs.finish)
			ev.ReasonCode, ev.Reason = code, r.HoldReason
		default:
			if queuedFollowsHeldAttempt(r.Terms) {
				r.HoldCode, r.HoldReason = queuedReasonSendUnclear, "Broker acceptance is unconfirmed; checking the existing attempt, never resending it."
				ev = r.transition(queuedEventHeld, rpc.QueuedAuthHeld, qs.finish)
				break
			}
			ev = r.resolve(queuedEventFailed, rpc.QueuedAuthFailed, queuedReasonSendUnclear,
				"the send did not return a confirmed result: "+automaticOutcomeReason(qs.res, qs.err)+"; confirm against the order journal and broker statements; not resent", qs.finish)
		}
		ev.ExecutorTickAt = qs.finish
		final = *r
		return []queuedAuthEvent{ev}
	})
	if outcomeErr != nil {
		s.warnf("queued authorisation %s: record send outcome: %v", qs.id, outcomeErr)
		return false
	}
	switch final.State {
	case rpc.QueuedAuthSent:
		s.infof("queued authorisation %s: sent %s %d %s at %g", qs.id, strings.ToLower(qs.terms.Action), final.QuantitySent, qs.terms.Key, final.LimitPrice)
		if final.CancelRequested {
			// The owner asked to cancel while it was being placed, but it
			// reached the broker: only a broker cancel stops it now.
			note := "the owner's cancel arrived while the order was being placed, after it reached the broker; cancel it with `canary order cancel " + final.OrderRef + "`"
			s.warnf("queued authorisation %s: %s", qs.id, note)
			e.recordQueuedOutcome(final, decisionSent, "cancel_too_late", note)
			break
		}
		e.recordQueuedOutcome(final, decisionSent, "", "")
	case rpc.QueuedAuthCancelled:
		s.infof("queued authorisation %s cancelled while it was being placed; nothing was sent", qs.id)
		e.recordQueuedOutcome(final, decisionCancelled, final.ReasonCode, final.Reason)
	case rpc.QueuedAuthHeld:
		s.infof("queued authorisation %s held after a refused send (%s): %s", qs.id, final.HoldCode, final.HoldReason)
		e.recordQueuedOutcome(final, decisionHeld, final.HoldCode, final.HoldReason)
	default:
		s.warnf("queued authorisation %s for %s failed (%s): %s", qs.id, qs.terms.Key, final.ReasonCode, final.Reason)
		e.recordQueuedOutcome(final, decisionFailed, final.ReasonCode, final.Reason)
	}
	return false
}

// queuedSubmitBlockers is the proposal-side half of the origin gate: the
// row must be the one the executor holds a grant for, the record must still
// be waiting, and proposal submit must still be enabled.
func (e *proposalEngine) queuedSubmitBlockers(prop rpc.TradeProposal, rec *queuedAuthRecord) []rpc.TradingBlocker {
	unauthorised := []rpc.TradingBlocker{{Code: "daemon_origin_unauthorised", Message: "queued submission requires the executor's grant for this record",
		Action: "Queue the proposal through Desk, or submit it by hand."}}
	if e == nil || e.server == nil || rec == nil {
		return unauthorised
	}
	grant := e.server.brokerWrites.queuedGrant.Load()
	current, ok := e.queued.get(rec.Terms.QueueID)
	if grant == nil || grant.QueueID != rec.Terms.QueueID || grant.Key != prop.Key || grant.Bucket != prop.Bucket || !ok || !current.waiting() {
		return unauthorised
	}
	if !e.server.cfg.AutoTrade.WithDefaults().FastPathEnabledResolved() {
		return []rpc.TradingBlocker{{Code: "fast_path_disabled", Message: "proposal submit is disabled by [auto_trade].fast_path_enabled"}}
	}
	return nil
}

// daemonOwnerQueuedOriginBlockers is the origin-specific policy for the
// executor's writes: accepted only while it holds a grant for one record that
// is still an authorised intent (waiting, or sending once its intent is
// persisted). Every other gate is evaluated by the same authorization as a
// human write.
func (s *Server) daemonOwnerQueuedOriginBlockers() []rpc.TradingBlocker {
	unauthorised := []rpc.TradingBlocker{{Code: "daemon_origin_unauthorised",
		Message: "daemon-owner-queued writes are issued only by the daemon's queued executor for an armed, owner-signed record",
		Action:  "Queue the proposal through Desk, or submit it by hand."}}
	if s == nil || s.engines.tradeProposals == nil {
		return unauthorised
	}
	grant := s.brokerWrites.queuedGrant.Load()
	if grant == nil {
		return unauthorised
	}
	rec, ok := s.engines.tradeProposals.queued.get(grant.QueueID)
	// A triggered trail re-pricing its sale cancels its own working order,
	// and only that one (queuedGrantCoversCancel).
	ownSale := ok && grant.CancelOrderRef != "" && queuedPlanTrail(rec.Terms) && rec.State == rpc.QueuedAuthSent && rec.OrderRef == grant.CancelOrderRef
	if !ok || !rec.liveIntent() && !ownSale || rec.Terms.Key != grant.Key || rec.Terms.Bucket != grant.Bucket || rec.CancelRequested || !rec.MandateEndedAt.IsZero() {
		return unauthorised
	}
	now := s.engines.tradeProposals.clock()
	if now.Before(rec.Terms.NotBefore) || !ownerQueueProtection(rec.Terms) && !now.Before(rec.Terms.NotAfter) {
		return []rpc.TradingBlocker{{Code: "queued_window_closed", Message: "The signed queue send window is not open."}}
	}
	return nil
}

// queuedLiveIntentFor reports the key of an armed, held or sending record for
// one contract and side in the current broker scope.
func (e *proposalEngine) queuedLiveIntentFor(contractSide string) (string, bool) {
	rec, ok := e.queuedLiveRecordFor(contractSide)
	return rec.Terms.Key, ok
}

// queuedLiveRecordFor is the armed, held or sending record for one contract
// and side in the current broker scope.
func (e *proposalEngine) queuedLiveRecordFor(contractSide string) (queuedAuthRecord, bool) {
	if e == nil || contractSide == "" || !e.queued.attached() {
		return queuedAuthRecord{}, false
	}
	scope := e.currentScope()
	for _, rec := range e.queued.list() {
		if rec.liveIntent() && !queuedPlanStanding(rec) && rec.ContractSide == contractSide && sameBrokerScope(rec.scope(), scope) {
			return rec, true
		}
	}
	return queuedAuthRecord{}, false
}

// queuedPlanStanding reports an exit plan's trail that only watches: armed
// or held, not fired, nothing of it at the broker. It is no intent to send
// yet, so it never holds back another sale of its option (a mandate
// reduction, a protection row, the owner's own reduce or close): the
// whole-line trail then covers what is left, and ends when nothing is.
// What still bounds two sells of one line: every send, the trail's
// included, re-reads the broker's working orders and Canary's own
// unacknowledged sends on the contract under brokerWriteMu
// (reductionOrderBlockers) and waits behind any; each sells at most what the
// broker shows held. Once the trail fires it is a live intent again and
// holds the contract as before. Worst case: a reduction sells part of the
// line just before the line is crossed, and the trail sells the rest once
// that order has ended.
func queuedPlanStanding(r queuedAuthRecord) bool {
	return queuedPlanTrail(r.Terms) && r.waiting() && r.Watch.TriggeredAt.IsZero() && r.OrderRef == ""
}

// queuedIntentGateBlockers refuses a preview, a prepared submit or a submit
// for a row whose exact contract and side a live queued authorisation covers,
// the row's own key included. Row generation still exempts the own key, so
// the executor's revalidation finds its row; the row's queued marker keeps it
// out of approvals. Only the executor's send of that very record passes,
// under its grant.
func (e *proposalEngine) queuedIntentGateBlockers(p rpc.TradeProposal, own *queuedAuthRecord) []rpc.TradingBlocker {
	rec, ok := e.queuedLiveRecordFor(proposalrow.ContractSide(p))
	if !ok {
		return nil
	}
	if own != nil && own.Terms.QueueID == rec.Terms.QueueID && e.server != nil {
		if grant := e.server.brokerWrites.queuedGrant.Load(); grant != nil && grant.QueueID == rec.Terms.QueueID {
			return nil
		}
	}
	return []rpc.TradingBlocker{{Code: queuedIntentExistsCode,
		Message: fmt.Sprintf("a queued authorisation (%s) for this contract and side is armed for the open; nothing else is sent beside it", rec.Terms.QueueID),
		Action:  "Cancel the queued authorisation first to act on this row now."}}
}

// recordQueuedOutcome writes one decision line for an executor outcome.
func (e *proposalEngine) recordQueuedOutcome(rec queuedAuthRecord, outcome, code, reason string) {
	e.recordDecision(proposalDecision{event: "queue_execute", prop: rpc.TradeProposal{Key: rec.Terms.Key, Bucket: rec.Terms.Bucket},
		rev: rec.Terms.RevisionAtQueue, accepted: true, accept: outcome, queue: rec.Terms.QueueID, code: code, note: reason,
		tokenID: rec.PreviewTokenID, orderRef: rec.OrderRef, mode: rec.Terms.AccountMode})
}

func boolRank(b bool) int {
	if b {
		return 1
	}
	return 0
}
