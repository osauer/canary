// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/alertshadow"
	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// Pre-authorised protection submission (see
// docs/docs/operate/protection.md, "Pre-authorised buckets").
//
// The daemon places the protective orders it already proposes, for the
// buckets the owner lists under [authority].pre_authorised: one durable
// record per proposal key and revision carries the notice, the veto window
// and the outcome. A record is created only for an unblocked proposal, is
// superseded the moment that proposal blocks, disappears or changes revision,
// submits exactly once, and never retries a possibly transmitted order.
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
// its window has closed after the notice (a latched record needs none), a
// deferred record once its resubmit time has passed and the freeze is lifted.
func (r automaticSubmissionRecord) due(now time.Time, frozen bool) bool {
	switch {
	case r.pending():
		return !now.Before(r.SubmitAt) && !now.Before(r.ResubmitAt) && (!r.NoticedAt.IsZero() || r.LatchSkippedWindow)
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
		DeferredAt: r.DeferredAt, ResubmitAt: r.ResubmitAt,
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
		doc.Records = append(doc.Records, *rec)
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
func (e *proposalEngine) automaticPolicy() (protectionPolicy, bool) {
	policy, ok, _ := e.automaticPolicyAuthority()
	return policy, ok
}

// automaticPolicyAuthority is the policy the automatic paths act on. While
// nothing is armed it lists no pre-authorised bucket, so no record is made,
// nothing submits and every surface says the rows wait for the owner; the
// blocker says why. The file's own list stays what it wrote.
func (e *proposalEngine) automaticPolicyAuthority() (protectionPolicy, bool, *rpc.TradingBlocker) {
	if e == nil || e.server == nil || e.server.policies.protectionPolicies == nil {
		return protectionPolicy{}, false, nil
	}
	// Pre-authorised submission pauses while a config.toml section that
	// shapes it ([trading], [auto_trade], [rulebook]) runs on Canary's
	// defaults; manual exits and trims continue.
	if paused, _ := e.server.configPausesAutomation(); paused {
		return protectionPolicy{}, false, nil
	}
	policy, status := e.server.policies.protectionPolicies.Active()
	switch status.Status {
	case rpc.ProtectionPolicyStatusActive, rpc.ProtectionPolicyStatusDefault:
	default:
		return protectionPolicy{}, false, nil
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
	served, ok := servedProposal(snap, prop.Key)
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
	policy   protectionPolicy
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
	r.window = r.policy.Authority.vetoWindow()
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
		if reason == "" {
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
		reason, carry = "proposal disappeared from the current set", !r.disabled && !r.ignored[scopedIgnoreKey(r.scope, rec.Key)]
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
	case r.policyOK && !r.policy.preAuthorised(rec.Bucket):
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
		if !r.policy.preAuthorised(bucket) || !proposalUnblocked(r.snap, prop) || r.queued[prop.Key] {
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
func (e *proposalEngine) automaticWillCreate(snap rpc.TradeProposalSnapshot, policy protectionPolicy) bool {
	queued := e.queuedLiveKeys(snap.Proposals)
	for _, prop := range snap.Proposals {
		if !policy.preAuthorised(e.automaticBucket(prop)) || !proposalUnblocked(snap, prop) || queued[prop.Key] {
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

// alertshadow.AutomaticNotice names one record for the alert producer. Deferred and
// Hold say what a waiting record waits for: trading.freeze, or the settling
// rule (AutomaticNoticeHoldHandOrder, AutomaticNoticeHoldUnverified). Either
// keeps the notice open under the same episode; neither is a recovery.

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
			case automaticHoldUnavailable:
				notice.Hold = alertshadow.AutomaticNoticeHoldUnverified
			case automaticHoldMandateVerdict:
				notice.Hold = alertshadow.AutomaticNoticeHoldMandate
			default:
				notice.Hold = alertshadow.AutomaticNoticeHoldHandOrder
			}
		}
		out = append(out, notice)
	}
	return out
}

// submitDueAutomatic submits every due record: a pending record whose window
// has closed and whose notice was recorded (a latched record needs no
// notice), and a deferred record once the freeze is lifted. The settling
// rule holds a due record of the current scope while a hand order placed
// after the record was created, or modified since, is still working at the
// broker; the record fires as soon as that order fills or is cancelled, on
// its original window. A held mandate row (no verdict confirms its sizing)
// holds its record the same way. The mandate batch goes in rank order, a row
// waiting at most one window for a better-ranked row on its clock; a refusal
// of one row never holds the others.
func (e *proposalEngine) submitDueAutomatic(ctx context.Context) {
	now := e.clock()
	frozen := e.server != nil && e.server.tradingFrozen()
	scope := e.currentScope()
	// The shared cached inventory decides a hold; a submission fires only
	// after a fresh inventory confirms nothing holds it. Each is read at most
	// once per cycle, and only when a record is due.
	var cached, fresh *automaticSettlingBook
	var served map[string]rpc.TradeProposal
	records := e.automatic.list()
	ordered := e.Snapshot(false).Proposals
	prioritizeCashSweepRecords(records, ordered)
	prioritizeMandateRecords(records, ordered)
	window := time.Duration(0)
	if policy, ok := e.automaticPolicy(); ok {
		window = policy.Authority.vetoWindow()
	}
	for _, rec := range records {
		if !rec.due(now, frozen) {
			continue
		}
		if ctx.Err() != nil {
			return
		}
		// Its record keeps waiting, on its own clock, and goes in the pass
		// where the better row goes.
		if mandateWaitsForBetterRank(rec, records, ordered, now, window) {
			continue
		}
		// A record that fell due while its row's session is closed, or
		// inside the opening window, waits for the open plus the offset.
		if served == nil {
			served = map[string]rpc.TradeProposal{}
			for _, prop := range e.Snapshot(false).Proposals {
				served[automaticRecordKey(prop.Key, prop.Revision)] = prop
			}
		}
		if prop, ok := served[automaticRecordKey(rec.Key, rec.Revision)]; ok {
			if len(mandateHeldBlockers(prop)) > 0 {
				e.holdAutomatic(ctx, rec, automaticHoldMandateVerdict)
				continue
			}
			if at := e.automaticSessionDue(prop, now); at.After(now) {
				e.rescheduleAutomatic(ctx, rec, at)
				continue
			}
			if rec.Episode != "" && e.automaticClockBeforeSession(prop, rec, now) {
				e.restartAutomaticClock(ctx, prop, rec, automaticNewSessionReason)
				continue
			}
		}
		// A record of another scope cannot fire here: revalidation against
		// the current proposal set refuses it and the refusal supersedes it.
		if brokerScopeConcrete(scope) && sameBrokerScope(stateio.RecordScope(rec.Broker, rec.AccountID, rec.AccountMode), scope) {
			if cached == nil {
				book := e.automaticSettlingBook(ctx, scope, false)
				cached = &book
			}
			hold := cached.hold(rec)
			if hold == "" {
				if fresh == nil {
					book := e.automaticSettlingBook(ctx, scope, true)
					fresh = &book
				}
				hold = fresh.hold(rec)
			}
			if hold != "" {
				e.holdAutomatic(ctx, rec, hold)
				continue
			}
		}
		e.submitAutomatic(ctx, rec)
	}
}

// automaticHandOrder is one order working at the broker whose origin is not
// the machine's own: placed by hand in TWS or by another API client (no
// journal row, so no origin), or through a human-tty or paired-device
// request, neither of which passed the gate.
type automaticHandOrder struct {
	// Mark names the order and its material terms (automaticOrderMark).
	Mark string
	// RequestedAt is the latest place or modify request the journal holds
	// for the order; zero when the journal does not track it.
	RequestedAt time.Time
	// Order is the broker's view of it, for a rule scoped to one contract
	// (holdSinceOn).
	Order ibkrlib.OrderLifecycleEvent
}

// automaticSettlingBook is one classified reading of the broker's working
// orders. ok is false when no complete, current inventory could be read.
type automaticSettlingBook struct {
	ok   bool
	hand []automaticHandOrder
}

// marks lists the book's hand-order marks for a record's baseline.
func (b automaticSettlingBook) marks() []string {
	var out []string
	for _, order := range b.hand {
		if order.Mark != "" {
			out = append(out, order.Mark)
		}
	}
	sort.Strings(out)
	return out
}

// hold applies the settling rule to rec and returns the hold reason, or ""
// when rec may fire. A working hand order holds rec when it was placed or
// last modified after rec was created: the journal saw a place or modify
// request for it since then, or it bears no mark of rec's baseline — a new
// order, a modified one, or any hand order at all when the baseline could
// not be read. An unreadable inventory holds too: the rule proves an
// absence, so doubt never reads as settled.
func (b automaticSettlingBook) hold(rec automaticSubmissionRecord) string {
	return b.holdSince(rec.CreatedAt, rec.SettlingBaseline, rec.SettlingBaselineKnown)
}

// holdSince applies the settling rule to an intent that began at since with
// the given baseline: automaticHoldHandOrder, automaticHoldUnavailable, or
// "" when nothing holds it.
func (b automaticSettlingBook) holdSince(since time.Time, baseline []string, baselineKnown bool) string {
	if !b.ok {
		return automaticHoldUnavailable
	}
	for _, order := range b.hand {
		if order.RequestedAt.After(since) || !baselineKnown ||
			order.Mark == "" || !slices.Contains(baseline, order.Mark) {
			return automaticHoldHandOrder
		}
	}
	return ""
}

// holdSinceOn is holdSince for an exit plan's sale of one held long option:
// only a hand order on that contract, or one without a contract id that
// could be on it, holds the sale. The account-wide rule keeps a machine
// from acting on a book the owner is changing by hand; a plan's sale acts on
// the owner's own signed terms for one line, and over a plan that runs for
// weeks a resting order elsewhere (a GTC stop on a stock) would blind it.
// What still bounds it: a working sell on the option itself is refused by
// the one-order-per-contract check before any send
// (reductionOrderBlockers), the sale never exceeds what the broker shows
// held, and a sale of a held long option only closes or reduces, so an
// order elsewhere cannot make it open or flip a position. Worst case: the
// trail sells the line while the owner is placing an unrelated hand order.
func (b automaticSettlingBook) holdSinceOn(contract rpc.ContractParams, since time.Time, baseline []string, baselineKnown bool) string {
	if !b.ok {
		return automaticHoldUnavailable
	}
	on := automaticSettlingBook{ok: true}
	for _, h := range b.hand {
		if h.Order.ConID == contract.ConID || h.Order.ConID <= 0 && optionExitSnapshotContractCouldMatch(h.Order, contract) {
			on.hand = append(on.hand, h)
		}
	}
	return on.holdSince(since, baseline, baselineKnown)
}

// automaticSettlingBook reads the broker's working orders in scope and keeps
// the hand orders, each with its mark and its latest journaled request. A
// slow broker read ends at automaticSettlingReadTimeout so it holds this
// cycle's due records rather than stalling the proposal refresh loop.
func (e *proposalEngine) automaticSettlingBook(ctx context.Context, scope stateio.BrokerScope, fresh bool) automaticSettlingBook {
	if e == nil || e.server == nil || ctx == nil {
		return automaticSettlingBook{}
	}
	readCtx, cancel := context.WithTimeout(ctx, automaticSettlingReadTimeout)
	defer cancel()
	snapshot, inventoryScope, err := e.server.brokerOpenOrderInventory(readCtx, fresh)
	if err != nil || !sameBrokerScope(inventoryScope, scope) {
		return automaticSettlingBook{}
	}
	if len(brokerWorkingOrders(snapshot, nil, scope)) == 0 {
		return automaticSettlingBook{ok: true}
	}
	views, eventsByKey, err := e.server.loadOrderViews()
	if err != nil {
		return automaticSettlingBook{}
	}
	book := automaticSettlingBook{ok: true}
	for _, order := range brokerWorkingOrders(snapshot, views, scope) {
		if automaticSettlingMachineOrigin(order.Origin()) {
			continue
		}
		hand := automaticHandOrder{Mark: automaticOrderMark(order.Order), Order: order.Order}
		if order.Journal != nil {
			hand.RequestedAt = latestOrderRequestAt(eventsByKey[orderViewKey(*order.Journal)])
		}
		book.hand = append(book.hand, hand)
	}
	return book
}

// automaticOrderMark names a working broker order and its material terms, so
// the same mark means the same order, unmodified. What the broker moves by
// itself — a trailing stop's trigger, a trailing limit's price — and fill
// progress are left out: only a modify changes the mark. An order with no
// identity has no mark and can never be proven standing.
func automaticOrderMark(order ibkrlib.OrderLifecycleEvent) string {
	identity := ""
	switch {
	case order.PermID != 0:
		identity = "perm:" + strconv.Itoa(order.PermID)
	case order.ClientIDPresent && order.OrderID != 0:
		identity = "order:" + strconv.Itoa(order.ClientID) + ":" + strconv.Itoa(order.OrderID)
	default:
		return ""
	}
	orderType := strings.ToUpper(strings.TrimSpace(order.OrderType))
	limit := order.LimitPrice
	if orderType == rpc.OrderTypeTRAIL || orderType == rpc.OrderTypeTRAILLIMIT {
		limit = 0
	}
	terms := fmt.Sprintf("%s|%d|%s|%s|%g|%g|%g|%g|%g|%s|%t|%d", identity, order.ConID,
		strings.ToUpper(strings.TrimSpace(order.Action)), orderType, order.TotalQuantity, limit, order.AuxPrice,
		order.TrailingPercent, order.LmtPriceOffset, strings.ToUpper(strings.TrimSpace(order.TIF)), order.OutsideRth, order.TriggerMethod)
	sum := sha256.Sum256([]byte(terms))
	return identity + "#" + hex.EncodeToString(sum[:8])
}

// latestOrderRequestAt is the latest place or modify request among one
// order's journal events; zero when there is none.
func latestOrderRequestAt(events []rpc.OrderEvent) time.Time {
	var latest time.Time
	for _, ev := range events {
		if (ev.Type == orderJournalEventSendAttempted || ev.Type == orderJournalEventModifyRequested) && ev.At.After(latest) {
			latest = ev.At
		}
	}
	return latest
}

// automaticSettlingMachineOrigin reports the origins the settling rule
// treats as the machine's own: the daemon's pre-authorised scheduler and
// queued executor, its protective stop guard, and the agent-origin gated CLI
// through which Desk places
// what the owner authorised. Canary cannot see Desk's receipts, so any
// agent-origin order counts as the gate's.
func automaticSettlingMachineOrigin(origin string) bool {
	switch origin {
	case rpc.OrderOriginDaemonPreAuthorised, rpc.OrderOriginDaemonOwnerQueued, rpc.OrderOriginAgent, rpc.OrderOriginDaemonProtectiveGuard, rpc.OrderOriginDeskAutomatic:
		return true
	default:
		return false
	}
}

// automaticSessionDue moves due to the open plus the opening offset when the
// row's order prices off the regular session and that session is not open
// that long at due (queued-authorisation design). A row that can be placed
// outside the session, or whose market has no calendar, keeps due.
func (e *proposalEngine) automaticSessionDue(prop rpc.TradeProposal, due time.Time) time.Time {
	if e == nil || e.server == nil || !proposalHasContract(prop) {
		return due
	}
	if !proposalNeedsOpenSession(prop) {
		return automaticCurrencySessionDue(prop, due)
	}
	// A sweep bill waits for its own session, like a stock for its exchange.
	market, session, hasMarket, ok := e.proposalSessionAt(prop, due, nil)
	if !hasMarket || !ok || session.State == marketcal.StateUnknown {
		return due
	}
	offset, _ := e.server.readinessOpeningOffset(market, prop.Bucket, e.clock())
	switch {
	case session.IsOpen && !session.Open.IsZero():
		if earliest := session.Open.Add(offset).UTC(); due.Before(earliest) {
			return earliest
		}
	case session.NextOpen != nil:
		return session.NextOpen.Add(offset).UTC()
	}
	return due
}

// automaticCurrencySessionDue keeps a row that may be sent outside its
// exchange's session (a trailing stop with its initial stop price) on its
// own window on a weekday, when it rests at the broker before the open as
// designed, and holds it while the currency market is closed: its preview
// prices the notional off the exact-session FX quote, which the weekend has
// none of, so the send would be refused and never retried (two stock stops
// once fell due on a Saturday afternoon and both failed).
// A row in the base currency needs no quote, but waits the same few hours
// rather than teaching the scheduler the account's base currency.
func automaticCurrencySessionDue(prop rpc.TradeProposal, due time.Time) time.Time {
	switch strings.ToUpper(strings.TrimSpace(proposalOrderPreviewParams(prop, prop.Quantity, 0).OrderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
	default:
		return due
	}
	session, known := idealproSessionAt(due)
	if !known || session.IsOpen || session.NextOpen == nil || !session.NextOpen.After(due) {
		return due
	}
	return session.NextOpen.UTC()
}

// rescheduleAutomatic moves a due record's submit time, or a deferred
// record's resubmit time, to at. The veto window is not touched.
func (e *proposalEngine) rescheduleAutomatic(ctx context.Context, rec automaticSubmissionRecord, at time.Time) {
	now := e.clock()
	err := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
		if !ok || !r.waiting() {
			return nil
		}
		if r.deferred() {
			if !at.After(r.ResubmitAt) {
				return nil
			}
			r.ResubmitAt = at
		} else {
			if !at.After(r.SubmitAt) {
				return nil
			}
			r.SubmitAt = at
		}
		return []automaticSubmissionEvent{{At: now, Type: automaticEventRescheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode,
			SubmitAt: r.SubmitAt, ResubmitAt: r.ResubmitAt, Reason: "the regular session is not open long enough yet; submits from " + at.Format(time.RFC3339) + ", the open plus the opening offset"}}
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: reschedule %s for the session: %v", rec.Key, err)
	}
}

// automaticClockBeforeSession reports a record whose veto clock started
// before the regular session it would now be sent in opened.
func (e *proposalEngine) automaticClockBeforeSession(prop rpc.TradeProposal, rec automaticSubmissionRecord, now time.Time) bool {
	if e == nil || e.server == nil || !proposalHasContract(prop) {
		return false
	}
	_, session, hasMarket, ok := e.proposalSessionAt(prop, now, nil)
	return hasMarket && ok && session.IsOpen && !session.Open.IsZero() && rec.CreatedAt.Before(session.Open)
}

// restartAutomaticClock starts a waiting record's veto clock again: a new
// notice is needed (the notice key carries the clock) and the full window
// runs from it, no earlier than the session allows.
func (e *proposalEngine) restartAutomaticClock(ctx context.Context, prop rpc.TradeProposal, rec automaticSubmissionRecord, reason string) {
	now := e.clock()
	window, err := time.ParseDuration(rec.VetoWindow)
	if err != nil || window <= 0 {
		window = defaultVetoWindow
	}
	due := e.automaticSessionDue(prop, now.Add(window))
	err = e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
		if !ok || !r.waiting() {
			return nil
		}
		r.CreatedAt, r.SubmitAt, r.NoticedAt = now, due, time.Time{}
		r.HeldAt, r.HoldReason = time.Time{}, ""
		r.ClockQuantity = r.Quantity
		return []automaticSubmissionEvent{{At: now, Type: automaticEventRescheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, Reason: reason}}
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: restart the veto clock of %s: %v", rec.Key, err)
	}
}

// holdAutomatic records that the settling rule holds a due record, once per
// hold and again only when the reason changes. The window is not touched.
func (e *proposalEngine) holdAutomatic(ctx context.Context, rec automaticSubmissionRecord, reason string) {
	now := e.clock()
	err := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
		if !ok || !r.waiting() || (!r.HeldAt.IsZero() && r.HoldReason == reason) {
			return nil
		}
		if r.HeldAt.IsZero() {
			r.HeldAt = now
		}
		r.HoldReason = reason
		return []automaticSubmissionEvent{{At: now, Type: automaticEventHeld, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, Reason: reason}}
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: record settling hold for %s: %v", rec.Key, err)
	}
}

// automaticWriteGrant is the request-scoped fact the broker-write gate
// checks for the daemon-preauthorised origin: which proposal the scheduler
// is submitting right now. It exists only while the scheduler holds
// brokerWriteMu, so no other write can observe it.
type automaticWriteGrant struct {
	Key      string
	Revision string
	Bucket   string
	Quantity int
	// ArmedAt is the arming the record's veto clock ran under.
	ArmedAt time.Time
	// Step is set only while the scheduler steps a placed mandate cut: the
	// grant then admits one modify of that order to that limit and no place.
	Step *automaticStepGrant
}

// submitAutomatic performs one automatic submission. The intent (state
// submitting, preview token id) is persisted after the preview is minted and
// before the broker call, so a crash in between is resolved from the order
// journal on restart and never produces a second order.
func (e *proposalEngine) submitAutomatic(ctx context.Context, rec automaticSubmissionRecord) {
	s := e.server
	if s == nil {
		return
	}
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	current, ok := e.automatic.get(rec.Key, rec.Revision)
	if !ok || !current.waiting() || e.clock().Before(current.ResubmitAt) {
		// A veto or another tick's retry floor landed between the list and
		// the lock. The retry floor is authoritative inside the write lock.
		return
	}
	now := e.clock()
	grant := &automaticWriteGrant{Key: rec.Key, Revision: rec.Revision, Bucket: rec.Bucket, Quantity: rec.Quantity, ArmedAt: current.ArmedAt}
	s.brokerWrites.automaticGrant.Store(grant)
	defer s.brokerWrites.automaticGrant.Store(nil)
	params := rpc.TradeProposalSubmitParams{Key: rec.Key, Revision: rec.Revision, Origin: rpc.OrderOriginDaemonPreAuthorised, TimeoutMs: int(automaticSubmitTimeout.Milliseconds())}
	if rec.EngineBucket == rpc.TradeProposalBucketCashSweep {
		params.Quantity = rec.Quantity
	}
	staged := false
	var placeErr error
	res, err := e.submit(ctx, params, proposalSubmitOptions{automatic: true, placeRefused: func(err error) { placeErr = err }, beforePlace: func(preview *rpc.OrderPreviewResult) error {
		if rec.EngineBucket == rpc.TradeProposalBucketCashSweep && (rec.Quantity <= 0 || preview.Draft.Quantity > rec.Quantity) {
			return errors.New("cash sweep quantity exceeds the amount in its automatic notice")
		}
		stageErr := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
			r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
			if !ok || !r.waiting() {
				return nil
			}
			r.State = rpc.TradeProposalAutomaticSubmitting
			r.SubmittingAt = e.clock()
			r.PreviewTokenID = preview.PreviewTokenID
			r.HeldAt, r.HoldReason = time.Time{}, ""
			return []automaticSubmissionEvent{{At: r.SubmittingAt, Type: automaticEventSubmitting, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode}}
		})
		if stageErr != nil {
			return fmt.Errorf("persist automatic submission intent: %w", stageErr)
		}
		if got, ok := e.automatic.get(rec.Key, rec.Revision); !ok || got.State != rpc.TradeProposalAutomaticSubmitting {
			return errors.New("automatic submission was vetoed before the broker call")
		}
		staged = true
		return nil
	}})
	finish := e.clock()
	deferred, held, retry := false, false, false
	outcomeErr := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		r, ok := records[automaticRecordKey(rec.Key, rec.Revision)]
		if !ok || r.terminal() {
			return nil
		}
		r.HeldAt, r.HoldReason = time.Time{}, ""
		switch {
		case err == nil && res.Accepted:
			r.ResolvedAt = finish
			r.State = rpc.TradeProposalAutomaticSubmitted
			r.SubmittedAt = finish
			r.OrderRef = res.OrderRef
			r.Reason = automaticPlacedReason
			r.Step = e.mandateCutStepBounds(res.Proposal)
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventSubmitted, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, OrderRef: r.OrderRef, Origin: rpc.OrderOriginDaemonPreAuthorised}}
		case err == nil && !staged && mandateHeldRefusal(res.Blockers):
			// The revalidated mandate row is held (its verdict cannot be
			// confirmed): nothing was sent, and the record keeps waiting on
			// its original window, as under the settling rule.
			held = true
			r.HeldAt, r.HoldReason = finish, automaticHoldMandateVerdict
			if !rec.HeldAt.IsZero() && rec.HoldReason == automaticHoldMandateVerdict {
				r.HeldAt = rec.HeldAt
			}
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventHeld, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, Reason: r.HoldReason}}
		case !staged && automaticDisarmedRefusal(res.Blockers), automaticUnsentAuthorityRefusal(placeErr):
			// Authority changed between the cycle's read and the send. A
			// staged refusal must carry both the typed authority cause and
			// proof of no transmission; no old clock survives a new arming.
			r.ResolvedAt = finish
			r.State = rpc.TradeProposalAutomaticSuperseded
			r.Reason = automaticOutcomeReason(res, err)
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventSuperseded, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, Reason: r.Reason}}
		case !staged && automaticBlockersSupersede(res.Blockers):
			r.ResolvedAt = finish
			r.State = rpc.TradeProposalAutomaticSuperseded
			r.Reason = automaticOutcomeReason(res, err)
			r.CarryClock = r.Episode != ""
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventSuperseded, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, Reason: r.Reason}}
		case automaticFrozenRefusal(res, err, placeErr):
			// The freeze refused the write before any broker frame, so the
			// record stays alive for this revision: a spent preview token or
			// staged attempt is proven unsent and the next attempt mints its
			// own.
			deferred = true
			r.State = rpc.TradeProposalAutomaticDeferred
			if r.DeferredAt.IsZero() {
				r.DeferredAt = finish
			}
			r.ResubmitAt = finish.Add(automaticDeferRetry)
			r.PreviewTokenID = ""
			r.Reason = "trading.freeze refused the submission before anything was sent; it resubmits once the freeze is lifted while this proposal revision is current"
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventDeferred, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, ResubmitAt: r.ResubmitAt, Reason: r.Reason}}
		case !staged && automaticTransientRefusal(res, err, placeErr):
			// e.submit returned before beforePlace persisted an intent, so
			// no broker place call was possible. Preserve this record and
			// the owner's elapsed veto window, while pacing fresh quote,
			// broker, policy and quantity revalidation on the next attempt.
			retry = true
			r.State = rpc.TradeProposalAutomaticPending
			r.ResolvedAt = time.Time{}
			r.ResubmitAt = finish.Add(automaticDeferRetry)
			r.Reason = automaticOutcomeReason(res, err)
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventRetryScheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, SubmitAt: r.SubmitAt, ResubmitAt: r.ResubmitAt, Reason: r.Reason}}
		default:
			r.ResolvedAt = finish
			r.State = rpc.TradeProposalAutomaticFailed
			r.FailureFinal = true
			r.Reason = automaticOutcomeReason(res, err)
			if staged && r.OrderRef == "" && res.OrderRef != "" {
				r.OrderRef = res.OrderRef
			}
			return []automaticSubmissionEvent{{At: finish, Type: automaticEventFailed, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, Reason: r.Reason}}
		}
	})
	if outcomeErr != nil {
		s.warnf("pre-authorised protection: record outcome for %s: %v", rec.Key, outcomeErr)
	}
	switch {
	case err == nil && res.Accepted:
		s.infof("pre-authorised protection: submitted %s bucket %s after %s", rec.Key, rec.Bucket, finish.Sub(now).Round(time.Millisecond))
	case deferred:
		s.infof("pre-authorised protection: %s bucket %s deferred by trading.freeze; resubmits once it is lifted", rec.Key, rec.Bucket)
	case held:
		s.infof("pre-authorised protection: %s bucket %s held until a fresh mandate verdict confirms its sizing", rec.Key, rec.Bucket)
	case retry:
		s.infof("pre-authorised protection: %s bucket %s waits for fresh evidence before retrying: %s", rec.Key, rec.Bucket, automaticOutcomeReason(res, err))
	default:
		s.warnf("pre-authorised protection: %s bucket %s not submitted: %s", rec.Key, rec.Bucket, automaticOutcomeReason(res, err))
	}
}

func automaticUnsentAuthorityRefusal(err error) bool {
	_, authority := errors.AsType[*automaticDisarmedError](err)
	return authority && ibkrlib.SendDispositionOf(err) == ibkrlib.SendDispositionDefinitelyUnsent
}

// automaticTransientRefusal only classifies pre-staging refusals. Every
// blocker must be a known temporary evidence/session condition; a hard or
// unknown blocker wins. Unclassified errors and all place-path outcomes stay
// terminal even when a caller suspects that nothing was transmitted.
func automaticTransientRefusal(res rpc.TradeProposalSubmitResult, err, placeErr error) bool {
	if res.Accepted || err != nil || placeErr != nil || len(res.Blockers) == 0 {
		return false
	}
	for _, blocker := range res.Blockers {
		code := blocker.Code
		if automaticTransientPreviewCode(code) || slices.Contains(readinessBrokerCodes, code) ||
			slices.Contains(readinessSessionCodes, code) || slices.Contains(readinessQuoteCodes, code) ||
			slices.Contains(readinessSpreadCodes, code) || slices.Contains(readinessHaltCodes, code) || slices.Contains(readinessDueCodes, code) {
			continue
		}
		switch code {
		case "proposal_refresh_failed", "order_journal_unavailable", "journal_authority_unavailable",
			reductionOrderUnavailableCode, "protective_order_evidence_unavailable", indexFutureOutsideHoursCode:
			continue
		}
		return false
	}
	return true
}

// automaticFrozenRefusal reports whether an automatic submission was refused
// by trading.freeze alone and provably sent nothing: at the write gate ahead
// of the preview, where the freeze is the only blocker, or at place time by
// the typed freeze refusal. Place admission raises that before anything is
// staged; the operation's gate and the wire guard raise it after staging but
// before the first broker frame, and their send outcome must then say
// definitely unsent. Only such a refusal is deferred; every other refusal
// fails as before.
func automaticFrozenRefusal(res rpc.TradeProposalSubmitResult, err, placeErr error) bool {
	if res.Accepted {
		return false
	}
	if placeErr == nil {
		return err == nil && tradingBlockersFreezeOnly(res.Blockers)
	}
	if !errors.Is(placeErr, errTradingFrozen) {
		return false
	}
	if _, staged := errors.AsType[*ibkrlib.SendDispositionError](placeErr); staged {
		return ibkrlib.SendDispositionOf(placeErr) == ibkrlib.SendDispositionDefinitelyUnsent
	}
	return true
}

// automaticSubmitBlockers is the proposal-side half of the origin gate: the
// revalidated proposal must be the one the scheduler holds a grant for, and
// its bucket must be pre-authorised by the policy active now.
func (e *proposalEngine) automaticSubmitBlockers(prop rpc.TradeProposal) []rpc.TradingBlocker {
	if e == nil || e.server == nil {
		return []rpc.TradingBlocker{{Code: "daemon_origin_unauthorised", Message: "automatic submission requires the daemon scheduler"}}
	}
	// submitAutomatic holds brokerWriteMu here, the same lock used when
	// acknowledging a keep-list change, so a notice cannot outlive a lock.
	if blockers := e.budgetHoldingLockBlockers(context.Background(), prop); len(blockers) > 0 {
		return blockers
	}
	if blockers := e.automaticLockBlockers(context.Background(), prop); len(blockers) > 0 {
		return blockers
	}
	grant := e.server.brokerWrites.automaticGrant.Load()
	bucket := e.automaticBucket(prop)
	if grant == nil || grant.Key != prop.Key || grant.Revision != prop.Revision || grant.Bucket != bucket {
		return []rpc.TradingBlocker{{Code: "daemon_origin_unauthorised", Message: "automatic submission grant does not name this proposal key, revision and bucket", Action: "Submit through `canary proposals submit` from a human terminal instead."}}
	}
	if prop.Bucket == rpc.TradeProposalBucketCashSweep && (grant.Quantity <= 0 || prop.Quantity != grant.Quantity) {
		return []rpc.TradingBlocker{{Code: "stale_revision", Message: "cash sweep quantity changed after its automatic notice; refresh proposals for a new veto window"}}
	}
	if paused := e.server.configAutomationPausedBlocker(); paused != nil {
		return []rpc.TradingBlocker{*paused}
	}
	policy, ok, disarmed := e.automaticPolicyAuthority()
	if disarmed != nil {
		return []rpc.TradingBlocker{*disarmed}
	}
	if !ok || !policy.preAuthorised(bucket) {
		return []rpc.TradingBlocker{{Code: "bucket_not_pre_authorised", Message: fmt.Sprintf("bucket %q is not pre-authorised by the active protection policy", nonEmptyString(bucket, prop.Bucket)), Action: "List the bucket under [authority].pre_authorised and bump policy_version, or submit by hand."}}
	}
	return nil
}

// automaticDisarmedRefusal reports a refusal by the standing authority.
func automaticDisarmedRefusal(blockers []rpc.TradingBlocker) bool {
	return slices.ContainsFunc(blockers, func(b rpc.TradingBlocker) bool { return b.Code == automaticDisarmedCode })
}

// automaticBlockersSupersede reports blockers that mean the proposal moved
// on rather than that the write was refused: the next cycle creates a fresh
// record for the new revision instead of recording a failure.
func automaticBlockersSupersede(blockers []rpc.TradingBlocker) bool {
	for _, b := range blockers {
		switch b.Code {
		case "stale_revision", "proposal_not_found":
			return true
		}
	}
	return false
}

func automaticOutcomeReason(res rpc.TradeProposalSubmitResult, err error) string {
	if err != nil {
		return err.Error()
	}
	if len(res.Blockers) > 0 {
		b := res.Blockers[0]
		if strings.TrimSpace(b.Message) == "" {
			return b.Code
		}
		return b.Code + ": " + b.Message
	}
	if strings.TrimSpace(res.Message) != "" {
		return res.Message
	}
	return "broker did not accept the order"
}

// recoverAutomaticAfterRestart resolves records a previous process left in
// submitting: the intent was persisted before the broker call, so the order
// journal decides what happened. A journaled send for the record's preview
// token means the order went out; a staged attempt without an outcome is
// uncertain and stays with the broker statements; no journal trace means the
// process died before the send. None of them is retried.
func (e *proposalEngine) recoverAutomaticAfterRestart(ctx context.Context) {
	var stuck []automaticSubmissionRecord
	for _, rec := range e.automatic.list() {
		if rec.State == rpc.TradeProposalAutomaticSubmitting && rec.SubmittingAt.Before(e.startedAt) {
			stuck = append(stuck, rec)
		}
	}
	if len(stuck) == 0 {
		return
	}
	var events []orderJournalEvent
	if e.server != nil && e.server.orders.orderJournal != nil {
		loaded, err := e.server.orders.orderJournal.LoadEvents(0)
		if err != nil {
			if e.server != nil {
				e.server.warnf("pre-authorised protection: restart recovery cannot read the order journal: %v", err)
			}
			return
		}
		events = loaded
	}
	now := e.clock()
	err := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		var out []automaticSubmissionEvent
		for _, stale := range stuck {
			r, ok := records[automaticRecordKey(stale.Key, stale.Revision)]
			if !ok || r.State != rpc.TradeProposalAutomaticSubmitting {
				continue
			}
			state, orderRef, reason := automaticRestartOutcome(events, r.PreviewTokenID)
			r.State, r.Reason, r.ResolvedAt = state, reason, now
			r.FailureFinal = state == rpc.TradeProposalAutomaticFailed
			if orderRef != "" {
				r.OrderRef = orderRef
			}
			eventType := automaticEventFailed
			if state == rpc.TradeProposalAutomaticSubmitted {
				eventType = automaticEventSubmitted
				r.SubmittedAt = now
			}
			out = append(out, automaticSubmissionEvent{At: now, Type: eventType, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, AccountID: r.AccountID, AccountMode: r.AccountMode, OrderRef: r.OrderRef, Reason: reason})
		}
		return out
	})
	if err != nil && e.server != nil {
		e.server.warnf("pre-authorised protection: restart recovery: %v", err)
	}
}

// automaticRestartOutcome classifies a submitting record from the journal
// events that carry its preview token.
func automaticRestartOutcome(events []orderJournalEvent, tokenID string) (state, orderRef, reason string) {
	outcome, orderRef := orderJournalSendOutcome(events, tokenID)
	switch outcome {
	case orderSendReached:
		return rpc.TradeProposalAutomaticSubmitted, orderRef, "order reached the broker before the daemon restarted; confirmed from the order journal"
	case orderSendFailedUnsent:
		return rpc.TradeProposalAutomaticFailed, orderRef, "broker send failed before the daemon restarted; not retried"
	case orderSendUnclear:
		return rpc.TradeProposalAutomaticFailed, orderRef, "broker send outcome unknown across the restart; confirm against the order journal and broker statements, not retried"
	default:
		return rpc.TradeProposalAutomaticFailed, "", "daemon restarted before the broker send; not retried"
	}
}

// orderSendOutcome is what the order journal proves about one preview
// token's broker send.
type orderSendOutcome int

const (
	// orderSendNone: the journal holds no attempt, so no frame was sent;
	// the place path stages its attempt before the first frame.
	orderSendNone orderSendOutcome = iota
	// orderSendFailedUnsent: the attempt failed and provably sent nothing.
	orderSendFailedUnsent
	// orderSendUnclear: an attempt was staged without a known outcome.
	orderSendUnclear
	// orderSendReached: the send completed or the broker answered it.
	orderSendReached
)

// orderJournalSendOutcome classifies the send of tokenID from the journal
// events that carry it, with the order reference they name.
func orderJournalSendOutcome(events []orderJournalEvent, tokenID string) (orderSendOutcome, string) {
	if strings.TrimSpace(tokenID) == "" {
		return orderSendNone, ""
	}
	attempted, orderRef := false, ""
	for _, ev := range events {
		if ev.PreviewTokenID != tokenID {
			continue
		}
		switch ev.Type {
		case orderJournalEventSendCompleted, orderJournalEventBrokerAcknowledged, orderJournalEventStatusUpdated:
			return orderSendReached, ev.OrderRef
		case orderJournalEventSendAttempted:
			attempted = true
			if orderRef == "" {
				orderRef = ev.OrderRef
			}
		case orderJournalEventSendError:
			if ev.SendDisposition == "" || ev.SendDisposition == "definitely_unsent" {
				return orderSendFailedUnsent, ev.OrderRef
			}
			attempted = true
			if orderRef == "" {
				orderRef = ev.OrderRef
			}
		}
	}
	if attempted {
		return orderSendUnclear, orderRef
	}
	return orderSendNone, ""
}

// Veto marks the pending automatic submission for a key vetoed. Only a human
// origin may veto; the hold lasts until the proposal's revision changes.
func (e *proposalEngine) Veto(ctx context.Context, p rpc.TradeProposalVetoParams) (rpc.TradeProposalVetoResult, error) {
	now := e.clock()
	key, revision := strings.TrimSpace(p.Key), strings.TrimSpace(p.Revision)
	if !originIsHuman(p.Origin) {
		return rpc.TradeProposalVetoResult{}, errBadRequest("proposal veto is human-only: agent, missing and unknown origins are refused; run `canary proposals veto` from an interactive terminal or use the paired app")
	}
	if key == "" {
		return rpc.TradeProposalVetoResult{}, errBadRequest("proposal key is required")
	}
	noticeID := strings.TrimSpace(p.NoticeID)
	conditional := p.NoticeID != "" || !p.VetoUntil.IsZero()
	if conditional && (noticeID == "" || p.VetoUntil.IsZero()) {
		return rpc.TradeProposalVetoResult{}, errBadRequest("notice_id and veto_until must be supplied together")
	}
	if !e.automatic.attached() {
		return rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: revision, Message: "automatic submission records are unavailable", AsOf: now}, nil
	}
	scope := e.currentScope()
	if !brokerScopeConcrete(scope) {
		return rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: revision, Message: "proposal veto requires a concrete account and paper/live mode", AsOf: now}, nil
	}
	snap := e.Snapshot(false)
	var served *rpc.TradeProposal
	for i := range snap.Proposals {
		if snap.Proposals[i].Key == key {
			served = &snap.Proposals[i]
			break
		}
	}
	policy, policyOK := e.automaticPolicy()
	var result rpc.TradeProposalVetoResult
	err := e.automatic.update(ctx, func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		now = e.clock()
		// Find the record: the exact revision when given, otherwise the
		// live one for the key (pending, deferred or submitting first, then
		// the served revision).
		var rec *automaticSubmissionRecord
		if revision != "" {
			rec = records[automaticRecordKey(key, revision)]
		} else {
			for _, candidate := range records {
				if candidate.Key != key {
					continue
				}
				if candidate.waiting() || candidate.State == rpc.TradeProposalAutomaticSubmitting {
					rec = candidate
					break
				}
			}
			if rec == nil && served != nil {
				rec = records[automaticRecordKey(key, served.Revision)]
			}
		}
		if conditional {
			// A key/revision may have received a new veto window while the
			// notification's request was in flight. Compare the stored window
			// and the daemon's current clock under the same lock as the veto.
			if rec == nil || automaticRecordWindowID(*rec) != noticeID ||
				p.VetoUntil.After(rec.SubmitAt) ||
				(rec.State != rpc.TradeProposalAutomaticVetoed && !now.Before(p.VetoUntil)) {
				result = rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: revision,
					Message: "this notification no longer identifies a current veto window; review the pending orders before vetoing", AsOf: now}
				return nil
			}
			// An exact retry of an already-persisted veto is safe after its
			// deadline: the state case below acknowledges it without a write.
		}
		if rec == nil {
			if served == nil || (revision != "" && served.Revision != revision) {
				result = rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: revision, Message: "no automatic submission is pending for this proposal key at this revision", AsOf: now}
				return nil
			}
			bucket := e.automaticBucket(*served)
			if !policyOK || !policy.preAuthorised(bucket) {
				result = rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: served.Revision, Message: "this proposal's bucket is not pre-authorised; nothing submits itself, so there is nothing to veto", AsOf: now}
				return nil
			}
			// No record yet (the row may still be blocked): hold the key at
			// this revision so it never gets a window later.
			rec = &automaticSubmissionRecord{
				Version: automaticDocumentVersion, Key: key, Revision: served.Revision, Bucket: bucket, EngineBucket: served.Bucket,
				Symbol: served.Symbol, SecType: served.SecType, Action: served.Action, Quantity: served.Quantity,
				Broker: snap.Broker, AccountID: snap.AccountID, AccountMode: snap.AccountMode, State: rpc.TradeProposalAutomaticPending,
				VetoWindow: policy.Authority.vetoWindow().String(), CreatedAt: now, SubmitAt: now,
			}
			if served.Mandate != nil {
				rec.Episode = served.Mandate.Episode
			}
			records[automaticRecordKey(rec.Key, rec.Revision)] = rec
		}
		switch rec.State {
		case rpc.TradeProposalAutomaticVetoed:
			result = rpc.TradeProposalVetoResult{Accepted: true, Key: key, Revision: rec.Revision, State: rec.State, Message: "already vetoed; the hold lasts until the proposal revision changes", Automatic: rec.view(true, now), AsOf: now}
			return nil
		case rpc.TradeProposalAutomaticSubmitting:
			result = rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: rec.Revision, State: rec.State, Message: "the order is already being placed; cancel it through the orders surface once it is journaled", Automatic: rec.view(true, now), AsOf: now}
			return nil
		case rpc.TradeProposalAutomaticPending, rpc.TradeProposalAutomaticDeferred:
		default:
			result = rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: rec.Revision, State: rec.State, Message: "this automatic submission is already " + rec.State + " and cannot be vetoed", Automatic: rec.view(true, now), AsOf: now}
			return nil
		}
		rec.State = rpc.TradeProposalAutomaticVetoed
		rec.VetoedAt = now
		rec.ResolvedAt = now
		rec.Origin = p.Origin
		rec.Reason = nonEmptyString(strings.TrimSpace(p.Reason), "vetoed by the owner")
		result = rpc.TradeProposalVetoResult{Accepted: true, Key: key, Revision: rec.Revision, State: rec.State, Message: "automatic submission vetoed; the hold lasts until the proposal revision changes", Automatic: rec.view(true, now), AsOf: now}
		return []automaticSubmissionEvent{{At: now, Type: automaticEventVetoed, Key: rec.Key, Revision: rec.Revision, Bucket: rec.Bucket, State: rec.State, AccountID: rec.AccountID, AccountMode: rec.AccountMode, Origin: p.Origin, Reason: rec.Reason}}
	})
	if err != nil {
		return rpc.TradeProposalVetoResult{Accepted: false, Key: key, Revision: revision, Message: "veto was not persisted: " + err.Error(), AsOf: now}, nil
	}
	return result, nil
}

// decorateAutomatic attaches the pre-authorisation fact and any automatic
// record to each served proposal. Records are keyed by key and revision, so
// a row shows only the record for the revision it carries.
func (e *proposalEngine) decorateAutomatic(snap *rpc.TradeProposalSnapshot) {
	if e == nil || snap == nil {
		return
	}
	policy, policyOK := e.automaticPolicy()
	now := e.clock()
	for i := range snap.Proposals {
		prop := &snap.Proposals[i]
		bucket := e.automaticBucket(*prop)
		pre := policyOK && policy.preAuthorised(bucket)
		if rec, ok := e.automatic.served(*prop); ok {
			prop.Automatic = rec.view(pre, now)
			continue
		}
		if bucket == "" && !pre {
			continue
		}
		prop.Automatic = &rpc.TradeProposalAutomatic{PreAuthorised: pre, Bucket: bucket}
		if pre {
			prop.Automatic.VetoWindow = policy.Authority.vetoWindow().String()
		}
	}
}

// automaticPendingCount reports pending records in the given scope for the
// status surface.
func (e *proposalEngine) automaticPendingCount(scope stateio.BrokerScope) int {
	return e.automaticCount(scope, automaticSubmissionRecord.pending)
}

// automaticDeferredCount reports freeze-deferred records in the given scope
// for the status surface.
func (e *proposalEngine) automaticDeferredCount(scope stateio.BrokerScope) int {
	return e.automaticCount(scope, automaticSubmissionRecord.deferred)
}

func (e *proposalEngine) automaticCount(scope stateio.BrokerScope, match func(automaticSubmissionRecord) bool) int {
	if e == nil || !e.automatic.attached() {
		return 0
	}
	n := 0
	for _, rec := range e.automatic.list() {
		if match(rec) && sameBrokerScope(stateio.RecordScope(rec.Broker, rec.AccountID, rec.AccountMode), scope) {
			n++
		}
	}
	return n
}

func (s *Server) handleTradeProposalsVeto(ctx context.Context, req *rpc.Request) (*rpc.TradeProposalVetoResult, error) {
	var p rpc.TradeProposalVetoParams
	if err := decodeFor(api.TradeProposalsVeto, req.Params, &p); err != nil {
		return nil, err
	}
	if req.Method == rpc.MethodTradeProposalsVetoWindow && (strings.TrimSpace(p.NoticeID) == "" || p.VetoUntil.IsZero()) {
		return nil, errBadRequest("notification veto requires notice_id and veto_until")
	}
	if s.engines.tradeProposals == nil {
		return &rpc.TradeProposalVetoResult{Accepted: false, Key: p.Key, Revision: p.Revision, Message: "proposal engine is unavailable", AsOf: s.orderNow()}, nil
	}
	res, err := s.engines.tradeProposals.Veto(ctx, p)
	if err != nil {
		return nil, err
	}
	return &res, nil
}
