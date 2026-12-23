// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/regime"
	"github.com/osauer/canary/v5/internal/rpc"
)

var alertShadowRegimeRequiredSources = [...]string{"breadth", "credit", "funding", "fx", "gamma", "vol"}

func alertShadowMapRegime(scope BrokerScope, result rpc.RegimeSnapshotResult, observedAt time.Time, previousSeverity rpc.AlertSeverity, heldOK bool) SourceBatch {
	policyFingerprint := stateio.OpaqueIdentity("alert-shadow-regime-policy", "market-stress-v1")
	batch := SourceBatch{
		Source: rpc.AlertSourceRegime, Status: alertShadowStatusUnavailable, Reason: alertShadowReasonSourceHealthUnavailable,
		InputAsOf: observedAt.UTC(), ObservedAt: observedAt.UTC(), EvidenceAsOf: result.AsOf.UTC(),
		EvidenceHealth: rpc.AlertEvidenceUnavailable, FreshUntil: observedAt.UTC().Add(alertShadowRegimeSilenceHorizon),
		PolicyFingerprint:   policyFingerprint,
		NegativeDestination: rpc.AlertDestinationAlerts, Scope: scope, Observations: []EpisodeObservation{},
	}
	valid, covered, health, reason, evidenceAsOf, lifecycle := RegimeEvidence(result, observedAt)
	batch.EvidenceHealth, batch.Reason = health, reason
	batch.Status = alertShadowStatusForEvidence(health)
	if !evidenceAsOf.IsZero() {
		batch.EvidenceAsOf = evidenceAsOf
	}
	if valid && ValidRegistryFingerprint(result.Fingerprint.Key) {
		batch.NegativeEvidenceFingerprint = result.Fingerprint.Key
		batch.NegativeReady = !batch.EvidenceAsOf.IsZero()
	}
	batch.Covered = covered
	if covered {
		batch.Status, batch.Reason = alertShadowStatusCurrent, alertShadowReasonCurrent
		// Only a reading that can end the episode restates its severity. A
		// snapshot that cannot be read keeps the episode and the severity it
		// was last seen at: restated at observe, the next stress snapshot
		// read as an escalation and pushed the same stress a second time.
		batch.NegativeSeverity = rpc.AlertSeverityObserve
	}
	if !valid {
		return batch
	}

	severity, active, stageValid := alertShadowRegimeStagePolicy(lifecycle)
	if !stageValid {
		batch.Covered = false
		batch.NegativeReady = false
		batch.NegativeSeverity = ""
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
		return batch
	}
	if !active {
		return batch
	}
	if !heldOK {
		return batch
	}
	if result.AuthorityHealth == nil || result.AuthorityHealth.Status != rpc.RegimeAuthorityFresh {
		return batch
	}
	// A broken early-warning input is undefined, never a warning. Confirmed
	// stress and panic may remain active with partial evidence only because the
	// lifecycle authority already proved an independently current co-signature.
	if lifecycle.Stage == rpc.LifecycleEarlyWarning && !covered {
		return batch
	}
	if !covered && lifecycle.Readiness != "degraded" {
		return batch
	}
	episodeKey, err := rpc.BuildAlertEpisodeKey(rpc.AlertSourceRegime, rpc.AlertKindMarketState,
		scope.account, scope.mode, "market_stress")
	if err != nil {
		batch.Covered = false
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
		return batch
	}
	escalation := ""
	if previousSeverity != "" && alertShadowSeverityRank(severity) > alertShadowSeverityRank(previousSeverity) {
		escalation = stateio.OpaqueIdentity("alert-shadow-regime-escalation", string(severity))
	}
	batch.Observations = append(batch.Observations, EpisodeObservation{
		EpisodeKey: episodeKey, Source: rpc.AlertSourceRegime, Kind: rpc.AlertKindMarketState, Active: true,
		PresentationCode:      rpc.AlertPresentationRegimeMarketStress,
		EscalationFingerprint: escalation, Severity: severity,
		EvidenceFingerprint: result.Fingerprint.Key, EvidenceHealth: batch.EvidenceHealth,
		Destination: rpc.AlertDestinationAlerts, EvidenceAsOf: batch.EvidenceAsOf, ObservedAt: observedAt.UTC(),
		PolicyFingerprint: policyFingerprint, ProducerDecisionReason: alertShadowDecisionRegimeActive,
	})
	return batch
}

// RegimeEvidence judges whether a regime snapshot may speak for the market.
// valid is false when the snapshot is malformed: a fingerprint, timestamp or
// source-health row does not check out. covered is false when it is genuine
// but too weak or old to rely on.
func RegimeEvidence(result rpc.RegimeSnapshotResult, observedAt time.Time) (valid, covered bool, health rpc.AlertEvidenceHealth, reason string, evidenceAsOf time.Time, lifecycle rpc.LifecycleState) {
	if result.AsOf.IsZero() || result.AsOf.After(observedAt) || result.Fingerprint.Version != rpc.RegimeFingerprintVersion ||
		!ValidRegistryFingerprint(result.Fingerprint.Key) || result.Fingerprint != rpc.BuildRegimeFingerprint(&result) ||
		result.Lifecycle.Fingerprint != regime.BuildLifecycleFingerprint(result.Lifecycle) {
		return false, false, rpc.AlertEvidenceError, ReasonEvidenceFingerprintInvalid, time.Time{}, rpc.LifecycleState{}
	}
	classifiedAtPublication := result
	classifiedAtPublication.SourceHealth = slices.Clone(result.SourceHealth)
	for i := range classifiedAtPublication.SourceHealth {
		source := &classifiedAtPublication.SourceHealth[i]
		if !source.AsOf.IsZero() && !source.AsOf.After(result.AsOf) {
			source.AgeSeconds = int64(result.AsOf.Sub(source.AsOf).Seconds())
		}
	}
	expectedLifecycle := regime.BuildLifecycle(&classifiedAtPublication)
	if expectedLifecycle.Fingerprint != result.Lifecycle.Fingerprint {
		return false, false, rpc.AlertEvidenceError, alertShadowReasonSnapshotInvalid, time.Time{}, rpc.LifecycleState{}
	}
	evidenceAsOf = result.AsOf.UTC()
	if result.AuthorityHealth == nil {
		return true, false, rpc.AlertEvidenceUnavailable, alertShadowReasonSourceHealthUnavailable, evidenceAsOf, result.Lifecycle
	}
	if err := rpc.ValidateRegimeAuthorityHealth(*result.AuthorityHealth); err != nil {
		return false, false, rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, evidenceAsOf, rpc.LifecycleState{}
	}
	if result.AuthorityHealth.LastSuccessAt != nil {
		lastSuccess := result.AuthorityHealth.LastSuccessAt.UTC()
		if lastSuccess.After(observedAt) {
			return false, false, rpc.AlertEvidenceError, alertShadowReasonSourceTimeInvalid, evidenceAsOf, rpc.LifecycleState{}
		}
		if lastSuccess.Before(evidenceAsOf) {
			evidenceAsOf = lastSuccess
		}
	}
	health, reason = rpc.AlertEvidenceCurrent, alertShadowReasonCurrent
	switch result.AuthorityHealth.Status {
	case rpc.RegimeAuthorityFresh:
	case rpc.RegimeAuthorityStale:
		health, reason = rpc.AlertEvidenceStale, alertShadowReasonSourceHealthStale
	case rpc.RegimeAuthorityUnavailable:
		health, reason = rpc.AlertEvidenceUnavailable, alertShadowReasonSourceHealthUnavailable
	default:
		return false, false, rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, evidenceAsOf, rpc.LifecycleState{}
	}

	classifiedNow := result
	classifiedNow.SourceHealth = slices.Clone(result.SourceHealth)
	seen := make(map[string]struct{}, len(result.SourceHealth))
	for i, source := range result.SourceHealth {
		name := strings.ToLower(strings.TrimSpace(source.Source))
		if name == "" {
			return false, false, rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, evidenceAsOf, rpc.LifecycleState{}
		}
		if _, duplicate := seen[name]; duplicate {
			return false, false, rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, evidenceAsOf, rpc.LifecycleState{}
		}
		seen[name] = struct{}{}
		if source.AsOf.IsZero() || source.AsOf.After(result.AsOf) || source.AsOf.After(observedAt) ||
			source.MaxAgeSeconds != rpc.RegimeSourceMaxAgeSeconds(name) {
			return false, false, rpc.AlertEvidenceError, alertShadowReasonSourceTimeInvalid, evidenceAsOf, rpc.LifecycleState{}
		}
		classifiedNow.SourceHealth[i].AgeSeconds = int64(observedAt.Sub(source.AsOf).Seconds())
		if source.AsOf.Before(evidenceAsOf) {
			evidenceAsOf = source.AsOf.UTC()
		}
		candidateHealth, candidateReason, ok := alertShadowRegimeSourceEvidence(result, name, source, observedAt)
		if !ok {
			return false, false, rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, evidenceAsOf, rpc.LifecycleState{}
		}
		if alertShadowEvidenceRank(candidateHealth) > alertShadowEvidenceRank(health) {
			health, reason = candidateHealth, candidateReason
		}
	}
	for _, required := range alertShadowRegimeRequiredSources {
		if _, ok := seen[required]; !ok {
			return true, false, rpc.AlertEvidenceUnavailable, alertShadowReasonSourceHealthMissing, evidenceAsOf, result.Lifecycle
		}
	}
	if len(seen) != len(alertShadowRegimeRequiredSources) {
		return false, false, rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, evidenceAsOf, rpc.LifecycleState{}
	}
	lifecycle = regime.BuildLifecycle(&classifiedNow)

	switch lifecycle.Readiness {
	case "ready":
	case "degraded":
		if alertShadowEvidenceRank(rpc.AlertEvidencePartial) > alertShadowEvidenceRank(health) {
			health, reason = rpc.AlertEvidencePartial, alertShadowReasonSourceHealthIncomplete
		}
	case "blocked":
		health, reason = rpc.AlertEvidencePartial, alertShadowReasonLifecycleDataQuality
	default:
		return false, false, rpc.AlertEvidenceError, alertShadowReasonSnapshotInvalid, evidenceAsOf, rpc.LifecycleState{}
	}
	if lifecycle.Stage == rpc.LifecycleDataQuality {
		health, reason = rpc.AlertEvidencePartial, alertShadowReasonLifecycleDataQuality
	}
	covered = result.AuthorityHealth.Status == rpc.RegimeAuthorityFresh && health == rpc.AlertEvidenceCurrent &&
		lifecycle.Readiness == "ready" && lifecycle.Stage != rpc.LifecycleDataQuality
	return true, covered, health, reason, evidenceAsOf, lifecycle
}

func alertShadowRegimeSourceEvidence(result rpc.RegimeSnapshotResult, name string, source rpc.SourceHealth, observedAt time.Time) (rpc.AlertEvidenceHealth, string, bool) {
	switch source.RefreshState {
	case "", rpc.SourceRefreshCurrent:
	case rpc.SourceRefreshNotDue, rpc.SourceRefreshPending:
		// Producer-authored scheduled window: closed (not_due) or refresh in
		// flight inside a bounded grace (pending). Accepted as current
		// evidence only when the currency model re-derives the same class
		// from the snapshot's own typed rows — RegimeClusterScheduledContext
		// is the single authority on which clusters may sit in a scheduled
		// window, so a stamp it does not corroborate is untrusted input: an
		// uncorroborated not_due keeps the raw age/status evaluation below,
		// an uncorroborated pending stays unrecognized vocabulary.
		class := rpc.RegimeFreshnessNotDue
		if source.RefreshState == rpc.SourceRefreshPending {
			class = rpc.RegimeFreshnessPending
		}
		if derived, scheduled := regime.ClusterScheduledContext(result, name); scheduled && derived == class {
			switch source.Status {
			case rpc.SourceStatusOK, rpc.SourceStatusStale:
				return rpc.AlertEvidenceCurrent, alertShadowReasonCurrent, true
			}
		} else if source.RefreshState == rpc.SourceRefreshPending {
			return rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, false
		}
	case rpc.SourceRefreshFetchFailed, rpc.SourceRefreshFetchFailedBackoff:
		// A failed due refresh is a data-health fact. The retained source row
		// still decides whether Regime evidence is stale or unavailable.
	default:
		return rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, false
	}
	if observedAt.Sub(source.AsOf) >= time.Duration(source.MaxAgeSeconds)*time.Second {
		return rpc.AlertEvidenceStale, alertShadowReasonSourceHealthStale, true
	}
	switch source.Status {
	case rpc.SourceStatusOK:
		return rpc.AlertEvidenceCurrent, alertShadowReasonCurrent, true
	case rpc.SourceStatusPartial, rpc.SourceStatusDegraded:
		return rpc.AlertEvidencePartial, alertShadowReasonSourceHealthIncomplete, true
	case rpc.SourceStatusStale:
		return rpc.AlertEvidenceStale, alertShadowReasonSourceHealthStale, true
	case rpc.SourceStatusUnknown:
		return rpc.AlertEvidenceUnavailable, alertShadowReasonSourceHealthUnavailable, true
	default:
		return rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, false
	}
}

// alertShadowRegimeStagePolicy decides which lifecycle states mint an active
// page-worthy episode. D2: the page channel
// inherits the composite's own eligibility discipline — only confirmed stress
// at act severity and panic at act or urgent page; early-warning and every
// watch-grade state are panel-and-brief surfaces, never pages. Replay
// evidence: 3,248 retained decisions over three weeks carried 950
// governor-held confirmed_stress@watch lines and this rule pages none of
// them, while the two legitimate VIX-shock act windows in them would each
// have paged once.
func alertShadowRegimeStagePolicy(lifecycle rpc.LifecycleState) (rpc.AlertSeverity, bool, bool) {
	severity := rpc.AlertSeverity(strings.ToLower(strings.TrimSpace(lifecycle.Severity)))
	if alertShadowSeverityRank(severity) < 0 {
		return "", false, false
	}
	switch lifecycle.Stage {
	case rpc.LifecycleEarlyWarning:
		return severity, false, severity == rpc.AlertSeverityWatch
	case rpc.LifecycleConfirmedStress:
		return severity, severity == rpc.AlertSeverityAct, severity == rpc.AlertSeverityWatch || severity == rpc.AlertSeverityAct
	case rpc.LifecyclePanic:
		return severity, severity == rpc.AlertSeverityAct || severity == rpc.AlertSeverityUrgent, severity == rpc.AlertSeverityWatch || severity == rpc.AlertSeverityAct || severity == rpc.AlertSeverityUrgent
	case rpc.LifecycleQuiet:
		return severity, false, severity == rpc.AlertSeverityObserve
	case rpc.LifecycleStabilization:
		return severity, false, severity == rpc.AlertSeverityObserve
	case rpc.LifecycleOpportunity:
		return severity, false, severity == rpc.AlertSeverityWatch
	case rpc.LifecycleDataQuality:
		return severity, false, severity == rpc.AlertSeverityWatch
	default:
		return "", false, false
	}
}

// RegimePageRank orders page-worthiness for the two-snapshot hold:
// 0 = not page-worthy, 1 = confirmed stress at act (held one snapshot before
// paging), 2 = panic (pages immediately — the tape is its own co-sign).
func RegimePageRank(lifecycle rpc.LifecycleState) int {
	_, active, valid := alertShadowRegimeStagePolicy(lifecycle)
	if !valid || !active {
		return 0
	}
	if lifecycle.Stage == rpc.LifecyclePanic {
		return 2
	}
	return 1
}

func alertShadowSeverityRank(severity rpc.AlertSeverity) int {
	switch severity {
	case rpc.AlertSeverityObserve:
		return 0
	case rpc.AlertSeverityWatch:
		return 1
	case rpc.AlertSeverityAct:
		return 2
	case rpc.AlertSeverityUrgent:
		return 3
	default:
		return -1
	}
}

func alertShadowRegimeInputFingerprint(scope BrokerScope, result rpc.RegimeSnapshotResult) (string, error) {
	type sourceHealth struct {
		Source       string    `json:"source"`
		Status       string    `json:"status"`
		AsOf         time.Time `json:"as_of"`
		MaxAge       int64     `json:"max_age"`
		RefreshState string    `json:"refresh_state,omitempty"`
	}
	health := make([]sourceHealth, 0, len(result.SourceHealth))
	for _, source := range result.SourceHealth {
		health = append(health, sourceHealth{Source: strings.ToLower(strings.TrimSpace(source.Source)),
			Status: strings.ToLower(strings.TrimSpace(source.Status)), AsOf: source.AsOf.UTC(),
			MaxAge: source.MaxAgeSeconds, RefreshState: strings.ToLower(strings.TrimSpace(source.RefreshState))})
	}
	sort.Slice(health, func(i, j int) bool { return health[i].Source < health[j].Source })
	type authorityHealth struct {
		Status        rpc.RegimeAuthorityStatus      `json:"status,omitempty"`
		Refreshing    bool                           `json:"refreshing"`
		LastSuccessAt *time.Time                     `json:"last_success_at,omitempty"`
		FailureCode   rpc.RegimeAuthorityFailureCode `json:"failure_code,omitempty"`
	}
	var authority *authorityHealth
	if result.AuthorityHealth != nil {
		authority = &authorityHealth{Status: result.AuthorityHealth.Status, Refreshing: result.AuthorityHealth.Refreshing,
			LastSuccessAt: result.AuthorityHealth.LastSuccessAt, FailureCode: result.AuthorityHealth.FailureCode}
	}
	return alertShadowFingerprint(struct {
		Account     string             `json:"account"`
		Mode        string             `json:"mode"`
		AsOf        time.Time          `json:"as_of"`
		Fingerprint rpc.Fingerprint    `json:"fingerprint"`
		Lifecycle   rpc.LifecycleState `json:"lifecycle"`
		Authority   *authorityHealth   `json:"authority,omitempty"`
		Health      []sourceHealth     `json:"health"`
	}{scope.account, scope.mode, result.AsOf.UTC(), result.Fingerprint, result.Lifecycle, authority, health})
}
