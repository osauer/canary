// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

const (
	alertShadowStatusNotObserved = "not_observed"
	alertShadowStatusCurrent     = "current"
	StatusPartial                = "partial"
	alertShadowStatusStale       = "stale"
	alertShadowStatusUnavailable = "unavailable"
	alertShadowStatusError       = "error"

	alertShadowReasonNotObserved                   = "not_observed"
	alertShadowReasonCurrent                       = "current"
	alertShadowReasonMissingRelevanceStamp         = "missing_relevance_stamp"
	alertShadowReasonInputHealthNotOK              = "input_health_not_ok"
	alertShadowReasonSourceHealthMissing           = "source_health_missing"
	alertShadowReasonSourceHealthIncomplete        = "source_health_incomplete"
	alertShadowReasonSourceHealthStale             = "source_health_stale"
	alertShadowReasonSourceHealthUnavailable       = "source_health_unavailable"
	alertShadowReasonSourceHealthError             = "source_health_error"
	alertShadowReasonSourceTimeInvalid             = "source_time_invalid"
	ReasonEvidenceFingerprintInvalid               = "evidence_fingerprint_invalid"
	alertShadowReasonPolicyFingerprintInvalid      = "policy_fingerprint_invalid"
	alertShadowReasonCandidateInvalid              = "candidate_invalid"
	alertShadowReasonSnapshotInvalid               = "snapshot_invalid"
	alertShadowReasonSnapshotInconsistent          = "snapshot_inconsistent"
	alertShadowReasonRuleGapDisclosed              = "rule_gap_disclosed"
	alertShadowReasonHealthUnapproved              = "health_unapproved"
	alertShadowReasonHealthStale                   = "health_stale"
	alertShadowReasonHealthUnavailable             = "health_unavailable"
	alertShadowReasonHealthError                   = "health_error"
	alertShadowReasonHealthTimeInvalid             = "health_time_invalid"
	alertShadowReasonBrokerScopeInvalid            = "broker_scope_invalid"
	alertShadowReasonRegistryApplyFailed           = "registry_apply_failed"
	alertShadowReasonSourceDisabled                = "source_disabled"
	alertShadowReasonConfirmationPending           = "confirmation_pending"
	alertShadowReasonLifecycleDataQuality          = "lifecycle_data_quality"
	alertShadowReasonPortfolioEvidenceStale        = "portfolio_evidence_stale"
	alertShadowReasonPortfolioEvidenceUnavailable  = "portfolio_evidence_unavailable"
	alertShadowDecisionLegacyGateActive            = "legacy_gate_active"
	alertShadowDecisionMarginIndependent           = "margin_cushion_independent"
	alertShadowDecisionNudgeActive                 = "nudge_active"
	alertShadowDecisionRulebookActive              = "rulebook_active"
	alertShadowDecisionOrderIntegrityActive        = "order_integrity_active"
	alertShadowDecisionRegimeActive                = "regime_active"
	alertShadowDecisionProtectionActive            = "protection_active"
	alertShadowDecisionProtectionAutomatic         = "protection_automatic_pending"
	alertShadowDecisionDataHealthActive            = "data_health_active"
	alertShadowDecisionClassifiedClear             = "classified_clear"
	alertShadowDecisionClassifiedNegativeUntrusted = "classified_negative_untrusted"

	alertShadowHumanLabelUnlabelled = "unlabelled"
)

// alertShadowExpectedSources is deliberately fixed. Delivery is not a producer
// and therefore never belongs in the measurement universe.
var alertShadowExpectedSources = [...]rpc.AlertSource{
	rpc.AlertSourceStress,
	rpc.AlertSourceRegime,
	rpc.AlertSourceRulebook,
	rpc.AlertSourceRiskPolicy,
	rpc.AlertSourceProtection,
	rpc.AlertSourceOrderIntegrity,
	rpc.AlertSourceReconciliation,
	rpc.AlertSourceGovernance,
	rpc.AlertSourceDataHealth,
}

var alertShadowNudgeSources = [...]rpc.AlertSource{
	rpc.AlertSourceRiskPolicy,
	rpc.AlertSourceReconciliation,
	rpc.AlertSourceGovernance,
}

const (
	alertShadowCursorStress = "stress"

	// stressEpisodeIdentity is hashed into the portfolio-stress episode key, so
	// it is a persisted lifecycle identity rather than a name. It stays
	// "portfolio_canary" because BuildAlertEpisodeKey is a SHA-256 over its
	// parts: changing this value produces a different key for the same
	// condition, with no way to map an old key to a new one. Every open
	// portfolio-stress episode would be abandoned mid-flight and reopen as a
	// fresh occurrence, re-paging the operator for an alert they already have.
	// It is only ever compared against itself, never displayed.
	stressEpisodeIdentity = "portfolio_canary"
	// marginEpisodeIdentity keys the independent margin-cushion episode.
	// Same persistence rule as stressEpisodeIdentity: never change it.
	marginEpisodeIdentity               = "margin_cushion"
	alertShadowCursorNudges             = "nudges"
	alertShadowCursorRegime             = "regime"
	alertShadowCursorRulebook           = "rulebook"
	alertShadowCursorProtection         = "protection"
	alertShadowCursorOrderIntegrity     = "order_integrity"
	alertShadowCursorDataHealth         = "data_health"
	alertShadowStressSilenceHorizon     = 5 * time.Minute
	alertShadowNudgeSilenceHorizon      = time.Minute
	alertShadowRegimeSilenceHorizon     = 2 * time.Minute
	alertShadowRulebookSilenceHorizon   = 2 * time.Minute
	alertShadowProtectionSilenceHorizon = time.Minute
	alertShadowOrderSilenceHorizon      = 2 * time.Minute
	alertShadowDataHealthSilenceHorizon = time.Minute
	HotPollRefreshInterval              = 30 * time.Second
	alertShadowReasonProducerSilent     = "producer_silent"
	ProtectionOrderUniverseJournaledAPI = string(rpc.AlertAuthorityUniverseJournaledAPIOrders)
	ProtectionOrderSnapshotMaxAge       = time.Minute
)

var alertShadowCanonicalRulebookRows = [...]struct {
	ID     string
	Number int
}{
	{risk.RuleSingleNameExposure, 1},
	{risk.RuleOptionLinePremium, 2},
	{risk.RuleCashSellOnly, 3},
	{risk.RuleExtrinsicBudget, 4},
	{risk.RuleExpiryRunway, 5},
	{risk.RuleCatalystCoverage, 6},
	{risk.RuleOverwriteEarnings, 7},
	{risk.RuleEarningsSizeFreeze, 8},
	{risk.RuleRedOnGreen, 9},
	{risk.RuleWinnerTrim, 10},
	{risk.RuleGreenDayAction, 11},
	{risk.RuleHedgeIntegrity, 12},
	{risk.RuleExitDiscipline, 13},
	{risk.RuleFXExposure, 14},
	{risk.RuleNetExposure, 15},
	{risk.RuleDeltaSwing, 16},
	{risk.RuleClusterStress, 17},
	{risk.RuleLossBudget, 18},
	{risk.RuleMarginHeadroom, 19},
	{risk.RuleEarningsPremiumFreeze, 20},
}

var alertShadowCanonicalRulebookHealth = [...]string{
	"account",
	"positions",
	"earnings",
	"regime_stage",
	"tape",
}

// Composer is the source-neutral candidate producer boundary. It
// has no sender, cooldown, or threshold policy. ObserveRegime applies a
// two-snapshot page hold, and ObserveOrderIntegrity mirrors the established
// two-pass mismatch confirmation. Producers submit already classified typed
// snapshots; the composer maintains source-scoped coverage and lets
// EpisodeRegistry own durable lifecycle identity.
type Composer struct {
	mu       alertProducerMutex
	registry *EpisodeRegistry
	now      func() time.Time
	scopes   map[string]*alertShadowScopeState
	// warnf names a slow observation (lockObservation); nil logs nothing.
	warnf func(format string, args ...any)
}

// alertObservationWarnAfter is how long one observation may wait for the
// producer lock and hold it before the log names both times. An alert commit
// under the broker evidence barrier spends exactly these two, so the barrier's
// hold line and this one together say which of them stalled the reader.
const alertObservationWarnAfter = time.Second

// lockObservation takes the producer lock for one observation of source and
// returns its release. The release logs an observation that waited, or held
// the lock (its registry read and durable write), for
// alertObservationWarnAfter or longer.
func (c *Composer) lockObservation(ctx context.Context, source string) (release func(), err error) {
	began := time.Now()
	if err := c.mu.lockContext(ctx); err != nil {
		if waited := time.Since(began); waited >= alertObservationWarnAfter && c.warnf != nil {
			c.warnf("alert producer: %s observation gave up after waiting %s for the producer", source, waited.Round(time.Millisecond))
		}
		return nil, fmt.Errorf("wait for alert producer: %w", err)
	}
	acquired := time.Now()
	return func() {
		c.mu.Unlock()
		waited, held := acquired.Sub(began), time.Since(acquired)
		if waited+held >= alertObservationWarnAfter && c.warnf != nil {
			c.warnf("alert producer: %s observation waited %s for the producer and held it %s", source, waited.Round(time.Millisecond), held.Round(time.Millisecond))
		}
	}, nil
}

type alertShadowScopeState struct {
	scope              BrokerScope
	sources            map[rpc.AlertSource]SourceBatch
	lastStress         alertShadowInputCursor
	lastNudges         alertShadowInputCursor
	lastRegime         alertShadowInputCursor
	lastRulebook       alertShadowInputCursor
	lastProtection     alertShadowInputCursor
	lastOrderIntegrity alertShadowInputCursor
	lastDataHealth     alertShadowInputCursor
	// regimePagePrev is the page rank (RegimePageRank) of the last
	// regime observation that could be read, for the two-snapshot hold. It
	// is in memory only and decides only whether a NEW episode may open: an
	// episode the registry already holds satisfies the hold from that
	// durable record, so a restart cannot close and reopen it.
	regimePagePrev       int
	orderConfirmations   map[string]struct{}
	pendingApplyFailures uint64
	applied              bool
}

type alertShadowInputCursor struct {
	AsOf        time.Time `json:"as_of,omitzero"`
	Fingerprint string    `json:"fingerprint,omitempty"`
}

// BrokerScope is a validated, normalized account/mode authority
// value. Raw parts exist only in memory and enter BuildAlertEpisodeKey; only
// the helper's opaque digest is persisted.
type BrokerScope struct {
	account   string
	mode      string
	authority string
}

// NudgeInput binds candidates, the exact constitution authority,
// and durable nudge-store health captured by one daemon composition call.
// Callers must not assemble these fields via independent later reads.
type NudgeInput struct {
	Snapshot          rpc.NudgesSnapshotResult
	PolicyFingerprint rpc.Fingerprint
	StoreHealth       rpc.NudgeInputHealth
	Scope             BrokerScope
}

// ProtectionInput binds the complete, unfiltered protection
// ledger to the portfolio-stream receipt that makes a negative trustworthy.
// General partial or unprotected rows are context only under the v1 producer
// policy; only orphaned and reconciliation-required facts are active.
type ProtectionInput struct {
	AsOf         time.Time
	EvidenceAsOf time.Time
	Status       string
	// StatusArm names the first condition behind an unavailable Status, for
	// transition logging only; it never reaches the mapper or a wire contract.
	StatusArm             string
	Summary               rpc.ProtectionCoverageSummary
	Scope                 BrokerScope
	OrderSnapshotAsOf     time.Time
	OrderSnapshotComplete bool
	OrderUniverse         string
	// Automatic lists the pending pre-authorised submission records in
	// scope. Each becomes one act-severity episode: the phone notice that
	// precedes the daemon placing the order. No symbol or quantity travels
	// here; the notice names the bucket and the Protection row holds the rest.
	Automatic []AutomaticNotice
}

// GatewayPhase is the connection state a data-health evaluation was made in.
type GatewayPhase string

const (
	GatewayConnecting GatewayPhase = "connecting"
	GatewayFailed     GatewayPhase = "failed"
	GatewayReady      GatewayPhase = "ready"
)

// DataHealthInput is one complete status.health evaluation. AsOf
// is the daemon observation time, not an upstream data timestamp: absence and
// failed due work can therefore remain distinct without fabricating evidence.
type DataHealthInput struct {
	AsOf                  time.Time
	Health                rpc.HealthResult
	Scope                 BrokerScope
	GatewayPhase          GatewayPhase
	ProposalsExpected     bool
	OpportunitiesExpected bool
}

// SourceBatch is one source's complete evaluation: how far it can be trusted,
// how long it stays fresh, and the conditions it observed.
type SourceBatch struct {
	Source                      rpc.AlertSource
	Status                      string
	Reason                      string
	AuthorityUniverse           rpc.AlertAuthorityUniverse
	InputAsOf                   time.Time
	ObservedAt                  time.Time
	EvidenceAsOf                time.Time
	EvidenceHealth              rpc.AlertEvidenceHealth
	FreshUntil                  time.Time
	PolicyFingerprint           string
	NegativeEvidenceFingerprint string
	NegativeSeverity            rpc.AlertSeverity
	NegativeDestination         rpc.AlertDestination
	Scope                       BrokerScope
	Covered                     bool
	NegativeReady               bool
	// MarginEvidenceObserved reports whether a stress batch carried any
	// margin-cushion evidence (margin signals or observed cushion values).
	// When false, the synthesized source-level negative must not recover
	// the margin-safety episode: an unobserved cushion is an omission,
	// never evidence that the account is safe.
	MarginEvidenceObserved bool
	DuplicateCandidates    uint64
	Observations           []EpisodeObservation
	// UncoveredRules lists canonical rulebook rule IDs whose per-rule coverage
	// failed this cycle (unknown row, or an evaluated row resting on a not-ok
	// relevant input). The source stays covered with these gaps disclosed;
	// rule IDs are policy vocabulary, never account or candidate identity.
	UncoveredRules []string
	// NegativeHold carries the episode keys whose absence-of-observation proves
	// nothing this cycle because their rule is uncovered. The negative for a
	// held episode is emitted with non-current evidence so the registry retains
	// it instead of recovering on ignorance.
	NegativeHold map[string]struct{}
}

// alertShadowStatusReport is the producer operational view. Counts are
// descriptive registry measurements only: human precision and recall stay
// explicitly unlabelled until an operator supplies outcome labels.
type alertShadowStatusReport struct {
	AsOf                  time.Time                 `json:"as_of,omitzero"`
	ExpectedSources       []rpc.AlertSource         `json:"expected_sources"`
	Evaluations           uint64                    `json:"evaluations"`
	RegistryApplyFailures uint64                    `json:"registry_apply_failures"`
	Equivocations         uint64                    `json:"equivocations"`
	LastErrorCode         string                    `json:"last_error_code,omitempty"`
	HumanPrecision        string                    `json:"human_precision"`
	HumanRecall           string                    `json:"human_recall"`
	Sources               []alertShadowSourceStatus `json:"sources"`
}

type alertShadowSourceStatus struct {
	Source            rpc.AlertSource            `json:"source"`
	Status            string                     `json:"status"`
	Reason            string                     `json:"reason"`
	AuthorityUniverse rpc.AlertAuthorityUniverse `json:"authority_universe,omitempty"`
	InputAsOf         time.Time                  `json:"input_as_of,omitzero"`
	ObservedAt        time.Time                  `json:"observed_at,omitzero"`
	Covered           bool                       `json:"covered"`
	UncoveredRules    []string                   `json:"uncovered_rules,omitempty"`
	Active            int                        `json:"active_candidates"`
	Measurements      alertShadowSourceMetrics   `json:"measurements"`
}

type alertShadowSourceMetrics struct {
	Evaluations          uint64        `json:"evaluations"`
	CoveredEvaluations   uint64        `json:"covered_evaluations"`
	ActiveEvaluations    uint64        `json:"active_evaluations"`
	ActiveObservations   uint64        `json:"active_observations"`
	EpisodesOpened       uint64        `json:"episodes_opened"`
	EpisodesEscalated    uint64        `json:"episodes_escalated"`
	EpisodesRecovered    uint64        `json:"episodes_recovered"`
	EpisodesReopened     uint64        `json:"episodes_reopened"`
	DuplicateInputs      uint64        `json:"duplicate_inputs"`
	DuplicateCandidates  uint64        `json:"duplicate_candidates"`
	RepeatedActive       uint64        `json:"repeated_active_observations"`
	ActiveEvidenceChurn  uint64        `json:"active_evidence_revisions"`
	Equivocations        uint64        `json:"equivocations"`
	StaleSuppressions    uint64        `json:"stale_suppressions"`
	CoverageFailures     uint64        `json:"coverage_failures"`
	TimeToObserveSamples uint64        `json:"time_to_observe_samples"`
	TimeToObserveTotal   time.Duration `json:"time_to_observe_total"`
	TimeToObserveMax     time.Duration `json:"time_to_observe_max"`
}

// NewComposer returns a composer that records episodes in registry.
func NewComposer(registry *EpisodeRegistry) *Composer {
	return &Composer{registry: registry, now: time.Now, scopes: make(map[string]*alertShadowScopeState)}
}

func defaultAlertShadowSources(scope BrokerScope) map[rpc.AlertSource]SourceBatch {
	out := make(map[rpc.AlertSource]SourceBatch, len(alertShadowExpectedSources))
	for _, source := range alertShadowExpectedSources {
		batch := SourceBatch{
			Source: source, Status: alertShadowStatusNotObserved, Reason: alertShadowReasonNotObserved,
			EvidenceHealth: rpc.AlertEvidenceUnavailable, Scope: scope, Observations: []EpisodeObservation{},
		}
		if source == rpc.AlertSourceProtection {
			batch.AuthorityUniverse = rpc.AlertAuthorityUniverseJournaledAPIOrders
		}
		out[source] = batch
	}
	return out
}

// NewBrokerScope binds alert evidence to one account and trading mode. It
// refuses a scope without a concrete account and a paper or live mode.
func NewBrokerScope(scope stateio.BrokerScope) (BrokerScope, error) {
	if !brokerScopeConcrete(scope) {
		return BrokerScope{}, errors.New("alert producer broker scope is not concrete")
	}
	account := strings.ToUpper(strings.TrimSpace(scope.Account))
	mode := strings.ToLower(strings.TrimSpace(scope.Mode))
	authority, err := rpc.BuildAlertAuthorityScope(strings.ToUpper(strings.TrimSpace(scope.KeyAccount())), mode)
	if err != nil {
		return BrokerScope{}, err
	}
	return BrokerScope{account: account, mode: mode, authority: authority}, nil
}

func (scope BrokerScope) valid() bool {
	return scope.account != "" && brokerScopeConcrete(stateio.BrokerScope{Account: scope.account, Mode: scope.mode}) &&
		rpc.ValidateAlertAuthorityScope(scope.authority) == nil
}

func (c *Composer) scopeStateLocked(scope BrokerScope) (*alertShadowScopeState, error) {
	if state := c.scopes[scope.authority]; state != nil {
		return state, nil
	}
	state := &alertShadowScopeState{scope: scope, sources: defaultAlertShadowSources(scope), orderConfirmations: make(map[string]struct{})}
	durable, ok, err := c.registry.scopeState(scope.authority)
	if err != nil {
		return nil, err
	}
	if ok {
		state.lastStress, state.lastNudges = durable.Cursors.Stress, durable.Cursors.Nudges
		state.lastRegime, state.lastRulebook = durable.Cursors.Regime, durable.Cursors.Rulebook
		state.lastProtection, state.lastOrderIntegrity = durable.Cursors.Protection, durable.Cursors.OrderIntegrity
		state.lastDataHealth = durable.Cursors.DataHealth
		for _, sourceState := range durable.SourceStates {
			batch := state.sources[sourceState.Source]
			batch.Status, batch.Reason = sourceState.Status, sourceState.Reason
			batch.InputAsOf, batch.ObservedAt, batch.EvidenceAsOf = sourceState.InputAsOf, sourceState.ObservedAt, sourceState.EvidenceAsOf
			batch.EvidenceHealth, batch.FreshUntil = sourceState.EvidenceHealth, sourceState.FreshUntil
			// Coverage is current-process knowledge. Durable producer evidence
			// remains available for audit and active-episode retention, but restart
			// cannot resurrect a trustworthy negative or omission boundary before
			// this process observes the source again.
			batch.Covered = false
			if sourceState.Covered {
				batch.Status, batch.Reason = alertShadowStatusNotObserved, alertShadowReasonNotObserved
				batch.EvidenceHealth = rpc.AlertEvidenceUnavailable
			}
			state.sources[sourceState.Source] = batch
		}
	}
	c.scopes[scope.authority] = state
	return state, nil
}

// ObserveStress consumes the daemon-authored Stress result. Eligibility is the
// existing legacy occurrence gate exactly, including its nil-relevance
// fail-open for positives. A missing relevance stamp can never authorize a
// negative or source coverage.
func (c *Composer) ObserveStress(ctx context.Context, scope BrokerScope, result rpc.StressResult) (rpc.AlertCandidateSnapshot, error) {
	if c == nil || c.registry == nil || ctx == nil {
		return rpc.AlertCandidateSnapshot{}, errors.New("alert producer is unavailable")
	}
	if result.AsOf.IsZero() || !scope.valid() {
		return rpc.AlertCandidateSnapshot{}, errors.New(alertShadowReasonBrokerScopeInvalid)
	}
	inputFingerprint, err := alertShadowStressInputFingerprint(scope, result)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}

	release, err := c.lockObservation(ctx, "Stress")
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	defer release()
	state, err := c.scopeStateLocked(scope)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	observedAt, err := c.observationTimeLocked(result.AsOf)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	if snapshot, handled, err := c.handleInputCursorLocked(ctx, state, &state.lastStress, result.AsOf, inputFingerprint, []rpc.AlertSource{rpc.AlertSourceStress}, observedAt); handled {
		return snapshot, err
	}
	previous := state.sources[rpc.AlertSourceStress]
	state.sources[rpc.AlertSourceStress] = alertShadowMapStress(scope, result, observedAt)
	cursor := alertShadowInputCursor{AsOf: result.AsOf.UTC(), Fingerprint: inputFingerprint}
	snapshot, err := c.applyLocked(ctx, state, observedAt, []rpc.AlertSource{rpc.AlertSourceStress}, alertShadowCursorStress, cursor)
	if err != nil {
		state.sources[rpc.AlertSourceStress] = previous
		c.recordApplyFailureLocked(ctx, state, observedAt)
		return rpc.AlertCandidateSnapshot{}, err
	}
	state.lastStress = cursor
	return snapshot, nil
}

// ObserveNudges splits the canonical Nudge snapshot into three non-overlapping
// producer owners. input.PolicyFingerprint must be the current constitution
// semantic fingerprint, not candidate copy or rendered text.
func (c *Composer) ObserveNudges(ctx context.Context, input NudgeInput) (rpc.AlertCandidateSnapshot, error) {
	if c == nil || c.registry == nil || ctx == nil {
		return rpc.AlertCandidateSnapshot{}, errors.New("alert producer is unavailable")
	}
	result := input.Snapshot
	if result.AsOf.IsZero() || !input.Scope.valid() {
		return rpc.AlertCandidateSnapshot{}, errors.New(alertShadowReasonBrokerScopeInvalid)
	}
	inputFingerprint, err := alertShadowNudgeInputFingerprint(input)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}

	release, err := c.lockObservation(ctx, "Nudges")
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	defer release()
	state, err := c.scopeStateLocked(input.Scope)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	observedAt, err := c.observationTimeLocked(result.AsOf)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	if snapshot, handled, err := c.handleInputCursorLocked(ctx, state, &state.lastNudges, result.AsOf, inputFingerprint, alertShadowNudgeSources[:], observedAt); handled {
		return snapshot, err
	}
	batches, duplicateCandidates, mapErr := alertShadowMapNudges(input, observedAt)
	if mapErr != nil {
		if dispositionErr := c.registry.RecordInputDisposition(ctx, input.Scope.authority, observedAt, alertShadowNudgeSources[:], alertShadowDispositionEquivocation); dispositionErr != nil {
			return rpc.AlertCandidateSnapshot{}, errors.Join(mapErr, dispositionErr)
		}
		snapshot, snapshotErr := c.currentSnapshotLocked(input.Scope)
		return snapshot, errors.Join(mapErr, snapshotErr)
	}
	previous := make(map[rpc.AlertSource]SourceBatch, len(alertShadowNudgeSources))
	for _, source := range alertShadowNudgeSources {
		previous[source] = state.sources[source]
		batch := batches[source]
		batch.DuplicateCandidates = duplicateCandidates[source]
		state.sources[source] = batch
	}
	cursor := alertShadowInputCursor{AsOf: result.AsOf.UTC(), Fingerprint: inputFingerprint}
	snapshot, err := c.applyLocked(ctx, state, observedAt, alertShadowNudgeSources[:], alertShadowCursorNudges, cursor)
	if err != nil {
		for _, source := range alertShadowNudgeSources {
			state.sources[source] = previous[source]
		}
		c.recordApplyFailureLocked(ctx, state, observedAt)
		return rpc.AlertCandidateSnapshot{}, err
	}
	state.lastNudges = cursor
	return snapshot, nil
}

// ObserveRegime consumes the validated daemon-served last-good snapshot. Its
// cursor uses the evaluation time rather than the retained market-data as_of:
// authority health can become stale while the same semantic last-good remains
// served, and that transition must not be misclassified as timestamp
// equivocation. Only confirmed stress at act severity and panic at act or
// urgent severity are active under the producer policy; early warning and
// data_quality are never active.
func (c *Composer) ObserveRegime(ctx context.Context, scope BrokerScope, result rpc.RegimeSnapshotResult) (rpc.AlertCandidateSnapshot, error) {
	if c == nil || c.registry == nil || ctx == nil {
		return rpc.AlertCandidateSnapshot{}, errors.New("alert producer is unavailable")
	}
	if result.AsOf.IsZero() || !scope.valid() {
		return rpc.AlertCandidateSnapshot{}, errors.New(alertShadowReasonBrokerScopeInvalid)
	}
	inputFingerprint, err := alertShadowRegimeInputFingerprint(scope, result)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}

	release, err := c.lockObservation(ctx, "Regime")
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	defer release()
	state, err := c.scopeStateLocked(scope)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	observedAt, err := c.observationTimeLocked(result.AsOf)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	if snapshot, handled, err := c.handleUnchangedInputThrottleLocked(state, &state.lastRegime, inputFingerprint,
		[]rpc.AlertSource{rpc.AlertSourceRegime}, observedAt, HotPollRefreshInterval); handled {
		return snapshot, err
	}
	if snapshot, handled, err := c.handleInputCursorLocked(ctx, state, &state.lastRegime, observedAt, inputFingerprint, []rpc.AlertSource{rpc.AlertSourceRegime}, observedAt); handled {
		return snapshot, err
	}
	previousSeverity, err := c.activeSourceSeverityLocked(scope, rpc.AlertSourceRegime, observedAt)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	// Two-snapshot hold: a confirmed-stress act state pages only when the
	// PREVIOUS readable regime observation was already page-worthy; panic
	// pages immediately. An episode that already paged has served its hold:
	// the registry's own record of it (previousSeverity) satisfies it, across
	// a daemon restart as within one process. Without that, the first
	// snapshot after a restart read as a calm one, closed the episode and
	// reopened it one snapshot later as a second push.
	pageRank := RegimePageRank(result.Lifecycle)
	heldOK := pageRank == 2 || (pageRank == 1 && (state.regimePagePrev >= 1 || previousSeverity != ""))
	previous := state.sources[rpc.AlertSourceRegime]
	batch := alertShadowMapRegime(scope, result, observedAt, previousSeverity, heldOK)
	state.sources[rpc.AlertSourceRegime] = batch
	cursor := alertShadowInputCursor{AsOf: observedAt.UTC(), Fingerprint: inputFingerprint}
	snapshot, err := c.applyLocked(ctx, state, observedAt, []rpc.AlertSource{rpc.AlertSourceRegime}, alertShadowCursorRegime, cursor)
	if err != nil {
		state.sources[rpc.AlertSourceRegime] = previous
		c.recordApplyFailureLocked(ctx, state, observedAt)
		return rpc.AlertCandidateSnapshot{}, err
	}
	state.lastRegime = cursor
	// Only a reading counts against the hold. A snapshot the producer could
	// not read as current evidence (data_quality, stale or missing sources)
	// proves neither stress nor calm, so it leaves the count where it was;
	// a page-worthy stage always counts, read on partial evidence or not.
	if pageRank > 0 || batch.Covered {
		state.regimePagePrev = pageRank
	}
	return snapshot, nil
}

// ObserveRulebook consumes the complete, unfiltered daemon rulebook result.
// The rulebook already owns every threshold and row classification; this
// adapter only projects watch/act facts into the source-neutral lifecycle.
// Degraded inputs may retain an active breach but can never authorize a clear.
func (c *Composer) ObserveRulebook(ctx context.Context, scope BrokerScope, result rpc.RulesResult) (rpc.AlertCandidateSnapshot, error) {
	if c == nil || c.registry == nil || ctx == nil {
		return rpc.AlertCandidateSnapshot{}, errors.New("alert producer is unavailable")
	}
	if result.AsOf.IsZero() || !scope.valid() {
		return rpc.AlertCandidateSnapshot{}, errors.New(alertShadowReasonBrokerScopeInvalid)
	}
	inputFingerprint, err := alertShadowRulebookInputFingerprint(scope, result)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}

	release, err := c.lockObservation(ctx, "Rulebook")
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	defer release()
	state, err := c.scopeStateLocked(scope)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	observedAt, err := c.observationTimeLocked(result.AsOf)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	if snapshot, handled, err := c.handleInputCursorLocked(ctx, state, &state.lastRulebook, result.AsOf, inputFingerprint, []rpc.AlertSource{rpc.AlertSourceRulebook}, observedAt); handled {
		return snapshot, err
	}
	previous := state.sources[rpc.AlertSourceRulebook]
	state.sources[rpc.AlertSourceRulebook] = MapRulebook(scope, result, observedAt)
	cursor := alertShadowInputCursor{AsOf: result.AsOf.UTC(), Fingerprint: inputFingerprint}
	snapshot, err := c.applyLocked(ctx, state, observedAt, []rpc.AlertSource{rpc.AlertSourceRulebook}, alertShadowCursorRulebook, cursor)
	if err != nil {
		state.sources[rpc.AlertSourceRulebook] = previous
		c.recordApplyFailureLocked(ctx, state, observedAt)
		return rpc.AlertCandidateSnapshot{}, err
	}
	state.lastRulebook = cursor
	return snapshot, nil
}

// ObserveProtection consumes a complete, unfiltered protection ledger plus
// the matching portfolio-stream receipt. The v1 producer policy opens
// only orphaned-order and reconciliation-required episodes. Partial and
// unprotected rows remain visible context and are authoritative negatives for
// this deliberately narrow producer; no universal stop obligation is implied.
func (c *Composer) ObserveProtection(ctx context.Context, input ProtectionInput) (rpc.AlertCandidateSnapshot, error) {
	if c == nil || c.registry == nil || ctx == nil {
		return rpc.AlertCandidateSnapshot{}, errors.New("alert producer is unavailable")
	}
	if input.AsOf.IsZero() || !input.Scope.valid() {
		return rpc.AlertCandidateSnapshot{}, errors.New(alertShadowReasonBrokerScopeInvalid)
	}
	inputFingerprint, err := alertShadowProtectionInputFingerprint(input)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}

	release, err := c.lockObservation(ctx, "Protection")
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	defer release()
	state, err := c.scopeStateLocked(input.Scope)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	observedAt, err := c.observationTimeLocked(input.AsOf)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	if snapshot, handled, err := c.handleUnchangedInputThrottleLocked(state, &state.lastProtection, inputFingerprint,
		[]rpc.AlertSource{rpc.AlertSourceProtection}, observedAt, HotPollRefreshInterval); handled {
		return snapshot, err
	}
	if snapshot, handled, err := c.handleInputCursorLocked(ctx, state, &state.lastProtection, input.AsOf, inputFingerprint, []rpc.AlertSource{rpc.AlertSourceProtection}, observedAt); handled {
		return snapshot, err
	}
	previous := state.sources[rpc.AlertSourceProtection]
	state.sources[rpc.AlertSourceProtection] = MapProtection(input, observedAt)
	cursor := alertShadowInputCursor{AsOf: input.AsOf.UTC(), Fingerprint: inputFingerprint}
	snapshot, err := c.applyLocked(ctx, state, observedAt, []rpc.AlertSource{rpc.AlertSourceProtection}, alertShadowCursorProtection, cursor)
	if err != nil {
		state.sources[rpc.AlertSourceProtection] = previous
		c.recordApplyFailureLocked(ctx, state, observedAt)
		return rpc.AlertCandidateSnapshot{}, err
	}
	state.lastProtection = cursor
	return snapshot, nil
}

// ObserveOrderIntegrity mirrors the established two-consecutive-pass mismatch
// gate inside the source-neutral candidate path. The app dispatcher owns
// delivery. A negative is trusted only when the daemon's portfolio stream
// receipts and scoped order journal were current at the same read.
func (c *Composer) ObserveOrderIntegrity(ctx context.Context, scope BrokerScope, input OrderIntegrityInput) (rpc.AlertCandidateSnapshot, error) {
	if c == nil || c.registry == nil || ctx == nil {
		return rpc.AlertCandidateSnapshot{}, errors.New("alert producer is unavailable")
	}
	if input.AsOf.IsZero() || !scope.valid() {
		return rpc.AlertCandidateSnapshot{}, errors.New(alertShadowReasonBrokerScopeInvalid)
	}
	inputFingerprint, err := alertShadowOrderIntegrityInputFingerprint(scope, input)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}

	release, err := c.lockObservation(ctx, "Order Integrity")
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	defer release()
	state, err := c.scopeStateLocked(scope)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	observedAt, err := c.observationTimeLocked(input.AsOf)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	if snapshot, handled, err := c.handleInputCursorLocked(ctx, state, &state.lastOrderIntegrity, input.AsOf, inputFingerprint, []rpc.AlertSource{rpc.AlertSourceOrderIntegrity}, observedAt); handled {
		return snapshot, err
	}
	previousBatch := state.sources[rpc.AlertSourceOrderIntegrity]
	previousConfirmations := state.orderConfirmations
	batch, confirmations := alertShadowMapOrderIntegrity(scope, input, observedAt, state.orderConfirmations)
	state.sources[rpc.AlertSourceOrderIntegrity] = batch
	state.orderConfirmations = confirmations
	cursor := alertShadowInputCursor{AsOf: input.AsOf.UTC(), Fingerprint: inputFingerprint}
	snapshot, err := c.applyLocked(ctx, state, observedAt, []rpc.AlertSource{rpc.AlertSourceOrderIntegrity}, alertShadowCursorOrderIntegrity, cursor)
	if err != nil {
		state.sources[rpc.AlertSourceOrderIntegrity] = previousBatch
		state.orderConfirmations = previousConfirmations
		c.recordApplyFailureLocked(ctx, state, observedAt)
		return rpc.AlertCandidateSnapshot{}, err
	}
	state.lastOrderIntegrity = cursor
	return snapshot, nil
}

// ObserveDataHealth consumes the complete typed status projection. It creates
// one source-neutral episode per failing root source in the approved allowlist;
// not_due, computing, and intentionally disabled states are not outages.
func (c *Composer) ObserveDataHealth(ctx context.Context, input DataHealthInput) (rpc.AlertCandidateSnapshot, error) {
	if c == nil || c.registry == nil || ctx == nil {
		return rpc.AlertCandidateSnapshot{}, errors.New("alert producer is unavailable")
	}
	if input.AsOf.IsZero() || !input.Scope.valid() {
		return rpc.AlertCandidateSnapshot{}, errors.New(alertShadowReasonBrokerScopeInvalid)
	}
	inputFingerprint, err := DataHealthInputFingerprint(input)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}

	release, err := c.lockObservation(ctx, "Data Health")
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	defer release()
	state, err := c.scopeStateLocked(input.Scope)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	observedAt, err := c.observationTimeLocked(input.AsOf)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	if snapshot, handled, err := c.handleUnchangedInputThrottleLocked(state, &state.lastDataHealth, inputFingerprint,
		[]rpc.AlertSource{rpc.AlertSourceDataHealth}, observedAt, HotPollRefreshInterval); handled {
		return snapshot, err
	}
	if snapshot, handled, err := c.handleInputCursorLocked(ctx, state, &state.lastDataHealth, input.AsOf, inputFingerprint, []rpc.AlertSource{rpc.AlertSourceDataHealth}, observedAt); handled {
		return snapshot, err
	}
	previous := state.sources[rpc.AlertSourceDataHealth]
	state.sources[rpc.AlertSourceDataHealth] = alertShadowMapDataHealth(input, observedAt)
	cursor := alertShadowInputCursor{AsOf: input.AsOf.UTC(), Fingerprint: inputFingerprint}
	snapshot, err := c.applyLocked(ctx, state, observedAt, []rpc.AlertSource{rpc.AlertSourceDataHealth}, alertShadowCursorDataHealth, cursor)
	if err != nil {
		state.sources[rpc.AlertSourceDataHealth] = previous
		// Data Health diagnoses the same SQLite authority that persists this
		// registry. Do not synchronously retry a failed store from the status
		// path; retain the measurement in memory for the next successful apply.
		state.pendingApplyFailures++
		return rpc.AlertCandidateSnapshot{}, err
	}
	state.lastDataHealth = cursor
	return snapshot, nil
}

// Snapshot returns only durable registry state. false means the composer has
// not committed an evaluation yet; callers must not manufacture a clear.
func (c *Composer) Snapshot(scope BrokerScope) (rpc.AlertCandidateSnapshot, bool, error) {
	if c == nil || c.registry == nil || !scope.valid() {
		return rpc.AlertCandidateSnapshot{}, false, errors.New("alert producer is unavailable")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	state, err := c.scopeStateLocked(scope)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, false, err
	}
	now := c.nowLocked()
	snapshot, ok, err := c.registry.Snapshot(scope.authority, now)
	if err != nil || !ok {
		return snapshot, ok, err
	}
	snapshot, err = c.projectProcessSnapshotLocked(snapshot, state, now)
	return snapshot, true, err
}

// Status reports, per expected source, what the last evaluation in scope
// found.
func (c *Composer) Status(scope BrokerScope) alertShadowStatusReport {
	report := alertShadowStatusReport{ExpectedSources: ExpectedSourceSlice(), HumanPrecision: alertShadowHumanLabelUnlabelled,
		HumanRecall: alertShadowHumanLabelUnlabelled, Sources: make([]alertShadowSourceStatus, 0, len(alertShadowExpectedSources))}
	if c == nil || c.registry == nil || !scope.valid() {
		return report
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.nowLocked()
	state, _ := c.scopeStateLocked(scope)
	durable, ok, err := c.registry.scopeState(scope.authority)
	if err != nil {
		report.LastErrorCode = alertShadowReasonRegistryApplyFailed
		return report
	}
	metricsBySource := make(map[rpc.AlertSource]alertShadowSourceMetrics)
	if ok {
		report.AsOf, report.Evaluations = durable.Metrics.AsOf, durable.Metrics.Evaluations
		report.RegistryApplyFailures, report.Equivocations = durable.Metrics.RegistryApplyFailures, durable.Metrics.Equivocations
		report.LastErrorCode = durable.Metrics.LastErrorCode
		for _, row := range durable.Metrics.Sources {
			metricsBySource[row.Source] = row.Measurements
		}
	}
	clockInvalid := ok && !durable.AsOf.IsZero() && durable.AsOf.After(now)
	if clockInvalid {
		report.LastErrorCode = alertShadowReasonSourceTimeInvalid
	}
	if state != nil && state.pendingApplyFailures > 0 {
		report.RegistryApplyFailures += state.pendingApplyFailures
		report.LastErrorCode = alertShadowReasonRegistryApplyFailed
	}
	activeBySource := make(map[rpc.AlertSource]int)
	if snapshot, snapshotOK, snapshotErr := c.registry.Snapshot(scope.authority, now); snapshotErr == nil && snapshotOK {
		for _, candidate := range snapshot.Candidates {
			if candidate.State != rpc.AlertEpisodeRecovered {
				activeBySource[candidate.Source]++
			}
		}
	}
	defaults := defaultAlertShadowSources(scope)
	for _, source := range alertShadowExpectedSources {
		batch := defaults[source]
		if state != nil {
			batch = state.sources[source]
		}
		covered := batch.Covered
		if covered && !batch.FreshUntil.IsZero() && now.After(batch.FreshUntil) {
			covered = false
			batch.Status, batch.Reason = alertShadowStatusStale, alertShadowReasonProducerSilent
		}
		if clockInvalid || (!batch.InputAsOf.IsZero() && batch.InputAsOf.After(now)) || (!batch.ObservedAt.IsZero() && batch.ObservedAt.After(now)) {
			covered = false
			batch.Status, batch.Reason = alertShadowStatusError, alertShadowReasonSourceTimeInvalid
		}
		report.Sources = append(report.Sources, alertShadowSourceStatus{
			Source: source, Status: batch.Status, Reason: batch.Reason, AuthorityUniverse: batch.AuthorityUniverse, InputAsOf: batch.InputAsOf,
			ObservedAt: batch.ObservedAt, Covered: covered, UncoveredRules: append([]string(nil), batch.UncoveredRules...),
			Active: activeBySource[source], Measurements: metricsBySource[source],
		})
	}
	return report
}

func (c *Composer) handleInputCursorLocked(ctx context.Context, state *alertShadowScopeState, cursor *alertShadowInputCursor, asOf time.Time, fingerprint string, sources []rpc.AlertSource, observedAt time.Time) (rpc.AlertCandidateSnapshot, bool, error) {
	asOf = asOf.UTC()
	disposition := ""
	var resultErr error
	if !cursor.AsOf.IsZero() && asOf.Before(cursor.AsOf) {
		disposition = alertShadowDispositionStale
	} else if asOf.Equal(cursor.AsOf) {
		if fingerprint != cursor.Fingerprint {
			disposition = alertShadowDispositionEquivocation
			resultErr = errors.New("alert producer input timestamp equivocation")
		} else if alertShadowSourcesNeedObservation(state, sources) {
			// The first identical producer read after restart is a real process
			// observation, not a duplicate. Re-evaluate it once so current-process
			// coverage can be re-established without waiting for semantic churn.
			return rpc.AlertCandidateSnapshot{}, false, nil
		} else {
			disposition = DispositionDuplicate
		}
	}
	if disposition == "" {
		return rpc.AlertCandidateSnapshot{}, false, nil
	}
	if err := c.registry.RecordInputDisposition(ctx, state.scope.authority, observedAt, sources, disposition); err != nil {
		return rpc.AlertCandidateSnapshot{}, true, err
	}
	snapshot, snapshotErr := c.currentSnapshotLocked(state.scope)
	return snapshot, true, errors.Join(resultErr, snapshotErr)
}

// handleUnchangedInputThrottleLocked keeps five-second app polling from
// turning semantically identical Protection or Data Health reads into a
// SQLite write storm. It never suppresses the first observation after restart
// and the refresh interval remains comfortably inside each producer's silence
// horizon.
func (c *Composer) handleUnchangedInputThrottleLocked(state *alertShadowScopeState, cursor *alertShadowInputCursor, fingerprint string, sources []rpc.AlertSource, observedAt time.Time, interval time.Duration) (rpc.AlertCandidateSnapshot, bool, error) {
	if state == nil || cursor == nil || cursor.AsOf.IsZero() || cursor.Fingerprint != fingerprint ||
		!observedAt.After(cursor.AsOf) || observedAt.Sub(cursor.AsOf) >= interval || alertShadowSourcesNeedObservation(state, sources) {
		return rpc.AlertCandidateSnapshot{}, false, nil
	}
	snapshot, err := c.currentSnapshotLocked(state.scope)
	return snapshot, true, err
}

func (c *Composer) activeSourceSeverityLocked(scope BrokerScope, source rpc.AlertSource, at time.Time) (rpc.AlertSeverity, error) {
	snapshot, ok, err := c.registry.Snapshot(scope.authority, at.UTC())
	if err != nil || !ok {
		return "", err
	}
	severity := rpc.AlertSeverity("")
	for _, candidate := range snapshot.Candidates {
		if candidate.Source != source || candidate.State == rpc.AlertEpisodeRecovered {
			continue
		}
		if severity != "" {
			return "", errors.New("alert producer source has multiple active singleton episodes")
		}
		severity = candidate.Severity
	}
	return severity, nil
}

func alertShadowSourcesNeedObservation(state *alertShadowScopeState, sources []rpc.AlertSource) bool {
	if state == nil {
		return true
	}
	for _, source := range sources {
		batch := state.sources[source]
		if !batch.Covered && batch.Status == alertShadowStatusNotObserved && batch.Reason == alertShadowReasonNotObserved {
			return true
		}
	}
	return false
}

func (c *Composer) currentSnapshotLocked(scope BrokerScope) (rpc.AlertCandidateSnapshot, error) {
	now := c.nowLocked()
	snapshot, ok, err := c.registry.Snapshot(scope.authority, now)
	if err != nil || !ok {
		return rpc.AlertCandidateSnapshot{}, err
	}
	state := c.scopes[scope.authority]
	if state == nil {
		return rpc.AlertCandidateSnapshot{}, errors.New("alert producer process scope is unavailable")
	}
	return c.projectProcessSnapshotLocked(snapshot, state, now)
}

func (c *Composer) projectProcessSnapshotLocked(snapshot rpc.AlertCandidateSnapshot, state *alertShadowScopeState, now time.Time) (rpc.AlertCandidateSnapshot, error) {
	coverage := alertShadowCoverage(now, state.sources)
	sources := alertSourceCoverageFromBatches(now, state.sources)
	if now.Before(snapshot.AsOf) {
		coverage = rpc.AlertCoverage{
			State: rpc.AlertCoverageUnavailable, Freshness: rpc.AlertCoverageUnknown, AsOf: snapshot.AsOf,
			ExpectedSources: append([]rpc.AlertSource(nil), coverage.ExpectedSources...), CoveredSources: []rpc.AlertSource{},
		}
		sources = UnavailableSourceCoverage(coverage.ExpectedSources)
	}
	covered := make(map[rpc.AlertSource]struct{}, len(coverage.CoveredSources))
	for _, source := range coverage.CoveredSources {
		covered[source] = struct{}{}
	}
	filtered := make([]rpc.AlertCandidate, 0, len(snapshot.Candidates))
	for _, candidate := range snapshot.Candidates {
		_, sourceCovered := covered[candidate.Source]
		if candidate.State == rpc.AlertEpisodeRecovered && (!state.applied || !sourceCovered) {
			continue
		}
		if candidate.EvidenceHealth == rpc.AlertEvidenceCurrent && !sourceCovered {
			health := state.sources[candidate.Source].EvidenceHealth
			if health == "" || health == rpc.AlertEvidenceCurrent {
				health = rpc.AlertEvidenceUnavailable
			}
			candidate.EvidenceHealth = health
		}
		filtered = append(filtered, candidate)
	}
	snapshot.Coverage = coverage
	snapshot.Sources = sources
	snapshot.Candidates = filtered
	snapshot.CurrentState = rpc.AlertSnapshotUnknown
	for _, candidate := range filtered {
		if candidate.State == rpc.AlertEpisodeOpen || candidate.State == rpc.AlertEpisodeEscalated {
			snapshot.CurrentState = rpc.AlertSnapshotActive
			break
		}
	}
	if snapshot.CurrentState != rpc.AlertSnapshotActive && coverage.State == rpc.AlertCoverageComplete && coverage.Freshness == rpc.AlertCoverageCurrent {
		snapshot.CurrentState = rpc.AlertSnapshotClear
	}
	if err := rpc.ValidateAlertCandidateSnapshot(snapshot); err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	return snapshot, nil
}

func alertSourceCoverageFromBatches(asOf time.Time, sources map[rpc.AlertSource]SourceBatch) []rpc.AlertSourceCoverage {
	rows := make([]rpc.AlertSourceCoverage, 0, len(alertShadowExpectedSources))
	for _, source := range alertShadowExpectedSources {
		batch := sources[source]
		row := rpc.AlertSourceCoverage{
			Source: source, Status: batch.Status, Reason: batch.Reason, EvidenceHealth: batch.EvidenceHealth,
			InputAsOf: batch.InputAsOf, ObservedAt: batch.ObservedAt, EvidenceAsOf: batch.EvidenceAsOf,
			FreshUntil: batch.FreshUntil, Covered: batch.Covered,
		}
		if row.Status == "" {
			row.Status, row.Reason, row.EvidenceHealth = alertShadowStatusNotObserved, alertShadowReasonNotObserved, rpc.AlertEvidenceUnavailable
		}
		if row.Covered && !row.FreshUntil.IsZero() && asOf.After(row.FreshUntil) {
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

func (c *Composer) recordApplyFailureLocked(ctx context.Context, state *alertShadowScopeState, at time.Time) {
	// The failed evaluation context may already be cancelled. A bounded,
	// cancellation-detached follow-up may still persist measurement evidence
	// without advancing producer cursors or lifecycle. If SQLite itself remains
	// unavailable, retain an in-memory pending count for the next successful
	// evaluation; there is no alternate file authority.
	persistContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	if err := c.registry.RecordApplyFailure(persistContext, state.scope.authority, at); err != nil {
		state.pendingApplyFailures++
	}
}

func (c *Composer) nowLocked() time.Time {
	now := time.Now().UTC()
	if c.now != nil {
		now = c.now().UTC()
	}
	return now
}

func (c *Composer) observationTimeLocked(sourceAsOf time.Time) (time.Time, error) {
	now := c.nowLocked()
	if now.Before(sourceAsOf) {
		return time.Time{}, errors.New("alert producer as_of is in the future")
	}
	return now, nil
}

func (c *Composer) applyLocked(ctx context.Context, state *alertShadowScopeState, evaluationAt time.Time, opportunitySources []rpc.AlertSource, cursorKind string, cursor alertShadowInputCursor) (rpc.AlertCandidateSnapshot, error) {
	evaluationAt = evaluationAt.UTC()
	durable, durableOK, err := c.registry.scopeState(state.scope.authority)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	} else if durableOK && evaluationAt.Before(durable.AsOf) {
		return rpc.AlertCandidateSnapshot{}, errors.New("alert registry authority clock is behind durable scoped state")
	}
	durablePolicyByEpisode := make(map[string]string, len(durable.Episodes))
	if durableOK {
		for _, record := range durable.Episodes {
			durablePolicyByEpisode[record.EpisodeKey] = record.PolicyFingerprint
		}
	}
	updated := make(map[rpc.AlertSource]struct{}, len(opportunitySources))
	for _, source := range opportunitySources {
		updated[source] = struct{}{}
		batch := state.sources[source]
		batch.ObservedAt = evaluationAt
		for i := range batch.Observations {
			batch.Observations[i].ObservedAt = evaluationAt
		}
		state.sources[source] = batch
	}
	before, beforeOK, err := c.registry.Snapshot(state.scope.authority, evaluationAt)
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	observations := make([]EpisodeObservation, 0)
	represented := make(map[string]struct{})
	for _, source := range opportunitySources {
		batch := state.sources[source]
		for _, observation := range batch.Observations {
			observations = append(observations, observation)
			if observation.Active {
				represented[observation.EpisodeKey] = struct{}{}
			}
		}
	}
	if beforeOK {
		for _, candidate := range before.Candidates {
			if candidate.State == rpc.AlertEpisodeRecovered {
				continue
			}
			if _, present := represented[candidate.EpisodeKey]; present {
				continue
			}
			if _, isUpdated := updated[candidate.Source]; !isUpdated {
				continue
			}
			batch := state.sources[candidate.Source]
			if !batch.NegativeReady || !alertShadowCandidateMatchesScope(candidate, batch.Scope) {
				continue
			}
			if candidate.Kind == rpc.AlertKindMarginSafety && !batch.MarginEvidenceObserved {
				// An unobserved margin cushion is an omission: the episode
				// holds on aging evidence instead of recovering on a
				// source-level negative that never saw the cushion.
				continue
			}
			// The retired Protection classifier cannot be recovered by a successor
			// authority universe merely because the new classifier omitted it. Other
			// sources use stable episode identities across legitimate policy changes,
			// so their current negative is the authoritative recovery evidence.
			if policy := durablePolicyByEpisode[candidate.EpisodeKey]; !alertShadowPolicyMayRecover(candidate.Source, policy, batch.PolicyFingerprint) {
				continue
			}
			reason := alertShadowDecisionClassifiedNegativeUntrusted
			negativeHealth := batch.EvidenceHealth
			if batch.Covered && batch.EvidenceHealth == rpc.AlertEvidenceCurrent {
				if _, held := batch.NegativeHold[candidate.EpisodeKey]; held {
					// This episode's rule is uncovered this cycle, so its
					// absence proves nothing: the negative stays untrusted and
					// non-current, and the registry retains the episode.
					negativeHealth = rpc.AlertEvidencePartial
				} else {
					reason = alertShadowDecisionClassifiedClear
				}
			}
			evidenceFingerprint := batch.NegativeEvidenceFingerprint
			if evidenceFingerprint == "" && !batch.Covered {
				// An untrusted negative may update health/source time, but must
				// retain the producer identity needed to prove broker scope on a
				// later authoritative observation.
				evidenceFingerprint = candidate.EvidenceFingerprint
			}
			if evidenceFingerprint == "" {
				evidenceFingerprint, err = alertShadowFingerprint(struct {
					Decision          string          `json:"decision"`
					Source            rpc.AlertSource `json:"source"`
					EpisodeKey        string          `json:"episode_key"`
					PolicyFingerprint string          `json:"policy_fingerprint"`
				}{"negative", candidate.Source, candidate.EpisodeKey, batch.PolicyFingerprint})
				if err != nil {
					return rpc.AlertCandidateSnapshot{}, err
				}
			}
			severity := candidate.Severity
			if batch.NegativeSeverity != "" {
				severity = batch.NegativeSeverity
			}
			destination := candidate.Destination
			if batch.NegativeDestination != "" {
				destination = batch.NegativeDestination
			}
			observations = append(observations, EpisodeObservation{
				EpisodeKey: candidate.EpisodeKey, Source: candidate.Source, Kind: candidate.Kind,
				PresentationCode: candidate.PresentationCode, Active: false, Severity: severity,
				EvidenceFingerprint: evidenceFingerprint, EvidenceHealth: negativeHealth,
				Destination: destination, EvidenceAsOf: batch.EvidenceAsOf, ObservedAt: evaluationAt,
				PolicyFingerprint: batch.PolicyFingerprint, ProducerDecisionReason: reason,
			})
		}
	}
	coverage := alertShadowCoverage(evaluationAt, state.sources)
	sourceStates := make([]alertEpisodeRegistrySourceState, 0, len(opportunitySources))
	for _, source := range opportunitySources {
		sourceStates = append(sourceStates, alertShadowRegistrySourceState(state.sources[source]))
	}
	snapshot, err := c.registry.Apply(ctx, EpisodeEvaluation{AuthorityScope: state.scope.authority, AsOf: evaluationAt,
		Coverage: coverage, Observations: observations, OpportunitySources: append([]rpc.AlertSource(nil), opportunitySources...),
		SourceStates: sourceStates, CursorKind: cursorKind, Cursor: cursor, PendingApplyFailures: state.pendingApplyFailures})
	if err != nil {
		return rpc.AlertCandidateSnapshot{}, err
	}
	state.pendingApplyFailures = 0
	state.applied = true
	return snapshot, nil
}

func alertShadowPolicyMayRecover(source rpc.AlertSource, durablePolicy, currentPolicy string) bool {
	if durablePolicy == "" || currentPolicy == "" {
		return false
	}
	if source == rpc.AlertSourceProtection {
		return durablePolicy == currentPolicy
	}
	return true
}

func alertShadowRegistrySourceState(batch SourceBatch) alertEpisodeRegistrySourceState {
	return alertEpisodeRegistrySourceState{Source: batch.Source, Status: batch.Status, Reason: batch.Reason,
		InputAsOf: batch.InputAsOf, ObservedAt: batch.ObservedAt, EvidenceAsOf: batch.EvidenceAsOf,
		EvidenceHealth: batch.EvidenceHealth, Covered: batch.Covered, FreshUntil: batch.FreshUntil,
		DuplicateCandidates: batch.DuplicateCandidates}
}

func alertShadowCoverage(asOf time.Time, sources map[rpc.AlertSource]SourceBatch) rpc.AlertCoverage {
	covered := make([]rpc.AlertSource, 0, len(alertShadowExpectedSources))
	stale := false
	for _, source := range alertShadowExpectedSources {
		batch := sources[source]
		if batch.Covered {
			covered = append(covered, source)
			if !batch.FreshUntil.IsZero() && asOf.After(batch.FreshUntil) {
				stale = true
			}
		}
	}
	coverage := rpc.AlertCoverage{
		State: rpc.AlertCoverageUnavailable, Freshness: rpc.AlertCoverageUnknown, AsOf: asOf,
		ExpectedSources: ExpectedSourceSlice(), CoveredSources: covered,
	}
	if len(covered) > 0 {
		coverage.State = rpc.AlertCoveragePartial
		coverage.Freshness = rpc.AlertCoverageCurrent
		if len(covered) == len(coverage.ExpectedSources) {
			coverage.State = rpc.AlertCoverageComplete
		}
		if stale {
			coverage.Freshness = rpc.AlertCoverageStale
		}
	}
	return coverage
}

// ExpectedSourceSlice returns a copy of the sources that must all report
// before coverage is complete.
func ExpectedSourceSlice() []rpc.AlertSource {
	out := make([]rpc.AlertSource, len(alertShadowExpectedSources))
	copy(out, alertShadowExpectedSources[:])
	return out
}

func alertShadowStatusForEvidence(health rpc.AlertEvidenceHealth) string {
	switch health {
	case rpc.AlertEvidenceCurrent:
		return alertShadowStatusCurrent
	case rpc.AlertEvidencePartial:
		return StatusPartial
	case rpc.AlertEvidenceStale:
		return alertShadowStatusStale
	case rpc.AlertEvidenceUnavailable:
		return alertShadowStatusUnavailable
	default:
		return alertShadowStatusError
	}
}

func alertShadowEvidenceRank(health rpc.AlertEvidenceHealth) int {
	switch health {
	case rpc.AlertEvidenceCurrent:
		return 0
	case rpc.AlertEvidencePartial:
		return 1
	case rpc.AlertEvidenceUnavailable:
		return 2
	case rpc.AlertEvidenceStale:
		return 3
	case rpc.AlertEvidenceError:
		return 4
	default:
		return 5
	}
}

func alertShadowObservationsEquivalent(left, right EpisodeObservation) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}

func alertShadowFingerprint(value any) (string, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return "", fmt.Errorf("fingerprint alert producer value: %w", err)
	}
	digest := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(digest[:]), nil
}
