// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package state

import (
	"errors"
	"fmt"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

// Alert-delivery constants version the app-local ledger and classify durable
// attempt transitions, aggregate health, occurrence endings, and completion
// dispositions. They do not grant transport eligibility.
const (
	AlertDeliveryVersion = "alert-delivery-v4"

	AlertDeliveryAttemptReserved       = "reserved"
	AlertDeliveryAttemptConfirmed      = "confirmed_pending_outcome"
	AlertDeliveryAttemptAccepted       = "push_service_accepted"
	AlertDeliveryAttemptRetry          = "retryable_failure"
	AlertDeliveryAttemptRejected       = "rejected"
	AlertDeliveryAttemptInterrupted    = "interrupted_uncertain"
	AlertDeliveryAttemptRetired        = "target_retired"
	AlertDeliveryAttemptInactive       = "occurrence_inactive"
	AlertDeliveryAttemptExhausted      = "retry_exhausted"
	AlertDeliveryAttemptModeSuppressed = "mode_suppressed"

	AlertDeliveryHealthHealthy     = "healthy"
	AlertDeliveryHealthDegraded    = "degraded"
	AlertDeliveryHealthUnavailable = "unavailable"
	AlertDeliveryHealthOverflow    = "overflow"

	AlertDeliveryHealthClassRetry          = "retry_pending"
	AlertDeliveryHealthClassRejected       = "transport_rejected"
	AlertDeliveryHealthClassObservation    = "producer_observation_rejected"
	AlertDeliveryHealthClassInterrupted    = "interrupted_uncertain"
	AlertDeliveryHealthClassStateWrite     = "state_write_failure"
	AlertDeliveryHealthClassOverflow       = "capacity_overflow"
	AlertDeliveryHealthClassNoSubscription = "no_active_subscription"
	AlertDeliveryHealthClassSigningKeys    = "signing_keys_unavailable"
	AlertDeliveryHealthClassSender         = "sender_unavailable"

	// alertDeliveryIdlePersistInterval bounds atomic state.json rewrites when
	// 1-minute alert candidate polls carry no material state change.
	alertDeliveryIdlePersistInterval = 10 * time.Minute
	AlertDeliveryHealthClassFuse     = "push_fuse_tripped"

	AlertDeliveryEndRecovered  = "recovered"
	AlertDeliveryEndOmitted    = "authoritative_omission"
	AlertDeliveryEndSuperseded = "qualified_escalation"
	// AlertDeliveryEndUnobservedRecovery ends an occurrence whose recovery the
	// producer emitted between two app samples; the producer's next occurrence
	// key for the same episode is the proof that it ended.
	AlertDeliveryEndUnobservedRecovery = "unobserved_recovery"
	// AlertDeliveryEndAuthorityScopeChanged labels an immutable public boundary
	// projection when the daemon moves to another opaque account/mode authority.
	// The private producer occurrence stays active and resumable: a context
	// switch is neither evidence of recovery nor a trustworthy clear.
	AlertDeliveryEndAuthorityScopeChanged = "authority_scope_changed"

	AlertDeliveryCompletionAccepted  AlertDeliveryCompletion = "accepted"
	AlertDeliveryCompletionRetryable AlertDeliveryCompletion = "retryable_failure"
	AlertDeliveryCompletionRejected  AlertDeliveryCompletion = "rejected"

	AlertDeliveryCompletionApplied         AlertDeliveryCompletionDisposition = "applied"
	AlertDeliveryCompletionAlreadyComplete AlertDeliveryCompletionDisposition = "already_complete"
	AlertDeliveryCompletionInactive        AlertDeliveryCompletionDisposition = "occurrence_inactive"
	AlertDeliveryCompletionRetired         AlertDeliveryCompletionDisposition = "target_retired"

	// AlertDispositionEligible and the related occurrence dispositions are
	// sampled when a producer occurrence is first persisted. An eligible
	// occurrence may only move to terminal suppression at the final mode gate;
	// no later mode upgrade can arm it again.
	AlertDispositionEligible        = "eligible"
	AlertDispositionModeSuppressed  = "mode_suppressed"
	AlertDispositionObserveOnly     = "observe_inbox_only"
	AlertDispositionCutoverExisting = "cutover_existing"
)

const (
	defaultAlertDeliveryMaxItems = 4096
	alertDeliveryRetention       = 90 * 24 * time.Hour
)

// Alert-delivery errors expose bounded, redacted failure classes while
// occurrence, target, attempt, and persisted artifact identities stay private.
var (
	ErrAlertDeliveryOverflow          = errors.New("alert delivery evidence overflow")
	ErrAlertDeliveryOldSnapshot       = errors.New("alert delivery snapshot is older than source authority")
	ErrAlertDeliveryUnknownOccurrence = errors.New("alert delivery occurrence not found")
	ErrAlertDeliveryInvalidTransition = errors.New("invalid alert delivery lifecycle transition")
	ErrAlertDeliveryAttentionRead     = errors.New("alert delivery attention read cursor is invalid")
	ErrAlertDeliveryUnavailable       = errors.New("alert delivery state is unavailable")
)

// alertDeliveryData is an optional, independently versioned section of the
// existing app state file. It is the sole current inbox, attention, delivery
// health, and Web Push authority.
type alertDeliveryData struct {
	SourceBaselines          map[string]map[rpc.AlertSource]alertDeliveryBaseline `json:"source_baselines"`
	Version                  string                                               `json:"version"`
	Generation               uint64                                               `json:"generation"`
	Snapshot                 rpc.AlertCandidateSnapshot                           `json:"snapshot"`
	SourceWatermarks         map[rpc.AlertSource]time.Time                        `json:"source_watermarks"`
	SourceWatermarksByScope  map[string]map[rpc.AlertSource]time.Time             `json:"source_watermarks_by_scope"`
	Episodes                 []alertDeliveryEpisode                               `json:"episodes,omitempty"`
	Occurrences              []alertDeliveryOccurrence                            `json:"occurrences,omitempty"`
	PreviousContexts         []alertDeliveryPreviousContext                       `json:"previous_contexts,omitempty"`
	PreviousContextHighWater uint64                                               `json:"previous_context_high_water_seq"`
	Attempts                 []alertDeliveryAttempt                               `json:"attempts,omitempty"`
	Receipts                 []alertDeliveryReceipt                               `json:"receipts,omitempty"`
	RetiredTargets           map[string]time.Time                                 `json:"retired_targets"`
	Baselines                map[string]alertDeliveryBaseline                     `json:"baselines"`
	Health                   AlertDeliveryHealth                                  `json:"delivery_health"`
	// ObservationRejectedAt stamps the first producer snapshot refused since the
	// last accepted one. Transport health cannot express this: nothing is ever
	// attempted while intake is refused, so an empty attempt ledger would
	// otherwise read as healthy for as long as the refusal lasts.
	ObservationRejectedAt   time.Time `json:"observation_rejected_at,omitzero"`
	AttentionHighWaterSeq   uint64    `json:"attention_high_water_seq"`
	AttentionReadThroughSeq uint64    `json:"attention_read_through_seq"`
}

// alertDeliveryBaseline records the first complete/current producer snapshot
// observed for one opaque account/mode scope. Until it exists, every active
// occurrence is visible but permanently classified as cutover_existing.
type alertDeliveryBaseline struct {
	EstablishedAt time.Time `json:"established_at"`
	SnapshotAsOf  time.Time `json:"snapshot_as_of"`
}

type alertDeliveryEpisode struct {
	AuthorityScope       string                `json:"authority_scope"`
	EpisodeKey           string                `json:"episode_key"`
	Source               rpc.AlertSource       `json:"source"`
	Kind                 rpc.AlertKind         `json:"kind"`
	CurrentOccurrenceKey string                `json:"current_occurrence_key"`
	State                rpc.AlertEpisodeState `json:"state"`
	FirstSeenAt          time.Time             `json:"first_seen_at"`
	LastSeenAt           time.Time             `json:"last_seen_at"`
}

type alertDeliveryOccurrence struct {
	AuthorityScope      string                    `json:"authority_scope"`
	OccurrenceKey       string                    `json:"occurrence_key"`
	EpisodeKey          string                    `json:"episode_key"`
	EvidenceFingerprint string                    `json:"evidence_fingerprint"`
	DisplayID           string                    `json:"display_id"`
	Source              rpc.AlertSource           `json:"source"`
	Kind                rpc.AlertKind             `json:"kind"`
	PresentationCode    rpc.AlertPresentationCode `json:"presentation_code"`
	State               rpc.AlertEpisodeState     `json:"state"`
	Severity            rpc.AlertSeverity         `json:"severity"`
	EvidenceHealth      rpc.AlertEvidenceHealth   `json:"evidence_health"`
	Destination         rpc.AlertDestination      `json:"destination"`
	EvidenceAsOf        time.Time                 `json:"evidence_as_of"`
	StateChangedAt      time.Time                 `json:"state_changed_at"`
	ObservedAt          time.Time                 `json:"observed_at"`
	FirstSeenAt         time.Time                 `json:"first_seen_at"`
	LastSeenAt          time.Time                 `json:"last_seen_at"`
	EndedAt             time.Time                 `json:"ended_at,omitzero"`
	EndReason           string                    `json:"end_reason,omitempty"`
	AttentionSeq        uint64                    `json:"attention_seq"`
	Disposition         string                    `json:"disposition"`
}

// alertDeliveryPreviousContext is an immutable, allowlisted audit projection
// created when the app moves away from an account/mode authority. It records
// that an alert was still active at the context boundary without changing the
// producer-owned occurrence lifecycle or minting v2 attention.
type alertDeliveryPreviousContext struct {
	AuthorityScope    string                    `json:"authority_scope"`
	ArchiveSeq        uint64                    `json:"archive_seq"`
	DisplayID         string                    `json:"display_id"`
	PriorDisplayID    string                    `json:"prior_display_id"`
	Source            rpc.AlertSource           `json:"source"`
	Kind              rpc.AlertKind             `json:"kind"`
	PresentationCode  rpc.AlertPresentationCode `json:"presentation_code"`
	State             rpc.AlertEpisodeState     `json:"state"`
	Severity          rpc.AlertSeverity         `json:"severity"`
	EvidenceHealth    rpc.AlertEvidenceHealth   `json:"evidence_health"`
	Destination       rpc.AlertDestination      `json:"destination"`
	EvidenceAsOf      time.Time                 `json:"evidence_as_of"`
	StateChangedAt    time.Time                 `json:"state_changed_at"`
	FirstSeenAt       time.Time                 `json:"first_seen_at"`
	LastSeenAt        time.Time                 `json:"last_seen_at"`
	EndedAt           time.Time                 `json:"ended_at"`
	EndReason         string                    `json:"end_reason"`
	OriginalAttention uint64                    `json:"original_attention_v2_seq"`
	Disposition       string                    `json:"disposition"`
}

type alertDeliveryAttempt struct {
	AuthorityScope string                             `json:"authority_scope"`
	ID             string                             `json:"id"`
	OccurrenceKey  string                             `json:"occurrence_key"`
	TargetRef      string                             `json:"target_ref"`
	ReceiptKey     string                             `json:"receipt_key"`
	AttemptNumber  int                                `json:"attempt_number"`
	ReservedAt     time.Time                          `json:"reserved_at"`
	CompletedAt    time.Time                          `json:"completed_at,omitzero"`
	Class          string                             `json:"class"`
	Disposition    AlertDeliveryCompletionDisposition `json:"disposition,omitempty"`
	RetryAt        time.Time                          `json:"retry_at,omitzero"`
	RetiredAt      time.Time                          `json:"retired_at,omitzero"`
}

type alertDeliveryReceipt struct {
	AuthorityScope string    `json:"authority_scope"`
	OccurrenceKey  string    `json:"occurrence_key"`
	TargetRef      string    `json:"target_ref"`
	ReceiptKey     string    `json:"receipt_key"`
	AcceptedAt     time.Time `json:"accepted_at"`
	RetiredAt      time.Time `json:"retired_at,omitzero"`
}

// AlertDeliveryOccurrenceView is safe for HTTP/SSE projection. Producer keys,
// evidence fingerprints, target identities, attempt IDs, and receipt keys are
// deliberately absent.
type AlertDeliveryOccurrenceView struct {
	DisplayID        string                    `json:"display_id"`
	Source           rpc.AlertSource           `json:"source"`
	Kind             rpc.AlertKind             `json:"kind"`
	PresentationCode rpc.AlertPresentationCode `json:"presentation_code"`
	State            rpc.AlertEpisodeState     `json:"state"`
	Severity         rpc.AlertSeverity         `json:"severity"`
	EvidenceHealth   rpc.AlertEvidenceHealth   `json:"evidence_health"`
	Destination      rpc.AlertDestination      `json:"destination"`
	EvidenceAsOf     time.Time                 `json:"evidence_as_of"`
	StateChangedAt   time.Time                 `json:"state_changed_at"`
	FirstSeenAt      time.Time                 `json:"first_seen_at"`
	LastSeenAt       time.Time                 `json:"last_seen_at"`
	EndedAt          time.Time                 `json:"ended_at,omitzero"`
	EndReason        string                    `json:"end_reason,omitempty"`
	AttentionSeq     uint64                    `json:"attention_seq"`
	Disposition      string                    `json:"disposition"`
}

// AlertDeliveryAttentionRef identifies one redacted unread occurrence without
// exposing its private producer key or evidence fingerprint.
type AlertDeliveryAttentionRef struct {
	DisplayID string          `json:"display_id"`
	Source    rpc.AlertSource `json:"source"`
	Kind      rpc.AlertKind   `json:"kind"`
}

// AlertDeliveryAttention is the source-neutral ledger's durable unread cursor.
// UnreadCount counts references above ReadThroughSeq through HighWaterSeq.
type AlertDeliveryAttention struct {
	UnreadCount    int                         `json:"unread_count"`
	HighWaterSeq   uint64                      `json:"high_water_seq"`
	ReadThroughSeq uint64                      `json:"read_through_seq"`
	UnreadRefs     []AlertDeliveryAttentionRef `json:"unread_refs"`
}

// AlertDeliveryAttemptTotals is a redacted projection of durable attempt
// dispositions; RetryPending is derived from current retained evidence.
type AlertDeliveryAttemptTotals struct {
	Attempts       int `json:"attempts"`
	Confirmed      int `json:"confirmed_pending_outcome"`
	Accepted       int `json:"push_service_accepted"`
	RetryPending   int `json:"retry_pending"`
	Rejected       int `json:"rejected"`
	Interrupted    int `json:"interrupted_uncertain"`
	TargetRetired  int `json:"target_retired"`
	Inactive       int `json:"occurrence_inactive"`
	RetryExhausted int `json:"retry_exhausted"`
	ModeSuppressed int `json:"mode_suppressed"`
}

// AlertDeliveryHealth summarizes app-local delivery readiness and outcomes.
// LastAcceptedAt records push-service acceptance, not device display or read.
type AlertDeliveryHealth struct {
	State          string    `json:"state"`
	Class          string    `json:"class,omitempty"`
	UpdatedAt      time.Time `json:"updated_at"`
	LastAcceptedAt time.Time `json:"last_push_service_acceptance_at,omitzero"`
}

// AlertDeliveryView is the redacted app projection of the source-neutral
// delivery ledger. Private authority scope, producer keys, target identities,
// attempts, and receipts are excluded from JSON.
type AlertDeliveryView struct {
	Initialized      bool                          `json:"initialized"`
	Version          string                        `json:"version,omitempty"`
	Generation       uint64                        `json:"generation"`
	AsOf             time.Time                     `json:"as_of,omitzero"`
	CurrentState     rpc.AlertSnapshotState        `json:"current_state,omitempty"`
	Coverage         rpc.AlertCoverage             `json:"coverage,omitzero"`
	Sources          []rpc.AlertSourceCoverage     `json:"sources,omitzero"`
	SourceWatermarks map[rpc.AlertSource]time.Time `json:"-"`
	Occurrences      []AlertDeliveryOccurrenceView `json:"occurrences"`
	Attention        AlertDeliveryAttention        `json:"attention"`
	AttemptTotals    AlertDeliveryAttemptTotals    `json:"-"`
	DeliveryHealth   AlertDeliveryHealth           `json:"delivery_health"`
	// AuthorityScope is private app coordination state. HTTP/SSE DTOs map the
	// view explicitly and JSON must never expose this opaque broker context.
	AuthorityScope string `json:"-"`
}

// AlertDeliveryReservation is the durable-before-send handoff for one
// occurrence-target attempt. Candidate is populated only after confirmation
// rechecks current eligibility under the store lock.
type AlertDeliveryReservation struct {
	AttemptID     string    `json:"-"`
	DisplayID     string    `json:"display_id"`
	AttemptNumber int       `json:"attempt_number"`
	ReservedAt    time.Time `json:"reserved_at"`
	RetryAt       time.Time `json:"retry_at,omitzero"`
	// Candidate is populated only by a successful ConfirmAlertTransport.
	// It is the exact current candidate checked under the same store lock as
	// the persisted confirmed-pending-outcome transition. Dispatchers must
	// build transport copy from this value, never from a prior due-work scan.
	Candidate rpc.AlertCandidate `json:"-"`
}

// AlertDeliveryCompletion classifies the transport result supplied when a
// confirmed reservation is completed.
type AlertDeliveryCompletion string

// AlertDeliveryCompletionDisposition reports whether completion was applied,
// already known, inactive, or reconciled after target retirement.
type AlertDeliveryCompletionDisposition string

// AlertDeliveryCompletionOutcome reports the durable disposition and retry
// state produced by completing one reservation.
type AlertDeliveryCompletionOutcome struct {
	Disposition AlertDeliveryCompletionDisposition `json:"disposition"`
	Class       string                             `json:"class"`
	RetryAt     time.Time                          `json:"retry_at,omitzero"`
}

// AlertDeliveryDueWork is an app-internal dispatch record. The private
// producer occurrence and validated candidate are available to Go callers but
// are excluded from JSON; DisplayID is the only public identity.
type AlertDeliveryDueWork struct {
	OccurrenceKey string             `json:"-"`
	Candidate     rpc.AlertCandidate `json:"-"`
	DisplayID     string             `json:"display_id"`
}

func (s *Store) initAlertDeliveryRuntime() {
	if s.alertDeliveryMaxItems <= 0 {
		s.alertDeliveryMaxItems = defaultAlertDeliveryMaxItems
	}
	if s.alertDeliveryInFlight == nil {
		s.alertDeliveryInFlight = make(map[string]bool)
	}
}

func newAlertDeliveryData() *alertDeliveryData {
	return &alertDeliveryData{
		Version:                 AlertDeliveryVersion,
		SourceWatermarks:        make(map[rpc.AlertSource]time.Time),
		SourceWatermarksByScope: make(map[string]map[rpc.AlertSource]time.Time),
		RetiredTargets:          make(map[string]time.Time),
		Baselines:               make(map[string]alertDeliveryBaseline),
	}
}

func bumpAlertDeliveryGeneration(data *alertDeliveryData) error {
	if data.Generation == ^uint64(0) {
		return ErrAttentionSequenceExhausted
	}
	data.Generation++
	return nil
}

func (s *Store) bumpAlertDeliveryGenerationLocked(data *alertDeliveryData) error {
	if err := bumpAlertDeliveryGeneration(data); err != nil {
		return err
	}
	// A volatile state-write failure is itself a public health generation.
	// Skip over it when persistence recovers so SSE consumers see both edges.
	if s.alertDeliveryVolatile != nil {
		return bumpAlertDeliveryGeneration(data)
	}
	return nil
}

// noteAlertObservationRejectedLocked stamps the first producer snapshot refused
// since the last accepted one. Repeat refusals in the same episode carry no new
// information, so they are not persisted and cannot amplify writes.
func (s *Store) noteAlertObservationRejectedLocked(prior *alertDeliveryData, at time.Time) {
	if prior == nil || !prior.ObservationRejectedAt.IsZero() {
		return
	}
	next := cloneAlertDeliveryData(prior)
	next.ObservationRejectedAt = at.UTC()
	s.recomputeAlertDeliveryHealthLocked(next, at)
	if err := s.bumpAlertDeliveryGenerationLocked(next); err != nil {
		return
	}
	s.data.AlertDelivery = next
	if err := s.save(); err != nil {
		s.data.AlertDelivery = prior
		s.noteAlertDeliverySaveFailureLocked(at)
		return
	}
	s.clearAlertDeliveryVolatileLocked()
}

func (s *Store) noteAlertDeliverySaveFailureLocked(at time.Time) {
	// Preserve one stable public outage generation until a successful write
	// proves recovery. Re-stamping the same persisted generation with a new
	// timestamp would create equal-generation equivocation for SSE/reconnect
	// consumers and can hide the later recovery edge.
	if s.alertDeliveryVolatile != nil {
		return
	}
	lastAccepted := time.Time{}
	if s.data.AlertDelivery != nil {
		lastAccepted = s.data.AlertDelivery.Health.LastAcceptedAt
	}
	health := AlertDeliveryHealth{State: AlertDeliveryHealthUnavailable, Class: AlertDeliveryHealthClassStateWrite, UpdatedAt: at.UTC(), LastAcceptedAt: lastAccepted}
	s.alertDeliveryVolatile = &health
	if s.data.AlertDelivery == nil {
		s.alertDeliveryVolatileGeneration = 1
	} else if s.data.AlertDelivery.Generation < ^uint64(0) {
		s.alertDeliveryVolatileGeneration = s.data.AlertDelivery.Generation + 1
	}
}

func (s *Store) clearAlertDeliveryVolatileLocked() {
	if s.alertDeliveryQuarantinedLocked() {
		return
	}
	s.alertDeliveryVolatile = nil
	s.alertDeliveryVolatileGeneration = 0
}

func (s *Store) setAlertDeliveryOverflowLocked(prior *alertDeliveryData, at time.Time) error {
	rollback := s.data.AlertDelivery
	next := cloneAlertDeliveryData(prior)
	if next == nil {
		next = newAlertDeliveryData()
	}
	if next.SourceWatermarksByScope == nil {
		next.SourceWatermarksByScope = make(map[string]map[rpc.AlertSource]time.Time)
	}
	if next.Snapshot.AuthorityScope != "" {
		next.SourceWatermarksByScope[next.Snapshot.AuthorityScope] = cloneAlertSourceWatermarks(next.SourceWatermarks)
	}
	next.Version = AlertDeliveryVersion
	next.Health = AlertDeliveryHealth{State: AlertDeliveryHealthOverflow, Class: AlertDeliveryHealthClassOverflow, UpdatedAt: at.UTC(), LastAcceptedAt: next.Health.LastAcceptedAt}
	if err := s.bumpAlertDeliveryGenerationLocked(next); err != nil {
		return ErrAlertDeliveryOverflow
	}
	s.data.AlertDelivery = next
	if err := s.save(); err != nil {
		s.data.AlertDelivery = rollback
		s.noteAlertDeliverySaveFailureLocked(at)
		return fmt.Errorf("%w: persist overflow health: %v", ErrAlertDeliveryOverflow, err)
	}
	s.clearAlertDeliveryVolatileLocked()
	return ErrAlertDeliveryOverflow
}

// ObserveAlertSnapshot validates and commits one complete producer contract.
// All lifecycle, authority-watermark, attention, and snapshot-view changes are
// written by the same atomic state-file replacement. Valid observations are
// persisted even when they only advance generation/coverage.
