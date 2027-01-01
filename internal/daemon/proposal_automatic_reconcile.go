// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// runAutomaticCycle is one pass of the pre-authorised scheduler, run after
// every proposal refresh in Run: resolve intents a previous process left at
// the broker, reconcile records against the served snapshot, then submit
// whatever is due.
func (e *proposalEngine) runAutomaticCycle(ctx context.Context) {
	if e == nil || !e.automatic.attached() || ctx == nil || ctx.Err() != nil {
		return
	}
	e.recoverAutomaticAfterRestart(ctx)
	e.reconcileAutomatic(ctx)
	e.submitDueAutomatic(ctx)
}

// reconcileAutomatic aligns records with the current snapshot: a pending
// record whose proposal is gone, blocked or re-revised is superseded, and
// every unblocked pre-authorised proposal without a record for its key and
// revision gets one, with its window already set.
func (e *proposalEngine) reconcileAutomatic(ctx context.Context) {
	snap := e.Snapshot(false)
	if snap.LoadedFromState {
		// A restored snapshot is last-session evidence; wait for a fresh
		// generation before creating or superseding anything from it.
		return
	}
	r := e.automaticReconcileInputs(ctx, snap)
	err := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		events := e.automaticSupersedeStale(ctx, r, records)
		if !r.policyOK || !brokerScopeConcrete(r.scope) {
			return events
		}
		return append(events, e.automaticCreateDue(r, records)...)
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: reconcile records: %v", err)
	}
}

// automaticReconcile is what one reconcile judges records by, all of it read
// before the record lock.
type automaticReconcile struct {
	snap     rpc.TradeProposalSnapshot
	now      time.Time
	scope    stateio.BrokerScope
	policy   policyfiles.Protection
	policyOK bool
	// disarmed is why the policy's standing authority is not armed; armedAt
	// is when it last was.
	disarmed *rpc.TradingBlocker
	armedAt  time.Time
	latched  bool
	window   time.Duration
	// baseline is the hand orders already working, when baselineKnown says
	// they were read.
	baseline      []string
	baselineKnown bool
	// present is the snapshot's rows by key, queued the keys an owner's
	// queued authorisation covers, ignored the scoped keys the owner ignored,
	// disabled whether the owner's config switched the proposals off.
	present  map[string]rpc.TradeProposal
	queued   map[string]bool
	ignored  map[string]bool
	disabled bool
}

// automaticReconcileInputs reads the policy, the broker's working orders and
// the live queued authorisations for one reconcile.
func (e *proposalEngine) automaticReconcileInputs(ctx context.Context, snap rpc.TradeProposalSnapshot) *automaticReconcile {
	r := &automaticReconcile{snap: snap, now: e.clock(), scope: e.currentScope()}
	r.policy, r.policyOK, r.disarmed = e.automaticPolicyAuthority()
	r.armedAt = e.server.standingAuthorityConfirmedAt(ctx)
	r.latched = brokerScopeConcrete(r.scope) && e.automaticLatched(r.scope)
	r.window = r.policy.Authority.VetoDuration()
	// A record about to be created captures the hand orders already working:
	// the settling rule never holds a record behind an order that stood,
	// unmodified, before the record existed. The broker is read outside the
	// record lock and only when a record will be created.
	if r.policyOK && brokerScopeConcrete(r.scope) && e.automaticWillCreate(r.snap, r.policy) {
		if book := e.automaticSettlingBook(ctx, r.scope, false); book.ok {
			r.baseline, r.baselineKnown = book.marks(), true
		}
	}
	r.present = make(map[string]rpc.TradeProposal, len(r.snap.Proposals))
	for _, prop := range r.snap.Proposals {
		r.present[prop.Key] = prop
	}
	// Rows whose contract and side carry a live queued authorisation: it is
	// the one order Canary sends for them, so none gets a record, the queued
	// row's own key included, and a waiting one is superseded. Read before the
	// record lock, since the queue's arm check reads records under its own.
	r.queued = e.queuedLiveKeys(r.snap.Proposals)
	// A row the owner ignored leaves the set by the owner's act: its record
	// passes no clock on (CarryClock).
	// So do the rows of a snapshot the owner's config switched off.
	r.ignored = map[string]bool{}
	e.mu.Lock()
	for k := range e.ignored {
		r.ignored[k] = true
	}
	e.mu.Unlock()
	r.disabled = slices.ContainsFunc(r.snap.Blockers, func(b rpc.TradingBlocker) bool { return b.Code == "proposals_disabled" })
	return r
}

// automaticSupersedeStale ends every waiting record its row no longer
// supports. It runs under the record lock.
func (e *proposalEngine) automaticSupersedeStale(ctx context.Context, r *automaticReconcile, records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
	var events []automaticSubmissionEvent
	for _, rec := range records {
		if !rec.waiting() {
			continue
		}
		reason, carry := e.automaticSupersedeReason(ctx, r, rec)
		if rec.retry {
			reason = r.automaticRetryEnds(rec, reason)
		}
		if reason == "" {
			continue
		}
		if rec.retry {
			events = append(events, rec.endRetry(r.now, reason))
			continue
		}
		rec.State = rpc.TradeProposalAutomaticSuperseded
		rec.Reason = reason
		rec.ResolvedAt = r.now
		rec.CarryClock = carry && rec.Episode != ""
		events = append(events, automaticSubmissionEvent{At: r.now, Type: automaticEventSuperseded, Key: rec.Key, Revision: rec.Revision, Bucket: rec.Bucket, State: rec.State, AccountID: rec.AccountID, AccountMode: rec.AccountMode, Reason: reason})
	}
	return events
}

// automaticSupersedeReason is why a waiting record ends, "" while it stands;
// the first that applies is the one the owner reads. carry says the row may
// come back in its mandate episode with the veto clock it had.
func (e *proposalEngine) automaticSupersedeReason(ctx context.Context, r *automaticReconcile, rec *automaticSubmissionRecord) (reason string, carry bool) {
	prop, ok := r.present[rec.Key]
	lockBlockers := append(e.budgetHoldingLockBlockers(ctx, prop), e.automaticLockBlockers(ctx, prop)...)
	switch {
	case r.disarmed != nil:
		// Disarming ends the veto clock with the authority: arming again
		// starts a full window, whatever else happened to the row.
		reason = r.disarmed.Message
	case !rec.ArmedAt.Equal(r.armedAt):
		reason = "armed again since this veto clock started; a new window starts"
	case !ok:
		reason, carry = "proposal disappeared from the current set", !r.disabled && !r.ignored[proposallog.IgnoreKey(r.scope, rec.Key)]
	case prop.Revision != rec.Revision && rec.Episode != "" && prop.Mandate != nil && prop.Mandate.Episode == rec.Episode:
		reason, carry = automaticEpisodeResizedReason, true
	case prop.Revision != rec.Revision:
		reason = "proposal revision changed; a new window starts for the new revision"
	case !proposalUnblocked(r.snap, prop):
		reason, carry = proposalBlockedReason(r.snap, prop), true
	case len(lockBlockers) > 0:
		reason = lockBlockers[0].Message
	case r.queued[rec.Key]:
		reason = automaticQueuedReason
	case rec.Bucket != rpc.PreAuthorisedBucketMandateReduction && e.coreLine(prop):
		reason = e.automaticExcludedReason(prop)
	case r.policyOK && !r.policy.PreAuthorises(rec.Bucket):
		reason = "bucket is no longer pre-authorised by the active policy"
	case !r.policyOK:
		reason = "protection policy is not active"
	}
	return reason, carry
}

// automaticCreateDue gives every unblocked pre-authorised row without a
// record for its key and revision one, with its window already set. It runs
// under the record lock.
func (e *proposalEngine) automaticCreateDue(r *automaticReconcile, records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
	var events []automaticSubmissionEvent
	for _, prop := range r.snap.Proposals {
		bucket := e.automaticBucket(prop)
		if !r.policy.PreAuthorises(bucket) || !proposalUnblocked(r.snap, prop) || r.queued[prop.Key] {
			continue
		}
		existing, exists := records[automaticRecordKey(prop.Key, prop.Revision)]
		recovering := exists && automaticRecoverableFailure(*existing)
		if exists && !automaticRecordReplaceable(*existing) {
			// One record per key and revision: a veto, an outcome or a
			// failure with possible broker contact hold until the revision
			// changes. A superseded record does not: it ended because the row
			// was gone, blocked or carried another revision, and the row is
			// back unblocked at this one, so it gets a fresh record (its
			// episode clock inherited below). Without this, a revision that
			// changed and changed back left every row without a record.
			continue
		}
		rec := r.newRecord(prop, bucket)
		// A reduction to budget is a discretionary-scale action, not a
		// stop: the governor and the mandate's forced reduction mark their
		// rows NeverSkipVeto and they wait the full window even under the
		// latched brake.
		// Restoring a formerly terminal, provably unsent failure is a new
		// veto opportunity. It always receives a new notice and full
		// window, including when the drawdown brake is now latched.
		if r.latched && !prop.NeverSkipVeto && !recovering {
			rec.LatchSkippedWindow = true
			rec.SubmitAt = r.now
		}
		if !r.followEpisode(records, prop, rec, recovering) {
			continue
		}
		// A row whose order prices off the regular session submits no
		// earlier than the open plus the opening offset: the due time is
		// max(notice + veto window, open + offset).
		rec.SubmitAt = e.automaticSessionDue(prop, rec.SubmitAt)
		records[automaticRecordKey(rec.Key, rec.Revision)] = rec
		events = append(events, automaticSubmissionEvent{At: r.now, Type: automaticEventCreated, Key: rec.Key, Revision: rec.Revision, Bucket: rec.Bucket, State: rec.State, AccountID: rec.AccountID, AccountMode: rec.AccountMode, SubmitAt: rec.SubmitAt, Reason: automaticCreatedReason(rec)})
	}
	return events
}

// newRecord is a row's record with a full veto window from now.
func (r *automaticReconcile) newRecord(prop rpc.TradeProposal, bucket string) *automaticSubmissionRecord {
	return &automaticSubmissionRecord{
		Version: automaticDocumentVersion, Key: prop.Key, Revision: prop.Revision, Bucket: bucket, EngineBucket: prop.Bucket,
		Symbol: prop.Symbol, SecType: prop.SecType, Action: prop.Action, Quantity: prop.Quantity,
		Broker: r.snap.Broker, AccountID: r.snap.AccountID, AccountMode: r.snap.AccountMode, State: rpc.TradeProposalAutomaticPending,
		VetoWindow: r.window.String(), ArmedAt: r.armedAt, CreatedAt: r.now, SubmitAt: r.now.Add(r.window),
		SettlingBaseline: slices.Clone(r.baseline), SettlingBaselineKnown: r.baselineKnown,
	}
}

// followEpisode ties a mandate row's record to its breach, and reports false
// when the row gets none: a line the owner vetoed in this breach gets no
// record again in it.
//
// A mandate row re-sized within its breach keeps the veto clock of the
// record it replaces, which never reached the broker, while its size stays
// within one lot above the size that clock (and its notice) was started for;
// a larger growth gets a fresh notice and a full window, re-noticed once per
// such growth, not per verdict. A row back after it dropped out, was blocked
// or was refused at send because it moved on keeps its clock the same way
// (CarryClock).
func (r *automaticReconcile) followEpisode(records map[string]*automaticSubmissionRecord, prop rpc.TradeProposal, rec *automaticSubmissionRecord, recovering bool) bool {
	if prop.Mandate == nil || prop.Mandate.Episode == "" {
		return true
	}
	rec.Episode, rec.ClockQuantity = prop.Mandate.Episode, prop.Quantity
	prior := automaticEpisodePrior(records, prop.Key, rec.Episode)
	if prior == nil {
		return true
	}
	if prior.State == rpc.TradeProposalAutomaticVetoed {
		return false
	}
	if !recovering && prior.State == rpc.TradeProposalAutomaticSuperseded && (prior.CarryClock || prior.Reason == automaticEpisodeResizedReason) &&
		!prior.ResolvedAt.Before(r.armedAt) && prop.Quantity <= prior.clockQuantity()+max(1, prop.Mandate.Lot) {
		rec.CreatedAt, rec.SubmitAt, rec.NoticedAt = prior.CreatedAt, prior.SubmitAt, prior.NoticedAt
		// The owner cannot veto a row out of the set: the clock pauses for
		// the part of the gap its window was still running, so the usable
		// veto time stays the whole window and a blip of seconds costs
		// seconds. Same start and notice: the alert episode re-opens.
		if (prior.CarryClock || prior.Reason == automaticEpisodeResizedReason) && prior.ResolvedAt.Before(prior.SubmitAt) && r.now.After(prior.ResolvedAt) {
			rec.SubmitAt = prior.SubmitAt.Add(r.now.Sub(prior.ResolvedAt))
		}
		// The pause keeps the whole window usable, never more: a clock past
		// its window (a session wait carried into the pause) would let newer
		// rows beat it.
		if latest := r.now.Add(r.window); rec.SubmitAt.After(latest) {
			rec.SubmitAt = latest
		}
		rec.SettlingBaseline, rec.SettlingBaselineKnown = slices.Clone(prior.SettlingBaseline), prior.SettlingBaselineKnown
		rec.ClockQuantity = prior.clockQuantity()
	}
	return true
}

// automaticEpisodePrior is the latest record of key in a mandate breach
// episode, the one a re-sized row's record follows.
func automaticEpisodePrior(records map[string]*automaticSubmissionRecord, key, episode string) *automaticSubmissionRecord {
	var prior *automaticSubmissionRecord
	for _, rec := range records {
		if rec.Key != key || rec.Episode != episode {
			continue
		}
		if prior == nil || rec.ResolvedAt.After(prior.ResolvedAt) || rec.ResolvedAt.Equal(prior.ResolvedAt) && rec.Revision > prior.Revision {
			prior = rec
		}
	}
	return prior
}

// automaticWillCreate reports whether reconcileAutomatic is about to create a
// record: an unblocked proposal in a pre-authorised bucket with no record for
// its key and revision yet.
func (e *proposalEngine) automaticWillCreate(snap rpc.TradeProposalSnapshot, policy policyfiles.Protection) bool {
	queued := e.queuedLiveKeys(snap.Proposals)
	for _, prop := range snap.Proposals {
		if !policy.PreAuthorises(e.automaticBucket(prop)) || !proposalUnblocked(snap, prop) || queued[prop.Key] {
			continue
		}
		if existing, exists := e.automatic.get(prop.Key, prop.Revision); !exists || automaticRecordReplaceable(existing) {
			return true
		}
	}
	return false
}

// automaticRecordReplaceable says whether a record for a key and revision
// yields to a fresh one when its row is served unblocked at that revision
// again: a superseded record or a legacy failure proven to precede preview
// staging does. Vetoes, submissions and potentially transmitted failures
// retain their key and revision; no new broker identity is minted for them.
func automaticRecordReplaceable(rec automaticSubmissionRecord) bool {
	return rec.State == rpc.TradeProposalAutomaticSuperseded || automaticRecoverableFailure(rec)
}

// automaticRecoverableFailure recognises failures older binaries made
// terminal before preview could complete. Before any place call the daemon
// persisted SubmittingAt and PreviewTokenID; either marker, any order
// reference, or any submitted/vetoed fact fences recovery. Legacy records
// retain only the first blocker as Reason, so accept only explicit preview
// stage codes emitted as a single refusal, never a generic error or an
// inferred absence from the broker journal. Reconciliation still requires
// the same current, unblocked, pre-authorised row and creates a fresh window.
func automaticRecoverableFailure(rec automaticSubmissionRecord) bool {
	if rec.State != rpc.TradeProposalAutomaticFailed || rec.FailureFinal || rec.ResolvedAt.IsZero() || !rec.SubmittingAt.IsZero() ||
		!rec.SubmittedAt.IsZero() || !rec.VetoedAt.IsZero() || rec.PreviewTokenID != "" || rec.OrderRef != "" {
		return false
	}
	code, _, _ := strings.Cut(rec.Reason, ": ")
	return automaticTransientPreviewCode(code)
}

func automaticTransientPreviewCode(code string) bool {
	switch code {
	case previewMarketClosedCode, previewQuoteStaleCode, previewQuoteNotLiveCode, previewQuoteNotTwoSidedCode,
		previewQuoteUnavailableCode, previewBrokerSessionChangedCode, previewContractUnresolvedCode,
		previewPositionUnavailableCode, previewNotionalUnavailableCode, previewWhatIfFailedCode, previewTokenUnavailableCode:
		return true
	}
	return false
}

func automaticCreatedReason(rec *automaticSubmissionRecord) string {
	if rec.LatchSkippedWindow {
		return "drawdown brake latched; submitting without the veto window"
	}
	return "veto window " + rec.VetoWindow
}

// markAutomaticNoticed records that the Protection alert producer accepted
// the notice episode for these records. The veto window is measured from
// the notice, so a delayed notice delays the submission rather than
// shortening the owner's chance to veto. A latched record ignores this.
func (e *proposalEngine) markAutomaticNoticed(ctx context.Context, keys []alertshadow.AutomaticNotice, at time.Time) {
	if e == nil || !e.automatic.attached() || len(keys) == 0 {
		return
	}
	err := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		var events []automaticSubmissionEvent
		for _, k := range keys {
			rec, ok := records[automaticRecordKey(k.Key, k.Revision)]
			if !ok || !rec.pending() || !rec.NoticedAt.IsZero() {
				continue
			}
			rec.NoticedAt = at.UTC()
			if !rec.LatchSkippedWindow {
				if window, err := time.ParseDuration(rec.VetoWindow); err == nil && window > 0 {
					if due := rec.NoticedAt.Add(window); due.After(rec.SubmitAt) {
						rec.SubmitAt = due
					}
				}
			}
			events = append(events, automaticSubmissionEvent{At: at.UTC(), Type: automaticEventNoticed, Key: rec.Key, Revision: rec.Revision, Bucket: rec.Bucket, State: rec.State, AccountID: rec.AccountID, AccountMode: rec.AccountMode, SubmitAt: rec.SubmitAt})
		}
		return events
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: record notice: %v", err)
	}
}

// automaticPendingNotices lists the waiting records in scope for the
// Protection alert producer: pending in the veto window, deferred by
// trading.freeze, or held by the settling rule. A waiting record may still
// submit, so its notice stays open; only a submission, a veto or a
// supersession ends it. It carries no symbol, quantity or order data: the
// notice names the bucket, the timing and the wait; the Protection row holds
// the rest.
func (e *proposalEngine) automaticPendingNotices(scope stateio.BrokerScope) []alertshadow.AutomaticNotice {
	if e == nil || !e.automatic.attached() {
		return nil
	}
	var out []alertshadow.AutomaticNotice
	for _, rec := range e.automatic.list() {
		if !rec.waiting() || !sameBrokerScope(stateio.RecordScope(rec.Broker, rec.AccountID, rec.AccountMode), scope) {
			continue
		}
		notice := alertshadow.AutomaticNotice{Key: rec.Key, Revision: rec.Revision, Episode: rec.Episode, ClockStart: rec.CreatedAt, ClockQuantity: rec.clockQuantity(),
			Bucket: rec.Bucket, SubmitAt: rec.SubmitAt, Latched: rec.LatchSkippedWindow, Deferred: rec.deferred()}
		if !rec.HeldAt.IsZero() {
			switch rec.HoldReason {
			case automaticHoldUnavailable, automaticHoldRetryEvidence:
				notice.Hold = alertshadow.AutomaticNoticeHoldUnverified
			case automaticHoldMandateVerdict, automaticHoldBudgetRanking:
				notice.Hold = alertshadow.AutomaticNoticeHoldMandate
			default:
				notice.Hold = alertshadow.AutomaticNoticeHoldHandOrder
			}
		}
		out = append(out, notice)
	}
	return out
}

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

// retryStillProven checks the journal again right before the retry's intent
// is stored.
func (e *proposalEngine) retryStillProven(ctx context.Context, rec automaticSubmissionRecord) error {
	rows, err := e.orderJournalRows(ctx)
	if err != nil {
		return fmt.Errorf("read the order journal for the first attempt: %w", err)
	}
	if _, unsent := orderbook.UnsentTryOf(rows, rec.PreviewTokenID); !unsent {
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
	open, executions, err := e.brokerOrdersToday(ctx, scope)
	if err != nil {
		return automaticHoldRetryEvidence, ""
	}
	// Read after the broker's answers, which are journaled as they come in.
	rows, err := e.orderJournalRows(ctx)
	if err != nil {
		return automaticHoldRetryEvidence, ""
	}
	try, unsent := orderbook.UnsentTryOf(rows, rec.PreviewTokenID)
	if !unsent {
		return "", automaticRetryNoProof
	}
	return "", orderbook.BrokerDoubtsUnsent(rows, try, slices.Concat(open.Orders, executions))
}

// brokerOrdersToday asks the broker afresh for every open order and every
// execution of the current day: what it takes to say that an order neither
// works nor filled.
func (e *proposalEngine) brokerOrdersToday(ctx context.Context, scope stateio.BrokerScope) (ibkrlib.OpenOrderSnapshot, []ibkrlib.OrderLifecycleEvent, error) {
	readCtx, cancel := context.WithTimeout(ctx, automaticSettlingReadTimeout)
	defer cancel()
	open, openScope, err := e.server.brokerOpenOrderInventory(readCtx, true)
	if err == nil && !sameBrokerScope(openScope, scope) {
		err = errBrokerOpenOrderInventoryChanged
	}
	if err != nil {
		return ibkrlib.OpenOrderSnapshot{}, nil, err
	}
	executions, err := e.brokerDayExecutions(readCtx, scope.Account)
	return open, executions, err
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
