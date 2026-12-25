// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/reconcile"
	"github.com/osauer/canary/v5/internal/rpc"
)

// evaluateRiskPolicyV3Reconciliation is the only daemon mutation path from
// retained statement evidence. It first installs a fully healthy
// statement-authoritative capital snapshot, then appends at most one automatic
// reconcile event for the pinned report. Three paths reach it: daemon startup,
// a successful Flex ingest, and the account-summary read on the day's first
// observation, where the broker report can land before today's runtime equity.
// The report-id gate keeps that third path idempotent.
func (s *Server) evaluateRiskPolicyV3Reconciliation() (extended bool) {
	defer func() {
		if recovered := recover(); recovered != nil {
			extended = false
			s.warnf("risk-policy v3 reconcile evaluation recovered: %v", recovered)
		}
	}()
	if s == nil || s.policies.riskPolicies == nil || s.policies.riskCapital == nil {
		return false
	}

	s.engines.reconMu.Lock()
	defer s.engines.reconMu.Unlock()
	s.policies.riskCapital.EnsureLoaded()
	mgr := s.policies.riskPolicies.snapshot()
	pol := mgr.policy
	if pol == nil || !pol.Semantics().StatementReconciliation {
		return false
	}

	evaluationScope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(evaluationScope) {
		return false
	}
	rep, snapshot := s.buildReconReportWithSnapshot()
	mutationScope := evaluationScope
	if snapshot != nil {
		mutationScope = snapshot.Scope
	}
	if !sameBrokerScope(mutationScope, evaluationScope) || !sameBrokerScope(mutationScope, s.currentBrokerStateScope()) {
		s.warnf("risk-policy v3 reconciliation stopped because the selected broker account changed during evaluation")
		return false
	}
	if rep.Status == rpc.ReconStatusActive && reconcile.StatementsHealthOK(rep.InputHealth) && snapshot != nil {
		if err := s.policies.riskCapital.IncorporateStatementSnapshotForScope(*snapshot, pol); err != nil {
			s.warnf("risk-policy statement capital snapshot unavailable: %v", err)
			return false
		}
	} else if rep.Status == rpc.ReconStatusUnavailable && strings.HasPrefix(rep.Message, "no retained Flex statements yet") {
		if err := s.policies.riskCapital.ActivateStatementAuthorityWithoutStatementsForScope(mutationScope); err != nil {
			s.warnf("risk-policy statement authority unavailable: %v", err)
			return false
		}
	}
	if !sameBrokerScope(mutationScope, s.currentBrokerStateScope()) {
		s.warnf("risk-policy v3 reconciliation stopped because the selected broker account changed before automatic extension")
		return false
	}

	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	if err := s.policies.riskCapital.RetainReconValuation(rep, mutationScope); err != nil {
		s.warnf("risk-policy reconciliation valuation evidence could not be retained: %v", err)
		s.engines.reconEvaluations.record(rep.ReportID, "the comparison evidence could not be retained")
		return false
	}
	if hold, held := reconcile.HoldFor(mgr.status, pol, rep, now); held {
		s.engines.reconEvaluations.record(rep.ReportID, "")
		s.debugf("risk-policy v3 report %s not extended: %s", rep.ReportID, hold.Detail)
		return false
	}
	ev, appended, err := s.policies.riskCapital.ApplyAutomaticReconcileForScope(rep.ReportID, rep.CoverageTo, mutationScope)
	if err != nil {
		s.warnf("risk-policy v3 auto-extend failed for report %s: %v", rep.ReportID, err)
		s.engines.reconEvaluations.record(rep.ReportID, "the automatic extension could not be recorded in the capital journal; the daemon log carries the error")
		return false
	}
	s.engines.reconEvaluations.record(rep.ReportID, "")
	if appended {
		s.infof("risk-policy reconcile clock extended automatically from clean report %s at %s", rep.ReportID, ev.At.Format(time.RFC3339))
	}
	return appended
}

// reconEvaluationRecord keeps the last report the evaluator judged and, when
// the extension it owed could not be recorded, why, so recon status can say
// so instead of a bare failure. The report id never leaves the daemon.
type reconEvaluationRecord struct {
	mu        sync.Mutex
	reportID  string
	notSealed string
}

func (r *reconEvaluationRecord) record(reportID, failure string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reportID, r.notSealed = reportID, failure
}

// failure is why the last evaluation of reportID could not record its
// extension, or "" when it was not that report or it recorded fine.
func (r *reconEvaluationRecord) failure(reportID string) string {
	if r == nil {
		return ""
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if reportID == "" || r.reportID != reportID {
		return ""
	}
	return r.notSealed
}

func (s *Server) reconAutomationStatus(report *rpc.ReconResult, now time.Time) rpc.ReconAutomationStatus {
	status := rpc.ReconAutomationStatus{
		Evaluation: rpc.ReconEvaluationStatus{State: rpc.ReconEvaluationStateWaiting, Reason: rpc.ReconEvaluationReasonReportPending},
	}
	if report == nil {
		status.Report = s.flexFetchStatusAt(now)
		if status.Report.State == rpc.ReconReportStateChecking {
			status.Evaluation = rpc.ReconEvaluationStatus{State: rpc.ReconEvaluationStateChecking, Reason: rpc.ReconEvaluationReasonReportPending}
		}
		return status
	}
	status.Report = report.Fetch
	if status.Report.State == rpc.ReconReportStateChecking {
		status.Evaluation = rpc.ReconEvaluationStatus{State: rpc.ReconEvaluationStateChecking, Reason: rpc.ReconEvaluationReasonReportPending}
		return status
	}
	if status.Report.State != rpc.ReconReportStateCurrent {
		return status
	}
	if report.Status == rpc.ReconStatusUnapproved {
		status.Evaluation = rpc.ReconEvaluationStatus{State: rpc.ReconEvaluationStateFailed, Reason: rpc.ReconEvaluationReasonPolicyUnapproved, Detail: report.Message}
		return status
	}
	if report.Status == rpc.ReconStatusActive && report.Unresolved == 0 && report.ReportID != "" && report.LastAutoExtendReportID == report.ReportID {
		status.Evaluation = rpc.ReconEvaluationStatus{State: rpc.ReconEvaluationStateComplete}
		return status
	}
	// The evaluator's own judgement of the report, so a stale statement, a
	// policy that is not active or a degraded report is named as what it is.
	mgr := s.policies.riskPolicies.snapshot()
	if hold, held := reconcile.HoldFor(mgr.status, mgr.policy, report, now); held {
		status.Evaluation = hold.Status()
		return status
	}
	// A clean, current, same-day report inside tolerance that the evaluator
	// has not extended: its extension failed to record, or the report changed
	// since the last evaluation (a policy revision, a dismissed exception)
	// and the next evaluation has not run yet.
	if failure := s.engines.reconEvaluations.failure(report.ReportID); failure != "" {
		status.Evaluation = rpc.ReconEvaluationStatus{State: rpc.ReconEvaluationStateFailed, Reason: rpc.ReconEvaluationReasonEvaluationFailed, Detail: failure}
		return status
	}
	status.Evaluation = rpc.ReconEvaluationStatus{State: rpc.ReconEvaluationStateWaiting, Reason: rpc.ReconEvaluationReasonEvaluationPending,
		Detail: "the report is clean and not yet extended: it changed since the last automatic extension (a policy revision or a dismissed exception) and is evaluated at the next policy adoption, statement ingest or first account reading of the day"}
	return status
}
