// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/reconcile"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// buildReconBacktest builds the read-only, full-window flow review and
// capital-ladder replay from retained statement truth. It changes no matching,
// sign-off, or enforcement state.
func (s *Server) buildReconBacktest() *rpc.ReconBacktestResult {
	res := &rpc.ReconBacktestResult{
		AsOf:       time.Now(),
		FlowCounts: make(map[string]int),
	}
	var health []rpc.SourceHealth
	pol := s.policies.riskPolicies.snapshot().policy
	rc := reconcile.PolicyOf(pol)
	if rc == nil {
		res.Status = rpc.ReconStatusUnapproved
		res.Message = "recon.* policy keys are unapproved; write them in the risk policy before the backtest can classify anything"
		res.InputHealth = append(health, rpc.SourceHealth{Source: "risk_policy", Status: "unapproved"})
		return res
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "reconciliation needs one selected broker account"
		res.InputHealth = append(health, rpc.SourceHealth{Source: "account_scope", Status: "unavailable", Notes: []string{rpc.ReconReportReasonAuthorityUnavailable}})
		return res
	}

	statements, problems, err := s.loadActiveRetainedFlexStatementsContext(context.Background(), nil)
	switch {
	case err != nil:
		s.warnf("reconciliation backtest: retained Flex statement read failed: %v", err)
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "retained statements are temporarily unavailable"
		res.InputHealth = append(health, rpc.SourceHealth{Source: "statements", Status: "unavailable", Notes: []string{rpc.ReconReportReasonStorageFailed}})
		return res
	case len(statements) == 0:
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "no retained Flex statements yet; enable [flex] and wait for the daily fetch, or check fetch.last_error"
		res.InputHealth = append(health, rpc.SourceHealth{Source: "statements", Status: "unavailable"})
		return res
	}
	statements, skipped := flexstatements.ForAccount(statements, scope)
	res.FlowCounts[reconcile.SkippedSiblings] = skipped
	if len(statements) == 0 {
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "no retained Flex statements belong to the selected account"
		res.InputHealth = append(health, rpc.SourceHealth{Source: "statements", Status: "unavailable", Notes: []string{
			rpc.ReconReportReasonReportInvalid,
			fmt.Sprintf("%s=%d", reconcile.SkippedSiblings, skipped),
		}})
		return res
	}
	res.Status = rpc.ReconStatusActive
	if len(problems) > 0 {
		for _, problem := range problems {
			s.warnf("reconciliation backtest: retained Flex statement rejected: %s", problem)
		}
		res.Status = rpc.ReconStatusDegraded
	}
	health = append(health, reconcile.StatementsHealth(len(problems), skipped))

	merged := reconcile.Merge(statements)
	res.StatementAsOf = merged.StatementAsOf
	res.CoverageFrom = merged.CoverageFrom
	res.CoverageTo = merged.CoverageTo
	res.ClassifiedCounts = merged.ClassifiedCounts
	res.EquityDays = len(merged.EquityByDay)
	res.PolicyFingerprint = &rpc.Fingerprint{Version: rpc.RiskConstitutionFingerprintVersion, Key: pol.FingerprintKey()}

	ctx, err := s.policies.riskCapital.ReplayContextForScope(scope)
	if err != nil {
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "capital state is unavailable for the selected account"
		res.InputHealth = append(health, rpc.SourceHealth{Source: "capital_state", Status: "unavailable", Notes: []string{rpc.ReconReportReasonAuthorityUnavailable}})
		return res
	}
	res.GenesisAt = ctx.GenesisAt
	matchableFlows, baseline := reconcile.PartitionBaseline(merged.Flows, ctx)
	baselineByLine := make(map[string]bool, len(baseline))
	for _, row := range baseline {
		baselineByLine[row.LineID] = true
	}
	events, err := s.policies.riskCapital.CapitalFlowEventsContextForScope(context.Background(), nil, scope)
	if err != nil {
		s.warnf("reconciliation backtest: capital event authority unavailable: %v", err)
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "capital events are temporarily unavailable"
		res.InputHealth = append(health, rpc.SourceHealth{Source: "capital_events", Status: "unavailable", Notes: []string{rpc.ReconReportReasonAuthorityUnavailable}})
		return res
	}
	if pol.Semantics().StatementReconciliation {
		events, _, _ = reconcile.SplitEvents(events, ctx, res.CoverageTo)
	}
	matchedExceptions, matched := reconcile.MatchFlows(matchableFlows, events, rc)
	if pol.Semantics().StatementReconciliation {
		for i := range matchedExceptions {
			if matchedExceptions[i].Category == rpc.ReconMissingFromLedger {
				matchedExceptions[i].Category = rpc.ReconConfirmed
			}
		}
	}
	exceptions := append(merged.Exceptions, matchedExceptions...)
	if err := s.applyReconDismissalsContext(context.Background(), exceptions, nil, scope); err != nil {
		s.warnf("reconciliation backtest: risk governance authority unavailable: %v", err)
		res.Status = rpc.ReconStatusUnavailable
		res.Message = "reconciliation decisions are temporarily unavailable"
		res.InputHealth = append(health, rpc.SourceHealth{Source: "risk_governance", Status: "unavailable", Notes: []string{rpc.ReconReportReasonAuthorityUnavailable}})
		return res
	}
	exceptionByLine := make(map[string]rpc.ReconException, len(exceptions))
	for _, ex := range exceptions {
		exceptionByLine[ex.LineID] = ex
		if ex.Category == rpc.ReconUncategorized {
			res.UncategorizedCount++
		}
	}

	flows := append([]riskcapital.ReconFlow(nil), merged.Flows...)
	sort.Slice(flows, func(i, j int) bool {
		if flows[i].ValueDate.Equal(flows[j].ValueDate) {
			return flows[i].ID < flows[j].ID
		}
		return flows[i].ValueDate.Before(flows[j].ValueDate)
	})
	for _, flow := range flows {
		amount := flow.AmountBase
		row := rpc.ReconBacktestFlow{
			LineID: flow.ID, Type: flow.Type, Description: flow.Desc,
			ValueDate: flow.ValueDate, AmountBase: &amount,
		}
		if baselineByLine[flow.ID] {
			row.Status = rpc.ReconBaseline
		} else if matched[flow.ID] {
			row.Status = "matched"
		} else if ex, ok := exceptionByLine[flow.ID]; ok {
			row.Status = ex.Category
			if ex.Category != rpc.ReconConfirmed {
				row.Dismissed = ex.Dismissed
			}
		}
		row.PreGenesis = baselineByLine[flow.ID]
		res.Flows = append(res.Flows, row)
		res.FlowCounts[row.Status]++
		if row.Dismissed {
			res.FlowCounts["dismissed"]++
		}
	}

	missing := reconcile.ReplayPrerequisites(ctx, pol)
	if len(missing) > 0 {
		res.Message = "equity replay unavailable: missing " + strings.Join(missing, ", ")
	} else {
		res.Replay = reconcile.ReplayCapital(merged, ctx, *pol.Drawdown.WarnConsumedPct, *pol.Drawdown.BlockConsumedPct, *pol.Capital.DeclaredRiskCapital, s.earliestCapitalWarnAt(scope))
	}
	res.ReportID = reconcile.BacktestReportID(res, pol.FingerprintKey(), reconcile.ScopeIdentity(scope))
	res.InputHealth = health
	return res
}

func earliestCapitalWarnAt() time.Time {
	path, err := stateio.DefaultTradingStatePath(riskcapital.RiskPolicyJournal)
	if err != nil {
		return time.Time{}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return time.Time{}
	}
	var earliest time.Time
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var entry struct {
			At   time.Time `json:"at"`
			Kind string    `json:"kind"`
			To   string    `json:"to"`
		}
		if json.Unmarshal([]byte(line), &entry) != nil || entry.Kind != "capital_tier" || entry.To != "warn" || entry.At.IsZero() {
			continue
		}
		if earliest.IsZero() || entry.At.Before(earliest) {
			earliest = entry.At
		}
	}
	return earliest
}

func (s *Server) earliestCapitalWarnAt(scope stateio.BrokerScope) time.Time {
	if s == nil || s.policies.riskCapital == nil || !s.policies.riskCapital.HasCore() {
		// Legacy unit/import helper only; Start binds core before runtime.
		return earliestCapitalWarnAt()
	}
	payloads, err := s.policies.riskCapital.GovernanceEventPayloadsForScope(context.Background(), scope)
	if err != nil {
		return time.Time{}
	}
	var earliest time.Time
	for _, payload := range payloads {
		var entry struct {
			At   time.Time `json:"at"`
			Kind string    `json:"kind"`
			To   string    `json:"to"`
		}
		if json.Unmarshal(payload, &entry) != nil || entry.Kind != "capital_tier" || entry.To != "warn" || entry.At.IsZero() {
			continue
		}
		if earliest.IsZero() || entry.At.Before(earliest) {
			earliest = entry.At
		}
	}
	return earliest
}
