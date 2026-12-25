// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstore"
	"github.com/osauer/canary/v5/internal/daemon/reconcile"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Reconciliation engine (internal-docs/design/post-trade-truth.md): matches broker
// statement flows against the declared capital-event ledger under the
// constitution's [recon] policy keys. Deterministic and regenerated from
// retained files on every call — the report id pins the exception and
// baseline sets a reconcile signs off. Never-false-match: an ambiguous
// pairing is an exception, never a best-effort pick.

// buildReconReport regenerates the report. It is cheap (local files only)
// and side-effect free apart from reading journals.
func (s *Server) buildReconReport() *rpc.ReconResult {
	res, _ := s.buildReconReportContext(context.Background())
	return res
}

func (s *Server) buildReconReportWithSnapshot() (*rpc.ReconResult, *riskcapital.StatementCapitalSnapshot) {
	res, snapshot, _ := s.buildReconReportWithSnapshotContext(context.Background())
	return res, snapshot
}

func (s *Server) buildReconReportContext(ctx context.Context) (*rpc.ReconResult, error) {
	res, _, err := s.buildReconReportWithSnapshotContext(ctx)
	return res, err
}

func (s *Server) buildReconReportWithSnapshotContext(ctx context.Context) (*rpc.ReconResult, *riskcapital.StatementCapitalSnapshot, error) {
	if err := s.nudgeScanCheck(ctx, "recon_start"); err != nil {
		return nil, nil, err
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	res := &rpc.ReconResult{AsOf: now, Counts: map[string]int{}}
	res.Fetch = s.flexFetchStatusAt(now)
	defer func() {
		res.Automation = s.reconAutomationStatus(res, now)
	}()
	var health []rpc.SourceHealth
	pol := s.policies.riskPolicies.snapshot().policy
	rc := reconcile.PolicyOf(pol)
	if rc == nil {
		res.Status = rpc.ReconStatusUnapproved
		res.Message = "recon.* policy keys are unapproved; write them in the risk policy before reconciliation can classify anything"
		health = append(health, rpc.SourceHealth{Source: "risk_policy", Status: "unapproved"})
		res.InputHealth = health
		return res, nil, nil
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "reconciliation needs one selected broker account"
		res.Fetch.State = rpc.ReconReportStateUnavailable
		res.Fetch.Reason = rpc.ReconReportReasonAuthorityUnavailable
		res.Fetch.LastError = flexfetch.ReasonMessage(res.Fetch.Reason)
		res.InputHealth = append(health, rpc.SourceHealth{Source: "account_scope", Status: "unavailable", Notes: []string{rpc.ReconReportReasonAuthorityUnavailable}})
		return res, nil, nil
	}
	if s.policies.riskCapital != nil {
		res.LastAutoExtendReportID, res.LastAutoExtendedAt = s.policies.riskCapital.LastAutoExtendForScope(scope)
	}

	statements, problems, err := s.loadActiveRetainedFlexStatementsContext(ctx, func(stage string) error { return s.nudgeScanCheck(ctx, stage) })
	if err != nil && ctx.Err() != nil {
		return nil, nil, ctx.Err()
	}
	switch {
	case err != nil:
		s.warnf("reconciliation: retained Flex statement read failed: %v", err)
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "retained statements are temporarily unavailable"
		res.Fetch.State = rpc.ReconReportStateUnavailable
		res.Fetch.Reason = rpc.ReconReportReasonStorageFailed
		res.Fetch.LastError = flexfetch.ReasonMessage(res.Fetch.Reason)
		res.InputHealth = append(health, rpc.SourceHealth{Source: "statements", Status: "unavailable", Notes: []string{rpc.ReconReportReasonStorageFailed}})
		return res, nil, nil
	case len(statements) == 0:
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "no retained Flex statements yet; enable [flex] and wait for the daily fetch, or check fetch.last_error"
		res.InputHealth = append(health, rpc.SourceHealth{Source: "statements", Status: "unavailable"})
		return res, nil, nil
	}
	statements, skipped := flexstore.ForAccount(statements, scope)
	res.Counts[reconcile.SkippedSiblings] = skipped
	if len(statements) == 0 {
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "no retained Flex statements belong to the selected account"
		res.Fetch.State = rpc.ReconReportStateUnavailable
		res.Fetch.Reason = rpc.ReconReportReasonReportInvalid
		res.Fetch.LastError = flexfetch.ReasonMessage(res.Fetch.Reason)
		res.InputHealth = append(health, rpc.SourceHealth{Source: "statements", Status: "unavailable", Notes: []string{
			rpc.ReconReportReasonReportInvalid,
			fmt.Sprintf("%s=%d", reconcile.SkippedSiblings, skipped),
		}})
		return res, nil, nil
	}
	res.Status = rpc.ReconStatusActive
	if len(problems) > 0 {
		for _, problem := range problems {
			s.warnf("reconciliation: retained Flex statement rejected: %s", problem)
		}
		res.Status = rpc.ReconStatusDegraded
	}
	health = append(health, reconcile.StatementsHealth(len(problems), skipped))

	merged := reconcile.Merge(statements)
	res.StatementAsOf = merged.StatementAsOf
	res.CoverageFrom = merged.CoverageFrom
	res.CoverageTo = merged.CoverageTo

	replayCtx, err := s.policies.riskCapital.ReplayContextForScope(scope)
	if err != nil {
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "capital state is unavailable for the selected account"
		res.InputHealth = append(health, rpc.SourceHealth{Source: "capital_state", Status: "unavailable", Notes: []string{rpc.ReconReportReasonAuthorityUnavailable}})
		return res, nil, nil
	}
	res.GenesisAt = replayCtx.GenesisAt
	matchableFlows, baseline := reconcile.PartitionBaseline(merged.Flows, replayCtx)
	events, err := s.policies.riskCapital.CapitalFlowEventsContextForScope(ctx, func(stage string) error { return s.nudgeScanCheck(ctx, stage) }, scope)
	if err != nil {
		return nil, nil, err
	}
	bridgeFlows := 0.0
	var bridgeEvents []riskcapital.CapitalEventV1
	if pol.Semantics().StatementReconciliation {
		events, bridgeEvents, bridgeFlows = reconcile.SplitEvents(events, replayCtx, res.CoverageTo)
	}
	matchedExceptions, matched := reconcile.MatchFlows(matchableFlows, events, rc)
	var confirmed []rpc.ReconException
	if pol.Semantics().StatementReconciliation {
		kept := matchedExceptions[:0]
		for _, ex := range matchedExceptions {
			if ex.Category == rpc.ReconMissingFromLedger {
				ex.Category = rpc.ReconConfirmed
				ex.Note = "broker-confirmed external flow; no declaration required under policy v3"
				confirmed = append(confirmed, ex)
				continue
			}
			kept = append(kept, ex)
		}
		matchedExceptions = kept
	}
	exceptions := append(merged.Exceptions, matchedExceptions...)
	if err := s.applyReconDismissalsContext(ctx, exceptions, func(stage string) error { return s.nudgeScanCheck(ctx, stage) }, scope); err != nil {
		return nil, nil, err
	}

	sort.Slice(exceptions, func(i, j int) bool { return exceptions[i].LineID < exceptions[j].LineID })
	sort.Slice(baseline, func(i, j int) bool { return baseline[i].LineID < baseline[j].LineID })
	sort.Slice(confirmed, func(i, j int) bool { return confirmed[i].LineID < confirmed[j].LineID })
	for _, ex := range exceptions {
		res.Counts[ex.Category]++
		if !ex.Dismissed {
			res.Unresolved++
		}
	}
	res.Counts["matched"] = len(matched)
	res.Counts[rpc.ReconBaseline] = len(baseline)
	res.Counts[rpc.ReconConfirmed] = len(confirmed)
	res.Exceptions = exceptions
	res.Baseline = baseline
	res.Confirmed = confirmed
	statementFlows := bridgeFlows
	for _, flow := range matchableFlows {
		statementFlows += flow.AmountBase
	}
	if pol.Semantics().StatementReconciliation {
		res.StatementCumFlowsBase = &statementFlows
	}
	res.Equity = s.reconEquityCheck(merged, scope)
	res.ReportID = reconcile.ReportID(exceptions, baseline, confirmed, matchableFlows, bridgeEvents, res.CoverageFrom, res.CoverageTo, res.StatementAsOf, pol, reconcile.ScopeIdentity(scope), res.Equity)
	res.InputHealth = health
	snapshot := &riskcapital.StatementCapitalSnapshot{
		Scope:           scope,
		CoverageTo:      res.CoverageTo,
		Flows:           matchableFlows,
		EquityDayTotals: reconcile.EquityDayTotals(merged.EquityByDay),
		NudgeConfirmedFlows: riskcapital.NudgeConfirmedFlowSnapshot{
			PolicyVersion:     pol.PolicyVersion,
			ProcessReminders:  pol.Semantics().ProcessReminders,
			PolicyIdentity:    nudgePolicyIdentity(pol),
			ReportStatus:      res.Status,
			ReportIdentity:    stateio.OpaqueIdentity("recon-report", res.ReportID),
			StatementAsOf:     res.StatementAsOf,
			StatementsHealthy: reconcile.StatementsHealthOK(res.InputHealth),
		},
	}
	for _, row := range confirmed {
		snapshot.NudgeConfirmedFlows.ConfirmedRows = append(snapshot.NudgeConfirmedFlows.ConfirmedRows, confirmedFlowContentIdentity(row))
	}
	for _, flow := range matchableFlows {
		snapshot.FlowsBase += flow.AmountBase
	}
	if err := s.nudgeScanCheck(ctx, "recon_complete"); err != nil {
		return nil, nil, err
	}
	return res, snapshot, nil
}

func (s *Server) nudgeScanCheck(ctx context.Context, _ string) error {
	return ctx.Err()
}

// applyReconDismissals folds journaled human dismissals into the exception
// list. The journal is the source of truth; nothing else stores them.
func (s *Server) applyReconDismissalsContext(ctx context.Context, exceptions []rpc.ReconException, checkpoint func(string) error, scope stateio.BrokerScope) error {
	if s == nil || s.policies.riskCapital == nil || !s.policies.riskCapital.HasCore() {
		// Legacy unit/import helper only; Start binds core before runtime.
		return applyReconDismissalsContext(ctx, exceptions, checkpoint)
	}
	if checkpoint != nil {
		if err := checkpoint("recon_dismissals_start"); err != nil {
			return err
		}
	} else if err := ctx.Err(); err != nil {
		return err
	}
	payloads, err := s.policies.riskCapital.GovernanceEventPayloadsForScope(ctx, scope)
	if err != nil {
		return err
	}
	reasons := map[string]string{}
	for _, payload := range payloads {
		if err := ctx.Err(); err != nil {
			return err
		}
		var entry struct {
			Kind   string `json:"kind"`
			LineID string `json:"line_id"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal(payload, &entry) == nil && entry.Kind == "recon_dismiss" && entry.LineID != "" {
			reasons[entry.LineID] = entry.Reason
		}
	}
	for i := range exceptions {
		if reason, ok := reasons[exceptions[i].LineID]; ok {
			exceptions[i].Dismissed = true
			exceptions[i].DismissReason = reason
		}
	}
	return nil
}

func applyReconDismissalsContext(ctx context.Context, exceptions []rpc.ReconException, checkpoint func(string) error) error {
	if checkpoint != nil {
		if err := checkpoint("recon_dismissals_start"); err != nil {
			return err
		}
	} else if err := ctx.Err(); err != nil {
		return err
	}
	path, err := stateio.DefaultTradingStatePath(riskcapital.RiskPolicyJournal)
	if err != nil {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	reasons := map[string]string{}
	for line := range strings.SplitSeq(string(data), "\n") {
		if err := ctx.Err(); err != nil {
			return err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry struct {
			Kind   string `json:"kind"`
			LineID string `json:"line_id"`
			Reason string `json:"reason"`
		}
		if json.Unmarshal([]byte(line), &entry) == nil && entry.Kind == "recon_dismiss" && entry.LineID != "" {
			reasons[entry.LineID] = entry.Reason
		}
	}
	for i := range exceptions {
		if err := ctx.Err(); err != nil {
			return err
		}
		if reason, ok := reasons[exceptions[i].LineID]; ok {
			exceptions[i].Dismissed = true
			exceptions[i].DismissReason = reason
		}
	}
	return nil
}

func (s *Server) reconEquityCheck(merged reconcile.Merged, scope stateio.BrokerScope) *rpc.ReconEquityCheck {
	var newestKey string
	var newest flexstmt.EquityRow
	for key, row := range merged.EquityByDay {
		if row.ReportDate.After(newest.ReportDate) {
			newest, newestKey = row, key
		}
	}
	if newest.ReportDate.IsZero() {
		return nil
	}
	// Never replace the latest statement with an older, more convenient pair.
	check := &rpc.ReconEquityCheck{StatementDate: newest.ReportDate, StatementTotalBase: newest.TotalBase, Comparability: "runtime_basis_missing"}
	if s.policies.riskCapital == nil {
		return check
	}
	ctx, err := s.policies.riskCapital.ReplayContextForScope(scope)
	if err != nil {
		return check
	}
	day := newest.ReportDate.UTC().Format("2006-01-02")
	if sample, ok := ctx.DailyValuation[day]; ok {
		return reconcile.CompareValuation(newest, merged.StatementByDay[newestKey], sample)
	}
	if equity, ok := ctx.DailyEquity[day]; ok {
		check.RuntimeEquityBase, check.SameDay = &equity, true
		if newest.TotalBase != 0 {
			check.RawDivergencePct = new((equity - newest.TotalBase) / math.Abs(newest.TotalBase) * 100)
		}
	} else if equity, asOf := s.policies.riskCapital.LastEquityForScope(scope); equity > 0 {
		check.RuntimeEquityBase, check.RuntimeAsOf = &equity, asOf
	}
	return check
}
