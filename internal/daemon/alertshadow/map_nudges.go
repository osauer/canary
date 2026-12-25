// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"encoding/json"
	"errors"
	"sort"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func alertShadowMapNudges(input NudgeInput, observedAt time.Time) (map[rpc.AlertSource]SourceBatch, map[rpc.AlertSource]uint64, error) {
	result := input.Snapshot
	policyFingerprint := input.PolicyFingerprint
	batches := make(map[rpc.AlertSource]SourceBatch, len(alertShadowNudgeSources))
	duplicates := make(map[rpc.AlertSource]uint64, len(alertShadowNudgeSources))
	health := rpc.NormalizeNudgeSourceHealth(result.SourceHealth, len(result.Candidates))
	validSnapshot := true
	if _, err := json.Marshal(result); err != nil {
		validSnapshot = false
	}
	policyValid := (policyFingerprint.Version == rpc.RiskConstitutionFingerprintVersion || policyFingerprint.Version == rpc.EffectivePolicyFingerprintVersion) && validRegistryFingerprint(policyFingerprint.Key)
	storeValid, storeReason := alertShadowNudgeStoreHealthValid(input.StoreHealth, result.AsOf)
	for _, source := range alertShadowNudgeSources {
		covered, evidenceHealth, reason, evidenceAsOf := alertShadowNudgeHealth(source, result.AsOf, health, input.StoreHealth)
		batch := SourceBatch{
			Source: source, Status: alertShadowStatusForEvidence(evidenceHealth), Reason: reason,
			InputAsOf: result.AsOf.UTC(), ObservedAt: observedAt.UTC(), EvidenceAsOf: evidenceAsOf,
			EvidenceHealth: evidenceHealth, PolicyFingerprint: policyFingerprint.Key,
			FreshUntil: observedAt.UTC().Add(alertShadowNudgeSilenceHorizon),
			Scope:      input.Scope,
			Covered:    covered, NegativeReady: policyValid && !evidenceAsOf.IsZero(), Observations: []EpisodeObservation{},
		}
		if covered {
			batch.Status = alertShadowStatusCurrent
			batch.Reason = alertShadowReasonCurrent
		}
		if !policyValid {
			batch.Covered = false
			batch.NegativeReady = false
			batch.Status = alertShadowStatusError
			batch.Reason = alertShadowReasonPolicyFingerprintInvalid
			batch.EvidenceHealth = rpc.AlertEvidenceError
		}
		if !validSnapshot {
			batch.Covered = false
			batch.Status = alertShadowStatusError
			batch.Reason = alertShadowReasonSnapshotInvalid
			batch.EvidenceHealth = rpc.AlertEvidenceError
		}
		if !storeValid {
			batch.Covered = false
			batch.NegativeReady = false
			batch.Status = alertShadowStatusError
			batch.Reason = storeReason
			batch.EvidenceHealth = rpc.AlertEvidenceError
		}
		batches[source] = batch
	}
	if !validSnapshot || !policyValid {
		return batches, duplicates, nil
	}

	seen := make(map[string]EpisodeObservation)
	invalidSources := make(map[rpc.AlertSource]bool, len(alertShadowNudgeSources))
	for _, wireCandidate := range result.Candidates {
		canonical, err := risk.CanonicalizeNudgeCandidate(risk.NudgeCandidate{
			Fingerprint: wireCandidate.Fingerprint, Kind: wireCandidate.Kind, State: wireCandidate.State,
			Severity: wireCandidate.Severity, Title: wireCandidate.Title, Body: wireCandidate.Body,
			OccurredAt: wireCandidate.OccurredAt, DueAt: wireCandidate.DueAt,
			ExpiresAt: wireCandidate.ExpiresAt, Destination: wireCandidate.Destination,
		})
		if err != nil || canonical.OccurredAt.After(result.AsOf) {
			for _, source := range alertShadowNudgeSources {
				batch := batches[source]
				batch.Covered = false
				batch.Status = alertShadowStatusError
				batch.Reason = alertShadowReasonCandidateInvalid
				batch.EvidenceHealth = rpc.AlertEvidenceError
				batches[source] = batch
				invalidSources[source] = true
			}
			continue
		}
		source, kind, ok := alertShadowNudgeOwner(canonical.Kind)
		if !ok {
			for _, owner := range alertShadowNudgeSources {
				batch := batches[owner]
				batch.Covered = false
				batch.Status = alertShadowStatusError
				batch.Reason = alertShadowReasonCandidateInvalid
				batch.EvidenceHealth = rpc.AlertEvidenceError
				batches[owner] = batch
				invalidSources[owner] = true
			}
			continue
		}
		// Housekeeping never pages: only capital protection mints an active
		// alert episode from the nudge surface. Process kinds keep their nudge
		// chip on the Brief tab and their Action Queue entry — this composer
		// simply mints no page-worthy episode for them (the companion to the D2
		// regime page policy).
		if !alertNudgeKindPages(canonical.Kind) {
			continue
		}
		severity, severityOK := alertShadowNudgeSeverity(canonical.Severity)
		destination, destinationOK := alertShadowNudgeDestination(canonical.Destination)
		if !severityOK || !destinationOK || !validRegistryFingerprint(canonical.Fingerprint) {
			batch := batches[source]
			batch.Covered = false
			batch.Status = alertShadowStatusError
			batch.Reason = alertShadowReasonCandidateInvalid
			batch.EvidenceHealth = rpc.AlertEvidenceError
			batches[source] = batch
			invalidSources[source] = true
			continue
		}
		_, candidateEvidenceHealth, _, _ := alertShadowNudgeCandidateHealth(canonical.Kind, result.AsOf, health, input.StoreHealth)
		episodeKey, err := rpc.BuildAlertEpisodeKey(
			source, kind, input.Scope.account, input.Scope.mode, canonical.Fingerprint,
		)
		if err != nil {
			return nil, nil, err
		}
		batch := batches[source]
		observation := EpisodeObservation{
			EpisodeKey: episodeKey, Source: source, Kind: kind, Active: true, Severity: severity,
			PresentationCode: alertNudgePresentationCode(canonical.Kind), EvidenceFingerprint: canonical.Fingerprint,
			EvidenceHealth: candidateEvidenceHealth, Destination: destination, EvidenceAsOf: canonical.OccurredAt.UTC(),
			ObservedAt: observedAt.UTC(), PolicyFingerprint: policyFingerprint.Key,
			ProducerDecisionReason: alertShadowDecisionNudgeActive,
		}
		if previous, duplicate := seen[episodeKey]; duplicate {
			if !alertShadowObservationsEquivalent(previous, observation) {
				return nil, nil, errors.New("alert producer nudge candidate equivocation")
			}
			duplicates[source]++
			continue
		}
		seen[episodeKey] = observation
		batch.Observations = append(batch.Observations, observation)
		batches[source] = batch
	}
	for _, source := range alertShadowNudgeSources {
		batch := batches[source]
		if invalidSources[source] {
			batch.Covered = false
			for i := range batch.Observations {
				batch.Observations[i].EvidenceHealth = rpc.AlertEvidenceError
			}
		}
		sort.Slice(batch.Observations, func(i, j int) bool {
			return batch.Observations[i].EpisodeKey < batch.Observations[j].EpisodeKey
		})
		batches[source] = batch
	}
	return batches, duplicates, nil
}

func alertShadowNudgeHealth(source rpc.AlertSource, asOf time.Time, health rpc.NudgeSourceHealth, storeHealth rpc.NudgeInputHealth) (bool, rpc.AlertEvidenceHealth, string, time.Time) {
	return alertShadowNudgeHealthInputs(asOf, alertShadowNudgeRequiredHealth(source, health, storeHealth))
}

func alertShadowNudgeCandidateHealth(kind string, asOf time.Time, health rpc.NudgeSourceHealth, storeHealth rpc.NudgeInputHealth) (bool, rpc.AlertEvidenceHealth, string, time.Time) {
	var inputs []rpc.NudgeInputHealth
	switch kind {
	case rpc.NudgeKindPolicyDrift:
		inputs = []rpc.NudgeInputHealth{health.Policy, health.Pins}
	case rpc.NudgeKindDrawdownLatched:
		inputs = []rpc.NudgeInputHealth{health.Policy, health.Capital}
	case rpc.NudgeKindShadowWouldBlock:
		inputs = []rpc.NudgeInputHealth{health.Policy, health.Capital, storeHealth}
	case rpc.NudgeKindReconcileException:
		inputs = []rpc.NudgeInputHealth{health.Policy, health.Reconciliation}
	case rpc.NudgeKindReconcileDue:
		inputs = []rpc.NudgeInputHealth{health.Policy, health.Capital, health.Cadence}
	case rpc.NudgeKindConfirmedFlow:
		inputs = []rpc.NudgeInputHealth{health.Policy, health.Reconciliation, health.ConfirmedFlow, storeHealth}
	case rpc.NudgeKindMonthlyPulse:
		inputs = []rpc.NudgeInputHealth{health.Policy, health.Pins, health.Cadence, storeHealth, health.Reconciliation}
	default:
		inputs = []rpc.NudgeInputHealth{{Status: rpc.NudgeInputStatusError, Reason: rpc.NudgeHealthReasonInvalid}}
	}
	return alertShadowNudgeHealthInputs(asOf, inputs)
}

func alertShadowNudgeHealthInputs(asOf time.Time, inputs []rpc.NudgeInputHealth) (bool, rpc.AlertEvidenceHealth, string, time.Time) {
	oldest := time.Time{}
	worst := rpc.AlertEvidenceCurrent
	reason := alertShadowReasonCurrent
	for _, input := range inputs {
		if input.AsOf.IsZero() || input.AsOf.After(asOf) {
			return false, rpc.AlertEvidenceError, alertShadowReasonHealthTimeInvalid, oldest
		}
		if oldest.IsZero() || input.AsOf.Before(oldest) {
			oldest = input.AsOf.UTC()
		}
		candidateHealth, candidateReason := alertShadowNudgeInputEvidence(input)
		if alertShadowEvidenceRank(candidateHealth) > alertShadowEvidenceRank(worst) {
			worst, reason = candidateHealth, candidateReason
		}
	}
	if worst != rpc.AlertEvidenceCurrent {
		return false, worst, reason, oldest
	}
	return true, rpc.AlertEvidenceCurrent, alertShadowReasonCurrent, oldest
}

func alertShadowNudgeRequiredHealth(source rpc.AlertSource, health rpc.NudgeSourceHealth, storeHealth rpc.NudgeInputHealth) []rpc.NudgeInputHealth {
	switch source {
	case rpc.AlertSourceRiskPolicy:
		return []rpc.NudgeInputHealth{health.Policy, health.Capital, health.Pins, storeHealth}
	case rpc.AlertSourceReconciliation:
		return []rpc.NudgeInputHealth{health.Policy, health.Reconciliation, health.Capital, health.Cadence, health.ConfirmedFlow, storeHealth}
	case rpc.AlertSourceGovernance:
		return []rpc.NudgeInputHealth{health.Policy, health.Pins, health.Cadence, storeHealth, health.Reconciliation}
	default:
		return []rpc.NudgeInputHealth{{Status: rpc.NudgeInputStatusError, Reason: rpc.NudgeHealthReasonInvalid}}
	}
}

func alertShadowNudgeInputEvidence(input rpc.NudgeInputHealth) (rpc.AlertEvidenceHealth, string) {
	switch input.Status {
	case rpc.NudgeInputStatusOK:
		return rpc.AlertEvidenceCurrent, alertShadowReasonCurrent
	case rpc.NudgeInputStatusInactive:
		// An explicitly inactive reminder dependency is authoritative negative
		// evidence, not missing evidence. This is how a valid v3 policy says that
		// v4 cadence and confirmed-flow producers are outside its candidate
		// universe while independent policy, drawdown, and reconciliation facts
		// remain evaluable.
		return rpc.AlertEvidenceCurrent, alertShadowReasonCurrent
	case rpc.NudgeInputStatusUnapproved:
		return rpc.AlertEvidencePartial, alertShadowReasonHealthUnapproved
	case rpc.NudgeInputStatusStale:
		return rpc.AlertEvidenceStale, alertShadowReasonHealthStale
	case rpc.NudgeInputStatusUnavailable:
		return rpc.AlertEvidenceUnavailable, alertShadowReasonHealthUnavailable
	case rpc.NudgeInputStatusError:
		return rpc.AlertEvidenceError, alertShadowReasonHealthError
	default:
		return rpc.AlertEvidenceError, alertShadowReasonHealthError
	}
}

func alertShadowNudgeStoreHealthValid(health rpc.NudgeInputHealth, asOf time.Time) (bool, string) {
	if health.AsOf.IsZero() || !health.AsOf.Equal(asOf) {
		return false, alertShadowReasonHealthTimeInvalid
	}
	switch health.Status {
	case rpc.NudgeInputStatusOK:
		return health.Reason == rpc.NudgeHealthReasonNone, alertShadowReasonHealthError
	case rpc.NudgeInputStatusStale:
		return health.Reason == rpc.NudgeHealthReasonEvidenceStale, alertShadowReasonHealthError
	case rpc.NudgeInputStatusUnavailable:
		return health.Reason == rpc.NudgeHealthReasonSourceUnavailable, alertShadowReasonHealthError
	case rpc.NudgeInputStatusError:
		return health.Reason == rpc.NudgeHealthReasonEvaluationError || health.Reason == rpc.NudgeHealthReasonInvalid, alertShadowReasonHealthError
	default:
		return false, alertShadowReasonHealthError
	}
}

// alertNudgeKindPages names the nudge kinds allowed to mint page-worthy alert
// episodes. Exactly one qualifies: the drawdown latch — capital protection.
func alertNudgeKindPages(kind string) bool {
	return kind == rpc.NudgeKindDrawdownLatched
}

func alertShadowNudgeOwner(kind string) (rpc.AlertSource, rpc.AlertKind, bool) {
	switch kind {
	case rpc.NudgeKindShadowWouldBlock:
		return rpc.AlertSourceRiskPolicy, rpc.AlertKindPortfolioRisk, true
	case rpc.NudgeKindDrawdownLatched:
		return rpc.AlertSourceRiskPolicy, rpc.AlertKindDrawdown, true
	case rpc.NudgeKindPolicyDrift:
		return rpc.AlertSourceRiskPolicy, rpc.AlertKindPolicyDrift, true
	case rpc.NudgeKindReconcileDue:
		return rpc.AlertSourceReconciliation, rpc.AlertKindGovernance, true
	case rpc.NudgeKindReconcileException:
		return rpc.AlertSourceReconciliation, rpc.AlertKindReconciliationException, true
	case rpc.NudgeKindConfirmedFlow:
		return rpc.AlertSourceReconciliation, rpc.AlertKindGovernance, true
	case rpc.NudgeKindMonthlyPulse:
		return rpc.AlertSourceGovernance, rpc.AlertKindGovernance, true
	default:
		return "", "", false
	}
}

func alertNudgePresentationCode(kind string) rpc.AlertPresentationCode {
	switch kind {
	case rpc.NudgeKindShadowWouldBlock:
		return rpc.AlertPresentationRiskPolicyLimitWouldBlock
	case rpc.NudgeKindDrawdownLatched:
		return rpc.AlertPresentationRiskPolicyDrawdownLatched
	case rpc.NudgeKindPolicyDrift:
		return rpc.AlertPresentationRiskPolicyDrift
	case rpc.NudgeKindReconcileDue:
		return rpc.AlertPresentationReconciliationDue
	case rpc.NudgeKindReconcileException:
		return rpc.AlertPresentationReconciliationException
	case rpc.NudgeKindConfirmedFlow:
		return rpc.AlertPresentationReconciliationConfirmedFlow
	case rpc.NudgeKindMonthlyPulse:
		return rpc.AlertPresentationGovernanceMonthlyPulse
	default:
		return ""
	}
}

func alertShadowCandidateMatchesScope(candidate rpc.AlertCandidate, scope BrokerScope) bool {
	if !scope.valid() {
		return false
	}
	// Rulebook and order-integrity observations use stable producer identities
	// (rule ID and journal route) rather than the evidence fingerprint as the
	// final episode-key component. The registry snapshot was already selected by
	// this exact opaque account/mode authority, and a covered batch is a complete
	// source-wide read for that authority, so omission is an explicit negative
	// for every prior episode owned by the same source.
	if candidate.Source == rpc.AlertSourceRegime || candidate.Source == rpc.AlertSourceRulebook ||
		candidate.Source == rpc.AlertSourceProtection || candidate.Source == rpc.AlertSourceOrderIntegrity ||
		candidate.Source == rpc.AlertSourceDataHealth {
		return true
	}
	identity := candidate.EvidenceFingerprint
	if candidate.Source == rpc.AlertSourceStress {
		identity = stressEpisodeIdentity
		if candidate.Kind == rpc.AlertKindMarginSafety {
			identity = marginEpisodeIdentity
		}
	}
	key, err := rpc.BuildAlertEpisodeKey(
		candidate.Source, candidate.Kind, scope.account, scope.mode, identity,
	)
	return err == nil && key == candidate.EpisodeKey
}

func alertShadowNudgeSeverity(severity string) (rpc.AlertSeverity, bool) {
	switch severity {
	case rpc.NudgeSeverityWatch:
		return rpc.AlertSeverityWatch, true
	case rpc.NudgeSeverityAct:
		return rpc.AlertSeverityAct, true
	default:
		return "", false
	}
}

func alertShadowNudgeDestination(destination string) (rpc.AlertDestination, bool) {
	switch destination {
	case rpc.NudgeDestinationMonitor:
		return rpc.AlertDestinationMonitor, true
	case rpc.NudgeDestinationAlerts:
		return rpc.AlertDestinationAlerts, true
	case rpc.NudgeDestinationBrief:
		return rpc.AlertDestinationBrief, true
	default:
		return "", false
	}
}

func alertShadowNudgeInputFingerprint(input NudgeInput) (string, error) {
	result := input.Snapshot
	type candidate struct {
		Fingerprint string    `json:"fingerprint"`
		Kind        string    `json:"kind"`
		State       string    `json:"state"`
		OccurredAt  time.Time `json:"occurred_at"`
		DueAt       time.Time `json:"due_at"`
	}
	candidates := make([]candidate, 0, len(result.Candidates))
	for _, item := range result.Candidates {
		candidates = append(candidates, candidate{
			Fingerprint: item.Fingerprint, Kind: item.Kind, State: item.State,
			OccurredAt: item.OccurredAt, DueAt: item.DueAt,
		})
	}
	sort.Slice(candidates, func(i, j int) bool {
		if candidates[i].Kind != candidates[j].Kind {
			return candidates[i].Kind < candidates[j].Kind
		}
		return candidates[i].Fingerprint < candidates[j].Fingerprint
	})
	return alertShadowFingerprint(struct {
		Account               string                          `json:"account"`
		Mode                  string                          `json:"mode"`
		AsOf                  time.Time                       `json:"as_of"`
		PolicyFingerprint     rpc.Fingerprint                 `json:"policy_fingerprint"`
		Candidates            []candidate                     `json:"candidates"`
		SourceHealth          rpc.NudgeSourceHealth           `json:"source_health"`
		StoreHealth           rpc.NudgeInputHealth            `json:"store_health"`
		ConfirmedFlowCoverage *rpc.NudgeConfirmedFlowCoverage `json:"confirmed_flow_coverage,omitempty"`
	}{
		input.Scope.account, input.Scope.mode, result.AsOf.UTC(), input.PolicyFingerprint, candidates,
		rpc.NormalizeNudgeSourceHealth(result.SourceHealth, len(result.Candidates)), input.StoreHealth, result.ConfirmedFlowCoverage,
	})
}
