// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

func alertShadowMapStress(scope BrokerScope, result rpc.StressResult, observedAt time.Time) SourceBatch {
	batch := SourceBatch{
		Source: rpc.AlertSourceStress, Status: alertShadowStatusUnavailable, Reason: alertShadowReasonSourceHealthUnavailable,
		InputAsOf: result.AsOf.UTC(), ObservedAt: observedAt.UTC(), EvidenceAsOf: result.AsOf.UTC(),
		EvidenceHealth: rpc.AlertEvidenceUnavailable, PolicyFingerprint: result.PolicyFingerprint.Key,
		NegativeEvidenceFingerprint: result.Fingerprint.Key, NegativeDestination: rpc.AlertDestinationAlerts,
		FreshUntil:   alertShadowStressFreshUntil(result, observedAt),
		Scope:        scope,
		Observations: []EpisodeObservation{},
	}
	covered, health, reason, evidenceAsOf := alertShadowStressHealth(result)
	batch.Covered = covered
	batch.EvidenceHealth = health
	batch.Reason = reason
	if !evidenceAsOf.IsZero() {
		batch.EvidenceAsOf = evidenceAsOf
	}
	batch.Status = alertShadowStatusForEvidence(health)
	if covered {
		batch.Status = alertShadowStatusCurrent
		batch.Reason = alertShadowReasonCurrent
	}
	if result.Fingerprint.Version != rpc.StressFingerprintVersion || !ValidRegistryFingerprint(result.Fingerprint.Key) {
		batch.Covered = false
		batch.NegativeReady = false
		batch.Status = alertShadowStatusError
		batch.Reason = ReasonEvidenceFingerprintInvalid
		batch.EvidenceHealth = rpc.AlertEvidenceError
		return batch
	}
	if result.PolicyFingerprint.Version != risk.StressPolicyFingerprintVersion || !ValidRegistryFingerprint(result.PolicyFingerprint.Key) {
		batch.Covered = false
		batch.NegativeReady = false
		batch.Status = alertShadowStatusError
		batch.Reason = alertShadowReasonPolicyFingerprintInvalid
		batch.EvidenceHealth = rpc.AlertEvidenceError
		return batch
	}
	severity, ok := alertShadowStressSeverity(result.Severity)
	if !ok {
		batch.Covered = false
		batch.NegativeReady = false
		batch.Status = alertShadowStatusError
		batch.Reason = alertShadowReasonCandidateInvalid
		batch.EvidenceHealth = rpc.AlertEvidenceError
		return batch
	}
	batch.NegativeSeverity = severity
	batch.NegativeReady = !batch.EvidenceAsOf.IsZero()
	if alertShadowStressOccurrenceEligible(result) {
		episodeKey, err := rpc.BuildAlertEpisodeKey(
			rpc.AlertSourceStress, rpc.AlertKindPortfolioRisk,
			scope.account, scope.mode, stressEpisodeIdentity,
		)
		if err != nil {
			batch.Covered = false
			batch.NegativeReady = false
			batch.Status = alertShadowStatusError
			batch.Reason = alertShadowReasonCandidateInvalid
			batch.EvidenceHealth = rpc.AlertEvidenceError
			return batch
		}
		batch.Observations = append(batch.Observations, EpisodeObservation{
			EpisodeKey: episodeKey, Source: rpc.AlertSourceStress, Kind: rpc.AlertKindPortfolioRisk,
			PresentationCode: rpc.AlertPresentationPortfolioStress, Active: true, Severity: severity,
			EvidenceFingerprint: result.Fingerprint.Key, EvidenceHealth: batch.EvidenceHealth,
			Destination: rpc.AlertDestinationAlerts, EvidenceAsOf: batch.EvidenceAsOf, ObservedAt: observedAt.UTC(),
			PolicyFingerprint: result.PolicyFingerprint.Key, ProducerDecisionReason: alertShadowDecisionLegacyGateActive,
		})
	}
	margin, marginActive, marginObserved := alertShadowMarginObservation(scope, result, batch, observedAt)
	batch.MarginEvidenceObserved = marginObserved
	if marginActive {
		batch.Observations = append(batch.Observations, margin)
	}
	return batch
}

// alertShadowMarginObservation is the independent account-risk producer: a
// low margin cushion alerts on its own authority, without the market
// confirmation the top-level stress verdict requires — the alert channel must
// not stay silent through an account-only emergency in a calm market.
// Severity comes from the margin signal the stress engine already raised from
// Rulebook rule 19's verdict and its watch and act bands, so this producer
// owns no thresholds and the policy keeps exactly one copy. Recovery rides
// the synthesized source-level negative, gated by MarginEvidenceObserved: an
// observed healthy cushion recovers the episode, an unobserved cushion holds
// it.
func alertShadowMarginObservation(scope BrokerScope, result rpc.StressResult, batch SourceBatch, observedAt time.Time) (observation EpisodeObservation, active, observed bool) {
	var worst risk.SignalSeverity
	for _, sig := range result.Signals {
		if sig.ID != risk.SignalMarginCushionLow && sig.ID != risk.SignalLookAheadCushionLow {
			continue
		}
		if worst == "" || alertShadowStressSeverityAtLeast(sig.Severity, worst) {
			worst = sig.Severity
		}
	}
	// CushionPct is Rulebook rule 19's measure (amendment 19), present only
	// when rule 19 measured the headroom; the look-ahead figure is context
	// and never makes an unmeasured cushion observed.
	observed = worst != "" || result.Portfolio.CushionPct != nil
	if worst == "" {
		return EpisodeObservation{}, false, observed
	}
	severity, ok := alertShadowStressSeverity(worst)
	if !ok {
		return EpisodeObservation{}, false, observed
	}
	episodeKey, err := rpc.BuildAlertEpisodeKey(
		rpc.AlertSourceStress, rpc.AlertKindMarginSafety,
		scope.account, scope.mode, marginEpisodeIdentity,
	)
	if err != nil {
		return EpisodeObservation{}, false, observed
	}
	return EpisodeObservation{
		EpisodeKey: episodeKey, Source: rpc.AlertSourceStress, Kind: rpc.AlertKindMarginSafety,
		PresentationCode: rpc.AlertPresentationMarginCushion, Active: true, Severity: severity,
		EvidenceFingerprint: result.Fingerprint.Key, EvidenceHealth: batch.EvidenceHealth,
		Destination: rpc.AlertDestinationAlerts, EvidenceAsOf: batch.EvidenceAsOf, ObservedAt: observedAt.UTC(),
		PolicyFingerprint: result.PolicyFingerprint.Key, ProducerDecisionReason: alertShadowDecisionMarginIndependent,
	}, true, observed
}

func alertShadowStressFreshUntil(result rpc.StressResult, observedAt time.Time) time.Time {
	deadline := observedAt.UTC().Add(alertShadowStressSilenceHorizon)
	for _, source := range result.SourceHealth {
		if source.AsOf.IsZero() || source.MaxAgeSeconds <= 0 {
			continue
		}
		candidate := source.AsOf.UTC().Add(time.Duration(source.MaxAgeSeconds) * time.Second)
		if candidate.Before(deadline) {
			deadline = candidate
		}
	}
	if deadline.Before(observedAt) {
		return observedAt.UTC()
	}
	return deadline
}

func alertShadowStressHealth(result rpc.StressResult) (bool, rpc.AlertEvidenceHealth, string, time.Time) {
	if result.PortfolioAlertRelevant == nil {
		return false, rpc.AlertEvidencePartial, alertShadowReasonMissingRelevanceStamp, alertShadowOldestStressSourceTime(result)
	}
	if strings.TrimSpace(result.InputHealth) != "ok" {
		return false, rpc.AlertEvidencePartial, alertShadowReasonInputHealthNotOK, alertShadowOldestStressSourceTime(result)
	}
	if len(result.SourceHealth) == 0 {
		return false, rpc.AlertEvidenceUnavailable, alertShadowReasonSourceHealthMissing, result.AsOf.UTC()
	}
	required := map[string]bool{"account": false, "positions": false, "regime": false}
	seen := make(map[string]struct{}, len(result.SourceHealth))
	evidenceAsOf := time.Time{}
	worstHealth := rpc.AlertEvidenceCurrent
	worstReason := alertShadowReasonCurrent
	for _, source := range result.SourceHealth {
		name := strings.TrimSpace(source.Source)
		if _, duplicate := seen[name]; duplicate || name == "" {
			return false, rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, alertShadowOldestStressSourceTime(result)
		}
		seen[name] = struct{}{}
		if _, ok := required[name]; ok {
			required[name] = true
		} else if name != "market_events" {
			return false, rpc.AlertEvidenceError, alertShadowReasonSourceHealthError, alertShadowOldestStressSourceTime(result)
		}
		if source.AsOf.IsZero() || source.AsOf.After(result.AsOf) {
			return false, rpc.AlertEvidenceError, alertShadowReasonSourceTimeInvalid, alertShadowOldestStressSourceTime(result)
		}
		if source.Fingerprint == nil || strings.TrimSpace(source.Fingerprint.Version) == "" || !ValidRegistryFingerprint(source.Fingerprint.Key) {
			return false, rpc.AlertEvidenceError, ReasonEvidenceFingerprintInvalid, alertShadowOldestStressSourceTime(result)
		}
		if evidenceAsOf.IsZero() || source.AsOf.Before(evidenceAsOf) {
			evidenceAsOf = source.AsOf.UTC()
		}
		rowHealth, rowReason := alertShadowStressSourceHealth(source)
		if alertShadowEvidenceRank(rowHealth) > alertShadowEvidenceRank(worstHealth) {
			worstHealth, worstReason = rowHealth, rowReason
		}
	}
	for _, present := range required {
		if !present {
			return false, rpc.AlertEvidencePartial, alertShadowReasonSourceHealthIncomplete, evidenceAsOf
		}
	}
	if worstHealth != rpc.AlertEvidenceCurrent {
		return false, worstHealth, worstReason, evidenceAsOf
	}
	return true, rpc.AlertEvidenceCurrent, alertShadowReasonCurrent, evidenceAsOf
}

func alertShadowStressSourceHealth(source rpc.SourceHealth) (rpc.AlertEvidenceHealth, string) {
	if source.MaxAgeSeconds > 0 && source.AgeSeconds > source.MaxAgeSeconds {
		return rpc.AlertEvidenceStale, alertShadowReasonSourceHealthStale
	}
	switch source.Status {
	case rpc.SourceStatusOK:
		return rpc.AlertEvidenceCurrent, alertShadowReasonCurrent
	case rpc.SourceStatusStale:
		return rpc.AlertEvidenceStale, alertShadowReasonSourceHealthStale
	case rpc.SourceStatusPartial, rpc.SourceStatusDegraded:
		return rpc.AlertEvidencePartial, alertShadowReasonSourceHealthIncomplete
	case rpc.SourceStatusUnknown:
		return rpc.AlertEvidenceUnavailable, alertShadowReasonSourceHealthUnavailable
	default:
		return rpc.AlertEvidenceError, alertShadowReasonSourceHealthError
	}
}

func alertShadowOldestStressSourceTime(result rpc.StressResult) time.Time {
	oldest := time.Time{}
	for _, source := range result.SourceHealth {
		if source.AsOf.IsZero() {
			continue
		}
		if oldest.IsZero() || source.AsOf.Before(oldest) {
			oldest = source.AsOf.UTC()
		}
	}
	if oldest.IsZero() {
		return result.AsOf.UTC()
	}
	return oldest
}

func alertShadowStressOccurrenceEligible(result rpc.StressResult) bool {
	// This is intentionally identical to internal/app/alerts' approved legacy
	// occurrence policy. Nil relevance fails open for the positive gate only.
	relevant := result.PortfolioAlertRelevant == nil || *result.PortfolioAlertRelevant
	return relevant && (alertShadowStressSeverityAtLeast(result.Severity, risk.SeverityWatch) ||
		alertShadowStressSeverityAtLeast(result.Severity, risk.SeverityAct) ||
		result.Action == "defend" || result.Action == "rebalance" || result.Action == "confirm_inputs")
}

func alertShadowStressSeverityAtLeast(got, want risk.SignalSeverity) bool {
	rank := map[risk.SignalSeverity]int{
		risk.SeverityObserve: 0, risk.SeverityWatch: 1, risk.SeverityAct: 2, risk.SeverityUrgent: 3,
	}
	return rank[got] >= rank[want]
}

func alertShadowStressSeverity(severity risk.SignalSeverity) (rpc.AlertSeverity, bool) {
	switch severity {
	case risk.SeverityObserve:
		return rpc.AlertSeverityObserve, true
	case risk.SeverityWatch:
		return rpc.AlertSeverityWatch, true
	case risk.SeverityAct:
		return rpc.AlertSeverityAct, true
	case risk.SeverityUrgent:
		return rpc.AlertSeverityUrgent, true
	default:
		return "", false
	}
}

// MapRulebook maps the rulebook's rows onto observations. A not-evaluated row
// that RulebookSafeNotEvaluated rejects makes the whole source an error; an
// unknown row only leaves its own rule uncovered.
func alertShadowStressInputFingerprint(scope BrokerScope, result rpc.StressResult) (string, error) {
	type sourceHealth struct {
		Source      string           `json:"source"`
		Status      string           `json:"status"`
		AsOf        time.Time        `json:"as_of"`
		Age         int64            `json:"age"`
		MaxAge      int64            `json:"max_age"`
		Fingerprint *rpc.Fingerprint `json:"fingerprint,omitempty"`
	}
	health := make([]sourceHealth, 0, len(result.SourceHealth))
	for _, source := range result.SourceHealth {
		health = append(health, sourceHealth{
			Source: source.Source, Status: source.Status, AsOf: source.AsOf, Age: source.AgeSeconds,
			MaxAge: source.MaxAgeSeconds, Fingerprint: source.Fingerprint,
		})
	}
	sort.Slice(health, func(i, j int) bool { return health[i].Source < health[j].Source })
	return alertShadowFingerprint(struct {
		Account           string              `json:"account"`
		Mode              string              `json:"mode"`
		AsOf              time.Time           `json:"as_of"`
		Fingerprint       rpc.Fingerprint     `json:"fingerprint"`
		PolicyFingerprint rpc.Fingerprint     `json:"policy_fingerprint"`
		Action            string              `json:"action"`
		Severity          risk.SignalSeverity `json:"severity"`
		Relevance         *bool               `json:"relevance,omitempty"`
		InputHealth       string              `json:"input_health"`
		SourceHealth      []sourceHealth      `json:"source_health"`
	}{
		Account: scope.account, Mode: scope.mode, AsOf: result.AsOf.UTC(),
		Fingerprint: result.Fingerprint, PolicyFingerprint: result.PolicyFingerprint,
		Action: result.Action, Severity: result.Severity, Relevance: result.PortfolioAlertRelevant,
		InputHealth: result.InputHealth, SourceHealth: health,
	})
}
