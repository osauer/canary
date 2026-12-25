// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

import (
	"cmp"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// PlanBookFingerprint names the exact book a planning generation was made for.
// Deliberately stronger than the bucketed display fingerprints: a planning
// generation cannot outlive a change in the actual financial observations.
func PlanBookFingerprint(account *rpc.AccountResult, positions *rpc.PositionsResult) string {
	if account == nil || positions == nil {
		return ""
	}
	a, p := *account, *positions
	a.AsOf, p.AsOf = time.Time{}, time.Time{}
	a.Authority, p.Authority = nil, nil
	if a.StreamObservation != nil {
		observation := *a.StreamObservation
		observation.ReadAt = time.Time{}
		a.StreamObservation = &observation
	}
	if a.DailyPnLObservation != nil && a.DailyPnLObservation.Status == rpc.DailyPnLObservationNotDue {
		observation := *a.DailyPnLObservation
		observation.AsOf = time.Time{}
		a.DailyPnLObservation = &observation
	}
	// These decorations are read-time UI context, not financial evidence.
	// Coverage is independently fenced by the working-order generation.
	p.ProtectionCoverage, p.ByUnderlying = nil, nil
	normalize := func(rows []rpc.PositionView) []rpc.PositionView {
		rows = slices.Clone(rows)
		for i := range rows {
			rows[i].SessionContext = nil
			rows[i].PriceAsOf, rows[i].QuotePriceAsOf = "", ""
		}
		slices.SortFunc(rows, func(a, b rpc.PositionView) int { return cmp.Compare(a.ConID, b.ConID) })
		return rows
	}
	p.Stocks, p.Options = normalize(p.Stocks), normalize(p.Options)
	raw, err := json.Marshal(struct {
		Account   rpc.AccountResult
		Positions rpc.PositionsResult
	}{a, p})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// PlanRowsFingerprint names the served rows a plan was calculated from.
// Served automatic/queue state can change without changing the proposal's
// immutable row revision. Include it in the plan's final concurrency fence.
func PlanRowsFingerprint(snap rpc.TradeProposalSnapshot) string {
	snap.Proposals = slices.Clone(snap.Proposals)
	for i := range snap.Proposals {
		snap.Proposals[i].Readiness = nil
		snap.Proposals[i].IndexLoss = nil
	}
	raw, err := json.Marshal(struct {
		Rows     []rpc.TradeProposal
		Blockers []rpc.TradingBlocker
		Loaded   bool
	}{snap.Proposals, snap.Blockers, snap.LoadedFromState})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// PlanEvidenceCurrent reports whether a snapshot still stands for this complete
// book, broker session and policy, and is no older than one refresh.
func PlanEvidenceCurrent(snap rpc.TradeProposalSnapshot, acct *rpc.AccountResult, pos *rpc.PositionsResult, now time.Time, cadence time.Duration, policy string) bool {
	a := snap.PlanningAuthority
	if policy == "" || snap.PlanningPolicyFingerprint != policy {
		return false
	}
	return acct != nil && pos != nil && stateio.AccountDataCurrent(pos.Authority) && stateio.AccountDataCurrent(a) && a.PortfolioComplete && !a.BrokerReadSession.DaemonStartedAt.IsZero() && a.BrokerReadSession.ConnectorGeneration > 0 && a.BrokerReadSession.SocketEpoch > 0 && a.Scope == pos.Authority.Scope && a.BrokerReadSession == pos.Authority.BrokerReadSession && snap.AccountID == a.Scope.AccountID && snap.AccountMode == a.Scope.AccountMode && !snap.LoadedFromState && len(snap.Blockers) == 0 && cadence > 0 && !snap.AsOf.IsZero() && !snap.AsOf.After(now) && now.Sub(snap.AsOf) <= cadence && snap.PlanningEvidence != "" && snap.PlanningEvidence == PlanBookFingerprint(acct, pos)
}
