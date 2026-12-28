// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/reduction"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestReduceWorkingCommitmentScalesReportedRelief(t *testing.T) {
	row := reduceTestOptionRow(5)
	srv, _ := newReducePreviewTestServer(t, row)
	appendReduceComboReservation(t, srv, 4, 4, []rpc.StrategyOrderLeg{{Contract: rpc.ContractParams{ConID: row.ConID}, Ratio: -1, Action: rpc.OrderActionSell}})
	leg, preview := srv.reduceLegPrepare(t.Context(), reduction.Candidate{Row: row, Qty: 2, DollarDelta: 6250, AllocatedDollars: 2500}, 0, "", nil)
	if preview == nil || leg.ReduceQuantity != 1 {
		t.Fatalf("fixture: preview=%v leg=%+v", preview != nil, leg)
	}
	if leg.RiskContributionCut != 1250 {
		t.Fatalf("relief=%g, want1250 for1 contract", leg.RiskContributionCut)
	}
	res := &rpc.TradeProposalReducePortfolioResult{Legs: []rpc.TradeProposalReduceLeg{leg}, TargetDollarDelta: 2500}
	reduction.Aggregate(res, false)
	if res.AchievedDollarDelta != 1250 || res.AchievedPctOfTarget == nil || *res.AchievedPctOfTarget != 50 {
		t.Fatalf("basket relief=%g percent=%v", res.AchievedDollarDelta, res.AchievedPctOfTarget)
	}
}
