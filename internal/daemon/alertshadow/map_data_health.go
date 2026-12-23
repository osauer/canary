// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

type DataHealthFact struct {
	Root         string    `json:"root"`
	Status       string    `json:"status"`
	Cadence      string    `json:"cadence,omitempty"`
	Code         int       `json:"code,omitempty"`
	EvidenceAsOf time.Time `json:"evidence_as_of"`
}

type alertShadowDataHealthSemanticFact struct {
	Root    string `json:"root"`
	Status  string `json:"status"`
	Cadence string `json:"cadence,omitempty"`
	Code    int    `json:"code,omitempty"`
}

func alertShadowMapDataHealth(input DataHealthInput, observedAt time.Time) SourceBatch {
	policyFingerprint := stateio.OpaqueIdentity("alert-shadow-data-health-policy", "root-source-v1")
	batch := SourceBatch{
		Source: rpc.AlertSourceDataHealth, Status: alertShadowStatusUnavailable, Reason: alertShadowReasonSourceHealthUnavailable,
		InputAsOf: input.AsOf.UTC(), ObservedAt: observedAt.UTC(), EvidenceAsOf: input.AsOf.UTC(),
		EvidenceHealth: rpc.AlertEvidenceUnavailable, FreshUntil: observedAt.UTC().Add(alertShadowDataHealthSilenceHorizon),
		PolicyFingerprint: policyFingerprint, NegativeSeverity: rpc.AlertSeverityWatch,
		NegativeDestination: rpc.AlertDestinationAlerts, Scope: input.Scope, Observations: []EpisodeObservation{},
	}
	facts, reason, valid, current := DataHealthFacts(input)
	if !valid {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, reason, rpc.AlertEvidenceError
		return batch
	}
	if !current {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusUnavailable, reason, rpc.AlertEvidenceUnavailable
		return batch
	}
	semanticFacts := alertShadowDataHealthSemanticFacts(facts)
	negativeFingerprint, err := alertShadowFingerprint(struct {
		Policy string                              `json:"policy"`
		Facts  []alertShadowDataHealthSemanticFact `json:"facts"`
	}{policyFingerprint, semanticFacts})
	if err != nil {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
		return batch
	}
	batch.NegativeEvidenceFingerprint = negativeFingerprint
	batch.Covered, batch.NegativeReady = true, true
	batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusCurrent, alertShadowReasonCurrent, rpc.AlertEvidenceCurrent
	for i, fact := range facts {
		episodeKey, err := rpc.BuildAlertEpisodeKey(rpc.AlertSourceDataHealth, rpc.AlertKindDataHealth,
			input.Scope.account, input.Scope.mode, fact.Root)
		if err != nil {
			batch.Covered, batch.NegativeReady = false, false
			batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
			return batch
		}
		evidenceFingerprint, err := alertShadowFingerprint(struct {
			Policy string                            `json:"policy"`
			Fact   alertShadowDataHealthSemanticFact `json:"fact"`
		}{policyFingerprint, semanticFacts[i]})
		if err != nil {
			batch.Covered, batch.NegativeReady = false, false
			batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
			return batch
		}
		batch.Observations = append(batch.Observations, EpisodeObservation{
			EpisodeKey: episodeKey, Source: rpc.AlertSourceDataHealth, Kind: rpc.AlertKindDataHealth,
			PresentationCode: DataHealthPresentationCode(fact.Root), Active: true, Severity: rpc.AlertSeverityWatch,
			EvidenceFingerprint: evidenceFingerprint, EvidenceHealth: rpc.AlertEvidenceCurrent,
			Destination: rpc.AlertDestinationAlerts, EvidenceAsOf: fact.EvidenceAsOf, ObservedAt: observedAt.UTC(),
			PolicyFingerprint: policyFingerprint, ProducerDecisionReason: alertShadowDecisionDataHealthActive,
		})
	}
	return batch
}

// DataHealthFacts reduces an evaluation to its degraded roots, a reason, and
// whether it is valid and current. While the gateway is connecting it is valid
// but not current.
func DataHealthFacts(input DataHealthInput) ([]DataHealthFact, string, bool, bool) {
	if input.AsOf.IsZero() {
		return nil, alertShadowReasonSourceTimeInvalid, false, false
	}
	facts := []DataHealthFact{}
	switch input.GatewayPhase {
	case GatewayConnecting:
		if input.Health.Connected {
			return nil, alertShadowReasonSourceHealthError, false, false
		}
		return nil, alertShadowReasonConfirmationPending, true, false
	case GatewayFailed:
		if input.Health.Connected {
			return nil, alertShadowReasonSourceHealthError, false, false
		}
		facts = append(facts, DataHealthFact{Root: "gateway", Status: "unavailable", EvidenceAsOf: input.AsOf.UTC()})
	case GatewayReady:
		if !input.Health.Connected {
			return nil, alertShadowReasonSourceHealthError, false, false
		}
	default:
		return nil, alertShadowReasonSourceHealthError, false, false
	}
	subsystems, subsystemFacts, refusal := dataHealthSubsystemFacts(input)
	if refusal != "" {
		return nil, refusal, false, false
	}
	facts = append(facts, subsystemFacts...)
	facts = append(facts, dataHealthExpectedFacts(input, subsystems)...)
	if input.Health.Connected {
		farmStatus, farmEvidenceAt, ok := alertShadowDataFarmAggregate(input, subsystems)
		if !ok {
			return nil, alertShadowReasonSourceHealthError, false, false
		}
		if farmStatus != "ready" {
			facts = append(facts, DataHealthFact{Root: "data_farms", Status: farmStatus, EvidenceAsOf: farmEvidenceAt})
		}
	}
	qualityFacts, refusal := dataHealthQualityFacts(input)
	if refusal != "" {
		return nil, refusal, false, false
	}
	facts = append(facts, qualityFacts...)
	sort.Slice(facts, func(i, j int) bool { return facts[i].Root < facts[j].Root })
	return facts, alertShadowReasonCurrent, true, true
}

// dataHealthSubsystemFacts returns the subsystem rows by name and a fact for
// each degraded root capability. A malformed or repeated row, or a missing
// storage row, refuses the snapshot with the returned reason.
func dataHealthSubsystemFacts(input DataHealthInput) (subsystems map[string]rpc.SubsystemHealth, facts []DataHealthFact, refusal string) {
	subsystems = make(map[string]rpc.SubsystemHealth, len(input.Health.Subsystems))
	for _, subsystem := range input.Health.Subsystems {
		name := strings.ToLower(strings.TrimSpace(subsystem.Name))
		status := strings.ToLower(strings.TrimSpace(subsystem.Status))
		if name == "" || status == "" {
			return nil, nil, alertShadowReasonSourceHealthError
		}
		if _, duplicate := subsystems[name]; duplicate {
			return nil, nil, alertShadowReasonSourceHealthError
		}
		subsystems[name] = subsystem
		if !subsystem.LastErrorAt.IsZero() && subsystem.LastErrorAt.After(input.AsOf) {
			return nil, nil, alertShadowReasonSourceTimeInvalid
		}
		// v1 keeps only independent root capabilities here. Gateway-derived
		// quote/history/chain rows and normal computing/disabled work would
		// multiply one outage into several noisy episodes.
		if name != "storage" && name != "proposals" && name != "opportunities" && name != "config" {
			continue
		}
		switch status {
		case "ready":
			continue
		case "computing", "disabled":
			if name != "storage" {
				continue
			}
			return nil, nil, alertShadowReasonSourceHealthError
		case "degraded", "unavailable", "error":
			evidenceAt := subsystem.LastErrorAt.UTC()
			if evidenceAt.IsZero() {
				evidenceAt = input.AsOf.UTC()
			}
			facts = append(facts, DataHealthFact{Root: "subsystem:" + name, Status: status, EvidenceAsOf: evidenceAt})
		default:
			return nil, nil, alertShadowReasonSourceHealthError
		}
	}
	if _, storageSeen := subsystems["storage"]; !storageSeen {
		return nil, nil, alertShadowReasonSourceHealthMissing
	}
	return subsystems, facts, ""
}

// dataHealthExpectedFacts reports an optional producer that should be running
// but is absent or disabled as unavailable.
func dataHealthExpectedFacts(input DataHealthInput, subsystems map[string]rpc.SubsystemHealth) []DataHealthFact {
	var facts []DataHealthFact
	for _, expected := range []struct {
		name    string
		enabled bool
	}{{"proposals", input.ProposalsExpected}, {"opportunities", input.OpportunitiesExpected}} {
		if !expected.enabled {
			continue
		}
		row, ok := subsystems[expected.name]
		if !ok || strings.EqualFold(strings.TrimSpace(row.Status), "disabled") {
			facts = append(facts, DataHealthFact{Root: "subsystem:" + expected.name, Status: "unavailable", EvidenceAsOf: input.AsOf.UTC()})
		}
	}
	return facts
}

// dataHealthQualityFacts returns a fact for each data surface that is neither
// current nor waiting for its next due time. A malformed or repeated row
// refuses the snapshot with the returned reason.
func dataHealthQualityFacts(input DataHealthInput) (facts []DataHealthFact, refusal string) {
	seenQuality := make(map[string]struct{}, len(input.Health.DataQuality))
	for _, quality := range input.Health.DataQuality {
		surface := strings.ToLower(strings.TrimSpace(quality.Surface))
		status := strings.ToLower(strings.TrimSpace(quality.Status))
		cadence := strings.ToLower(strings.TrimSpace(quality.CadenceState))
		if surface == "" || status == "" {
			return nil, alertShadowReasonSourceHealthError
		}
		if _, duplicate := seenQuality[surface]; duplicate {
			return nil, alertShadowReasonSourceHealthError
		}
		seenQuality[surface] = struct{}{}
		if !quality.AsOf.IsZero() && quality.AsOf.After(input.AsOf) {
			return nil, alertShadowReasonSourceTimeInvalid
		}
		switch cadence {
		case "", rpc.DataCadenceCurrent, rpc.DataCadenceNotDue, rpc.DataCadenceMissedSession, rpc.DataCadenceNoLastGood, rpc.DataCadenceUnknown:
		default:
			return nil, alertShadowReasonSourceHealthError
		}
		switch status {
		case "ok", "ready", "partial", "stale", "degraded", "unavailable", "error":
		default:
			return nil, alertShadowReasonSourceHealthError
		}
		if cadence == rpc.DataCadenceNotDue && (status == "ok" || status == "ready" || status == "partial" || status == "stale" || status == "degraded") {
			continue
		}
		if (status == "ok" || status == "ready") && (cadence == "" || cadence == rpc.DataCadenceCurrent) {
			continue
		}
		evidenceAt := quality.AsOf.UTC()
		if evidenceAt.IsZero() {
			evidenceAt = input.AsOf.UTC()
		}
		facts = append(facts, DataHealthFact{Root: "quality:" + surface, Status: status, Cadence: cadence, EvidenceAsOf: evidenceAt})
	}
	return facts, ""
}

func alertShadowDataFarmAggregate(input DataHealthInput, subsystems map[string]rpc.SubsystemHealth) (string, time.Time, bool) {
	status := "ready"
	evidenceAt := input.AsOf.UTC()
	subsystemUnavailable := false
	for _, name := range []string{"quote", "history", "chain"} {
		subsystem, ok := subsystems[name]
		if !ok {
			return "", time.Time{}, false
		}
		rowStatus := strings.ToLower(strings.TrimSpace(subsystem.Status))
		switch rowStatus {
		case "ready":
		case "degraded":
			// A degraded readiness row can mean only that this daemon did not
			// observe TWS's informational farm-connected notice. Absence of a
			// positive notice is diagnostic uncertainty, not evidence that a
			// farm failed. Explicit broken/disconnected rows below own incidents.
		case "unavailable", "error":
			subsystemUnavailable = true
		default:
			return "", time.Time{}, false
		}
		if !subsystem.LastErrorAt.IsZero() && subsystem.LastErrorAt.Before(evidenceAt) {
			evidenceAt = subsystem.LastErrorAt.UTC()
		}
	}
	if len(input.Health.DataFarms) == 0 && subsystemUnavailable {
		// Withhold a new verdict when a dependent subsystem is unavailable but
		// the daemon has no typed farm-failure evidence.
		return "", time.Time{}, false
	}
	for _, farm := range input.Health.DataFarms {
		farmType := strings.ToLower(strings.TrimSpace(farm.Type))
		farmStatus := strings.ToLower(strings.TrimSpace(farm.Status))
		switch farmType {
		case "market", "historical", "security_definition", "connectivity":
		default:
			return "", time.Time{}, false
		}
		if farmStatus != "disconnected" && farmStatus != "broken" {
			return "", time.Time{}, false
		}
		if !farm.AsOf.IsZero() && farm.AsOf.After(input.AsOf) {
			return "", time.Time{}, false
		}
		if !farm.AsOf.IsZero() && farm.AsOf.Before(evidenceAt) {
			evidenceAt = farm.AsOf.UTC()
		}
		if farmStatus == "broken" {
			status = "unavailable"
		} else if status == "ready" {
			status = "degraded"
		}
	}
	return status, evidenceAt, true
}

func alertShadowDataHealthSemanticFacts(facts []DataHealthFact) []alertShadowDataHealthSemanticFact {
	out := make([]alertShadowDataHealthSemanticFact, 0, len(facts))
	for _, fact := range facts {
		out = append(out, alertShadowDataHealthSemanticFact{Root: fact.Root, Status: fact.Status, Cadence: fact.Cadence, Code: fact.Code})
	}
	return out
}

// DataHealthPresentationCode names the copy a degraded root is shown with.
func DataHealthPresentationCode(root string) rpc.AlertPresentationCode {
	switch root {
	case "gateway":
		return rpc.AlertPresentationDataHealthGateway
	case "subsystem:storage":
		return rpc.AlertPresentationDataHealthStorage
	case "subsystem:proposals":
		return rpc.AlertPresentationDataHealthProposals
	case "subsystem:opportunities":
		return rpc.AlertPresentationDataHealthOpportunities
	case "subsystem:config":
		return rpc.AlertPresentationDataHealthConfig
	case "data_farms":
		return rpc.AlertPresentationDataHealthDataFarms
	case "quality:regime":
		return rpc.AlertPresentationDataHealthRegime
	case "quality:gamma":
		return rpc.AlertPresentationDataHealthGamma
	default:
		return rpc.AlertPresentationDataHealthQuality
	}
}

func DataHealthInputFingerprint(input DataHealthInput) (string, error) {
	type subsystem struct {
		Name   string `json:"name"`
		Status string `json:"status"`
	}
	type quality struct {
		Surface string `json:"surface"`
		Status  string `json:"status"`
		Cadence string `json:"cadence,omitempty"`
	}
	type farm struct {
		Type   string `json:"type"`
		Status string `json:"status"`
		Code   int    `json:"code,omitempty"`
	}
	subsystems := make([]subsystem, 0, len(input.Health.Subsystems))
	for _, row := range input.Health.Subsystems {
		subsystems = append(subsystems, subsystem{Name: strings.ToLower(strings.TrimSpace(row.Name)),
			Status: strings.ToLower(strings.TrimSpace(row.Status))})
	}
	sort.Slice(subsystems, func(i, j int) bool { return subsystems[i].Name < subsystems[j].Name })
	qualities := make([]quality, 0, len(input.Health.DataQuality))
	for _, row := range input.Health.DataQuality {
		qualities = append(qualities, quality{Surface: strings.ToLower(strings.TrimSpace(row.Surface)),
			Status: strings.ToLower(strings.TrimSpace(row.Status)), Cadence: strings.ToLower(strings.TrimSpace(row.CadenceState))})
	}
	sort.Slice(qualities, func(i, j int) bool { return qualities[i].Surface < qualities[j].Surface })
	farms := make([]farm, 0, len(input.Health.DataFarms))
	for _, row := range input.Health.DataFarms {
		farms = append(farms, farm{Type: strings.ToLower(strings.TrimSpace(row.Type)),
			Status: strings.ToLower(strings.TrimSpace(row.Status)), Code: row.Code})
	}
	sort.Slice(farms, func(i, j int) bool {
		if farms[i].Type != farms[j].Type {
			return farms[i].Type < farms[j].Type
		}
		if farms[i].Code != farms[j].Code {
			return farms[i].Code < farms[j].Code
		}
		return farms[i].Status < farms[j].Status
	})
	facts, reason, valid, current := DataHealthFacts(input)
	return alertShadowFingerprint(struct {
		Account               string                              `json:"account"`
		Mode                  string                              `json:"mode"`
		Connected             bool                                `json:"connected"`
		GatewayPhase          GatewayPhase                        `json:"gateway_phase"`
		ProposalsExpected     bool                                `json:"proposals_expected"`
		OpportunitiesExpected bool                                `json:"opportunities_expected"`
		Subsystems            []subsystem                         `json:"subsystems"`
		Quality               []quality                           `json:"quality"`
		Farms                 []farm                              `json:"farms"`
		Facts                 []alertShadowDataHealthSemanticFact `json:"facts"`
		Reason                string                              `json:"reason"`
		Valid                 bool                                `json:"valid"`
		Current               bool                                `json:"current"`
	}{input.Scope.account, input.Scope.mode, input.Health.Connected, input.GatewayPhase, input.ProposalsExpected,
		input.OpportunitiesExpected, subsystems, qualities, farms, alertShadowDataHealthSemanticFacts(facts), reason, valid, current})
}
