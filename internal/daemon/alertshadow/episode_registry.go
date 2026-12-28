// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Alert production.
// daemon.db is the only authority for source evaluations, Regime
// publications, alert episodes, occurrence identity and lifecycle; the app
// owns the inbox and delivery (internal/app/alerts). Account and broker mode
// are bound into an opaque scope; raw account, order, symbol, target and
// subscription identities never appear in public output. An alert grants no
// trading authority, and the daemon never sends a push. A recorded daemon
// alert means registry publication only (phone delivery may come to belong
// to another app such as Desk).
//
// A producer source is covered only when it can express both an active fact
// and a trustworthy negative. A failed required Stress source makes the
// result unknown, never a clear; Stress's wire source stays canary because
// the value keys retained records. Regime opens only from producer-qualified
// stress states. Rulebook coverage is per rule: a degraded input un-covers
// only the rules resting on it, disclosed as uncovered_rules. Manual TWS
// orders and unmatched API orders are reported as outside authority, never
// adopted. Startup, expected not_due and disabled services are not Data
// Health outages.

const (
	alertEpisodeRegistryDocumentVersion = 4
	EpisodeRegistryStateKind            = "alert_episode_registry"

	// This is a storage bound, not an alert, escalation, or delivery policy.
	// Active episodes are never counted against it and are never evicted.
	alertEpisodeRegistryInactiveLimit = 256
	alertEpisodeRegistryCASAttempts   = 8

	DispositionDuplicate               = "duplicate"
	alertShadowDispositionStale        = "stale"
	alertShadowDispositionEquivocation = "equivocation"

	// EpisodeIdlePersistInterval bounds SQLite writes while evaluations only
	// repeat what the registry already holds. Material changes
	// (alertEpisodeDocumentsMateriallyEqual) persist immediately; the clocks,
	// cursors and counters of a repeat, and the evidence of an alert that
	// stands as it stood, stay in memory and flush on this slower cadence. An
	// orderly stop flushes them (SaveUnsaved), so only a crash may lose up to
	// one interval of them.
	EpisodeIdlePersistInterval = 5 * time.Minute
)

// EpisodeObservation is an already-classified, redacted producer fact.
// The registry does not decide whether a condition is active, its severity,
// presentation, or whether an escalation qualifies. A non-empty
// EscalationFingerprint is the producer's stable identity for a qualifying
// escalation; replaying the same identity does not mint another occurrence.
type EpisodeObservation struct {
	EpisodeKey             string
	Source                 rpc.AlertSource
	Kind                   rpc.AlertKind
	PresentationCode       rpc.AlertPresentationCode
	Active                 bool
	EscalationFingerprint  string
	Severity               rpc.AlertSeverity
	EvidenceFingerprint    string
	EvidenceHealth         rpc.AlertEvidenceHealth
	Destination            rpc.AlertDestination
	EvidenceAsOf           time.Time
	ObservedAt             time.Time
	PolicyFingerprint      string
	ProducerDecisionReason string
}

// EpisodeEvaluation is one source-coverage boundary. Absence from
// Observations is explicitly an omission, never negative evidence. An active
// episode recovers only from an Active=false observation inside complete,
// current coverage with current evidence for that covered source.
type EpisodeEvaluation struct {
	AuthorityScope       string
	AsOf                 time.Time
	Coverage             rpc.AlertCoverage
	Observations         []EpisodeObservation
	OpportunitySources   []rpc.AlertSource
	SourceStates         []alertEpisodeRegistrySourceState
	CursorKind           string
	Cursor               alertShadowInputCursor
	PendingApplyFailures uint64
}

// EpisodeRegistry owns producer lifecycle identity and its durable audit.
// It has no sender, target, page policy, cooldown, or threshold.
type EpisodeRegistry struct {
	mu              sync.Mutex
	core            *corestore.Store
	revision        int64
	document        alertEpisodeRegistryDocument
	persistedDoc    alertEpisodeRegistryDocument
	lastPersistedAt time.Time
	// unsaved says the document holds something the store does not.
	unsaved       bool
	inactiveLimit int
}

type alertEpisodeRegistryDocument struct {
	Version                int                                 `json:"version"`
	UpdatedAt              time.Time                           `json:"updated_at"`
	NextOccurrenceSequence uint64                              `json:"next_occurrence_sequence"`
	Scopes                 []alertEpisodeRegistryScopeDocument `json:"scopes"`
	LegacyUnscoped         *alertEpisodeLegacyUnscoped         `json:"legacy_unscoped,omitempty"`
}

type alertEpisodeLegacyUnscoped struct {
	MigratedAt  time.Time       `json:"migrated_at"`
	Fingerprint string          `json:"fingerprint"`
	Document    json.RawMessage `json:"document"`
}

type alertEpisodeRegistryScopeDocument struct {
	AuthorityScope string                            `json:"authority_scope"`
	AsOf           time.Time                         `json:"as_of"`
	Coverage       rpc.AlertCoverage                 `json:"coverage"`
	SourceStates   []alertEpisodeRegistrySourceState `json:"source_states"`
	Cursors        alertShadowDurableCursors         `json:"input_cursors"`
	Metrics        alertShadowDurableMetrics         `json:"commissioning_metrics"`
	Episodes       []alertEpisodeRegistryRecord      `json:"episodes"`
}

type alertEpisodeRegistrySourceState struct {
	Source         rpc.AlertSource         `json:"source"`
	Status         string                  `json:"status"`
	Reason         string                  `json:"reason"`
	InputAsOf      time.Time               `json:"input_as_of"`
	ObservedAt     time.Time               `json:"observed_at"`
	EvidenceAsOf   time.Time               `json:"evidence_as_of"`
	EvidenceHealth rpc.AlertEvidenceHealth `json:"evidence_health"`
	Covered        bool                    `json:"covered"`
	FreshUntil     time.Time               `json:"fresh_until"`
	// DuplicateCandidates is an evaluation-local commissioning delta. It is
	// folded atomically into Metrics by Apply and never persisted as source
	// authority.
	DuplicateCandidates uint64 `json:"-"`
}

type alertShadowDurableCursors struct {
	Stress         alertShadowInputCursor `json:"stress"`
	Nudges         alertShadowInputCursor `json:"nudges"`
	Regime         alertShadowInputCursor `json:"regime,omitzero"`
	Rulebook       alertShadowInputCursor `json:"rulebook,omitzero"`
	Protection     alertShadowInputCursor `json:"protection,omitzero"`
	OrderIntegrity alertShadowInputCursor `json:"order_integrity,omitzero"`
	DataHealth     alertShadowInputCursor `json:"data_health,omitzero"`
}

type alertShadowDurableMetrics struct {
	AsOf                  time.Time                              `json:"as_of,omitzero"`
	Evaluations           uint64                                 `json:"evaluations"`
	RegistryApplyFailures uint64                                 `json:"registry_apply_failures"`
	Equivocations         uint64                                 `json:"equivocations"`
	LastErrorCode         string                                 `json:"last_error_code,omitempty"`
	Sources               []alertShadowDurableSourceMeasurements `json:"sources"`
}

type alertShadowDurableSourceMeasurements struct {
	Source       rpc.AlertSource          `json:"source"`
	Measurements alertShadowSourceMetrics `json:"measurements"`
}

type alertEpisodeRegistryRecord struct {
	AuthorityScope             string                    `json:"authority_scope"`
	EpisodeKey                 string                    `json:"episode_key"`
	OccurrenceKey              string                    `json:"occurrence_key"`
	Source                     rpc.AlertSource           `json:"source"`
	Kind                       rpc.AlertKind             `json:"kind"`
	PresentationCode           rpc.AlertPresentationCode `json:"presentation_code"`
	State                      rpc.AlertEpisodeState     `json:"state"`
	Severity                   rpc.AlertSeverity         `json:"severity"`
	EvidenceFingerprint        string                    `json:"evidence_fingerprint"`
	EvidenceHealth             rpc.AlertEvidenceHealth   `json:"evidence_health"`
	Destination                rpc.AlertDestination      `json:"destination"`
	EvidenceAsOf               time.Time                 `json:"evidence_as_of"`
	StateChangedAt             time.Time                 `json:"state_changed_at"`
	ObservedAt                 time.Time                 `json:"observed_at"`
	PolicyFingerprint          string                    `json:"policy_fingerprint"`
	ProducerDecisionReason     string                    `json:"producer_decision_reason"`
	RegistryDecisionReason     string                    `json:"registry_decision_reason"`
	LastSourceObservedAt       time.Time                 `json:"last_source_observed_at"`
	LastObservationFingerprint string                    `json:"last_observation_fingerprint"`
	LastEscalationFingerprint  string                    `json:"last_escalation_fingerprint,omitempty"`
	EmitRecovered              bool                      `json:"emit_recovered"`
}

type alertEpisodeDecision struct {
	EpisodeKey             string                    `json:"episode_key"`
	OccurrenceKey          string                    `json:"occurrence_key,omitempty"`
	Source                 rpc.AlertSource           `json:"source"`
	Kind                   rpc.AlertKind             `json:"kind"`
	PresentationCode       rpc.AlertPresentationCode `json:"presentation_code"`
	Action                 string                    `json:"action"`
	BeforeState            rpc.AlertEpisodeState     `json:"before_state,omitempty"`
	AfterState             rpc.AlertEpisodeState     `json:"after_state,omitempty"`
	Severity               rpc.AlertSeverity         `json:"severity"`
	EvidenceFingerprint    string                    `json:"evidence_fingerprint"`
	EvidenceHealth         rpc.AlertEvidenceHealth   `json:"evidence_health"`
	Destination            rpc.AlertDestination      `json:"destination"`
	EvidenceAsOf           time.Time                 `json:"evidence_as_of"`
	ObservedAt             time.Time                 `json:"observed_at"`
	PolicyFingerprint      string                    `json:"policy_fingerprint"`
	ProducerDecisionReason string                    `json:"producer_decision_reason"`
	RegistryDecisionReason string                    `json:"registry_decision_reason"`
}

const (
	alertDecisionOpened                      = "opened"
	alertDecisionReopened                    = "reopened"
	alertDecisionEscalated                   = "escalated"
	alertDecisionRefreshedActive             = "refreshed_active"
	alertDecisionRecovered                   = "recovered"
	alertDecisionConfirmedRecovered          = "confirmed_recovered"
	alertDecisionNegativeWithoutEpisode      = "negative_without_episode"
	alertDecisionHeldOmitted                 = "held_omitted"
	alertDecisionHeldPartial                 = "held_partial"
	alertDecisionHeldStale                   = "held_stale"
	alertDecisionHeldUnavailable             = "held_unavailable"
	alertDecisionHeldUntrustedEvidence       = "held_untrusted_evidence"
	alertDecisionReasonPositive              = "producer_positive"
	alertDecisionReasonAuthoritativeNegative = "authoritative_negative"
	alertDecisionReasonSourceOmitted         = "source_omitted"
	alertDecisionReasonLegacyRetired         = "legacy_presentation_retired"
)

// NewEpisodeRegistry loads the persisted episodes from core. It fails rather
// than start empty over unreadable state.
func NewEpisodeRegistry(ctx context.Context, core *corestore.Store) (*EpisodeRegistry, error) {
	return newAlertEpisodeRegistryWithInactiveLimit(ctx, core, alertEpisodeRegistryInactiveLimit)
}

func newAlertEpisodeRegistryWithInactiveLimit(ctx context.Context, core *corestore.Store, inactiveLimit int) (*EpisodeRegistry, error) {
	if core == nil {
		return nil, errors.New("alert episode registry requires SQLite authority")
	}
	if inactiveLimit < 0 {
		return nil, errors.New("alert episode registry inactive limit must not be negative")
	}
	r := &EpisodeRegistry{core: core, inactiveLimit: inactiveLimit}
	if err := r.reload(ctx); err != nil {
		return nil, err
	}
	return r, nil
}

// Apply evaluates one already-classified producer batch and atomically persists
// the current registry when the batch changed the document materially or the
// idle persist interval has elapsed; otherwise the change stays in memory until
// the next write. The registry document contains the operational lifecycle and
// commissioning counters; beta transition events were an unbounded duplicate
// with no operational reader.
//
// Every transition is written with its own source time. The refusal of
// out-of-order observations therefore survives a crash for everything before
// the last transition. What was applied after it left every alert's state,
// severity and occurrence as stored: applying it again changes none of them,
// and brings the evidence back up to date.
func (r *EpisodeRegistry) Apply(ctx context.Context, evaluation EpisodeEvaluation) (rpc.AlertCandidateSnapshot, error) {
	if r == nil || r.core == nil {
		return rpc.AlertCandidateSnapshot{}, errors.New("alert episode registry is unavailable")
	}
	if err := validateAlertEpisodeEvaluation(evaluation); err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for range alertEpisodeRegistryCASAttempts {
		next, _, err := applyAlertEpisodeEvaluation(r.document, evaluation, r.inactiveLimit)
		if err != nil {
			return rpc.AlertCandidateSnapshot{}, err
		}
		needsPersist := r.revision == 0 ||
			r.lastPersistedAt.IsZero() ||
			evaluation.AsOf.Before(r.lastPersistedAt) ||
			evaluation.AsOf.Sub(r.lastPersistedAt) >= EpisodeIdlePersistInterval ||
			!alertEpisodeDocumentsMateriallyEqual(r.persistedDoc, next)
		if !needsPersist {
			r.document, r.unsaved = next, true
			scopeDocument, ok := findAlertEpisodeScope(next.Scopes, evaluation.AuthorityScope)
			if !ok {
				return rpc.AlertCandidateSnapshot{}, errors.New("alert episode scope is missing")
			}
			return alertEpisodeSnapshot(scopeDocument, evaluation.AsOf)
		}
		documentJSON, err := json.Marshal(next)
		if err != nil {
			return rpc.AlertCandidateSnapshot{}, fmt.Errorf("encode alert episode registry: %w", err)
		}
		update := corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: EpisodeRegistryStateKind,
			ExpectedRevision: r.revision, JSON: documentJSON,
		}
		saved, err := r.core.CompareAndSwapStateDocument(ctx, update)
		if errors.Is(err, corestore.ErrRevisionConflict) {
			if reloadErr := r.reload(ctx); reloadErr != nil {
				return rpc.AlertCandidateSnapshot{}, reloadErr
			}
			continue
		}
		if err != nil {
			return rpc.AlertCandidateSnapshot{}, fmt.Errorf("persist alert episode registry: %w", err)
		}
		r.revision = saved.Revision
		r.document, r.unsaved = next, false
		r.persistedDoc = cloneAlertEpisodeRegistryDocument(next)
		r.lastPersistedAt = evaluation.AsOf.UTC()
		scopeDocument, ok := findAlertEpisodeScope(next.Scopes, evaluation.AuthorityScope)
		if !ok {
			return rpc.AlertCandidateSnapshot{}, errors.New("persisted alert episode scope is missing")
		}
		return alertEpisodeSnapshot(scopeDocument, evaluation.AsOf)
	}
	return rpc.AlertCandidateSnapshot{}, errors.New("persist alert episode registry: repeated revision conflict")
}

// RecordInputDisposition durably accounts for an input that correctly did not
// enter lifecycle evaluation. It mutates only redacted commissioning counters;
// producer cursors and candidate state remain unchanged. A duplicate input is
// counted in memory once the registry has been persisted, and reaches SQLite
// with the next persisted write.
func (r *EpisodeRegistry) RecordInputDisposition(ctx context.Context, authorityScope string, at time.Time, sources []rpc.AlertSource, disposition string) error {
	if r == nil || r.core == nil {
		return errors.New("alert episode registry is unavailable")
	}
	if err := rpc.ValidateAlertAuthorityScope(authorityScope); err != nil {
		return err
	}
	if at.IsZero() {
		return errors.New("alert registry input disposition requires as_of")
	}
	if disposition != DispositionDuplicate && disposition != alertShadowDispositionStale && disposition != alertShadowDispositionEquivocation {
		return errors.New("invalid alert registry input disposition")
	}
	seen := make(map[rpc.AlertSource]struct{}, len(sources))
	for _, source := range sources {
		if _, ok := seen[source]; ok {
			return errors.New("duplicate alert registry disposition source")
		}
		seen[source] = struct{}{}
		if !alertCoverageContains(ExpectedSourceSlice(), source) {
			return errors.New("invalid alert registry disposition source")
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for range alertEpisodeRegistryCASAttempts {
		next := cloneAlertEpisodeRegistryDocument(r.document)
		metrics := next.measurementsOf(authorityScope, at)
		if disposition == alertShadowDispositionEquivocation {
			metrics.Equivocations++
		}
		for source := range seen {
			measurement := alertShadowDurableSourceMetric(metrics, source)
			if measurement == nil {
				return errors.New("alert registry disposition source metric is missing")
			}
			switch disposition {
			case DispositionDuplicate:
				measurement.DuplicateInputs++
			case alertShadowDispositionStale:
				measurement.StaleSuppressions++
			case alertShadowDispositionEquivocation:
				measurement.Equivocations++
			}
		}
		sort.Slice(next.Scopes, func(i, j int) bool { return next.Scopes[i].AuthorityScope < next.Scopes[j].AuthorityScope })
		if err := validateAlertEpisodeRegistryDocument(next, r.inactiveLimit); err != nil {
			return err
		}
		// Keep duplicate-input commissioning counters in memory so idle polling
		// never triggers a SQLite write; they flush on the next material write
		// or heartbeat.
		if disposition == DispositionDuplicate && r.revision > 0 {
			r.document, r.unsaved = next, true
			return nil
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return fmt.Errorf("encode alert episode registry disposition: %w", err)
		}
		saved, err := r.core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: EpisodeRegistryStateKind,
			ExpectedRevision: r.revision, JSON: raw,
		})
		if errors.Is(err, corestore.ErrRevisionConflict) {
			if reloadErr := r.reload(ctx); reloadErr != nil {
				return reloadErr
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("persist alert registry input disposition: %w", err)
		}
		r.revision = saved.Revision
		r.document, r.unsaved = next, false
		r.persistedDoc = cloneAlertEpisodeRegistryDocument(next)
		r.lastPersistedAt = at.UTC()
		return nil
	}
	return errors.New("persist alert registry input disposition: repeated revision conflict")
}

// measurementsOf returns the commissioning counters of authorityScope and moves
// the document's and the counters' clocks up to at. A scope that is not there
// yet is added with unknown coverage and no episodes. The pointer is valid
// until the scopes are sorted or appended to.
func (d *alertEpisodeRegistryDocument) measurementsOf(authorityScope string, at time.Time) *alertShadowDurableMetrics {
	i := slices.IndexFunc(d.Scopes, func(s alertEpisodeRegistryScopeDocument) bool { return s.AuthorityScope == authorityScope })
	if i < 0 {
		d.Scopes = append(d.Scopes, alertEpisodeRegistryScopeDocument{
			AuthorityScope: authorityScope, AsOf: at.UTC(),
			Coverage: rpc.AlertCoverage{
				State: rpc.AlertCoverageUnavailable, Freshness: rpc.AlertCoverageUnknown, AsOf: at.UTC(),
				ExpectedSources: ExpectedSourceSlice(), CoveredSources: []rpc.AlertSource{},
			},
			SourceStates: []alertEpisodeRegistrySourceState{},
			Metrics: alertShadowDurableMetrics{
				AsOf: at.UTC(), Sources: newAlertShadowDurableSourceMeasurements(),
			},
			Episodes: []alertEpisodeRegistryRecord{},
		})
		i = len(d.Scopes) - 1
	}
	if d.UpdatedAt.IsZero() || at.After(d.UpdatedAt) {
		d.UpdatedAt = at.UTC()
	}
	metrics := &d.Scopes[i].Metrics
	if metrics.AsOf.IsZero() || at.After(metrics.AsOf) {
		metrics.AsOf = at.UTC()
	}
	return metrics
}

// RecordApplyFailure durably accounts for a lifecycle evaluation that could
// not be committed. It intentionally advances neither producer cursors nor
// candidate/source authority. A later successful retry remains the only path
// that may mutate lifecycle; this document change is commissioning evidence
// only.
func (r *EpisodeRegistry) RecordApplyFailure(ctx context.Context, authorityScope string, at time.Time) error {
	if r == nil || r.core == nil {
		return errors.New("alert episode registry is unavailable")
	}
	if err := rpc.ValidateAlertAuthorityScope(authorityScope); err != nil {
		return err
	}
	if at.IsZero() {
		return errors.New("alert registry apply failure requires as_of")
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	for range alertEpisodeRegistryCASAttempts {
		next := cloneAlertEpisodeRegistryDocument(r.document)
		metrics := next.measurementsOf(authorityScope, at)
		metrics.RegistryApplyFailures++
		metrics.LastErrorCode = alertShadowReasonRegistryApplyFailed
		sort.Slice(next.Scopes, func(i, j int) bool { return next.Scopes[i].AuthorityScope < next.Scopes[j].AuthorityScope })
		if err := validateAlertEpisodeRegistryDocument(next, r.inactiveLimit); err != nil {
			return err
		}
		raw, err := json.Marshal(next)
		if err != nil {
			return fmt.Errorf("encode alert registry apply failure: %w", err)
		}
		saved, err := r.core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: EpisodeRegistryStateKind,
			ExpectedRevision: r.revision, JSON: raw,
		})
		if errors.Is(err, corestore.ErrRevisionConflict) {
			if reloadErr := r.reload(ctx); reloadErr != nil {
				return reloadErr
			}
			continue
		}
		if err != nil {
			return fmt.Errorf("persist alert registry apply failure: %w", err)
		}
		r.revision = saved.Revision
		r.document, r.unsaved = next, false
		return nil
	}
	return errors.New("persist alert registry apply failure: repeated revision conflict")
}

// Snapshot returns the durable current producer view. The bool is false until
// the first evaluation has been committed; callers must represent that state
// as unavailable instead of manufacturing a clear snapshot.
func (r *EpisodeRegistry) Snapshot(authorityScope string, now time.Time) (rpc.AlertCandidateSnapshot, bool, error) {
	if r == nil {
		return rpc.AlertCandidateSnapshot{}, false, errors.New("alert episode registry is unavailable")
	}
	if err := rpc.ValidateAlertAuthorityScope(authorityScope); err != nil {
		return rpc.AlertCandidateSnapshot{}, false, err
	}
	if now.IsZero() {
		return rpc.AlertCandidateSnapshot{}, false, errors.New("alert episode registry snapshot requires now")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.revision == 0 {
		return rpc.AlertCandidateSnapshot{}, false, nil
	}
	scopeDocument, ok := findAlertEpisodeScope(r.document.Scopes, authorityScope)
	if !ok {
		return rpc.AlertCandidateSnapshot{}, false, nil
	}
	snapshot, err := alertEpisodeSnapshot(scopeDocument, now.UTC())
	return snapshot, true, err
}

// scopeState returns a private clone used to hydrate one in-memory producer
// context after restart. It contains only opaque scope identity and redacted
// alert state; raw broker account/mode values are never stored here.
func (r *EpisodeRegistry) scopeState(authorityScope string) (alertEpisodeRegistryScopeDocument, bool, error) {
	if r == nil {
		return alertEpisodeRegistryScopeDocument{}, false, errors.New("alert episode registry is unavailable")
	}
	if err := rpc.ValidateAlertAuthorityScope(authorityScope); err != nil {
		return alertEpisodeRegistryScopeDocument{}, false, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	scopeDocument, ok := findAlertEpisodeScope(r.document.Scopes, authorityScope)
	if !ok {
		return alertEpisodeRegistryScopeDocument{}, false, nil
	}
	return cloneAlertEpisodeScopeDocument(scopeDocument), true, nil
}

// SaveUnsaved stores what the idle pace has held back, so an orderly restart
// reads the registry exactly as it stood. Only a crash can read it older.
func (r *EpisodeRegistry) SaveUnsaved(ctx context.Context) error {
	if r == nil || r.core == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.unsaved || r.revision == 0 {
		return nil
	}
	raw, err := json.Marshal(r.document)
	if err != nil {
		return fmt.Errorf("encode alert episode registry: %w", err)
	}
	saved, err := r.core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: EpisodeRegistryStateKind,
		ExpectedRevision: r.revision, JSON: raw,
	})
	if err != nil {
		return fmt.Errorf("persist alert episode registry: %w", err)
	}
	r.revision, r.unsaved = saved.Revision, false
	r.persistedDoc = cloneAlertEpisodeRegistryDocument(r.document)
	r.lastPersistedAt = r.document.UpdatedAt.UTC()
	return nil
}

func (r *EpisodeRegistry) reload(ctx context.Context) error {
	doc, ok, err := r.core.GetStateDocument(ctx, stateio.DaemonStateScope, EpisodeRegistryStateKind)
	if err != nil {
		return fmt.Errorf("load alert episode registry: %w", err)
	}
	if !ok {
		r.revision = 0
		r.document = alertEpisodeRegistryDocument{Version: alertEpisodeRegistryDocumentVersion, Scopes: []alertEpisodeRegistryScopeDocument{}}
		return nil
	}
	decoded, err := decodeAlertEpisodeRegistryDocument(doc.JSON)
	if err != nil {
		return fmt.Errorf("load alert episode registry revision %d: %w", doc.Revision, err)
	}
	if err := validateAlertEpisodeRegistryDocument(decoded, r.inactiveLimit); err != nil {
		return fmt.Errorf("load alert episode registry revision %d: %w", doc.Revision, err)
	}
	r.revision = doc.Revision
	r.document, r.unsaved = decoded, false
	r.persistedDoc = cloneAlertEpisodeRegistryDocument(decoded)
	r.lastPersistedAt = decoded.UpdatedAt.UTC()
	return nil
}

// alertEpisodeDocumentsMateriallyEqual reports whether two registry documents
// carry identical durable state (scopes, coverage posture, source statuses, and
// episode records). Observation clocks, input cursors and counters are not
// material, and neither is LastObservationFingerprint, which hashes those
// clocks: each field it covers besides them is compared here by itself.
//
// An episode's evidence fingerprint is not material either. A producer hashes
// the figures behind an alert into it, so on an open market it moves with the
// prices while the alert stands as it stood: same state, severity, occurrence
// and escalation. Stored at once, it wrote the whole registry up to 90 times
// an hour. A new, reopened, escalated or recovered alert changes one of the
// fields compared here and is stored with its evidence.
func alertEpisodeDocumentsMateriallyEqual(a, b alertEpisodeRegistryDocument) bool {
	if a.Version != b.Version || a.NextOccurrenceSequence != b.NextOccurrenceSequence || len(a.Scopes) != len(b.Scopes) {
		return false
	}
	for i := range a.Scopes {
		sa, sb := a.Scopes[i], b.Scopes[i]
		if sa.AuthorityScope != sb.AuthorityScope ||
			sa.Coverage.State != sb.Coverage.State ||
			sa.Coverage.Freshness != sb.Coverage.Freshness ||
			!slices.Equal(sa.Coverage.ExpectedSources, sb.Coverage.ExpectedSources) ||
			!slices.Equal(sa.Coverage.CoveredSources, sb.Coverage.CoveredSources) ||
			len(sa.SourceStates) != len(sb.SourceStates) ||
			len(sa.Episodes) != len(sb.Episodes) {
			return false
		}
		for j := range sa.SourceStates {
			xa, xb := sa.SourceStates[j], sb.SourceStates[j]
			if xa.Source != xb.Source || xa.Status != xb.Status || xa.Reason != xb.Reason ||
				xa.EvidenceHealth != xb.EvidenceHealth || xa.Covered != xb.Covered {
				return false
			}
		}
		for j := range sa.Episodes {
			ea, eb := sa.Episodes[j], sb.Episodes[j]
			if ea.AuthorityScope != eb.AuthorityScope || ea.EpisodeKey != eb.EpisodeKey || ea.OccurrenceKey != eb.OccurrenceKey ||
				ea.Source != eb.Source || ea.Kind != eb.Kind || ea.PresentationCode != eb.PresentationCode ||
				ea.State != eb.State || ea.Severity != eb.Severity ||
				ea.EvidenceHealth != eb.EvidenceHealth || ea.Destination != eb.Destination ||
				!ea.StateChangedAt.Equal(eb.StateChangedAt) || ea.PolicyFingerprint != eb.PolicyFingerprint ||
				ea.ProducerDecisionReason != eb.ProducerDecisionReason || ea.RegistryDecisionReason != eb.RegistryDecisionReason ||
				ea.LastEscalationFingerprint != eb.LastEscalationFingerprint ||
				ea.EmitRecovered != eb.EmitRecovered {
				return false
			}
		}
	}
	return true
}

func applyAlertEpisodeEvaluation(base alertEpisodeRegistryDocument, evaluation EpisodeEvaluation, inactiveLimit int) (alertEpisodeRegistryDocument, []alertEpisodeDecision, error) {
	next := cloneAlertEpisodeRegistryDocument(base)
	next.Version = alertEpisodeRegistryDocumentVersion
	if next.UpdatedAt.IsZero() || evaluation.AsOf.After(next.UpdatedAt) {
		next.UpdatedAt = evaluation.AsOf.UTC()
	}

	scopeIndex := -1
	for i := range next.Scopes {
		if next.Scopes[i].AuthorityScope == evaluation.AuthorityScope {
			scopeIndex = i
			break
		}
	}
	if scopeIndex < 0 {
		next.Scopes = append(next.Scopes, alertEpisodeRegistryScopeDocument{
			AuthorityScope: evaluation.AuthorityScope,
			SourceStates:   []alertEpisodeRegistrySourceState{},
			Metrics: alertShadowDurableMetrics{
				Sources: newAlertShadowDurableSourceMeasurements(),
			},
			Episodes: []alertEpisodeRegistryRecord{},
		})
		scopeIndex = len(next.Scopes) - 1
	}
	scopeDocument := &next.Scopes[scopeIndex]
	if !scopeDocument.AsOf.IsZero() && evaluation.AsOf.Before(scopeDocument.AsOf) {
		return alertEpisodeRegistryDocument{}, nil, errors.New("alert episode evaluation moves scoped as_of backwards")
	}
	beforeScope := cloneAlertEpisodeScopeDocument(*scopeDocument)
	scopeDocument.AsOf = evaluation.AsOf.UTC()
	scopeDocument.Coverage = cloneAlertCoverage(evaluation.Coverage)
	mergeAlertEpisodeSourceStates(scopeDocument, evaluation.SourceStates)
	for i := range scopeDocument.Episodes {
		if scopeDocument.Episodes[i].State == rpc.AlertEpisodeRecovered {
			scopeDocument.Episodes[i].EmitRecovered = false
		}
	}

	observations := append([]EpisodeObservation(nil), evaluation.Observations...)
	sort.Slice(observations, func(i, j int) bool { return observations[i].EpisodeKey < observations[j].EpisodeKey })
	byEpisode := make(map[string]int, len(scopeDocument.Episodes))
	for i := range scopeDocument.Episodes {
		byEpisode[scopeDocument.Episodes[i].EpisodeKey] = i
	}
	seen := make(map[string]struct{}, len(observations))
	decisions := make([]alertEpisodeDecision, 0, len(observations)+len(scopeDocument.Episodes))

	for _, observation := range observations {
		if _, duplicate := seen[observation.EpisodeKey]; duplicate {
			return alertEpisodeRegistryDocument{}, nil, fmt.Errorf("alert episode observation equivocation for %s", observation.EpisodeKey)
		}
		seen[observation.EpisodeKey] = struct{}{}
		observationFingerprint, err := alertEpisodeObservationFingerprint(observation)
		if err != nil {
			return alertEpisodeRegistryDocument{}, nil, err
		}
		idx, exists := byEpisode[observation.EpisodeKey]
		if exists {
			record := &scopeDocument.Episodes[idx]
			if record.Source != observation.Source || record.Kind != observation.Kind {
				return alertEpisodeRegistryDocument{}, nil, fmt.Errorf("alert episode identity equivocation for %s", observation.EpisodeKey)
			}
			if observation.ObservedAt.Before(record.LastSourceObservedAt) {
				return alertEpisodeRegistryDocument{}, nil, fmt.Errorf("alert episode observation is out of order for %s", observation.EpisodeKey)
			}
			if observation.ObservedAt.Equal(record.LastSourceObservedAt) && observationFingerprint != record.LastObservationFingerprint {
				return alertEpisodeRegistryDocument{}, nil, fmt.Errorf("alert episode observation timestamp equivocation for %s", observation.EpisodeKey)
			}
		}

		if observation.Active {
			if !exists {
				occurrence, err := allocateAlertOccurrence(&next, observation.EpisodeKey)
				if err != nil {
					return alertEpisodeRegistryDocument{}, nil, err
				}
				state := rpc.AlertEpisodeOpen
				if observation.EscalationFingerprint != "" {
					state = rpc.AlertEpisodeEscalated
				}
				record := recordFromAlertObservation(evaluation.AuthorityScope, observation, occurrence, state, observation.ObservedAt, observationFingerprint)
				record.RegistryDecisionReason = alertDecisionReasonPositive
				scopeDocument.Episodes = append(scopeDocument.Episodes, record)
				byEpisode[record.EpisodeKey] = len(scopeDocument.Episodes) - 1
				decisions = append(decisions, decisionFromAlertRecord(record, "", alertDecisionOpened))
				continue
			}

			record := &scopeDocument.Episodes[idx]
			before := record.State
			action := alertDecisionRefreshedActive
			if record.State == rpc.AlertEpisodeRecovered {
				occurrence, err := allocateAlertOccurrence(&next, observation.EpisodeKey)
				if err != nil {
					return alertEpisodeRegistryDocument{}, nil, err
				}
				record.OccurrenceKey = occurrence
				record.State = rpc.AlertEpisodeOpen
				if observation.EscalationFingerprint != "" {
					record.State = rpc.AlertEpisodeEscalated
				}
				record.StateChangedAt = observation.ObservedAt
				record.LastEscalationFingerprint = observation.EscalationFingerprint
				action = alertDecisionReopened
			} else if observation.EscalationFingerprint != "" && observation.EscalationFingerprint != record.LastEscalationFingerprint {
				occurrence, err := allocateAlertOccurrence(&next, observation.EpisodeKey)
				if err != nil {
					return alertEpisodeRegistryDocument{}, nil, err
				}
				record.OccurrenceKey = occurrence
				record.State = rpc.AlertEpisodeEscalated
				record.StateChangedAt = observation.ObservedAt
				record.LastEscalationFingerprint = observation.EscalationFingerprint
				action = alertDecisionEscalated
			}
			applyAlertObservationToRecord(record, observation, observationFingerprint)
			record.RegistryDecisionReason = alertDecisionReasonPositive
			decisions = append(decisions, decisionFromAlertRecord(*record, before, action))
			continue
		}

		if !exists {
			decisions = append(decisions, decisionFromAlertObservation(observation, alertDecisionNegativeWithoutEpisode, ""))
			continue
		}
		record := &scopeDocument.Episodes[idx]
		before := record.State
		if record.State == rpc.AlertEpisodeRecovered {
			if alertObservationCanRecover(evaluation.Coverage, observation) {
				applyAlertObservationToRecord(record, observation, observationFingerprint)
				record.EvidenceHealth = rpc.AlertEvidenceCurrent
				record.RegistryDecisionReason = alertDecisionReasonAuthoritativeNegative
				decisions = append(decisions, decisionFromAlertRecord(*record, before, alertDecisionConfirmedRecovered))
				continue
			}
			// A degraded negative cannot revise the already-authoritative recovery
			// candidate into an invalid stale/partial recovered candidate. Retain
			// that lifecycle fact while journaling this source observation.
			record.LastSourceObservedAt = observation.ObservedAt
			record.LastObservationFingerprint = observationFingerprint
			record.PolicyFingerprint = observation.PolicyFingerprint
			record.ProducerDecisionReason = observation.ProducerDecisionReason
			action := alertHoldDecision(evaluation.Coverage, observation)
			record.RegistryDecisionReason = action
			decision := decisionFromAlertObservation(observation, action, record.State)
			decision.OccurrenceKey = record.OccurrenceKey
			decision.BeforeState = before
			decision.RegistryDecisionReason = action
			decisions = append(decisions, decision)
			continue
		}
		applyAlertObservationToRecord(record, observation, observationFingerprint)
		if alertObservationCanRecover(evaluation.Coverage, observation) {
			record.State = rpc.AlertEpisodeRecovered
			record.StateChangedAt = observation.ObservedAt
			record.EvidenceHealth = rpc.AlertEvidenceCurrent
			record.RegistryDecisionReason = alertDecisionReasonAuthoritativeNegative
			record.EmitRecovered = true
			decisions = append(decisions, decisionFromAlertRecord(*record, before, alertDecisionRecovered))
			continue
		}
		action := alertHoldDecision(evaluation.Coverage, observation)
		record.RegistryDecisionReason = action
		decisions = append(decisions, decisionFromAlertRecord(*record, before, action))
	}

	opportunitySources := alertEpisodeOpportunitySet(evaluation)
	for i := range scopeDocument.Episodes {
		record := &scopeDocument.Episodes[i]
		if record.State == rpc.AlertEpisodeRecovered {
			continue
		}
		if _, opportunity := opportunitySources[record.Source]; !opportunity {
			continue
		}
		if _, observed := seen[record.EpisodeKey]; observed {
			continue
		}
		if alertLegacyPresentationCanRetire(evaluation, *record) {
			before := record.State
			record.State = rpc.AlertEpisodeRecovered
			record.StateChangedAt = evaluation.AsOf.UTC()
			record.ObservedAt = evaluation.AsOf.UTC()
			record.LastSourceObservedAt = evaluation.AsOf.UTC()
			record.EvidenceAsOf = evaluation.AsOf.UTC()
			record.EvidenceHealth = rpc.AlertEvidenceCurrent
			record.RegistryDecisionReason = alertDecisionReasonLegacyRetired
			record.EmitRecovered = true
			decisions = append(decisions, decisionFromAlertRecord(*record, before, alertDecisionRecovered))
			continue
		}
		before := record.State
		record.EvidenceHealth = omittedAlertEvidenceHealth(evaluation.Coverage, record.Source)
		record.ObservedAt = evaluation.AsOf
		record.RegistryDecisionReason = alertDecisionReasonSourceOmitted
		decisions = append(decisions, decisionFromAlertRecord(*record, before, alertDecisionHeldOmitted))
	}

	trimInactiveAlertEpisodes(scopeDocument, inactiveLimit)
	sort.Slice(scopeDocument.Episodes, func(i, j int) bool {
		return scopeDocument.Episodes[i].EpisodeKey < scopeDocument.Episodes[j].EpisodeKey
	})
	sort.Slice(decisions, func(i, j int) bool {
		if decisions[i].EpisodeKey == decisions[j].EpisodeKey {
			return decisions[i].Action < decisions[j].Action
		}
		return decisions[i].EpisodeKey < decisions[j].EpisodeKey
	})
	applyAlertShadowEvaluationMetrics(scopeDocument, beforeScope, evaluation, decisions)
	applyAlertShadowCursor(scopeDocument, evaluation.CursorKind, evaluation.Cursor)
	sort.Slice(next.Scopes, func(i, j int) bool { return next.Scopes[i].AuthorityScope < next.Scopes[j].AuthorityScope })
	if err := validateAlertEpisodeRegistryDocument(next, inactiveLimit); err != nil {
		return alertEpisodeRegistryDocument{}, nil, fmt.Errorf("build alert episode registry: %w", err)
	}
	return next, decisions, nil
}

func alertLegacyPresentationCanRetire(evaluation EpisodeEvaluation, record alertEpisodeRegistryRecord) bool {
	if record.PresentationCode != rpc.AlertPresentationRulebookLegacyCondition || record.Source != rpc.AlertSourceRulebook {
		return false
	}
	if evaluation.Coverage.Freshness != rpc.AlertCoverageCurrent || !alertCoverageContains(evaluation.Coverage.CoveredSources, record.Source) {
		return false
	}
	// Retirement is a compatibility lifecycle transition, not an inference
	// that an old untyped condition recovered. It is allowed only after the
	// current typed Rulebook producer has supplied at least one observation in
	// the same evaluation; those named episode keys supersede the unscoped v2
	// compatibility lamp.
	for _, observation := range evaluation.Observations {
		if observation.Source == rpc.AlertSourceRulebook && observation.PresentationCode != rpc.AlertPresentationRulebookLegacyCondition {
			return true
		}
	}
	return false
}

func recordFromAlertObservation(authorityScope string, observation EpisodeObservation, occurrence string, state rpc.AlertEpisodeState, changedAt time.Time, observationFingerprint string) alertEpisodeRegistryRecord {
	record := alertEpisodeRegistryRecord{
		AuthorityScope: authorityScope, EpisodeKey: observation.EpisodeKey, OccurrenceKey: occurrence, Source: observation.Source,
		Kind: observation.Kind, State: state, StateChangedAt: changedAt,
		LastEscalationFingerprint: observation.EscalationFingerprint,
	}
	applyAlertObservationToRecord(&record, observation, observationFingerprint)
	return record
}

func applyAlertObservationToRecord(record *alertEpisodeRegistryRecord, observation EpisodeObservation, observationFingerprint string) {
	record.Severity = observation.Severity
	record.PresentationCode = observation.PresentationCode
	record.EvidenceFingerprint = observation.EvidenceFingerprint
	record.EvidenceHealth = observation.EvidenceHealth
	record.Destination = observation.Destination
	record.EvidenceAsOf = observation.EvidenceAsOf
	record.ObservedAt = observation.ObservedAt
	record.PolicyFingerprint = observation.PolicyFingerprint
	record.ProducerDecisionReason = observation.ProducerDecisionReason
	record.LastSourceObservedAt = observation.ObservedAt
	record.LastObservationFingerprint = observationFingerprint
}

func allocateAlertOccurrence(document *alertEpisodeRegistryDocument, episodeKey string) (string, error) {
	document.NextOccurrenceSequence++
	key, err := rpc.BuildAlertOccurrenceKey(episodeKey, fmt.Sprintf("sequence:%d", document.NextOccurrenceSequence))
	if err != nil {
		return "", fmt.Errorf("allocate alert occurrence: %w", err)
	}
	return key, nil
}

func alertObservationCanRecover(coverage rpc.AlertCoverage, observation EpisodeObservation) bool {
	// CoveredSources is the per-source completeness claim. Aggregate coverage
	// may remain partial while one source is current and authoritative; that
	// source may recover only its own explicit negative episode. Aggregate
	// partial coverage still prevents a clear snapshot and omission is handled
	// separately, never as negative evidence.
	if coverage.Freshness != rpc.AlertCoverageCurrent || observation.EvidenceHealth != rpc.AlertEvidenceCurrent {
		return false
	}
	return alertCoverageContains(coverage.CoveredSources, observation.Source)
}

func alertHoldDecision(coverage rpc.AlertCoverage, observation EpisodeObservation) string {
	if coverage.State == rpc.AlertCoverageUnavailable {
		return alertDecisionHeldUnavailable
	}
	if coverage.Freshness == rpc.AlertCoverageStale {
		return alertDecisionHeldStale
	}
	if !alertCoverageContains(coverage.CoveredSources, observation.Source) {
		return alertDecisionHeldPartial
	}
	return alertDecisionHeldUntrustedEvidence
}

func omittedAlertEvidenceHealth(coverage rpc.AlertCoverage, source rpc.AlertSource) rpc.AlertEvidenceHealth {
	if coverage.State == rpc.AlertCoverageUnavailable {
		return rpc.AlertEvidenceUnavailable
	}
	if coverage.Freshness == rpc.AlertCoverageStale {
		return rpc.AlertEvidenceStale
	}
	if !alertCoverageContains(coverage.CoveredSources, source) {
		return rpc.AlertEvidencePartial
	}
	return rpc.AlertEvidenceUnavailable
}

func alertCoverageContains(sources []rpc.AlertSource, source rpc.AlertSource) bool {
	return slices.Contains(sources, source)
}

func trimInactiveAlertEpisodes(document *alertEpisodeRegistryScopeDocument, inactiveLimit int) {
	type inactive struct {
		index int
		at    time.Time
		key   string
	}
	var recovered []inactive
	for i, record := range document.Episodes {
		if record.State == rpc.AlertEpisodeRecovered {
			recovered = append(recovered, inactive{index: i, at: record.ObservedAt, key: record.EpisodeKey})
		}
	}
	if len(recovered) <= inactiveLimit {
		return
	}
	sort.Slice(recovered, func(i, j int) bool {
		if recovered[i].at.Equal(recovered[j].at) {
			return recovered[i].key < recovered[j].key
		}
		return recovered[i].at.Before(recovered[j].at)
	})
	drop := make(map[int]struct{}, len(recovered)-inactiveLimit)
	for _, item := range recovered[:len(recovered)-inactiveLimit] {
		drop[item.index] = struct{}{}
	}
	kept := make([]alertEpisodeRegistryRecord, 0, len(document.Episodes)-len(drop))
	for i, record := range document.Episodes {
		if _, remove := drop[i]; !remove {
			kept = append(kept, record)
		}
	}
	document.Episodes = kept
}

func alertEpisodeSnapshot(document alertEpisodeRegistryScopeDocument, now time.Time) (rpc.AlertCandidateSnapshot, error) {
	clockInvalid := now.Before(document.AsOf)
	// Candidate timestamps are immutable audit evidence and must remain at or
	// before the snapshot timestamp. Keep the durable boundary as the wire
	// timestamp during rollback, but strip all current coverage below so the
	// future state can never manufacture a clear or a trustworthy recovery.
	if clockInvalid {
		now = document.AsOf
	}
	now = now.UTC()
	coverage, staleSources := projectAlertEpisodeCoverage(document, now)
	sources := projectAlertSourceCoverage(document, coverage, staleSources, now)
	if clockInvalid {
		coverage = rpc.AlertCoverage{
			State: rpc.AlertCoverageUnavailable, Freshness: rpc.AlertCoverageUnknown, AsOf: now,
			ExpectedSources: append([]rpc.AlertSource(nil), document.Coverage.ExpectedSources...),
			CoveredSources:  []rpc.AlertSource{},
		}
		staleSources = make(map[rpc.AlertSource]struct{}, len(coverage.ExpectedSources))
		for _, source := range coverage.ExpectedSources {
			staleSources[source] = struct{}{}
		}
		sources = UnavailableSourceCoverage(coverage.ExpectedSources)
	}
	candidates := make([]rpc.AlertCandidate, 0, len(document.Episodes))
	for _, record := range document.Episodes {
		if record.State == rpc.AlertEpisodeRecovered && !record.EmitRecovered {
			continue
		}
		candidate := alertCandidateFromRecord(record)
		if _, stale := staleSources[candidate.Source]; stale {
			if candidate.State == rpc.AlertEpisodeRecovered {
				continue
			}
			if candidate.EvidenceHealth != rpc.AlertEvidenceError {
				candidate.EvidenceHealth = rpc.AlertEvidenceStale
			}
		}
		candidates = append(candidates, candidate)
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Source != candidates[j].Source {
			return candidates[i].Source < candidates[j].Source
		}
		if candidates[i].Kind != candidates[j].Kind {
			return candidates[i].Kind < candidates[j].Kind
		}
		return candidates[i].EpisodeKey < candidates[j].EpisodeKey
	})
	state := rpc.AlertSnapshotUnknown
	for _, candidate := range candidates {
		if candidate.State == rpc.AlertEpisodeOpen || candidate.State == rpc.AlertEpisodeEscalated {
			state = rpc.AlertSnapshotActive
			break
		}
	}
	if state != rpc.AlertSnapshotActive && coverage.State == rpc.AlertCoverageComplete && coverage.Freshness == rpc.AlertCoverageCurrent {
		state = rpc.AlertSnapshotClear
	}
	snapshot := rpc.AlertCandidateSnapshot{
		SchemaVersion: rpc.AlertCandidateSnapshotVersion, AuthorityScope: document.AuthorityScope, AsOf: now,
		CurrentState: state, Coverage: coverage, Sources: sources, Candidates: candidates,
	}
	if err := rpc.ValidateAlertCandidateSnapshot(snapshot); err != nil {
		return rpc.AlertCandidateSnapshot{}, fmt.Errorf("validate alert episode snapshot: %w", err)
	}
	return snapshot, nil
}

func projectAlertSourceCoverage(document alertEpisodeRegistryScopeDocument, coverage rpc.AlertCoverage, stale map[rpc.AlertSource]struct{}, now time.Time) []rpc.AlertSourceCoverage {
	states := make(map[rpc.AlertSource]alertEpisodeRegistrySourceState, len(document.SourceStates))
	for _, state := range document.SourceStates {
		states[state.Source] = state
	}
	rows := make([]rpc.AlertSourceCoverage, 0, len(coverage.ExpectedSources))
	for _, source := range coverage.ExpectedSources {
		state, ok := states[source]
		if !ok {
			row := rpc.AlertSourceCoverage{Source: source, Status: alertShadowStatusNotObserved, Reason: alertShadowReasonNotObserved, EvidenceHealth: rpc.AlertEvidenceUnavailable}
			if alertCoverageContains(coverage.CoveredSources, source) {
				row.Status, row.Reason, row.EvidenceHealth, row.Covered = alertShadowStatusCurrent, alertShadowReasonCurrent, rpc.AlertEvidenceCurrent, true
				row.InputAsOf, row.ObservedAt, row.EvidenceAsOf, row.FreshUntil = document.AsOf, document.AsOf, document.AsOf, now
			}
			rows = append(rows, row)
			continue
		}
		row := rpc.AlertSourceCoverage{
			Source: state.Source, Status: state.Status, Reason: state.Reason, EvidenceHealth: state.EvidenceHealth,
			InputAsOf: state.InputAsOf, ObservedAt: state.ObservedAt, EvidenceAsOf: state.EvidenceAsOf,
			FreshUntil: state.FreshUntil, Covered: state.Covered,
		}
		if _, expired := stale[source]; expired {
			row.Status, row.Reason = alertShadowStatusStale, alertShadowReasonProducerSilent
			if row.EvidenceHealth != rpc.AlertEvidenceError {
				row.EvidenceHealth = rpc.AlertEvidenceStale
			}
		}
		rows = append(rows, row)
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Source < rows[j].Source })
	return rows
}

// UnavailableSourceCoverage marks every expected source as unread.
func UnavailableSourceCoverage(expected []rpc.AlertSource) []rpc.AlertSourceCoverage {
	rows := make([]rpc.AlertSourceCoverage, 0, len(expected))
	for _, source := range expected {
		rows = append(rows, rpc.AlertSourceCoverage{
			Source: source, Status: alertShadowStatusUnavailable, Reason: alertShadowReasonSourceTimeInvalid,
			EvidenceHealth: rpc.AlertEvidenceUnavailable,
		})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].Source < rows[j].Source })
	return rows
}

func projectAlertEpisodeCoverage(document alertEpisodeRegistryScopeDocument, now time.Time) (rpc.AlertCoverage, map[rpc.AlertSource]struct{}) {
	if len(document.SourceStates) == 0 {
		coverage := cloneAlertCoverage(document.Coverage)
		coverage.AsOf = now
		return coverage, map[rpc.AlertSource]struct{}{}
	}
	coveredState := make(map[rpc.AlertSource]alertEpisodeRegistrySourceState, len(document.SourceStates))
	stale := make(map[rpc.AlertSource]struct{})
	for _, state := range document.SourceStates {
		coveredState[state.Source] = state
	}
	covered := make([]rpc.AlertSource, 0, len(document.SourceStates))
	for _, source := range document.Coverage.ExpectedSources {
		state, ok := coveredState[source]
		if !ok {
			continue
		}
		if !state.Covered {
			continue
		}
		covered = append(covered, source)
		if !state.FreshUntil.IsZero() && now.After(state.FreshUntil) {
			stale[source] = struct{}{}
		}
	}
	coverage := rpc.AlertCoverage{
		State: rpc.AlertCoverageUnavailable, Freshness: rpc.AlertCoverageUnknown, AsOf: now,
		ExpectedSources: cloneAlertSources(document.Coverage.ExpectedSources), CoveredSources: covered,
	}
	if len(covered) > 0 {
		coverage.State = rpc.AlertCoveragePartial
		if len(covered) == len(coverage.ExpectedSources) {
			coverage.State = rpc.AlertCoverageComplete
		}
		coverage.Freshness = rpc.AlertCoverageCurrent
		if len(stale) > 0 {
			coverage.Freshness = rpc.AlertCoverageStale
		}
	}
	return coverage, stale
}

func alertCandidateFromRecord(record alertEpisodeRegistryRecord) rpc.AlertCandidate {
	return rpc.AlertCandidate{
		EpisodeKey: record.EpisodeKey, OccurrenceKey: record.OccurrenceKey,
		EvidenceFingerprint: record.EvidenceFingerprint, Source: record.Source, Kind: record.Kind,
		PresentationCode: record.PresentationCode, State: record.State, Severity: record.Severity,
		EvidenceHealth: record.EvidenceHealth, Destination: record.Destination,
		EvidenceAsOf: record.EvidenceAsOf, StateChangedAt: record.StateChangedAt, ObservedAt: record.ObservedAt,
	}
}

func decisionFromAlertRecord(record alertEpisodeRegistryRecord, before rpc.AlertEpisodeState, action string) alertEpisodeDecision {
	return alertEpisodeDecision{
		EpisodeKey: record.EpisodeKey, OccurrenceKey: record.OccurrenceKey, Source: record.Source, Kind: record.Kind,
		PresentationCode: record.PresentationCode, Action: action, BeforeState: before, AfterState: record.State, Severity: record.Severity,
		EvidenceFingerprint: record.EvidenceFingerprint,
		EvidenceHealth:      record.EvidenceHealth, Destination: record.Destination, EvidenceAsOf: record.EvidenceAsOf,
		ObservedAt: record.ObservedAt, PolicyFingerprint: record.PolicyFingerprint,
		ProducerDecisionReason: record.ProducerDecisionReason, RegistryDecisionReason: record.RegistryDecisionReason,
	}
}

func decisionFromAlertObservation(observation EpisodeObservation, action string, after rpc.AlertEpisodeState) alertEpisodeDecision {
	return alertEpisodeDecision{
		EpisodeKey: observation.EpisodeKey, Source: observation.Source, Kind: observation.Kind,
		PresentationCode: observation.PresentationCode, Action: action, AfterState: after, Severity: observation.Severity,
		EvidenceFingerprint: observation.EvidenceFingerprint,
		EvidenceHealth:      observation.EvidenceHealth, Destination: observation.Destination,
		EvidenceAsOf: observation.EvidenceAsOf, ObservedAt: observation.ObservedAt,
		PolicyFingerprint: observation.PolicyFingerprint, ProducerDecisionReason: observation.ProducerDecisionReason,
		RegistryDecisionReason: alertDecisionReasonAuthoritativeNegative,
	}
}

func validateAlertEpisodeEvaluation(evaluation EpisodeEvaluation) error {
	if err := rpc.ValidateAlertAuthorityScope(evaluation.AuthorityScope); err != nil {
		return err
	}
	if evaluation.AsOf.IsZero() {
		return errors.New("alert episode evaluation requires as_of")
	}
	if err := evaluation.Coverage.Validate(); err != nil {
		return fmt.Errorf("invalid alert episode coverage: %w", err)
	}
	if evaluation.Coverage.AsOf.After(evaluation.AsOf) {
		return errors.New("alert episode coverage is after evaluation as_of")
	}
	if evaluation.Coverage.Freshness == rpc.AlertCoverageCurrent && !evaluation.Coverage.AsOf.Equal(evaluation.AsOf) {
		return errors.New("current alert episode coverage must match evaluation as_of")
	}
	if evaluation.Observations == nil {
		return errors.New("alert episode evaluation requires observations")
	}
	opportunities := make(map[rpc.AlertSource]struct{}, len(evaluation.OpportunitySources))
	for _, source := range evaluation.OpportunitySources {
		if !alertCoverageContains(evaluation.Coverage.ExpectedSources, source) {
			return errors.New("alert episode opportunity source is outside expected coverage")
		}
		if _, duplicate := opportunities[source]; duplicate {
			return errors.New("alert episode evaluation contains duplicate opportunity source")
		}
		opportunities[source] = struct{}{}
	}
	seenStates := make(map[rpc.AlertSource]struct{}, len(evaluation.SourceStates))
	for _, state := range evaluation.SourceStates {
		if err := validateAlertEpisodeSourceState(state, evaluation.Coverage.ExpectedSources, evaluation.AsOf); err != nil {
			return err
		}
		if _, duplicate := seenStates[state.Source]; duplicate {
			return errors.New("alert episode evaluation contains duplicate source state")
		}
		seenStates[state.Source] = struct{}{}
		if len(opportunities) > 0 {
			if _, ok := opportunities[state.Source]; !ok {
				return errors.New("alert episode source state has no evaluation opportunity")
			}
		}
	}
	if evaluation.CursorKind != "" {
		if evaluation.CursorKind != alertShadowCursorStress && evaluation.CursorKind != alertShadowCursorNudges &&
			evaluation.CursorKind != alertShadowCursorRegime && evaluation.CursorKind != alertShadowCursorRulebook &&
			evaluation.CursorKind != alertShadowCursorProtection && evaluation.CursorKind != alertShadowCursorOrderIntegrity &&
			evaluation.CursorKind != alertShadowCursorDataHealth {
			return errors.New("alert episode evaluation has invalid cursor kind")
		}
		if err := validateAlertShadowInputCursor(evaluation.Cursor); err != nil {
			return err
		}
	}
	for i, observation := range evaluation.Observations {
		if err := validateAlertEpisodeObservation(observation, evaluation.Coverage, evaluation.AsOf); err != nil {
			return fmt.Errorf("invalid alert episode observation %d: %w", i, err)
		}
	}
	return nil
}

func validateAlertEpisodeSourceState(state alertEpisodeRegistrySourceState, expected []rpc.AlertSource, asOf time.Time) error {
	if !alertCoverageContains(expected, state.Source) {
		return errors.New("alert episode source state is outside expected coverage")
	}
	if !risk.ValidAlertCode(state.Status) || !risk.ValidAlertCode(state.Reason) {
		return errors.New("alert episode source state has invalid status or reason")
	}
	if state.InputAsOf.IsZero() || state.ObservedAt.IsZero() || state.EvidenceAsOf.IsZero() || state.FreshUntil.IsZero() {
		return errors.New("alert episode source state requires timestamps")
	}
	if state.InputAsOf.After(state.ObservedAt) || state.ObservedAt.After(asOf) || state.EvidenceAsOf.After(asOf) {
		return errors.New("alert episode source state timestamps are out of order")
	}
	if state.FreshUntil.Before(state.ObservedAt) {
		return errors.New("alert episode source state fresh_until precedes observation")
	}
	switch state.EvidenceHealth {
	case rpc.AlertEvidenceCurrent, rpc.AlertEvidencePartial, rpc.AlertEvidenceStale, rpc.AlertEvidenceUnavailable, rpc.AlertEvidenceError:
	default:
		return errors.New("alert episode source state has invalid evidence health")
	}
	if state.Covered && state.EvidenceHealth != rpc.AlertEvidenceCurrent {
		return errors.New("covered alert episode source state requires current evidence")
	}
	return nil
}

func validateAlertEpisodeObservation(observation EpisodeObservation, coverage rpc.AlertCoverage, asOf time.Time) error {
	dummyOccurrence, err := rpc.BuildAlertOccurrenceKey(observation.EpisodeKey, "validation")
	if err != nil {
		return err
	}
	dummyState := rpc.AlertEpisodeOpen
	candidate := rpc.AlertCandidate{
		EpisodeKey: observation.EpisodeKey, OccurrenceKey: dummyOccurrence,
		EvidenceFingerprint: observation.EvidenceFingerprint, Source: observation.Source, Kind: observation.Kind,
		PresentationCode: observation.PresentationCode, State: dummyState, Severity: observation.Severity,
		EvidenceHealth: observation.EvidenceHealth, Destination: observation.Destination,
		EvidenceAsOf: observation.EvidenceAsOf, StateChangedAt: observation.ObservedAt, ObservedAt: observation.ObservedAt,
	}
	if err := rpc.ValidateAlertCandidate(candidate); err != nil {
		return err
	}
	if observation.ObservedAt.After(asOf) {
		return errors.New("observation observed_at is after evaluation as_of")
	}
	if !alertCoverageContains(coverage.ExpectedSources, observation.Source) {
		return errors.New("observation source is outside expected coverage")
	}
	if observation.EvidenceHealth == rpc.AlertEvidenceCurrent && !alertCoverageContains(coverage.CoveredSources, observation.Source) {
		return errors.New("current observation source is not covered")
	}
	if !validRegistryFingerprint(observation.PolicyFingerprint) {
		return errors.New("observation policy fingerprint is invalid")
	}
	if observation.EscalationFingerprint != "" && !validRegistryFingerprint(observation.EscalationFingerprint) {
		return errors.New("observation escalation fingerprint is invalid")
	}
	if !risk.ValidAlertCode(observation.ProducerDecisionReason) {
		return errors.New("observation producer decision reason is invalid")
	}
	return nil
}

// validateAlertEpisodeRegistryDocument refuses a registry the daemon could not
// have written: every scope, source state, cursor and episode must be valid,
// in canonical order and no later than the document itself.
func validateAlertEpisodeRegistryDocument(document alertEpisodeRegistryDocument, inactiveLimit int) error {
	if document.Version != alertEpisodeRegistryDocumentVersion {
		return errors.New("invalid alert episode registry version")
	}
	if document.UpdatedAt.IsZero() {
		return errors.New("alert episode registry is missing updated_at")
	}
	if document.Scopes == nil {
		return errors.New("alert episode registry requires scopes")
	}
	if document.LegacyUnscoped != nil {
		if err := validateAlertEpisodeLegacyUnscoped(*document.LegacyUnscoped, document.UpdatedAt); err != nil {
			return err
		}
	}
	seenOccurrences := make(map[string]struct{})
	totalEpisodes := 0
	previousScope := ""
	for scopeIndex, scopeDocument := range document.Scopes {
		if err := rpc.ValidateAlertAuthorityScope(scopeDocument.AuthorityScope); err != nil {
			return fmt.Errorf("invalid alert episode registry scope %d: %w", scopeIndex, err)
		}
		if previousScope != "" && scopeDocument.AuthorityScope <= previousScope {
			return errors.New("alert episode registry scopes are not canonical")
		}
		previousScope = scopeDocument.AuthorityScope
		if err := validateAlertEpisodeScopeState(scopeIndex, scopeDocument, document.UpdatedAt); err != nil {
			return err
		}
		if err := validateAlertEpisodeScopeRecords(scopeDocument, seenOccurrences, inactiveLimit); err != nil {
			return err
		}
		totalEpisodes += len(scopeDocument.Episodes)
	}
	if document.NextOccurrenceSequence < uint64(totalEpisodes) {
		return errors.New("alert episode registry occurrence sequence regressed")
	}
	return nil
}

// validateAlertEpisodeLegacyUnscoped checks that the evidence kept from
// before scopes existed is still the bytes its digest names.
func validateAlertEpisodeLegacyUnscoped(legacy alertEpisodeLegacyUnscoped, updatedAt time.Time) error {
	if legacy.MigratedAt.IsZero() || legacy.MigratedAt.After(updatedAt) || !validRegistryFingerprint(legacy.Fingerprint) || len(legacy.Document) == 0 {
		return errors.New("alert episode registry legacy unscoped evidence is invalid")
	}
	digest := sha256.Sum256(legacy.Document)
	if legacy.Fingerprint != "sha256:"+hex.EncodeToString(digest[:]) {
		return errors.New("alert episode registry legacy unscoped fingerprint mismatch")
	}
	return nil
}

// validateAlertEpisodeScopeState checks everything a scope holds besides its
// episodes: its time and coverage, the source states, the input cursors and
// the commissioning metrics.
func validateAlertEpisodeScopeState(scopeIndex int, scopeDocument alertEpisodeRegistryScopeDocument, updatedAt time.Time) error {
	if scopeDocument.AsOf.IsZero() || scopeDocument.AsOf.After(updatedAt) {
		return fmt.Errorf("invalid alert episode registry scope timestamp at %d", scopeIndex)
	}
	if err := scopeDocument.Coverage.Validate(); err != nil {
		return fmt.Errorf("invalid alert episode registry scope coverage %d: %w", scopeIndex, err)
	}
	if scopeDocument.Coverage.AsOf.After(scopeDocument.AsOf) ||
		(scopeDocument.Coverage.Freshness == rpc.AlertCoverageCurrent && !scopeDocument.Coverage.AsOf.Equal(scopeDocument.AsOf)) {
		return fmt.Errorf("invalid alert episode registry scope coverage timestamp at %d", scopeIndex)
	}
	if scopeDocument.SourceStates == nil || scopeDocument.Episodes == nil {
		return fmt.Errorf("alert episode registry scope %d requires source states and episodes", scopeIndex)
	}
	previousSource := rpc.AlertSource("")
	for _, sourceState := range scopeDocument.SourceStates {
		if previousSource != "" && sourceState.Source <= previousSource {
			return errors.New("alert episode registry source states are not canonical")
		}
		previousSource = sourceState.Source
		if err := validateAlertEpisodeSourceState(sourceState, scopeDocument.Coverage.ExpectedSources, scopeDocument.AsOf); err != nil {
			return fmt.Errorf("invalid alert episode registry source state: %w", err)
		}
	}
	for _, input := range []struct {
		name   string
		cursor alertShadowInputCursor
	}{
		{"Stress", scopeDocument.Cursors.Stress},
		{"Nudge", scopeDocument.Cursors.Nudges},
		{"Regime", scopeDocument.Cursors.Regime},
		{"Rulebook", scopeDocument.Cursors.Rulebook},
		{"Protection", scopeDocument.Cursors.Protection},
		{"Order Integrity", scopeDocument.Cursors.OrderIntegrity},
		{"Data Health", scopeDocument.Cursors.DataHealth},
	} {
		if err := validateAlertShadowInputCursorOptional(input.cursor); err != nil {
			return fmt.Errorf("invalid alert episode registry %s cursor: %w", input.name, err)
		}
	}
	if err := validateAlertShadowDurableMetrics(scopeDocument.Metrics, updatedAt); err != nil {
		return fmt.Errorf("invalid alert episode registry commissioning metrics: %w", err)
	}
	return nil
}

// validateAlertEpisodeScopeRecords checks a scope's episodes in order and
// bounds its recovered history. Occurrences are unique across all scopes, so
// it adds this scope's to seenOccurrences.
func validateAlertEpisodeScopeRecords(scopeDocument alertEpisodeRegistryScopeDocument, seenOccurrences map[string]struct{}, inactiveLimit int) error {
	seenEpisodes := make(map[string]struct{}, len(scopeDocument.Episodes))
	inactive := 0
	previousKey := ""
	for recordIndex, record := range scopeDocument.Episodes {
		if record.AuthorityScope != scopeDocument.AuthorityScope {
			return fmt.Errorf("alert episode registry record %d has wrong authority scope", recordIndex)
		}
		if previousKey != "" && record.EpisodeKey <= previousKey {
			return errors.New("alert episode registry episodes are not canonical")
		}
		previousKey = record.EpisodeKey
		candidate := alertCandidateFromRecord(record)
		if err := rpc.ValidateAlertCandidate(candidate); err != nil {
			return fmt.Errorf("invalid alert episode registry record %d: %w", recordIndex, err)
		}
		if record.ObservedAt.After(scopeDocument.AsOf) {
			return fmt.Errorf("alert episode registry record %d is after scoped as_of", recordIndex)
		}
		if _, duplicate := seenEpisodes[record.EpisodeKey]; duplicate {
			return errors.New("alert episode registry contains duplicate episode")
		}
		seenEpisodes[record.EpisodeKey] = struct{}{}
		if _, duplicate := seenOccurrences[record.OccurrenceKey]; duplicate {
			return errors.New("alert episode registry contains duplicate occurrence")
		}
		seenOccurrences[record.OccurrenceKey] = struct{}{}
		if err := validateAlertEpisodeRecordAudit(recordIndex, record, scopeDocument.AsOf); err != nil {
			return err
		}
		if record.State == rpc.AlertEpisodeRecovered {
			inactive++
		} else if record.EmitRecovered {
			return fmt.Errorf("active alert episode registry record %d emits recovery", recordIndex)
		}
	}
	if inactive > inactiveLimit {
		return errors.New("alert episode registry inactive history exceeds bound")
	}
	return nil
}

// validateAlertEpisodeRecordAudit checks the fields that explain an episode's
// last decision: its digests, reasons and source time.
func validateAlertEpisodeRecordAudit(recordIndex int, record alertEpisodeRegistryRecord, scopeAsOf time.Time) error {
	if !validRegistryFingerprint(record.PolicyFingerprint) || !validRegistryFingerprint(record.LastObservationFingerprint) {
		return fmt.Errorf("invalid alert episode registry audit fingerprint at record %d", recordIndex)
	}
	if record.LastEscalationFingerprint != "" && !validRegistryFingerprint(record.LastEscalationFingerprint) {
		return fmt.Errorf("invalid alert episode registry escalation fingerprint at record %d", recordIndex)
	}
	if !risk.ValidAlertCode(record.ProducerDecisionReason) || !risk.ValidAlertCode(record.RegistryDecisionReason) {
		return fmt.Errorf("invalid alert episode registry decision reason at record %d", recordIndex)
	}
	if record.LastSourceObservedAt.IsZero() || record.LastSourceObservedAt.After(scopeAsOf) {
		return fmt.Errorf("invalid alert episode registry source timestamp at record %d", recordIndex)
	}
	return nil
}

func decodeAlertEpisodeRegistryDocument(raw []byte) (alertEpisodeRegistryDocument, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	var document alertEpisodeRegistryDocument
	if err := decoder.Decode(&document); err != nil {
		return alertEpisodeRegistryDocument{}, err
	}
	if err := decoder.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		if err == nil {
			return alertEpisodeRegistryDocument{}, errors.New("alert episode registry contains trailing JSON")
		}
		return alertEpisodeRegistryDocument{}, err
	}
	return document, nil
}

func alertEpisodeObservationFingerprint(observation EpisodeObservation) (string, error) {
	raw, err := json.Marshal(struct {
		EpisodeKey             string                    `json:"episode_key"`
		Source                 rpc.AlertSource           `json:"source"`
		Kind                   rpc.AlertKind             `json:"kind"`
		PresentationCode       rpc.AlertPresentationCode `json:"presentation_code"`
		Active                 bool                      `json:"active"`
		EscalationFingerprint  string                    `json:"escalation_fingerprint,omitempty"`
		Severity               rpc.AlertSeverity         `json:"severity"`
		EvidenceFingerprint    string                    `json:"evidence_fingerprint"`
		EvidenceHealth         rpc.AlertEvidenceHealth   `json:"evidence_health"`
		Destination            rpc.AlertDestination      `json:"destination"`
		EvidenceAsOf           time.Time                 `json:"evidence_as_of"`
		ObservedAt             time.Time                 `json:"observed_at"`
		PolicyFingerprint      string                    `json:"policy_fingerprint"`
		ProducerDecisionReason string                    `json:"producer_decision_reason"`
	}{
		EpisodeKey: observation.EpisodeKey, Source: observation.Source, Kind: observation.Kind,
		PresentationCode: observation.PresentationCode,
		Active:           observation.Active, EscalationFingerprint: observation.EscalationFingerprint,
		Severity:            observation.Severity,
		EvidenceFingerprint: observation.EvidenceFingerprint, EvidenceHealth: observation.EvidenceHealth,
		Destination: observation.Destination, EvidenceAsOf: observation.EvidenceAsOf,
		ObservedAt: observation.ObservedAt, PolicyFingerprint: observation.PolicyFingerprint,
		ProducerDecisionReason: observation.ProducerDecisionReason,
	})
	if err != nil {
		return "", fmt.Errorf("fingerprint alert episode observation: %w", err)
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}

// validRegistryFingerprint reports whether value is a well-formed sha256
// fingerprint.
func validRegistryFingerprint(value string) bool {
	return stateio.ValidSHA256Fingerprint(value)
}

func cloneAlertCoverage(in rpc.AlertCoverage) rpc.AlertCoverage {
	out := in
	out.ExpectedSources = make([]rpc.AlertSource, len(in.ExpectedSources))
	copy(out.ExpectedSources, in.ExpectedSources)
	out.CoveredSources = make([]rpc.AlertSource, len(in.CoveredSources))
	copy(out.CoveredSources, in.CoveredSources)
	return out
}

func cloneAlertSources(in []rpc.AlertSource) []rpc.AlertSource {
	out := make([]rpc.AlertSource, len(in))
	copy(out, in)
	return out
}

func findAlertEpisodeScope(scopes []alertEpisodeRegistryScopeDocument, authorityScope string) (alertEpisodeRegistryScopeDocument, bool) {
	for _, scopeDocument := range scopes {
		if scopeDocument.AuthorityScope == authorityScope {
			return scopeDocument, true
		}
	}
	return alertEpisodeRegistryScopeDocument{}, false
}

func cloneAlertEpisodeScopeDocument(in alertEpisodeRegistryScopeDocument) alertEpisodeRegistryScopeDocument {
	out := in
	out.Coverage = cloneAlertCoverage(in.Coverage)
	out.SourceStates = make([]alertEpisodeRegistrySourceState, len(in.SourceStates))
	copy(out.SourceStates, in.SourceStates)
	out.Metrics.Sources = make([]alertShadowDurableSourceMeasurements, len(in.Metrics.Sources))
	copy(out.Metrics.Sources, in.Metrics.Sources)
	out.Episodes = make([]alertEpisodeRegistryRecord, len(in.Episodes))
	copy(out.Episodes, in.Episodes)
	return out
}

func cloneAlertEpisodeRegistryDocument(in alertEpisodeRegistryDocument) alertEpisodeRegistryDocument {
	out := in
	out.Scopes = make([]alertEpisodeRegistryScopeDocument, len(in.Scopes))
	for i := range in.Scopes {
		out.Scopes[i] = cloneAlertEpisodeScopeDocument(in.Scopes[i])
	}
	if in.LegacyUnscoped != nil {
		legacy := *in.LegacyUnscoped
		legacy.Document = append(json.RawMessage(nil), in.LegacyUnscoped.Document...)
		out.LegacyUnscoped = &legacy
	}
	return out
}

func mergeAlertEpisodeSourceStates(scopeDocument *alertEpisodeRegistryScopeDocument, updates []alertEpisodeRegistrySourceState) {
	if len(updates) == 0 {
		if scopeDocument.SourceStates == nil {
			scopeDocument.SourceStates = []alertEpisodeRegistrySourceState{}
		}
		return
	}
	bySource := make(map[rpc.AlertSource]alertEpisodeRegistrySourceState, len(scopeDocument.SourceStates)+len(updates))
	for _, state := range scopeDocument.SourceStates {
		state.DuplicateCandidates = 0
		bySource[state.Source] = state
	}
	for _, state := range updates {
		persisted := state
		persisted.DuplicateCandidates = 0
		bySource[state.Source] = persisted
	}
	scopeDocument.SourceStates = scopeDocument.SourceStates[:0]
	for _, state := range bySource {
		scopeDocument.SourceStates = append(scopeDocument.SourceStates, state)
	}
	sort.Slice(scopeDocument.SourceStates, func(i, j int) bool {
		return scopeDocument.SourceStates[i].Source < scopeDocument.SourceStates[j].Source
	})
}

func alertEpisodeOpportunitySet(evaluation EpisodeEvaluation) map[rpc.AlertSource]struct{} {
	sources := evaluation.OpportunitySources
	if sources == nil {
		// Direct lifecycle tests and legacy internal callers predate explicit
		// producer opportunities. Treat their declared expected universe as the
		// opportunity boundary; production composer calls always pass a precise
		// non-nil set.
		sources = evaluation.Coverage.ExpectedSources
	}
	out := make(map[rpc.AlertSource]struct{}, len(sources))
	for _, source := range sources {
		out[source] = struct{}{}
	}
	return out
}

func newAlertShadowDurableSourceMeasurements() []alertShadowDurableSourceMeasurements {
	out := make([]alertShadowDurableSourceMeasurements, 0, len(alertShadowExpectedSources))
	for _, source := range alertShadowExpectedSources {
		out = append(out, alertShadowDurableSourceMeasurements{Source: source})
	}
	return out
}

func alertShadowDurableSourceMetric(metrics *alertShadowDurableMetrics, source rpc.AlertSource) *alertShadowSourceMetrics {
	for i := range metrics.Sources {
		if metrics.Sources[i].Source == source {
			return &metrics.Sources[i].Measurements
		}
	}
	return nil
}

func applyAlertShadowEvaluationMetrics(scopeDocument *alertEpisodeRegistryScopeDocument, before alertEpisodeRegistryScopeDocument, evaluation EpisodeEvaluation, decisions []alertEpisodeDecision) {
	metrics := &scopeDocument.Metrics
	if metrics.Sources == nil {
		metrics.Sources = newAlertShadowDurableSourceMeasurements()
	}
	metrics.AsOf = evaluation.AsOf.UTC()
	metrics.Evaluations++
	metrics.RegistryApplyFailures += evaluation.PendingApplyFailures
	metrics.LastErrorCode = ""

	covered := make(map[rpc.AlertSource]struct{}, len(evaluation.Coverage.CoveredSources))
	for _, source := range evaluation.Coverage.CoveredSources {
		covered[source] = struct{}{}
	}
	activeCounts := make(map[rpc.AlertSource]uint64)
	for _, observation := range evaluation.Observations {
		if observation.Active {
			activeCounts[observation.Source]++
		}
	}
	stateBySource := make(map[rpc.AlertSource]alertEpisodeRegistrySourceState, len(evaluation.SourceStates))
	for _, state := range evaluation.SourceStates {
		stateBySource[state.Source] = state
	}
	for source := range alertEpisodeOpportunitySet(evaluation) {
		metric := alertShadowDurableSourceMetric(metrics, source)
		if metric == nil {
			continue
		}
		metric.Evaluations++
		if _, ok := covered[source]; ok {
			metric.CoveredEvaluations++
		} else {
			metric.CoverageFailures++
		}
		if count := activeCounts[source]; count > 0 {
			metric.ActiveEvaluations++
			metric.ActiveObservations += count
		}
		if state, ok := stateBySource[source]; ok {
			metric.DuplicateCandidates += state.DuplicateCandidates
			if !state.InputAsOf.IsZero() {
				delay := max(evaluation.AsOf.Sub(state.InputAsOf), 0)
				metric.TimeToObserveSamples++
				metric.TimeToObserveTotal += delay
				if delay > metric.TimeToObserveMax {
					metric.TimeToObserveMax = delay
				}
			}
			if state.Status == alertShadowStatusStale {
				metric.StaleSuppressions++
			}
		}
	}

	beforeRecords := make(map[string]alertEpisodeRegistryRecord, len(before.Episodes))
	for _, record := range before.Episodes {
		beforeRecords[record.EpisodeKey] = record
	}
	for _, decision := range decisions {
		metric := alertShadowDurableSourceMetric(metrics, decision.Source)
		if metric == nil {
			continue
		}
		switch decision.Action {
		case alertDecisionOpened:
			metric.EpisodesOpened++
		case alertDecisionReopened:
			metric.EpisodesReopened++
		case alertDecisionEscalated:
			metric.EpisodesEscalated++
		case alertDecisionRecovered:
			metric.EpisodesRecovered++
		case alertDecisionRefreshedActive:
			if prior, ok := beforeRecords[decision.EpisodeKey]; ok {
				if prior.EvidenceFingerprint == decision.EvidenceFingerprint {
					metric.RepeatedActive++
				} else {
					metric.ActiveEvidenceChurn++
				}
			}
		}
	}
}

func applyAlertShadowCursor(scopeDocument *alertEpisodeRegistryScopeDocument, kind string, cursor alertShadowInputCursor) {
	switch kind {
	case alertShadowCursorStress:
		scopeDocument.Cursors.Stress = cursor
	case alertShadowCursorNudges:
		scopeDocument.Cursors.Nudges = cursor
	case alertShadowCursorRegime:
		scopeDocument.Cursors.Regime = cursor
	case alertShadowCursorRulebook:
		scopeDocument.Cursors.Rulebook = cursor
	case alertShadowCursorProtection:
		scopeDocument.Cursors.Protection = cursor
	case alertShadowCursorOrderIntegrity:
		scopeDocument.Cursors.OrderIntegrity = cursor
	case alertShadowCursorDataHealth:
		scopeDocument.Cursors.DataHealth = cursor
	}
}

func validateAlertShadowInputCursor(cursor alertShadowInputCursor) error {
	if cursor.AsOf.IsZero() || !validRegistryFingerprint(cursor.Fingerprint) {
		return errors.New("alert registry input cursor is invalid")
	}
	return nil
}

func validateAlertShadowInputCursorOptional(cursor alertShadowInputCursor) error {
	if cursor.AsOf.IsZero() && cursor.Fingerprint == "" {
		return nil
	}
	return validateAlertShadowInputCursor(cursor)
}

func validateAlertShadowDurableMetrics(metrics alertShadowDurableMetrics, documentAsOf time.Time) error {
	if metrics.Sources == nil || len(metrics.Sources) != len(alertShadowExpectedSources) {
		return errors.New("commissioning metrics require the fixed source universe")
	}
	if !metrics.AsOf.IsZero() && metrics.AsOf.After(documentAsOf) {
		return errors.New("commissioning metrics timestamp is after document")
	}
	if metrics.LastErrorCode != "" && !risk.ValidAlertCode(metrics.LastErrorCode) {
		return errors.New("commissioning metrics last error code is invalid")
	}
	for i, row := range metrics.Sources {
		if row.Source != alertShadowExpectedSources[i] {
			return errors.New("commissioning metrics source universe is not canonical")
		}
		measurement := row.Measurements
		if measurement.TimeToObserveTotal < 0 || measurement.TimeToObserveMax < 0 {
			return errors.New("commissioning metrics contain negative latency")
		}
		if measurement.TimeToObserveSamples == 0 && (measurement.TimeToObserveTotal != 0 || measurement.TimeToObserveMax != 0) {
			return errors.New("commissioning metrics latency has no samples")
		}
		if measurement.TimeToObserveSamples > 0 && measurement.TimeToObserveMax > measurement.TimeToObserveTotal {
			return errors.New("commissioning metrics maximum latency exceeds total")
		}
	}
	return nil
}
