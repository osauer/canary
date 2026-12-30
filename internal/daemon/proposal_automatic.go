// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Pre-authorised protection submission (see
// docs/operate/protection.md, "Pre-authorised buckets").
//
// The daemon places the protective orders it already proposes, for the
// buckets the owner lists under [authority].pre_authorised: one durable
// record per proposal key and revision carries the notice, the veto window
// and the outcome. A record is created only for an unblocked proposal, is
// superseded the moment that proposal blocks, disappears or changes revision,
// submits exactly once, and never retries a possibly transmitted order. A
// restart that proves a protective order unsent sends it once more
// (proposal_automatic_reconcile.go).
// Transient refusals before submission intent was staged keep their record
// and veto clock for a paced, fully revalidated retry. A submission refused
// by trading.freeze alone, having sent nothing, is deferred until the freeze
// lifts while its revision is current. The settling rule holds a due
// submission, without restarting its veto window, while an order placed
// outside Canary's gate after the record was created, or modified since, is
// still working at the broker. The broker write goes through the ordinary
// proposal submit path with the
// daemon-preauthorised origin, so every existing gate still decides.

const (
	automaticStateKind       = "trade_proposals_automatic"
	automaticCoreEventType   = "trade_proposal_automatic_event"
	automaticDocumentVersion = 1

	automaticEventCreated    = "created"
	automaticEventNoticed    = "noticed"
	automaticEventVetoed     = "vetoed"
	automaticEventSubmitting = "submitting"
	automaticEventSubmitted  = "submitted"
	automaticEventSuperseded = "superseded"
	automaticEventFailed     = "failed"
	// automaticEventDeferred journals a freeze refusal that keeps the record
	// alive; automaticEventHeld journals the settling rule holding it.
	automaticEventDeferred = "deferred"
	automaticEventHeld     = "held"
	// automaticEventRescheduled journals a due time moved to the open plus
	// the opening offset.
	automaticEventRescheduled = "rescheduled"
	// automaticEventRetryScheduled records a transient refusal before the
	// submission boundary; it retains the owner's notice and veto clock.
	automaticEventRetryScheduled = "retry_scheduled"

	// automaticSubmitTimeout bounds the quote/WhatIf wait of one automatic
	// submission, the same default the CLI uses.
	automaticSubmitTimeout = 5 * time.Second

	// automaticDeferRetry bounds retries after an unsent transient refusal.
	// A freeze-deferred record also waits for the freeze to be lifted, so a
	// long freeze costs no refused attempts.
	automaticDeferRetry = time.Minute

	// automaticSettlingReadTimeout bounds one settling-rule read of the
	// broker's open-order inventory.
	automaticSettlingReadTimeout = 10 * time.Second
)

// Settling-rule hold reasons. Neither names an order, symbol or account.
const (
	automaticHoldHandOrder   = "settling: an order placed outside Canary's gate after this proposal revision appeared, or modified since, is still working at the broker; this submits once it fills or is cancelled, without a new veto window"
	automaticHoldUnavailable = "settling: the broker's open-order inventory is unavailable, so a new or modified hand order cannot be ruled out; this submits once it can, without a new veto window"
	// automaticQueuedReason supersedes a record whose contract and side carry
	// a live queued authorisation: the owner armed that order, and Canary
	// sends it instead.
	automaticQueuedReason = "a queued authorisation the owner armed is live for this contract and side; Canary sends that order instead"
	// automaticEpisodeResizedReason supersedes a mandate record whose row was
	// re-sized within its breach episode: the new revision's record carries
	// the veto clock on while its size stays within one lot above the size
	// the clock was started for, so a batch re-sized every verdict is never
	// starved; a larger growth starts a fresh notice and a full window.
	automaticEpisodeResizedReason = "the reduction was re-sized within its breach; the new revision keeps this veto clock unless it grew by more than one lot"
	// automaticNewSessionReason restarts a mandate record whose veto clock
	// began before the session it would be sent in: a fresh notice and a
	// full window in the session, never a send at the open on a clock the
	// owner may have slept through.
	automaticNewSessionReason = "a new session: the reduction gets a fresh notice and a full veto window before it is placed"
)

// automaticSubmissionRecord is one durable automatic-submission intent, keyed
// by proposal key and revision. Timestamps are UTC.
type automaticSubmissionRecord struct {
	Broker       string `json:"broker,omitempty"`
	Version      int    `json:"version"`
	Key          string `json:"key"`
	Revision     string `json:"revision"`
	Bucket       string `json:"bucket"`
	EngineBucket string `json:"engine_bucket,omitempty"`
	Symbol       string `json:"symbol,omitempty"`
	SecType      string `json:"sec_type,omitempty"`
	Action       string `json:"action,omitempty"`
	Quantity     int    `json:"quantity,omitempty"`
	AccountID    string `json:"account_id"`
	AccountMode  string `json:"account_mode"`
	State        string `json:"state"`
	// VetoWindow is the window in force when the record was created.
	VetoWindow         string `json:"veto_window,omitempty"`
	LatchSkippedWindow bool   `json:"latch_skipped_window,omitempty"`
	// ArmedAt is the device confirmation this record's veto clock runs under.
	// A new arming starts a full window, even with no pass seeing the disarm.
	ArmedAt      time.Time `json:"armed_at,omitzero"`
	CreatedAt    time.Time `json:"created_at"`
	SubmitAt     time.Time `json:"submit_at"`
	NoticedAt    time.Time `json:"noticed_at,omitzero"`
	VetoedAt     time.Time `json:"vetoed_at,omitzero"`
	SubmittingAt time.Time `json:"submitting_at,omitzero"`
	SubmittedAt  time.Time `json:"submitted_at,omitzero"`
	ResolvedAt   time.Time `json:"resolved_at,omitzero"`
	// PreviewTokenID is persisted before the broker call so a restart can
	// find the journaled attempt for this exact record.
	PreviewTokenID string `json:"preview_token_id,omitempty"`
	OrderRef       string `json:"order_ref,omitempty"`
	Reason         string `json:"reason,omitempty"`
	// FailureFinal distinguishes a current terminal decision, made from all
	// typed blockers, from legacy failures that retained only the first
	// blocker's text. A hard refusal must never become a legacy retry.
	FailureFinal bool `json:"failure_final,omitempty"`
	// Origin records who vetoed (human-tty or human-paired-device).
	Origin string `json:"origin,omitempty"`
	// DeferredAt is the first freeze refusal; ResubmitAt is the earliest
	// retry after a freeze or a transient refusal before submission staging.
	DeferredAt time.Time `json:"deferred_at,omitzero"`
	ResubmitAt time.Time `json:"resubmit_at,omitzero"`
	// HeldAt and HoldReason record the settling rule holding a due record;
	// the next submission attempt clears them.
	HeldAt     time.Time `json:"held_at,omitzero"`
	HoldReason string    `json:"hold_reason,omitempty"`
	// SettlingBaseline marks the hand orders already working at the broker
	// when the record was created (automaticOrderMark);
	// SettlingBaselineKnown says whether that inventory could be read. A
	// hand order still bearing a baseline mark stood unmodified before the
	// record existed and never holds it.
	SettlingBaseline      []string `json:"settling_baseline,omitempty"`
	SettlingBaselineKnown bool     `json:"settling_baseline_known,omitempty"`
	// Episode is a mandate reduction's breach episode: a row re-sized
	// within it by at most one lot above ClockQuantity, the size its notice
	// carried when its veto clock started (CreatedAt), keeps that clock
	// across revisions; an owner's veto holds its line for the rest of it.
	Episode       string `json:"episode,omitempty"`
	ClockQuantity int    `json:"clock_quantity,omitempty"`
	// CarryClock marks a mandate record superseded for a reason that is not
	// the owner's act (re-sized, dropped out of the set, blocked, or refused
	// at send because the row moved on; never ignored or proposals switched
	// off): the row served again in the same breach keeps this record's veto
	// clock, paused for the gap. A clock started before the session the row would be
	// sent in still restarts at that session (automaticNewSessionReason).
	CarryClock bool `json:"carry_clock,omitempty"`
	// Step is a placed mandate sale's stepping state (mandate_cut_step.go):
	// the bounds it was placed under and the steps its limit has taken
	// toward the bid since. Nil on every other record.
	Step *automaticCutStep `json:"step,omitempty"`
	// RetriedAt is when the one retry after a restart was on its way to the
	// broker (proposal_automatic_reconcile.go). It is stored before the send, so
	// a record that has it is never retried again.
	RetriedAt time.Time `json:"retried_at,omitzero"`
	// retry marks a record of this process that waits to be sent that once.
	// It is pending here and stored as submitting (stored).
	retry bool
}

// clockQuantity is the size a record's veto clock was started for.
func (r automaticSubmissionRecord) clockQuantity() int {
	if r.ClockQuantity > 0 {
		return r.ClockQuantity
	}
	return r.Quantity
}

func (r automaticSubmissionRecord) pending() bool {
	return r.State == rpc.TradeProposalAutomaticPending
}

func (r automaticSubmissionRecord) deferred() bool {
	return r.State == rpc.TradeProposalAutomaticDeferred
}

// waiting reports a record that may still submit: pending in its window, or
// deferred by the freeze. Both are superseded, vetoed and submitted alike.
func (r automaticSubmissionRecord) waiting() bool {
	return r.pending() || r.deferred()
}

// due reports whether the scheduler may attempt r now: a pending record once
// its window has closed after the notice (a latched record needs none) and,
// for the retry after a restart, nothing is frozen, a
// deferred record once its resubmit time has passed and the freeze is lifted.
func (r automaticSubmissionRecord) due(now time.Time, frozen bool) bool {
	switch {
	case r.pending():
		return !(r.retry && frozen) && !now.Before(r.SubmitAt) && !now.Before(r.ResubmitAt) && (!r.NoticedAt.IsZero() || r.LatchSkippedWindow)
	case r.deferred():
		return !frozen && !now.Before(r.ResubmitAt)
	default:
		return false
	}
}

func (r automaticSubmissionRecord) terminal() bool {
	switch r.State {
	case rpc.TradeProposalAutomaticVetoed, rpc.TradeProposalAutomaticSubmitted,
		rpc.TradeProposalAutomaticSuperseded, rpc.TradeProposalAutomaticFailed:
		return true
	}
	return false
}

func (r automaticSubmissionRecord) view(preAuthorised bool, now time.Time) *rpc.TradeProposalAutomatic {
	out := &rpc.TradeProposalAutomatic{
		PreAuthorised: preAuthorised, Bucket: r.Bucket, State: r.State, NoticeID: automaticRecordNoticeID(r),
		CreatedAt: r.CreatedAt, SubmitAt: r.SubmitAt, NoticedAt: r.NoticedAt, VetoedAt: r.VetoedAt,
		SubmittedAt: r.SubmittedAt, OrderReference: r.OrderRef, Reason: r.Reason,
		LatchSkippedWindow: r.LatchSkippedWindow, VetoWindow: r.VetoWindow,
		DeferredAt: r.DeferredAt, ResubmitAt: r.ResubmitAt, RestartRetry: r.retry && r.pending(),
	}
	switch {
	case r.waiting() && !r.HeldAt.IsZero():
		out.HeldAt, out.Reason = r.HeldAt, r.HoldReason
	case r.pending() && r.NoticedAt.IsZero() && !r.LatchSkippedWindow && !now.Before(r.SubmitAt):
		out.Reason = "waiting for the phone notice to be recorded before the window can close"
	}
	return out
}

type automaticSubmissionEvent struct {
	Broker      string    `json:"broker,omitempty"`
	Version     int       `json:"version"`
	At          time.Time `json:"at"`
	Type        string    `json:"type"`
	Key         string    `json:"key"`
	Revision    string    `json:"revision"`
	Bucket      string    `json:"bucket,omitempty"`
	State       string    `json:"state,omitempty"`
	AccountID   string    `json:"account_id,omitempty"`
	AccountMode string    `json:"account_mode,omitempty"`
	SubmitAt    time.Time `json:"submit_at,omitzero"`
	ResubmitAt  time.Time `json:"resubmit_at,omitzero"`
	OrderRef    string    `json:"order_ref,omitempty"`
	Origin      string    `json:"origin,omitempty"`
	Reason      string    `json:"reason,omitempty"`
}

type automaticSubmissionDocument struct {
	Version int                         `json:"version"`
	Records []automaticSubmissionRecord `json:"records"`
}

// automaticSubmissionStore owns the records in daemon.db. Every mutation is
// a read-modify-write under mu followed by a compare-and-swap of the whole
// document with its events in one transaction, so a veto and a cycle can
// never overwrite each other and a crash leaves either the old or the new
// document, never a torn one.
type automaticSubmissionStore struct {
	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	records  map[string]*automaticSubmissionRecord
}

func automaticRecordKey(key, revision string) string {
	return strings.TrimSpace(key) + "|" + strings.TrimSpace(revision)
}

func (s *automaticSubmissionStore) bindCore(ctx context.Context, core *corestore.Store) error {
	if s == nil || core == nil {
		return errors.New("automatic submission store is not attached")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, automaticStateKind)
	if err != nil {
		return err
	}
	records := map[string]*automaticSubmissionRecord{}
	var revision int64
	if ok {
		var parsed automaticSubmissionDocument
		if err := json.Unmarshal(doc.JSON, &parsed); err != nil {
			return fmt.Errorf("decode automatic submission state: %w", err)
		}
		for i := range parsed.Records {
			rec := parsed.Records[i]
			if strings.TrimSpace(rec.Key) == "" || strings.TrimSpace(rec.Revision) == "" {
				return errors.New("automatic submission state is malformed")
			}
			records[automaticRecordKey(rec.Key, rec.Revision)] = &rec
		}
		revision = doc.Revision
	}
	s.mu.Lock()
	s.core, s.records, s.revision = core, records, revision
	s.mu.Unlock()
	return nil
}

func (s *automaticSubmissionStore) attached() bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.core != nil
}

// list returns copies of every record, oldest first.
func (s *automaticSubmissionStore) list() []automaticSubmissionRecord {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.listLocked()
}

func (s *automaticSubmissionStore) listLocked() []automaticSubmissionRecord {
	out := make([]automaticSubmissionRecord, 0, len(s.records))
	for _, rec := range s.records {
		out = append(out, *rec)
	}
	sort.Slice(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return automaticRecordKey(out[i].Key, out[i].Revision) < automaticRecordKey(out[j].Key, out[j].Revision)
	})
	return out
}

// served is the record a served row reads: the one for its key and
// revision, or, for a mandate row in a breach episode whose line the owner
// vetoed, that veto, which holds the line for the rest of the episode.
func (s *automaticSubmissionStore) served(p rpc.TradeProposal) (automaticSubmissionRecord, bool) {
	if rec, ok := s.get(p.Key, p.Revision); ok {
		return rec, true
	}
	if s == nil || p.Mandate == nil || p.Mandate.Episode == "" {
		return automaticSubmissionRecord{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if prior := automaticEpisodePrior(s.records, p.Key, p.Mandate.Episode); prior != nil && prior.State == rpc.TradeProposalAutomaticVetoed {
		return *prior, true
	}
	return automaticSubmissionRecord{}, false
}

func (s *automaticSubmissionStore) get(key, revision string) (automaticSubmissionRecord, bool) {
	if s == nil {
		return automaticSubmissionRecord{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	rec, ok := s.records[automaticRecordKey(key, revision)]
	if !ok {
		return automaticSubmissionRecord{}, false
	}
	return *rec, true
}

// update runs mutate against the live record map under the store lock and
// persists the result with its events atomically. mutate returns the events
// to append; returning none means nothing changed and nothing is written.
func (s *automaticSubmissionStore) update(ctx context.Context, mutate func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent) error {
	if s == nil {
		return errors.New("automatic submission store is not attached")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.core == nil {
		return errors.New("automatic submission store is not attached")
	}
	working := make(map[string]*automaticSubmissionRecord, len(s.records))
	for k, rec := range s.records {
		copied := *rec
		working[k] = &copied
	}
	events := mutate(working)
	if len(events) == 0 {
		return nil
	}
	doc := automaticSubmissionDocument{Version: automaticDocumentVersion}
	for _, rec := range working {
		doc.Records = append(doc.Records, rec.stored())
	}
	sort.Slice(doc.Records, func(i, j int) bool {
		return automaticRecordKey(doc.Records[i].Key, doc.Records[i].Revision) < automaticRecordKey(doc.Records[j].Key, doc.Records[j].Revision)
	})
	raw, err := json.Marshal(doc)
	if err != nil {
		return err
	}
	inputs := make([]corestore.EventInput, 0, len(events))
	for i, ev := range events {
		if ev.Version == 0 {
			ev.Version = automaticDocumentVersion
		}
		if ev.At.IsZero() {
			ev.At = time.Now().UTC()
		}
		payload, err := json.Marshal(ev)
		if err != nil {
			return err
		}
		eventKey, err := stateio.CoreStoreEventKey(ctx, s.core, "proposal-automatic", ev.At, payload, i)
		if err != nil {
			return err
		}
		inputs = append(inputs, corestore.EventInput{ScopeKey: stateio.DaemonStateScope, EventKey: eventKey, Type: automaticCoreEventType, Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon, OccurredAt: ev.At, PayloadJSON: payload})
	}
	saved, _, err := s.core.CompareAndSwapStateDocumentWithEvents(ctx, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: automaticStateKind, ExpectedRevision: s.revision, JSON: raw,
	}, inputs)
	if err != nil {
		return fmt.Errorf("persist automatic submission state: %w", err)
	}
	s.revision = saved.Revision
	s.records = working
	return nil
}

// automaticBucketFor maps a proposal onto the policy's pre-authorised bucket
// vocabulary. The option profit trail shares the engine's trailing_stop
// bucket, so the engine bucket alone cannot name it. Anything outside the
// vocabulary (theta hygiene, risk reduction, exit reviews, unit exits)
// returns "" and can never be pre-authorised.
func automaticBucketFor(p rpc.TradeProposal) string {
	switch p.Bucket {
	case rpc.TradeProposalBucketTrailingStop:
		if p.OptionExit == nil {
			return rpc.PreAuthorisedBucketTrailingStop
		}
		if p.OptionExit.Kind == risk.OptionExitActionProfitTrail {
			return rpc.PreAuthorisedBucketOptionProfitTrail
		}
		return ""
	case rpc.TradeProposalBucketOptionLossExit:
		if p.OptionExit != nil && p.OptionExit.Kind == risk.OptionExitActionLoss {
			return rpc.PreAuthorisedBucketOptionLossExit
		}
		return ""
	case rpc.PreAuthorisedBucketBudgetReduction:
		return rpc.PreAuthorisedBucketBudgetReduction
	case rpc.TradeProposalBucketMandateReduction:
		// Every mandate row is NeverSkipVeto: the full window even under the
		// latched brake, each order held to the caps in force.
		return rpc.PreAuthorisedBucketMandateReduction
	case rpc.TradeProposalBucketCashSweep:
		// Every sweep row is NeverSkipVeto: the full window even under the
		// latched brake, and max_order_notional bounds each order.
		return rpc.PreAuthorisedBucketCashSweep
	default:
		return ""
	}
}

// automaticBucket is automaticBucketFor with the core's exclusion (owner
// decision D5): protection's automatic sales leave
// out the core sleeve's contract, so a protection sale cannot lower the
// holding the next decision would buy back. The mandate's forced reduction
// still covers it, and its rows are still served for the owner's hand.
//
// A sale of a put on a hedge-listed index is never automatic, whatever bucket
// names it and whatever the owner pre-authorised: protection is sold on the
// device only. The list of pre-authorised buckets alone would not keep a put
// measured as directional from an unattended exit.
func (e *proposalEngine) automaticBucket(p rpc.TradeProposal) string {
	bucket := automaticBucketFor(p)
	if bucket != "" && hedgePutSale(e.rulebookPolicy(), p) {
		return ""
	}
	if len(e.budgetHoldingLockBlockers(context.Background(), p)) > 0 {
		return ""
	}
	if len(e.automaticLockBlockers(context.Background(), p)) > 0 {
		return ""
	}
	if bucket == "" || bucket == rpc.PreAuthorisedBucketMandateReduction || !e.coreLine(p) {
		return bucket
	}
	return ""
}

// coreLine reports whether a row trades a reserved line: the core sleeve's
// contract, or the line a live register entry reserves (strategy_placement.go;
// D5 extended to every entry).
func (e *proposalEngine) coreLine(p rpc.TradeProposal) bool {
	if e == nil || e.server == nil || p.Contract.ConID <= 0 {
		return false
	}
	return slices.Contains(e.server.mandateReservedIDs(context.Background()), p.Contract.ConID)
}

// automaticCoreExcludedReason supersedes a waiting record of the core's
// contract outside the forced reduction; automaticStrategyExcludedReason
// one of another entry's reserved line.
const (
	automaticCoreExcludedReason     = "the core sleeve's contract is outside protection's automatic sales; the mandate's forced reduction still covers it"
	automaticStrategyExcludedReason = "a registered strategy's line is outside protection's automatic sales, as the core's is; the mandate's forced reduction still covers it"
)

// automaticExcludedReason names why a reserved line's record is superseded.
func (e *proposalEngine) automaticExcludedReason(p rpc.TradeProposal) string {
	if e != nil && e.server != nil && slices.Contains(e.server.coreContractIDs(context.Background()), p.Contract.ConID) {
		return automaticCoreExcludedReason
	}
	return automaticStrategyExcludedReason
}

// automaticPolicy returns the active policy when it is safe to act on; a
// drifted or errored policy pre-authorises nothing.
func (e *proposalEngine) automaticPolicy() (policyfiles.Protection, bool) {
	policy, ok, _ := e.automaticPolicyAuthority()
	return policy, ok
}

// automaticPolicyAuthority is the policy the automatic paths act on. While
// nothing is armed it lists no pre-authorised bucket, so no record is made,
// nothing submits and every surface says the rows wait for the owner; the
// blocker says why. The file's own list stays what it wrote.
func (e *proposalEngine) automaticPolicyAuthority() (policyfiles.Protection, bool, *rpc.TradingBlocker) {
	if e == nil || e.server == nil || e.server.policies.protectionPolicies == nil {
		return policyfiles.Protection{}, false, nil
	}
	// Pre-authorised submission pauses while a config.toml section that
	// shapes it ([trading], [auto_trade], [rulebook]) runs on Canary's
	// defaults; manual exits and trims continue.
	if paused, _ := e.server.configPausesAutomation(); paused {
		return policyfiles.Protection{}, false, nil
	}
	policy, status := e.server.policies.protectionPolicies.Active()
	switch status.Status {
	case rpc.ProtectionPolicyStatusActive, rpc.ProtectionPolicyStatusDefault:
	default:
		return policyfiles.Protection{}, false, nil
	}
	scope := e.currentScope()
	if disarmed := e.server.standingAuthorityBlocker(context.Background(), scope.Account, scope.Mode); disarmed != nil {
		policy.Authority.PreAuthorised, policy.Cash.PreAuthorised = nil, nil
		return policy, true, disarmed
	}
	return policy, true, nil
}

func (e *proposalEngine) automaticLatched(scope stateio.BrokerScope) bool {
	if e == nil {
		return false
	}
	if e.latchedForTest != nil {
		return e.latchedForTest(scope)
	}
	return e.server.drawdownBlockLatched(scope)
}

// drawdownBlockLatched reads the risk constitution's drawdown block latch
// for one broker scope through the daemon's capital runtime, the same read
// the brief's ready.latch row is built from. Unavailable state is not a
// latch.
func (s *Server) drawdownBlockLatched(scope stateio.BrokerScope) bool {
	if s == nil || s.policies.riskCapital == nil || !brokerScopeConcrete(scope) {
		return false
	}
	var policy *risk.Constitution
	if s.policies.riskPolicies != nil {
		policy = s.policies.riskPolicies.snapshot().policy
	}
	return s.policies.riskCapital.Report(policy, nil, scope).BlockLatched
}

// proposalUnblocked reports whether prop, as served in snap, may be acted on:
// the snapshot carries no blockers of its own, the row is generated rather
// than blocked, and snap serves that key at that row revision.
func proposalUnblocked(snap rpc.TradeProposalSnapshot, prop rpc.TradeProposal) bool {
	if len(snap.Blockers) > 0 || snap.LoadedFromState {
		return false
	}
	if prop.State == rpc.TradeProposalStateBlocked || !prop.AutomaticEligible() {
		return false
	}
	served, ok := proposalrow.Served(snap, prop.Key)
	return ok && prop.Revision != "" && prop.Revision == served.Revision
}

func proposalBlockedReason(snap rpc.TradeProposalSnapshot, prop rpc.TradeProposal) string {
	if len(snap.Blockers) > 0 {
		return "proposal set blocked: " + snap.Blockers[0].Code
	}
	if len(prop.Blockers) > 0 {
		return "proposal blocked: " + prop.Blockers[0].Code
	}
	if prop.Shadow {
		return "proposal is a shadow row"
	}
	if prop.State == rpc.TradeProposalStateBlocked {
		return "proposal blocked"
	}
	return "proposal no longer actionable"
}
