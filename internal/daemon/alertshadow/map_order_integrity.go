// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"sort"
	"strconv"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func alertShadowMapOrderIntegrity(scope BrokerScope, input OrderIntegrityInput, observedAt time.Time, previous map[string]struct{}) (SourceBatch, map[string]struct{}) {
	evidenceAsOf := input.EvidenceAsOf.UTC()
	if evidenceAsOf.IsZero() {
		evidenceAsOf = input.AsOf.UTC()
	}
	policyFingerprint := stateio.OpaqueIdentity("order-integrity-policy", "order-integrity-classifier-v1")
	batch := SourceBatch{
		Source: rpc.AlertSourceOrderIntegrity, Status: alertShadowStatusUnavailable, Reason: alertShadowReasonSourceHealthUnavailable,
		InputAsOf: input.AsOf.UTC(), ObservedAt: observedAt.UTC(), EvidenceAsOf: evidenceAsOf,
		EvidenceHealth: rpc.AlertEvidenceUnavailable, FreshUntil: observedAt.UTC().Add(alertShadowOrderSilenceHorizon),
		PolicyFingerprint: policyFingerprint, NegativeSeverity: rpc.AlertSeverityUrgent,
		NegativeDestination: rpc.AlertDestinationAlerts, Scope: scope, Observations: []EpisodeObservation{},
	}
	next := make(map[string]struct{})
	switch input.Status {
	case OrderIntegrityHealthStale:
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusStale, alertShadowReasonSourceHealthStale, rpc.AlertEvidenceStale
		return batch, next
	case OrderIntegrityHealthUnavailable:
		return batch, next
	case OrderIntegrityHealthCurrent:
		if input.EvidenceAsOf.IsZero() || input.EvidenceAsOf.After(input.AsOf) {
			batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonSourceTimeInvalid, rpc.AlertEvidenceError
			return batch, next
		}
	default:
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonSnapshotInvalid, rpc.AlertEvidenceError
		return batch, next
	}

	pending := false
	for _, order := range input.Orders {
		if !order.Open || order.ReconciliationKind == "" {
			continue
		}
		routeKey := orderViewKey(order)
		if routeKey == "" || order.ReconciliationSeverity != rpc.OrderReconciliationSeverityCritical {
			batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
			batch.Covered = false
			return batch, make(map[string]struct{})
		}
		confirmationKey := stateio.OpaqueIdentity("order-integrity-confirmation", routeKey, order.ReconciliationKind,
			strconv.FormatFloat(order.Remaining, 'g', -1, 64), strconv.FormatFloat(order.ReduceToQuantity, 'g', -1, 64))
		next[confirmationKey] = struct{}{}
		if _, confirmed := previous[confirmationKey]; !confirmed {
			pending = true
			continue
		}
		episodeKey, err := rpc.BuildAlertEpisodeKey(rpc.AlertSourceOrderIntegrity, rpc.AlertKindOrderIntegrity,
			scope.account, scope.mode, routeKey)
		if err != nil {
			batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
			batch.Covered = false
			return batch, make(map[string]struct{})
		}
		evidenceFingerprint, err := alertShadowFingerprint(struct {
			Route       string    `json:"route"`
			Kind        string    `json:"kind"`
			Severity    string    `json:"severity"`
			Remaining   float64   `json:"remaining"`
			ShortRisk   float64   `json:"short_risk"`
			ReduceTo    float64   `json:"reduce_to"`
			BrokerTruth time.Time `json:"broker_truth"`
		}{routeKey, order.ReconciliationKind, order.ReconciliationSeverity, order.Remaining,
			order.ShortRiskQuantity, order.ReduceToQuantity, order.BrokerTruthAsOf.UTC()})
		if err != nil {
			batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
			batch.Covered = false
			return batch, make(map[string]struct{})
		}
		batch.Observations = append(batch.Observations, EpisodeObservation{
			EpisodeKey: episodeKey, Source: rpc.AlertSourceOrderIntegrity, Kind: rpc.AlertKindOrderIntegrity,
			PresentationCode: rpc.AlertPresentationOrderIntegrityMismatch, Active: true, Severity: rpc.AlertSeverityUrgent,
			EvidenceFingerprint: evidenceFingerprint, EvidenceHealth: rpc.AlertEvidenceCurrent,
			Destination: rpc.AlertDestinationAlerts, EvidenceAsOf: evidenceAsOf, ObservedAt: observedAt.UTC(),
			PolicyFingerprint: policyFingerprint, ProducerDecisionReason: alertShadowDecisionOrderIntegrityActive,
		})
	}
	negativeFingerprint, err := alertShadowFingerprint(struct {
		Policy string   `json:"policy"`
		Open   []string `json:"open_confirmations"`
	}{policyFingerprint, sortedAlertShadowKeys(next)})
	if err != nil {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
		return batch, make(map[string]struct{})
	}
	batch.NegativeEvidenceFingerprint = negativeFingerprint
	if pending {
		batch.Status, batch.Reason, batch.EvidenceHealth = StatusPartial, alertShadowReasonConfirmationPending, rpc.AlertEvidencePartial
		for i := range batch.Observations {
			batch.Observations[i].EvidenceHealth = rpc.AlertEvidencePartial
		}
		return batch, next
	}
	batch.Covered, batch.NegativeReady = true, true
	batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusCurrent, alertShadowReasonCurrent, rpc.AlertEvidenceCurrent
	sort.Slice(batch.Observations, func(i, j int) bool { return batch.Observations[i].EpisodeKey < batch.Observations[j].EpisodeKey })
	return batch, next
}

func sortedAlertShadowKeys(values map[string]struct{}) []string {
	out := make([]string, 0, len(values))
	for value := range values {
		out = append(out, value)
	}
	sort.Strings(out)
	return out
}

func alertShadowOrderIntegrityInputFingerprint(scope BrokerScope, input OrderIntegrityInput) (string, error) {
	type orderFact struct {
		Route       string    `json:"route"`
		Kind        string    `json:"kind"`
		Severity    string    `json:"severity"`
		Remaining   float64   `json:"remaining"`
		ShortRisk   float64   `json:"short_risk"`
		ReduceTo    float64   `json:"reduce_to"`
		BrokerTruth time.Time `json:"broker_truth"`
	}
	facts := make([]orderFact, 0, len(input.Orders))
	for _, order := range input.Orders {
		if !order.Open || order.ReconciliationKind == "" {
			continue
		}
		facts = append(facts, orderFact{
			Route: orderViewKey(order), Kind: order.ReconciliationKind, Severity: order.ReconciliationSeverity,
			Remaining: order.Remaining, ShortRisk: order.ShortRiskQuantity, ReduceTo: order.ReduceToQuantity,
			BrokerTruth: order.BrokerTruthAsOf.UTC(),
		})
	}
	sort.Slice(facts, func(i, j int) bool { return facts[i].Route < facts[j].Route })
	return alertShadowFingerprint(struct {
		Account      string      `json:"account"`
		Mode         string      `json:"mode"`
		AsOf         time.Time   `json:"as_of"`
		Status       string      `json:"status"`
		EvidenceAsOf time.Time   `json:"evidence_as_of"`
		Facts        []orderFact `json:"facts"`
	}{scope.account, scope.mode, input.AsOf.UTC(), input.Status, input.EvidenceAsOf.UTC(), facts})
}
