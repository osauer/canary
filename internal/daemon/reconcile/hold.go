// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reconcile

import (
	"cmp"
	"fmt"
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Hold is why a report does not extend the policy clock by itself,
// as recon status says it: the evaluation state and reason, and the cause in
// words without a report id, an amount or a threshold.
type Hold struct {
	State, Reason, Detail string
}

// Status is the hold as recon status serves it.
func (h Hold) Status() rpc.ReconEvaluationStatus {
	return rpc.ReconEvaluationStatus{State: h.State, Reason: h.Reason, Detail: h.Detail}
}

// HoldFor judges the conditions a clean report must meet to extend
// the clock (docs/docs/operate/reconciliation.md): the one judgement the
// evaluator acts on and recon status reports, so the status can never call
// a hold the evaluator knows a failure. held is false when the report
// extends the clock.
func HoldFor(policyStatus string, pol *risk.Constitution, rep *rpc.ReconResult, now time.Time) (hold Hold, held bool) {
	failed := func(reason, detail string) (Hold, bool) {
		return Hold{State: rpc.ReconEvaluationStateFailed, Reason: reason, Detail: detail}, true
	}
	attention := func(reason, detail string) (Hold, bool) {
		return Hold{State: rpc.ReconEvaluationStateAttentionRequired, Reason: reason, Detail: detail}, true
	}
	waiting := func(reason, detail string) (Hold, bool) {
		return Hold{State: rpc.ReconEvaluationStateWaiting, Reason: reason, Detail: detail}, true
	}
	switch {
	case pol == nil:
		return failed(rpc.ReconEvaluationReasonPolicyUnapproved, "no risk policy is in force")
	case policyStatus != rpc.RiskPolicyStatusActive:
		return failed(rpc.ReconEvaluationReasonPolicyUnapproved, "the risk policy is "+policyStatus+", not active; the clock extends only under an active policy")
	case !pol.Semantics().StatementReconciliation:
		return waiting(rpc.ReconEvaluationReasonEvaluationPending, "the policy predates statement reconciliation (risk-policy v3): the clock is extended by canary policy capital-event reconcile")
	case PolicyOf(pol) == nil || pol.Recon.MaxEquityDivergencePct == nil:
		return failed(rpc.ReconEvaluationReasonPolicyUnapproved, "recon.* policy keys are unapproved")
	case rep == nil:
		return failed(rpc.ReconEvaluationReasonEvaluationFailed, "no reconciliation report could be built")
	case rep.Status == rpc.ReconStatusDegraded:
		return failed(rpc.ReconEvaluationReasonEvaluationFailed, "a retained statement could not be read, so the report is degraded and extends nothing; canary recon show names the input health")
	case rep.Status != rpc.ReconStatusActive:
		return failed(rpc.ReconEvaluationReasonEvaluationFailed, cmp.Or(rep.Message, "the report is "+rep.Status))
	case !StatementsHealthOK(rep.InputHealth):
		return failed(rpc.ReconEvaluationReasonEvaluationFailed, "the retained statements are not healthy; canary recon show names the input health")
	case rep.Unresolved != 0:
		noun := "exceptions"
		if rep.Unresolved == 1 {
			noun = "exception"
		}
		return attention(rpc.ReconEvaluationReasonExceptionsNeedReview, fmt.Sprintf("%d unresolved %s; declare or dismiss each, then the clean report extends the clock", rep.Unresolved, noun))
	case rep.ReportID == "":
		return failed(rpc.ReconEvaluationReasonEvaluationFailed, "the report carries no id")
	case rep.StatementAsOf.IsZero():
		return failed(rpc.ReconEvaluationReasonEvaluationFailed, "the newest statement carries no generation time")
	}
	maxAge := time.Duration(*pol.Recon.MaxReportAgeDays) * 24 * time.Hour
	switch {
	case now.Sub(rep.StatementAsOf) > maxAge:
		return attention(rpc.ReconEvaluationReasonReportStale, "the newest statement is older than recon.max_report_age_days; the clock extends when a fresher one lands (report.next_attempt)")
	case rep.Equity == nil || rep.Equity.Comparability != "comparable" || !rep.Equity.SameDay || rep.Equity.DivergencePct == nil || !finite(*rep.Equity.DivergencePct):
		return waiting(rpc.ReconEvaluationReasonAccountValuePending, "the account reading cannot yet be compared on the statement’s closing prices and FX rates; complete valuation evidence is required")
	case rep.Equity.StatementDate.IsZero() || now.Sub(rep.Equity.StatementDate) > maxAge:
		return attention(rpc.ReconEvaluationReasonReportStale, "the statement day the account equity pairs with is older than recon.max_report_age_days; the clock extends when a fresher statement lands (report.next_attempt)")
	case math.Abs(*rep.Equity.DivergencePct) > *pol.Recon.MaxEquityDivergencePct:
		return attention(rpc.ReconEvaluationReasonAccountValueMismatch, "the statement equity and the account reading, valued at the same closing prices and FX rates, differ by more than recon.max_equity_divergence_pct")
	}
	return Hold{}, false
}

// StatementsHealthOK reports whether the statement source row reads ok.
func StatementsHealthOK(health []rpc.SourceHealth) bool {
	for _, row := range health {
		if row.Source == "statements" {
			return row.Status == "ok"
		}
	}
	return false
}
