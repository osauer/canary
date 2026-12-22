// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

var evidenceTestNow = time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)

// TestRulebookEvidenceStates pins what one Rulebook snapshot may claim: a
// malformed snapshot reports its worst defect, the first of equal rank, and a
// degraded input leaves only the rules that rest on it uncovered.
func TestRulebookEvidenceStates(t *testing.T) {
	now := evidenceTestNow
	health := func(r *rpc.RulesResult, source, status string) {
		for i := range r.InputHealth {
			if r.InputHealth[i].Source == source {
				r.InputHealth[i].Status = status
				r.Status = "degraded"
			}
		}
	}
	rule := func(r *rpc.RulesResult, id string) *risk.RuleRow {
		for i := range r.Rules {
			if r.Rules[i].ID == id {
				return &r.Rules[i]
			}
		}
		t.Fatalf("no rule %s", id)
		return nil
	}
	for _, tt := range []struct {
		name, status, reason string
		evidence             rpc.AlertEvidenceHealth
		edit                 func(r *rpc.RulesResult)
	}{
		{"disabled before a bad policy", alertShadowStatusUnavailable, alertShadowReasonSourceDisabled, rpc.AlertEvidenceUnavailable,
			func(r *rpc.RulesResult) { r.Status, r.PolicyFingerprint = "disabled", nil }},
		{"policy before status", alertShadowStatusError, alertShadowReasonPolicyFingerprintInvalid, rpc.AlertEvidenceError,
			func(r *rpc.RulesResult) { r.Status, r.PolicyFingerprint = "future", nil }},
		{"unknown status", alertShadowStatusError, alertShadowReasonSnapshotInvalid, rpc.AlertEvidenceError,
			func(r *rpc.RulesResult) { r.Status = "future" }},
		{"unnamed source before a bad rule", alertShadowStatusError, alertShadowReasonSourceHealthError, rpc.AlertEvidenceError,
			func(r *rpc.RulesResult) { r.InputHealth[0].Source, r.Rules[0].Mode = " account", "future" }},
		{"repeated source", alertShadowStatusError, alertShadowReasonSourceHealthError, rpc.AlertEvidenceError,
			func(r *rpc.RulesResult) { r.InputHealth = append(r.InputHealth, r.InputHealth[0]) }},
		{"source after the snapshot", alertShadowStatusError, alertShadowReasonSourceTimeInvalid, rpc.AlertEvidenceError,
			func(r *rpc.RulesResult) { r.InputHealth[0].AsOf = now.Add(time.Second) }},
		{"expired source", alertShadowStatusStale, alertShadowReasonSourceHealthStale, rpc.AlertEvidenceStale,
			func(r *rpc.RulesResult) {
				r.InputHealth[0].AsOf, r.InputHealth[0].MaxAgeSeconds = now.Add(-time.Minute), 30
			}},
		{"missing source", StatusPartial, alertShadowReasonSourceHealthIncomplete, rpc.AlertEvidencePartial,
			func(r *rpc.RulesResult) { r.InputHealth = r.InputHealth[1:] }},
		{"missing source with a stale one", alertShadowStatusStale, alertShadowReasonSourceHealthStale, rpc.AlertEvidenceStale,
			func(r *rpc.RulesResult) { health(r, "tape", rpc.SourceStatusStale); r.InputHealth = r.InputHealth[1:] }},
		{"ok with a bad input", alertShadowStatusError, alertShadowReasonSnapshotInconsistent, rpc.AlertEvidenceError,
			func(r *rpc.RulesResult) { health(r, "tape", rpc.SourceStatusStale); r.Status = "ok" }},
		{"degraded with none", alertShadowStatusError, alertShadowReasonSnapshotInconsistent, rpc.AlertEvidenceError,
			func(r *rpc.RulesResult) { r.Status = "degraded" }},
		{"wrong rule number", alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError,
			func(r *rpc.RulesResult) { r.Rules[0].Number++ }},
		{"missing rule", StatusPartial, alertShadowReasonSourceHealthIncomplete, rpc.AlertEvidencePartial,
			func(r *rpc.RulesResult) { r.Rules = r.Rules[1:] }},
		{"unsafe not evaluated", alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError,
			func(r *rpc.RulesResult) { rule(r, risk.RuleNetExposure).Status = risk.RuleStatusNotEvaluated }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			result := rulebookModeTestResult(now)
			result.Rules[len(result.Rules)-1].Status = risk.RuleStatusAct
			tt.edit(&result)
			got := MapRulebook(BrokerScope{account: "redacted", mode: "paper"}, result, now)
			if got.Covered || got.Status != tt.status || got.Reason != tt.reason || got.EvidenceHealth != tt.evidence {
				t.Fatalf("covered %v status %s reason %s evidence %s, want %s %s %s", got.Covered, got.Status, got.Reason, got.EvidenceHealth, tt.status, tt.reason, tt.evidence)
			}
			for _, observation := range got.Observations {
				if observation.EvidenceHealth != tt.evidence {
					t.Fatalf("observation claims %s evidence", observation.EvidenceHealth)
				}
			}
		})
	}

	t.Run("one input gap holds back its own rules", func(t *testing.T) {
		result := rulebookModeTestResult(now)
		health(&result, "tape", rpc.SourceStatusStale)
		rule(&result, risk.RuleWinnerTrim).Status = risk.RuleStatusAct
		rule(&result, risk.RuleSingleNameExposure).Status = risk.RuleStatusWatch
		rule(&result, risk.RuleLossBudget).Status = risk.RuleStatusUnknown
		result.InputHealth[0].MaxAgeSeconds = 30
		got := MapRulebook(BrokerScope{account: "redacted", mode: "paper"}, result, now)
		want := []string{risk.RuleRedOnGreen, risk.RuleWinnerTrim, risk.RuleLossBudget}
		slices.Sort(want)
		if !got.Covered || got.Reason != alertShadowReasonRuleGapDisclosed || !slices.Equal(got.UncoveredRules, want) || len(got.NegativeHold) != 3 {
			t.Fatalf("batch = %+v, want %v uncovered", got, want)
		}
		if !got.FreshUntil.Equal(now.Add(30 * time.Second)) {
			t.Fatalf("fresh until %s, want the earliest input expiry", got.FreshUntil)
		}
		evidence := map[rpc.AlertPresentationCode]rpc.AlertEvidenceHealth{}
		for _, observation := range got.Observations {
			evidence[observation.PresentationCode] = observation.EvidenceHealth
		}
		if want := map[rpc.AlertPresentationCode]rpc.AlertEvidenceHealth{
			alertRulebookPresentationCode(risk.RuleWinnerTrim):         rpc.AlertEvidencePartial,
			alertRulebookPresentationCode(risk.RuleSingleNameExposure): rpc.AlertEvidenceCurrent,
		}; !reflect.DeepEqual(evidence, want) {
			t.Fatalf("observations = %v, want %v", evidence, want)
		}
	})
}

func evidenceTestHealth() DataHealthInput {
	input := DataHealthInput{AsOf: evidenceTestNow, GatewayPhase: GatewayReady, Health: rpc.HealthResult{Connected: true}}
	for _, name := range []string{"storage", "quote", "history", "chain"} {
		input.Health.Subsystems = append(input.Health.Subsystems, rpc.SubsystemHealth{Name: name, Status: "ready"})
	}
	return input
}

// TestDataHealthFactsRefusals pins which defect a refused health snapshot
// names, and that a gateway still connecting is valid without a verdict.
func TestDataHealthFactsRefusals(t *testing.T) {
	later := evidenceTestNow.Add(time.Second)
	for _, tt := range []struct {
		name, reason string
		valid        bool
		edit         func(in *DataHealthInput)
	}{
		{"no time before a bad phase", alertShadowReasonSourceTimeInvalid, false, func(in *DataHealthInput) { in.AsOf, in.GatewayPhase = time.Time{}, "future" }},
		{"unknown phase", alertShadowReasonSourceHealthError, false, func(in *DataHealthInput) { in.GatewayPhase = "future" }},
		{"connecting", alertShadowReasonConfirmationPending, true, func(in *DataHealthInput) { in.GatewayPhase, in.Health.Connected = GatewayConnecting, false }},
		{"connecting yet connected", alertShadowReasonSourceHealthError, false, func(in *DataHealthInput) { in.GatewayPhase = GatewayConnecting }},
		{"failed yet connected", alertShadowReasonSourceHealthError, false, func(in *DataHealthInput) { in.GatewayPhase = GatewayFailed }},
		{"ready yet disconnected", alertShadowReasonSourceHealthError, false, func(in *DataHealthInput) { in.Health.Connected = false }},
		{"no storage row before a missing farm row", alertShadowReasonSourceHealthMissing, false, func(in *DataHealthInput) { in.Health.Subsystems = nil }},
		{"storage disabled", alertShadowReasonSourceHealthError, false, func(in *DataHealthInput) { in.Health.Subsystems[0].Status = "disabled" }},
		{"repeated subsystem before its time", alertShadowReasonSourceHealthError, false, func(in *DataHealthInput) {
			in.Health.Subsystems = append(in.Health.Subsystems, rpc.SubsystemHealth{Name: "Storage", Status: "ready", LastErrorAt: later})
		}},
		{"subsystem error after the snapshot", alertShadowReasonSourceTimeInvalid, false, func(in *DataHealthInput) { in.Health.Subsystems[1].LastErrorAt = later }},
		{"missing farm row", alertShadowReasonSourceHealthError, false, func(in *DataHealthInput) { in.Health.Subsystems = in.Health.Subsystems[:3] }},
		{"repeated surface", alertShadowReasonSourceHealthError, false, func(in *DataHealthInput) {
			in.Health.DataQuality = []rpc.DataQualityHealth{{Surface: "x", Status: "ok"}, {Surface: "X", Status: "ok"}}
		}},
		{"surface time before its cadence", alertShadowReasonSourceTimeInvalid, false, func(in *DataHealthInput) {
			in.Health.DataQuality = []rpc.DataQualityHealth{{Surface: "x", Status: "ok", AsOf: later, CadenceState: "future"}}
		}},
		{"unknown cadence", alertShadowReasonSourceHealthError, false, func(in *DataHealthInput) {
			in.Health.DataQuality = []rpc.DataQualityHealth{{Surface: "x", Status: "ok", CadenceState: "future"}}
		}},
		{"unknown surface status", alertShadowReasonSourceHealthError, false, func(in *DataHealthInput) {
			in.Health.DataQuality = []rpc.DataQualityHealth{{Surface: "x", Status: "future"}}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			input := evidenceTestHealth()
			tt.edit(&input)
			facts, reason, valid, current := DataHealthFacts(input)
			if facts != nil || reason != tt.reason || valid != tt.valid || current {
				t.Fatalf("facts %v reason %s valid %v current %v, want %s valid %v", facts, reason, valid, current, tt.reason, tt.valid)
			}
		})
	}
}

func TestDataHealthFactsNamesEachRootOnce(t *testing.T) {
	now, earlier := evidenceTestNow, evidenceTestNow.Add(-time.Hour)
	input := evidenceTestHealth()
	input.ProposalsExpected, input.OpportunitiesExpected = true, true
	input.Health.Subsystems[0] = rpc.SubsystemHealth{Name: "Storage", Status: "Degraded", LastErrorAt: earlier}
	input.Health.Subsystems = append(input.Health.Subsystems,
		rpc.SubsystemHealth{Name: "proposals", Status: "disabled"}, rpc.SubsystemHealth{Name: "config", Status: "computing"},
		rpc.SubsystemHealth{Name: "scanner", Status: "error"})
	input.Health.DataFarms = []rpc.DataFarmHealth{{Type: "market", Status: "broken", AsOf: earlier}}
	input.Health.DataQuality = []rpc.DataQualityHealth{
		{Surface: "ready", Status: "ready", CadenceState: rpc.DataCadenceCurrent},
		{Surface: "not_due", Status: "stale", CadenceState: rpc.DataCadenceNotDue},
		{Surface: "failed", Status: "error", CadenceState: rpc.DataCadenceNotDue},
		{Surface: "missed", Status: "ok", CadenceState: rpc.DataCadenceMissedSession, AsOf: earlier},
	}
	facts, reason, valid, current := DataHealthFacts(input)
	want := []DataHealthFact{
		{Root: "data_farms", Status: "unavailable", EvidenceAsOf: earlier},
		{Root: "quality:failed", Status: "error", Cadence: rpc.DataCadenceNotDue, EvidenceAsOf: now},
		{Root: "quality:missed", Status: "ok", Cadence: rpc.DataCadenceMissedSession, EvidenceAsOf: earlier},
		{Root: "subsystem:opportunities", Status: "unavailable", EvidenceAsOf: now},
		{Root: "subsystem:proposals", Status: "unavailable", EvidenceAsOf: now},
		{Root: "subsystem:storage", Status: "degraded", EvidenceAsOf: earlier},
	}
	if !reflect.DeepEqual(facts, want) || reason != alertShadowReasonCurrent || !valid || !current {
		t.Fatalf("facts %+v reason %s valid %v current %v, want %+v", facts, reason, valid, current, want)
	}

	input = evidenceTestHealth()
	input.GatewayPhase, input.Health.Connected = GatewayFailed, false
	facts, _, valid, current = DataHealthFacts(input)
	if want := []DataHealthFact{{Root: "gateway", Status: "unavailable", EvidenceAsOf: now}}; !reflect.DeepEqual(facts, want) || !valid || !current {
		t.Fatalf("failed gateway facts %+v valid %v current %v", facts, valid, current)
	}
}

// evidenceTestRegistryDocument is a valid registry of two scopes with two
// open Rulebook episodes each.
func evidenceTestRegistryDocument(t *testing.T) alertEpisodeRegistryDocument {
	t.Helper()
	document := alertEpisodeRegistryDocument{Version: alertEpisodeRegistryDocumentVersion, Scopes: []alertEpisodeRegistryScopeDocument{}}
	for _, account := range []string{"redacted-a", "redacted-b"} {
		scope := BrokerScope{account: account, mode: "paper"}
		result := rulebookModeTestResult(evidenceTestNow)
		result.Rules[0].Status, result.Rules[1].Status = risk.RuleStatusWatch, risk.RuleStatusAct
		batch := MapRulebook(scope, result, evidenceTestNow)
		authority, err := rpc.BuildAlertAuthorityScope(scope.account, scope.mode)
		if err != nil {
			t.Fatal(err)
		}
		sources := []rpc.AlertSource{rpc.AlertSourceRulebook}
		state := alertEpisodeRegistrySourceState{Source: rpc.AlertSourceRulebook, Status: batch.Status, Reason: batch.Reason,
			InputAsOf: batch.InputAsOf, ObservedAt: batch.ObservedAt, EvidenceAsOf: batch.EvidenceAsOf, EvidenceHealth: batch.EvidenceHealth,
			Covered: true, FreshUntil: batch.FreshUntil}
		document, _, err = applyAlertEpisodeEvaluation(document, EpisodeEvaluation{
			AuthorityScope: authority, AsOf: evidenceTestNow,
			Coverage: rpc.AlertCoverage{State: rpc.AlertCoverageComplete, Freshness: rpc.AlertCoverageCurrent, AsOf: evidenceTestNow,
				ExpectedSources: sources, CoveredSources: sources},
			Observations: batch.Observations, OpportunitySources: sources, SourceStates: []alertEpisodeRegistrySourceState{state},
		}, 1)
		if err != nil {
			t.Fatal(err)
		}
	}
	return document
}

// TestEpisodeRegistryDocumentRefusals pins what makes a stored registry
// unreadable and, where two defects are present, which one is named.
func TestEpisodeRegistryDocumentRefusals(t *testing.T) {
	valid := evidenceTestRegistryDocument(t)
	if err := validateAlertEpisodeRegistryDocument(valid, 1); err != nil {
		t.Fatalf("a valid registry was refused: %v", err)
	}
	later := evidenceTestNow.Add(time.Second)
	legacy := func(body string, digest string) *alertEpisodeLegacyUnscoped {
		return &alertEpisodeLegacyUnscoped{MigratedAt: evidenceTestNow, Fingerprint: digest, Document: json.RawMessage(body)}
	}
	sum := sha256.Sum256([]byte(`{}`))
	digest := "sha256:" + hex.EncodeToString(sum[:])
	accepted := cloneAlertEpisodeRegistryDocument(valid)
	accepted.LegacyUnscoped = legacy(`{}`, digest)
	if err := validateAlertEpisodeRegistryDocument(accepted, 1); err != nil {
		t.Fatalf("bound legacy evidence was refused: %v", err)
	}
	for _, tt := range []struct {
		name, want string
		edit       func(d *alertEpisodeRegistryDocument)
	}{
		{"version before time", "invalid alert episode registry version", func(d *alertEpisodeRegistryDocument) { d.Version, d.UpdatedAt = 0, time.Time{} }},
		{"no time before no scopes", "missing updated_at", func(d *alertEpisodeRegistryDocument) { d.UpdatedAt, d.Scopes = time.Time{}, nil }},
		{"no scopes", "requires scopes", func(d *alertEpisodeRegistryDocument) { d.Scopes = nil }},
		{"legacy evidence without a digest", "legacy unscoped evidence is invalid", func(d *alertEpisodeRegistryDocument) { d.LegacyUnscoped = legacy(`{}`, "") }},
		{"legacy evidence changed", "legacy unscoped fingerprint mismatch", func(d *alertEpisodeRegistryDocument) { d.LegacyUnscoped = legacy(`[]`, digest) }},
		{"scope name", "invalid alert episode registry scope 1:", func(d *alertEpisodeRegistryDocument) { d.Scopes[1].AuthorityScope = "x" }},
		{"scope order", "scopes are not canonical", func(d *alertEpisodeRegistryDocument) { slices.Reverse(d.Scopes) }},
		{"scope time", "scope timestamp at 0", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].AsOf = later }},
		{"scope coverage", "scope coverage 0:", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].Coverage.State = "future" }},
		{"coverage time", "scope coverage timestamp at 0", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].Coverage.AsOf = later }},
		{"no episodes list", "requires source states and episodes", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].Episodes = nil }},
		{"repeated source", "source states are not canonical", func(d *alertEpisodeRegistryDocument) {
			d.Scopes[0].SourceStates = append(d.Scopes[0].SourceStates, d.Scopes[0].SourceStates[0])
		}},
		{"source before cursor", "registry source state:", func(d *alertEpisodeRegistryDocument) {
			d.Scopes[0].SourceStates[0].Status = ""
			d.Scopes[0].Cursors.Stress.Fingerprint = "x"
		}},
		{"cursors in order", "Nudge cursor", func(d *alertEpisodeRegistryDocument) {
			d.Scopes[0].Cursors.DataHealth.Fingerprint = "x"
			d.Scopes[0].Cursors.Nudges.Fingerprint = "x"
		}},
		{"data health cursor before metrics", "Data Health cursor", func(d *alertEpisodeRegistryDocument) {
			d.Scopes[0].Cursors.DataHealth.Fingerprint = "x"
			d.Scopes[0].Metrics.Sources = nil
		}},
		{"metrics before episodes", "commissioning metrics", func(d *alertEpisodeRegistryDocument) {
			d.Scopes[0].Metrics.Sources = nil
			d.Scopes[0].Episodes[0].AuthorityScope = "x"
		}},
		{"episode scope", "record 0 has wrong authority scope", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].Episodes[0].AuthorityScope = "x" }},
		{"episode order", "episodes are not canonical", func(d *alertEpisodeRegistryDocument) { slices.Reverse(d.Scopes[0].Episodes) }},
		{"episode candidate", "invalid alert episode registry record 1:", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].Episodes[1].Severity = "future" }},
		{"episode time", "record 0 is after scoped as_of", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].Episodes[0].ObservedAt = later }},
		{"policy digest before decision", "audit fingerprint at record 0", func(d *alertEpisodeRegistryDocument) {
			d.Scopes[0].Episodes[0].PolicyFingerprint, d.Scopes[0].Episodes[0].RegistryDecisionReason = "", ""
		}},
		{"escalation digest", "escalation fingerprint at record 0", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].Episodes[0].LastEscalationFingerprint = "x" }},
		{"decision reason", "decision reason at record 0", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].Episodes[0].RegistryDecisionReason = "" }},
		{"episode source time", "source timestamp at record 0", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].Episodes[0].LastSourceObservedAt = later }},
		{"active episode emits recovery", "active alert episode registry record 0 emits recovery", func(d *alertEpisodeRegistryDocument) { d.Scopes[0].Episodes[0].EmitRecovered = true }},
		{"sequence below the episodes of every scope", "occurrence sequence regressed", func(d *alertEpisodeRegistryDocument) { d.NextOccurrenceSequence = 3 }},
		{"recovered history", "inactive history exceeds bound", func(d *alertEpisodeRegistryDocument) {
			for i := range d.Scopes[1].Episodes {
				d.Scopes[1].Episodes[i].State = rpc.AlertEpisodeRecovered
			}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			document := cloneAlertEpisodeRegistryDocument(valid)
			tt.edit(&document)
			if err := validateAlertEpisodeRegistryDocument(document, 1); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("error %v, want %q", err, tt.want)
			}
		})
	}
}
