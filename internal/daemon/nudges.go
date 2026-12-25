// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/reconcile"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

func (s *Server) installNudgeStateStore() {
	if s == nil {
		return
	}
	s.policies.nudges = riskcapital.NewNudgeStore(s.nowUTC)
	if s.policies.riskCapital != nil {
		s.policies.riskCapital.SetObserveConfirmedFlows(s.observeConfirmedFlows)
	}
}

type nudgeAuthorityState struct {
	riskPolicyEvaluation
	policyIdentity string
	policyHealth   rpc.NudgeInputHealth
	pinsReadable   bool
	// eligible is the current, validated base policy authority used by
	// version-independent facts (policy drift, capital latch/shadow, and
	// reconciliation exceptions). Cadence and confirmed-flow features have
	// narrower gates so a missing process-reminder field cannot suppress an
	// unrelated risk fact.
	eligible              bool
	cadenceEligible       bool
	confirmedFlowEligible bool
}

func (s *Server) governanceMonthlyPulseForAuthority(authority nudgeAuthorityState, constitution *risk.Constitution, _ *rpc.ReconResult, now time.Time) risk.MonthlyPulseEvaluation {
	if constitution == nil || !constitution.Semantics().ProcessReminders {
		return risk.MonthlyPulseEvaluation{}
	}
	identity := riskcapital.NudgePolicyIdentity(constitution)
	// Without require_signoff the pins are informational disclosure, so a
	// changed or unpinned sibling never holds the pulse open.
	pinsClean := !constitution.SignoffRequired() || policyPinsReady(authority.report.Inventory)
	return risk.EvaluateMonthlyPulse(risk.MonthlyPulseInput{
		Now: now, Cadence: constitution.Cadence, PolicyFingerprint: identity,
		PolicyEvidenceReady: authority.cadenceEligible && authority.policyIdentity == identity && pinsClean,
	})
}

// currentNudgeAuthority builds the governance view from the daemon's current
// manager state in one read. A retained last-good constitution is not current
// authority when the file is absent, errored, drifted, stale, or internally
// inconsistent.
func (s *Server) currentNudgeAuthority(now time.Time) nudgeAuthorityState {
	return s.nudgeAuthorityForPolicy(s.acceptedRiskPolicy(now), now)
}

func (s *Server) nudgeAuthorityForPolicy(evaluation riskPolicyEvaluation, now time.Time) nudgeAuthorityState {
	now = now.UTC()
	unavailable := rpc.NudgeInputHealth{Status: rpc.NudgeInputStatusUnavailable, Reason: rpc.NudgeHealthReasonSourceUnavailable, AsOf: now}
	state := nudgeAuthorityState{riskPolicyEvaluation: evaluation, policyHealth: unavailable}
	mgr := evaluation.manager
	lastFingerprint, reloadInterval := mgr.fingerprint, mgr.reloadInterval
	if mgr.policy != nil {
		state.policyIdentity = riskcapital.NudgePolicyIdentity(mgr.policy)
	}

	healthAt := mgr.lastCheckedAt.UTC()
	if healthAt.IsZero() || healthAt.After(now) {
		healthAt = now
	}
	setHealth := func(status, reason string) {
		state.policyHealth = rpc.NudgeInputHealth{Status: status, Reason: reason, AsOf: healthAt}
	}
	switch mgr.status {
	case rpc.RiskPolicyStatusAbsent:
		setHealth(rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
		return state
	case rpc.RiskPolicyStatusDrift:
		setHealth(rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonPolicyUnapproved)
		return state
	case rpc.RiskPolicyStatusError:
		setHealth(rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
		return state
	case rpc.RiskPolicyStatusActive:
	default:
		setHealth(rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
		return state
	}
	if mgr.source != "file" || mgr.policy == nil {
		setHealth(rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
		return state
	}
	if mgr.loadedAt.IsZero() || mgr.loadedAt.After(now) || mgr.lastCheckedAt.After(now) {
		setHealth(rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
		return state
	}
	freshFor := max(2*reloadInterval, time.Minute)
	if mgr.lastCheckedAt.IsZero() || now.Sub(mgr.lastCheckedAt) > freshFor {
		setHealth(rpc.NudgeInputStatusStale, rpc.NudgeHealthReasonEvidenceStale)
		return state
	}
	baseUnapproved := false
	for _, key := range state.report.Unapproved {
		if !strings.HasPrefix(key, "cadence.nudges.") && !strings.HasPrefix(key, "cadence.monthly.") {
			baseUnapproved = true
			break
		}
	}
	if baseUnapproved {
		setHealth(rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonPolicyUnapproved)
		return state
	}
	if err := mgr.policy.Validate(); err != nil || mgr.policy.FingerprintKey() == "" || mgr.policy.FingerprintKey() != lastFingerprint {
		setHealth(rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
		return state
	}
	state.pinsReadable = policyPinsReadable(state.report.Inventory, false)
	if !mgr.policy.Semantics().StatementReconciliation {
		setHealth(rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonPolicyUnapproved)
		return state
	}
	setHealth(rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	state.eligible = true
	state.confirmedFlowEligible = mgr.policy.Semantics().ProcessReminders
	// Cadence keys all default in code (machine timezone, code schedule);
	// authored overrides are validated at load, so a healthy current-format policy is
	// always cadence-eligible.
	state.cadenceEligible = state.confirmedFlowEligible && len(state.report.Unapproved) == 0
	return state
}

// ObserveConfirmedFlows is the governance-only adapter around successful
// capital incorporation. Capital truth remains installed regardless of this
// advisory check; coverage advances only under current healthy process-reminder evidence
// and fresh, fully healthy broker-backed statement evidence.
func (s *Server) observeConfirmedFlows(snapshot riskcapital.NudgeConfirmedFlowSnapshot) {
	if s == nil || s.policies.nudges == nil {
		return
	}
	now := time.Now().UTC()
	if s.now != nil {
		now = s.now().UTC()
	}
	authority := s.currentNudgeAuthority(now)
	if !authority.confirmedFlowEligible || !snapshot.ProcessReminders ||
		snapshot.PolicyIdentity != authority.policyIdentity || snapshot.ReportStatus != rpc.ReconStatusActive ||
		!snapshot.StatementsHealthy || strings.TrimSpace(snapshot.ReportIdentity) == "" || snapshot.StatementAsOf.IsZero() ||
		snapshot.StatementAsOf.After(now) || reconReportStale(authority.policy, &rpc.ReconResult{StatementAsOf: snapshot.StatementAsOf}, now) {
		return
	}
	_ = s.policies.nudges.ObserveConfirmedFlows(snapshot)
}

func confirmedFlowContentIdentity(row rpc.ReconException) string {
	amount := ""
	if row.AmountBase != nil {
		amount = strconv.FormatFloat(*row.AmountBase, 'g', -1, 64)
	}
	return stateio.OpaqueIdentity("confirmed-flow", row.LineID, row.Category, row.Type,
		row.Description, row.ValueDate.UTC().Format(time.RFC3339Nano), amount)
}

func (s *Server) handleNudgesSnapshot(ctx context.Context, req *rpc.Request) (*rpc.NudgesSnapshotResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(req.Params) > 0 {
		var p rpc.NudgesSnapshotParams
		if err := decodeFor(api.NudgesSnapshot, req.Params, &p); err != nil {
			return nil, err
		}
	}
	var shadowInput alertshadow.NudgeInput
	result, err := s.composeNudgesSnapshotContextWithAuthority(ctx, &shadowInput)
	if err != nil {
		return nil, err
	}
	// The custom RPC marshal is a mandatory safety boundary: it validates
	// timestamps/coverage and replaces every display field with canonical copy.
	wire, err := json.Marshal(result)
	if err != nil {
		return nil, fmt.Errorf("marshal nudge snapshot: %w", err)
	}
	var canonical rpc.NudgesSnapshotResult
	if err := json.Unmarshal(wire, &canonical); err != nil {
		return nil, fmt.Errorf("decode canonical nudge snapshot: %w", err)
	}
	shadowInput.Snapshot = canonical
	s.observeNudgesAlertShadow(ctx, shadowInput)
	return &canonical, nil
}

// composeNudgesSnapshotContextWithAuthority captures the exact policy,
// nudge-store health, and broker scope used by this composition for the
// source-neutral alert producer. This avoids later independent reads racing a
// policy reload, persistence fault, or account/mode transition after the
// snapshot was built.
func (s *Server) composeNudgesSnapshotContextWithAuthority(ctx context.Context, shadowInput *alertshadow.NudgeInput) (rpc.NudgesSnapshotResult, error) {
	now := time.Now().UTC()
	if s != nil && s.now != nil {
		now = s.now().UTC()
	}
	result := rpc.NudgesSnapshotResult{AsOf: now, Candidates: []rpc.NudgeCandidate{}}
	unavailable := nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
	result.SourceHealth = rpc.NudgeSourceHealth{
		Policy: unavailable, Reconciliation: unavailable, Capital: unavailable,
		Pins: unavailable, Cadence: unavailable,
		ConfirmedFlow: nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonCoverageUnavailable),
	}
	authority := s.currentNudgeAuthority(now)
	if shadowInput != nil {
		storeHealth := s.nudgeStoreHealth(now)
		scope, _ := alertshadow.NewBrokerScope(s.currentBrokerStateScope())
		*shadowInput = alertshadow.NudgeInput{
			PolicyFingerprint: rpc.Fingerprint{Version: rpc.EffectivePolicyFingerprintVersion, Key: authority.policyIdentity},
			StoreHealth:       storeHealth,
			Scope:             scope,
		}
	}
	result.SourceHealth.Policy = authority.policyHealth
	if authority.policyHealth.Status == rpc.NudgeInputStatusInactive {
		if err := s.composeInactiveNudges(ctx, &result, authority, now); err != nil {
			return rpc.NudgesSnapshotResult{}, err
		}
		return result, nil
	}
	if authority.policyHealth.Status != rpc.NudgeInputStatusOK {
		return result, nil
	}
	policy := authority.policy
	composeNudgePins(&result, authority, now)
	switch {
	case !policy.Semantics().ProcessReminders:
		result.SourceHealth.Cadence = nudgeHealthAt(now, rpc.NudgeInputStatusInactive, rpc.NudgeHealthReasonProcessRemindersNotEnabled)
	case !authority.cadenceEligible:
		result.SourceHealth.Cadence = nudgeHealthAt(now, rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonCadenceUnapproved)
	default:
		result.SourceHealth.Cadence = nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	}
	if s.policies.riskCapital != nil {
		s.composeNudgeCapital(&result, authority, now)
	}

	var report *rpc.ReconResult
	if s.policies.riskCapital != nil {
		var err error
		report, err = s.buildReconReportContext(ctx)
		if err != nil {
			return rpc.NudgesSnapshotResult{}, err
		}
	}
	currentConfirmed := []string(nil)
	if report != nil {
		result.Reconciliation = &report.Automation
		for _, row := range report.Confirmed {
			currentConfirmed = append(currentConfirmed, confirmedFlowContentIdentity(row))
		}
		result.SourceHealth.Reconciliation = nudgeReconciliationHealth(policy, report, now)
		unresolved, occurredAt := reconcileNudgeIdentities(report)
		if candidate := risk.EvaluateReconcileException(unresolved, occurredAt); candidate != nil {
			result.Candidates = append(result.Candidates, rpcNudgeCandidate(candidate))
		}
	}
	if err := s.composeNudgeConfirmedFlow(ctx, &result, authority, report, currentConfirmed); err != nil {
		return rpc.NudgesSnapshotResult{}, err
	}

	monthly := s.governanceMonthlyPulseForAuthority(authority, policy, report, now)
	if monthly.Candidate != nil {
		result.Candidates = append(result.Candidates, rpcNudgeCandidate(monthly.Candidate))
	}

	sort.Slice(result.Candidates, func(i, j int) bool {
		if result.Candidates[i].Kind != result.Candidates[j].Kind {
			return result.Candidates[i].Kind < result.Candidates[j].Kind
		}
		return result.Candidates[i].Fingerprint < result.Candidates[j].Fingerprint
	})
	if err := ctx.Err(); err != nil {
		return rpc.NudgesSnapshotResult{}, err
	}
	return result, nil
}

// nudgeHealthAt is one input's health row as of the composition's instant.
func nudgeHealthAt(now time.Time, status, reason string) rpc.NudgeInputHealth {
	return rpc.NudgeInputHealth{Status: status, Reason: reason, AsOf: now}
}

// nudgeStoreHealth is the health of the nudge store itself.
func (s *Server) nudgeStoreHealth(now time.Time) rpc.NudgeInputHealth {
	if s == nil || s.policies.nudges == nil {
		return nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
	}
	if s.policies.nudges.Healthy() {
		return nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	}
	return nudgeHealthAt(now, rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
}

// nudgeCapitalHealth grades the capital evidence: an unapproved policy first,
// then an equity reading that is missing or stale.
func nudgeCapitalHealth(capital rpc.CapitalStateReport, now time.Time) rpc.NudgeInputHealth {
	switch {
	case capital.Tier == risk.CapitalTierUnapproved:
		return nudgeHealthAt(now, rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonPolicyUnapproved)
	case capital.EquityAsOf.IsZero():
		return nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
	case capital.EquityStale:
		return nudgeHealthAt(now, rpc.NudgeInputStatusStale, rpc.NudgeHealthReasonEvidenceStale)
	default:
		return nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	}
}

// nudgeReconciliationHealth grades the reconciliation report by its status
// and, while active, by the age of its statement.
func nudgeReconciliationHealth(policy *risk.Constitution, report *rpc.ReconResult, now time.Time) rpc.NudgeInputHealth {
	switch report.Status {
	case rpc.ReconStatusActive:
		if reconReportStale(policy, report, now) {
			return nudgeHealthAt(now, rpc.NudgeInputStatusStale, rpc.NudgeHealthReasonEvidenceStale)
		}
		return nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	case rpc.ReconStatusUnapproved:
		return nudgeHealthAt(now, rpc.NudgeInputStatusUnapproved, rpc.NudgeHealthReasonPolicyUnapproved)
	case rpc.ReconStatusUnavailable:
		return nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
	default:
		return nudgeHealthAt(now, rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
	}
}

// composeInactiveNudges fills the source health while the policy's process
// reminders are off. No candidate is raised; the capital and reconciliation
// evidence is still reported.
func (s *Server) composeInactiveNudges(ctx context.Context, result *rpc.NudgesSnapshotResult, authority nudgeAuthorityState, now time.Time) error {
	inactive := nudgeHealthAt(now, rpc.NudgeInputStatusInactive, rpc.NudgeHealthReasonProcessRemindersNotEnabled)
	result.SourceHealth.Cadence = inactive
	result.SourceHealth.ConfirmedFlow = inactive
	if authority.pinsReadable {
		result.SourceHealth.Pins = nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	}
	if s.policies.riskCapital == nil {
		return nil
	}
	result.SourceHealth.Capital = nudgeCapitalHealth(authority.report.Capital, now)
	report, err := s.buildReconReportContext(ctx)
	if err != nil {
		return err
	}
	result.Reconciliation = &report.Automation
	result.SourceHealth.Reconciliation = nudgeReconciliationHealth(authority.policy, report, now)
	return nil
}

// composeNudgePins raises the policy-drift candidate when a pinned policy
// differs from the live one and the policy requires sign-off.
func composeNudgePins(result *rpc.NudgesSnapshotResult, authority nudgeAuthorityState, now time.Time) {
	inventory := authority.report.Inventory
	var mismatches []risk.NudgePinMismatch
	for _, pin := range inventory {
		switch pin.Status {
		case "match":
		case "drift":
			mismatches = append(mismatches, risk.NudgePinMismatch{
				Policy: pin.Policy, PinnedID: pin.PinnedID, PinnedVersion: pin.PinnedVersion,
				LiveID: pin.LiveID, LiveVersion: pin.LiveVersion,
			})
		}
	}
	if authority.pinsReadable {
		result.SourceHealth.Pins = nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
	} else {
		result.SourceHealth.Pins = nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
	}
	if authority.pinsReadable && authority.policy.SignoffRequired() {
		if candidate := risk.EvaluatePolicyDrift(mismatches, stableNudgeTime(authority.loadedAt, now)); candidate != nil {
			result.Candidates = append(result.Candidates, rpcNudgeCandidate(candidate))
		}
	}
}

// composeNudgeCapital grades the capital evidence and raises the candidates
// that rest on it: the drawdown latch, the shadow observation and a
// reconciliation coming due.
func (s *Server) composeNudgeCapital(result *rpc.NudgesSnapshotResult, authority nudgeAuthorityState, now time.Time) {
	policy, capital := authority.policy, authority.report.Capital
	result.SourceHealth.Capital = nudgeCapitalHealth(capital, now)
	latchOpen, latchEpisode, latchedAt := authority.capitalNudge.LatchOpen, authority.capitalNudge.Episode, authority.capitalNudge.OccurredAt
	if candidate := risk.EvaluateDrawdownLatched(latchEpisode, latchOpen, latchedAt); candidate != nil {
		result.Candidates = append(result.Candidates, rpcNudgeCandidate(candidate))
		if result.Context == nil {
			result.Context = &rpc.NudgeSnapshotContext{}
		}
		result.Context.Drawdown = &rpc.NudgeDrawdownSummary{Tier: rpc.NudgeDrawdownTierBlock, ConsumedPct: capital.ConsumedPct}
	}
	if s.policies.nudges != nil {
		if candidate, count := s.policies.nudges.ShadowObservation(authority.policyIdentity, latchEpisode, latchOpen); candidate != nil {
			result.Candidates = append(result.Candidates, rpcNudgeCandidate(candidate))
			if result.Context == nil {
				result.Context = &rpc.NudgeSnapshotContext{}
			}
			result.Context.Shadow = &rpc.NudgeShadowSummary{Count: count}
		}
	}
	clock := s.policies.riskCapital.UnreconciledClockForScope(policy, now, authority.scope)
	if authority.cadenceEligible && clock.Approved && !clock.Deadline.IsZero() {
		if candidate := risk.EvaluateReconcileDue(risk.ReconcileDueInput{
			Now: now, Deadline: clock.Deadline,
			WarningDays: new(policy.Cadence.ResolvedReconcileWarningDays()),
		}); candidate != nil {
			result.Candidates = append(result.Candidates, rpcNudgeCandidate(candidate))
		}
	}
}

// composeNudgeConfirmedFlow grades the coverage of confirmed cash movements
// against the reconciliation report they come from.
func (s *Server) composeNudgeConfirmedFlow(ctx context.Context, result *rpc.NudgesSnapshotResult, authority nudgeAuthorityState, report *rpc.ReconResult, currentConfirmed []string) error {
	policy, now := authority.policy, result.AsOf
	if !authority.confirmedFlowEligible {
		result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusInactive, rpc.NudgeHealthReasonProcessRemindersNotEnabled)
	} else if s.policies.nudges != nil && s.policies.nudges.Healthy() {
		coverage, _, established, err := s.policies.nudges.ConfirmedCoverage(ctx, currentConfirmed)
		if err != nil {
			return err
		}
		if established {
			result.ConfirmedFlowCoverage = coverage
			switch {
			case report == nil || report.Status == rpc.ReconStatusUnavailable:
				result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusUnavailable, rpc.NudgeHealthReasonSourceUnavailable)
			case report.Status != rpc.ReconStatusActive:
				result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
			case reconReportStale(policy, report, now):
				result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusStale, rpc.NudgeHealthReasonEvidenceStale)
			default:
				// Statement-confirmed cash movements emit NO candidate: the
				// statement is the confirmation, the capital state has already
				// credited the flow, and the journal remembers it permanently.
				// The daily brief's capital-events row carries the awareness.
				// Nothing the authority already
				// proved may stand as a pending confirmation, however briefly.
				result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusOK, rpc.NudgeHealthReasonNone)
			}
		}
	} else if s.policies.nudges != nil {
		result.SourceHealth.ConfirmedFlow = nudgeHealthAt(now, rpc.NudgeInputStatusError, rpc.NudgeHealthReasonEvaluationError)
	}
	return nil
}

func stableNudgeTime(preferred, fallback time.Time) time.Time {
	if preferred.IsZero() || preferred.After(fallback) {
		return fallback
	}
	return preferred
}

func reconReportStale(policy *risk.Constitution, report *rpc.ReconResult, now time.Time) bool {
	rc := reconcile.PolicyOf(policy)
	return rc == nil || report == nil || report.StatementAsOf.IsZero() || report.StatementAsOf.After(now) ||
		now.Sub(report.StatementAsOf) > time.Duration(*rc.MaxReportAgeDays)*24*time.Hour
}

func reconcileNudgeIdentities(report *rpc.ReconResult) ([]risk.ReconcileExceptionIdentity, time.Time) {
	if report == nil {
		return nil, time.Time{}
	}
	rows := make([]risk.ReconcileExceptionIdentity, 0, report.Unresolved)
	var occurredAt time.Time
	for _, row := range report.Exceptions {
		if row.Dismissed {
			continue
		}
		material := []string{row.Category, row.ValueDate.UTC().Format(time.RFC3339Nano), row.EventAt.UTC().Format(time.RFC3339Nano)}
		if row.AmountBase != nil {
			material = append(material, strconv.FormatFloat(*row.AmountBase, 'g', -1, 64))
		}
		if row.EventAmountBase != nil {
			material = append(material, strconv.FormatFloat(*row.EventAmountBase, 'g', -1, 64))
		}
		rows = append(rows, risk.ReconcileExceptionIdentity{Kind: row.Category, Identity: row.LineID, Material: material})
		at := row.ValueDate
		if at.IsZero() {
			at = row.EventAt
		}
		if !at.IsZero() && (occurredAt.IsZero() || at.Before(occurredAt)) {
			occurredAt = at
		}
	}
	if occurredAt.IsZero() {
		occurredAt = stableNudgeTime(report.CoverageFrom, report.AsOf)
	}
	return rows, occurredAt
}

func rpcNudgeCandidate(candidate *risk.NudgeCandidate) rpc.NudgeCandidate {
	if candidate == nil {
		return rpc.NudgeCandidate{}
	}
	return rpc.NudgeCandidate{
		Fingerprint: candidate.Fingerprint, Kind: candidate.Kind, State: candidate.State,
		Severity: candidate.Severity, Title: candidate.Title, Body: candidate.Body,
		OccurredAt: candidate.OccurredAt, DueAt: candidate.DueAt,
		ExpiresAt: candidate.ExpiresAt, Destination: candidate.Destination,
	}
}
