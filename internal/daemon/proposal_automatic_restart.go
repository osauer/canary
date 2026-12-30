// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A submission the daemon's stop cut off (docs/operate/protection.md, "After
// a restart").
//
// The intent is stored before the broker call and the order journal stages the
// attempt before the first byte, so after a restart the journal says what
// became of the send. An order that reduces risk and is proven not sent is
// sent once more, through submitAutomatic and every gate it has. Anything
// else is settled without a send.
//
// The retry waits as a pending record, so a veto, a disarm, a hold and a
// changed row meet it as they meet any other. It is stored as submitting: a
// daemon that ends before the retry begins proves the first attempt unsent
// again, and an earlier build settles it as failed. submitAutomatic stores
// RetriedAt with the retry's own intent, before its send. A stop in between
// loses the retry and never repeats it.

const (
	automaticRetryUnsent  = "not sent before the daemon restarted"
	automaticRetryWaits   = automaticRetryUnsent + "; waits to be sent once more"
	automaticRetrySending = automaticRetryUnsent + "; being sent once more"
	automaticRetryPlaced  = automaticPlacedReason + "; it was " + automaticRetryUnsent + " and was sent once more"
	automaticRetryEnded   = automaticRetryUnsent + ", and not sent again: "

	// automaticHoldRetryEvidence holds the retry while the broker's side of
	// the proof cannot be read.
	automaticHoldRetryEvidence = automaticRetryUnsent + "; it is sent once more after the broker's open orders and today's executions show no trace of it, and they cannot be read right now"

	automaticRetryDayEnded = "the day it was for has ended"
	automaticRetryNoProof  = "the order journal does not prove that nothing was sent"
)

// stored is the record as daemon.db keeps it.
func (r automaticSubmissionRecord) stored() automaticSubmissionRecord {
	if r.retry && r.pending() {
		r.State = rpc.TradeProposalAutomaticSubmitting
	}
	return r
}

// endRetry settles a record whose retry is not, or no longer, to be sent. It
// is final for this key and revision.
func (r *automaticSubmissionRecord) endRetry(now time.Time, why string) automaticSubmissionEvent {
	r.State, r.Reason, r.ResolvedAt, r.FailureFinal, r.retry = rpc.TradeProposalAutomaticFailed, automaticRetryEnded+why, now, true, false
	r.HeldAt, r.HoldReason = time.Time{}, ""
	return automaticSubmissionEvent{At: now, Type: automaticEventFailed, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, OrderRef: r.OrderRef, Reason: r.Reason}
}

// automaticReducesRisk reports whether the record's order protects or reduces,
// by the classes Canary gives its rows. A cash sweep and a buy that adds have
// neither.
func automaticReducesRisk(r automaticSubmissionRecord) bool {
	row := rpc.TradeProposal{Bucket: r.EngineBucket, Action: r.Action}
	class := deskExecutionClass(row)
	return class == rpc.DeskClassProtect || class == rpc.DeskClassReduce || proposalrow.IsReduction(row)
}

// sameExecutionsDay reports whether the broker's executions of today, asked at
// now, cover an order sent at sent.
func sameExecutionsDay(sent, now time.Time) bool {
	return sent.Local().Format(time.DateOnly) == now.Local().Format(time.DateOnly)
}

// recoverAutomaticAfterRestart resolves records a previous process left in
// submitting: the intent was persisted before the broker call, so the order
// journal decides what happened. A journaled send for the record's preview
// token means the order went out; a staged attempt without an outcome is
// uncertain and stays with the broker statements. Neither is retried. No
// attempt, or one the transport proves unsent, means nothing left: an order
// that reduces risk then waits for its one retry. An unreadable journal
// settles nothing.
func (e *proposalEngine) recoverAutomaticAfterRestart(ctx context.Context) {
	var stuck []automaticSubmissionRecord
	for _, rec := range e.automatic.list() {
		if e.leftSubmitting(rec) {
			stuck = append(stuck, rec)
		}
	}
	if len(stuck) == 0 {
		return
	}
	rows, err := e.orderJournalRows(ctx)
	if err != nil {
		e.server.warnf("pre-authorised protection: restart recovery cannot read the order journal: %v", err)
		return
	}
	now := e.clock()
	err = e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		var out []automaticSubmissionEvent
		for _, stale := range stuck {
			r, ok := records[automaticRecordKey(stale.Key, stale.Revision)]
			if !ok || r.State != rpc.TradeProposalAutomaticSubmitting {
				continue
			}
			out = append(out, r.settleAfterRestart(rows, now))
		}
		return out
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: restart recovery: %v", err)
	}
}

// leftSubmitting reports a record a previous process left between its intent
// and its outcome.
func (e *proposalEngine) leftSubmitting(rec automaticSubmissionRecord) bool {
	return rec.State == rpc.TradeProposalAutomaticSubmitting && rec.SubmittingAt.Before(e.startedAt)
}

// orderJournalRows is the whole order journal; none without a journal.
func (e *proposalEngine) orderJournalRows(ctx context.Context) (orderbook.OrderJournalRows, error) {
	if e.server == nil || e.server.orders.orderJournal == nil {
		return nil, nil
	}
	history, err := e.server.orders.orderJournal.ReadHistory(ctx)
	return history.Rows, err
}

// settleAfterRestart moves a record a previous process left in submitting to
// its outcome, or to its one retry.
func (r *automaticSubmissionRecord) settleAfterRestart(rows orderbook.OrderJournalRows, now time.Time) automaticSubmissionEvent {
	state, orderRef, reason := automaticRestartOutcome(orderbook.JournalEventsOf(rows), r.PreviewTokenID)
	eventType := automaticEventFailed
	_, unsent := unsentTryOf(rows, r.PreviewTokenID)
	switch {
	case state == rpc.TradeProposalAutomaticSubmitted:
		eventType = automaticEventSubmitted
		r.SubmittedAt = now
	case !unsent:
		reason += ": " + automaticRetryNoProof
	case !r.VetoedAt.IsZero():
		state, eventType, reason = rpc.TradeProposalAutomaticVetoed, automaticEventVetoed, automaticRetryUnsent+"; "+r.Reason
	case !r.RetriedAt.IsZero():
		return r.endRetry(now, "the one further attempt was not sent either")
	case !automaticReducesRisk(*r):
		reason += ": only an order that reduces risk is sent once more"
	case !sameExecutionsDay(r.SubmittingAt, now):
		reason += ": " + automaticRetryDayEnded
	default:
		r.State, r.Reason, r.retry = rpc.TradeProposalAutomaticPending, automaticRetryWaits, true
		return automaticSubmissionEvent{At: now, Type: automaticEventRetryScheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, Reason: r.Reason}
	}
	r.State, r.Reason, r.ResolvedAt = state, reason, now
	r.FailureFinal = state == rpc.TradeProposalAutomaticFailed
	if orderRef != "" {
		r.OrderRef = orderRef
	}
	return automaticSubmissionEvent{At: now, Type: eventType, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, OrderRef: r.OrderRef, Reason: reason}
}

// automaticRestartOutcome classifies a submitting record from the journal
// events that carry its preview token.
func automaticRestartOutcome(events []orderbook.OrderJournalEvent, tokenID string) (state, orderRef, reason string) {
	outcome, orderRef := orderbook.OrderJournalSendOutcome(events, tokenID)
	switch outcome {
	case orderbook.OrderSendReached:
		return rpc.TradeProposalAutomaticSubmitted, orderRef, "order reached the broker before the daemon restarted; confirmed from the order journal"
	case orderbook.OrderSendFailedUnsent:
		return rpc.TradeProposalAutomaticFailed, orderRef, "broker send failed before the daemon restarted; not retried"
	case orderbook.OrderSendUnclear:
		return rpc.TradeProposalAutomaticFailed, orderRef, "broker send outcome unknown across the restart; confirm against the order journal and broker statements, not retried"
	default:
		return rpc.TradeProposalAutomaticFailed, "", "daemon restarted before the broker send; not retried"
	}
}

// unsentTry is what the order journal knows of an attempt it proves unsent:
// the reference and client it was previewed under, and the broker order ID it
// reserved, zero when it ended before that.
type unsentTry struct {
	orderRef          string
	clientID, orderID int
}

// unsentTryOf returns the attempt of tokenID when the journal proves that no
// byte of it left. The journal must hold the token's preview, which every
// attempt has before its intent: a journal without it does not cover the
// attempt, and its silence proves nothing.
func unsentTryOf(rows orderbook.OrderJournalRows, tokenID string) (unsentTry, bool) {
	outcome, orderID := orderbook.OrderJournalTryOutcome(rows, tokenID)
	if outcome != orderbook.OrderSendNone && outcome != orderbook.OrderSendFailedUnsent {
		return unsentTry{}, false
	}
	for _, row := range rows {
		if ev := row.Body; ev.Type == orderbook.OrderJournalEventPreviewed && ev.PreviewTokenID == tokenID && ev.OrderRef != "" {
			return unsentTry{orderRef: ev.OrderRef, clientID: ev.ClientID, orderID: orderID}, true
		}
	}
	return unsentTry{}, false
}

// retryStillProven checks the journal again right before the retry's intent
// is stored.
func (e *proposalEngine) retryStillProven(ctx context.Context, rec automaticSubmissionRecord) error {
	rows, err := e.orderJournalRows(ctx)
	if err != nil {
		return fmt.Errorf("read the order journal for the first attempt: %w", err)
	}
	if _, unsent := unsentTryOf(rows, rec.PreviewTokenID); !unsent {
		return errors.New(automaticRetryNoProof)
	}
	if !sameExecutionsDay(rec.SubmittingAt, e.clock()) {
		return errors.New(automaticRetryDayEnded)
	}
	return nil
}

// retryEvidence puts the first attempt's proof to the broker before the
// retry: its open orders and its executions of the day. hold says the retry
// waits because one of them cannot be read; end says why it is over.
func (e *proposalEngine) retryEvidence(ctx context.Context, rec automaticSubmissionRecord) (hold, end string) {
	scope := e.currentScope()
	if !brokerScopeConcrete(scope) || !sameBrokerScope(stateio.RecordScope(rec.Broker, rec.AccountID, rec.AccountMode), scope) {
		return automaticHoldRetryEvidence, ""
	}
	readCtx, cancel := context.WithTimeout(ctx, automaticSettlingReadTimeout)
	defer cancel()
	open, openScope, err := e.server.brokerOpenOrderInventory(readCtx, true)
	if err != nil || !sameBrokerScope(openScope, scope) {
		return automaticHoldRetryEvidence, ""
	}
	executions, err := e.brokerDayExecutions(readCtx, scope.Account)
	if err != nil {
		return automaticHoldRetryEvidence, ""
	}
	// Read after the broker's answers, which are journaled as they come in.
	rows, err := e.orderJournalRows(ctx)
	if err != nil {
		return automaticHoldRetryEvidence, ""
	}
	try, unsent := unsentTryOf(rows, rec.PreviewTokenID)
	if !unsent {
		return "", automaticRetryNoProof
	}
	return "", brokerDoubtsUnsent(rows, try, slices.Concat(open.Orders, executions))
}

// brokerDoubtsUnsent is why the orders the broker reports contradict the
// journal's proof, "" when they do not: one of them is the attempt itself, or
// an order of the same API client that the journal never staged, so the
// journal is missing sends.
func brokerDoubtsUnsent(rows orderbook.OrderJournalRows, try unsentTry, reported []ibkrlib.OrderLifecycleEvent) string {
	refs, ids := map[string]bool{}, map[int]bool{}
	for _, row := range rows {
		if ev := row.Body; ev.Type == orderbook.OrderJournalEventSendAttempted {
			refs[ev.OrderRef] = true
			if ev.ClientID == try.clientID {
				ids[ev.ReservedOrderID] = true
			}
		}
	}
	for _, o := range reported {
		own := !o.ClientIDPresent || o.ClientID == try.clientID
		switch {
		case o.WhatIf:
		case o.OrderRef == try.orderRef, own && try.orderID > 0 && o.OrderID == try.orderID:
			return "the broker reports this order"
		case own && !(o.OrderRef != "" && refs[o.OrderRef]) && !(o.OrderID > 0 && ids[o.OrderID]):
			return "the broker reports an order of this connection that the order journal does not hold"
		}
	}
	return ""
}

// brokerDayExecutions is the broker's complete list of the account's
// executions of the current day. An incomplete answer, or one from a session
// that changed meanwhile, is an error, never an empty list.
func (e *proposalEngine) brokerDayExecutions(ctx context.Context, account string) ([]ibkrlib.OrderLifecycleEvent, error) {
	var snap ibkrlib.ExecutionsSnapshot
	var err error
	if e.executionsForTest != nil {
		snap, err = e.executionsForTest(ctx)
	} else {
		authority, authorityErr := e.server.setupMarkoutBrokerAuthority()
		if authorityErr != nil {
			return nil, authorityErr
		}
		snap, err = authority.connector.FetchExecutions(ctx, account, automaticSettlingReadTimeout)
		if err == nil && !e.server.orderPreviewBrokerAuthorityCurrent(authority) {
			err = errors.New("the broker session changed during the read")
		}
	}
	if err == nil && !snap.Complete {
		err = errors.New("the broker did not finish the day's executions")
	}
	if err != nil {
		return nil, err
	}
	return snap.Executions, nil
}

// endAutomaticRetry records that a waiting retry is over.
func (e *proposalEngine) endAutomaticRetry(ctx context.Context, rec automaticSubmissionRecord, why string) {
	now := e.clock()
	err := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
		if !ok || !r.retry || !r.pending() {
			return nil
		}
		return []automaticSubmissionEvent{r.endRetry(now, why)}
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: end the retry of %s: %v", rec.Key, err)
	}
}

// automaticRetryEnds is why a reconcile ends a waiting retry, "" while it
// stands. reason is what would supersede any other waiting record. A row that
// is only blocked, or missing from a set that could not be built, is waited
// for: after a restart the first evidence comes in piece by piece.
func (r *automaticReconcile) automaticRetryEnds(rec *automaticSubmissionRecord, reason string) string {
	if !sameExecutionsDay(rec.SubmittingAt, r.now) {
		return automaticRetryDayEnded
	}
	prop, served := r.present[rec.Key]
	waits := len(r.snap.Blockers) > 0 || served && prop.Revision == rec.Revision && !proposalUnblocked(r.snap, prop)
	if waits && r.disarmed == nil && rec.ArmedAt.Equal(r.armedAt) {
		return ""
	}
	return reason
}
