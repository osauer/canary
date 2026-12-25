// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A book of longs and long index puts large enough to make it net short. The
// net sweep followed the net direction and sold the puts; the owner expected
// the longs cut and the puts kept.
func reduceScopeBook() *rpc.PositionsResult {
	return reduceTestPortfolio([]rpc.PositionView{
		{Symbol: "LONG", SecType: "STOCK", ConID: 1, Currency: "USD", Quantity: 100, Mark: 100},
		{Symbol: "TECH", SecType: "STOCK", ConID: 2, Currency: "USD", Quantity: 7, Mark: 400},
		{Symbol: "SHRT", SecType: "STOCK", ConID: 3, Currency: "USD", Quantity: -50, Mark: 80},
	}, []rpc.PositionView{
		{Symbol: "SPY", SecType: "OPTION", ConID: 9, Currency: "USD", Quantity: 4, Right: "P", Multiplier: 100, Delta: new(-0.5), Underlying: new(600.0)},
	})
}

func reduceKeptReason(kept []rpc.TradeProposalReduceKept, conID int) string {
	for _, k := range kept {
		if k.ConID == conID {
			return k.Reason
		}
	}
	return ""
}

func replaceHoldingLocks(t *testing.T, s *Server, locks []rpc.HoldingLock, rev int64, id string) (*rpc.HoldingLocks, error) {
	t.Helper()
	raw, err := json.Marshal(rpc.HoldingLocksReplaceRequest{Locks: locks, ExpectedRevision: rev, RequestID: id})
	if err != nil {
		t.Fatal(err)
	}
	return s.handleHoldingLocksReplace(t.Context(), &rpc.Request{Method: rpc.MethodHoldingLocksReplace, Params: raw})
}

func TestHoldingLocksPersistReplayAndFence(t *testing.T) {
	s, _, _ := watchlistServer(t)
	empty, err := s.handleHoldingLocksList(t.Context(), &rpc.Request{})
	if err != nil || empty.Revision != 0 || len(empty.Locks) != 0 || empty.Locks == nil {
		t.Fatal(empty, err)
	}
	spy := rpc.HoldingLock{ConID: 9, Symbol: " spy ", Role: "Hedge"}
	saved, err := replaceHoldingLocks(t, s, []rpc.HoldingLock{spy, {ConID: 12, Symbol: "GLD", Role: "core"}}, 0, "lock-1")
	if err != nil || saved.Revision != 1 || len(saved.Locks) != 2 || saved.Locks[0].Symbol != "GLD" || saved.Locks[1].ConID != 9 || saved.Locks[1].Symbol != "SPY" || saved.Locks[1].Role != "hedge" {
		t.Fatalf("saved = %+v err %v, want normalized and ordered by name", saved, err)
	}
	if _, ok := saved.Match("SPY", 0); !ok {
		t.Fatal("a lock covers its name")
	}
	if _, ok := saved.Match("OTHER", 9); !ok {
		t.Fatal("a lock still covers the contract it was placed from")
	}
	if _, ok := saved.Match("OTHER", 1); ok {
		t.Fatal("an unlocked name and contract must not match")
	}
	replay, err := replaceHoldingLocks(t, s, []rpc.HoldingLock{{ConID: 12, Symbol: "GLD", Role: "core"}, spy}, 0, "lock-1")
	if err != nil || !replay.Replay || replay.Revision != 1 {
		t.Fatalf("replay = %+v err %v", replay, err)
	}
	var rpcErr *rpc.Error
	if _, err = replaceHoldingLocks(t, s, nil, 0, "lock-2"); err == nil {
		t.Fatal("a nil list must be refused")
	}
	if _, err = replaceHoldingLocks(t, s, []rpc.HoldingLock{}, 0, "lock-3"); !errors.As(err, &rpcErr) || rpcErr.Code != rpc.CodeHoldingLocksConflict {
		t.Fatalf("stale revision = %v, want a conflict", err)
	}
	if _, err = replaceHoldingLocks(t, s, []rpc.HoldingLock{{ConID: 9, Symbol: "SPY", Role: "keep"}}, 1, "lock-4"); err == nil {
		t.Fatal("an unknown role must be refused")
	}
	folded, err := replaceHoldingLocks(t, s, []rpc.HoldingLock{{ConID: 10, Symbol: "SPY", Role: "core"}, spy}, 1, "lock-5")
	if err != nil || folded.Revision != 2 || len(folded.Locks) != 1 || folded.Locks[0].Role != rpc.HoldingLockRoleHedge || folded.Locks[0].ConID != 0 {
		t.Fatalf("folded = %+v err %v, want one SPY lock as hedge spanning contracts", folded, err)
	}
	cleared, err := replaceHoldingLocks(t, s, []rpc.HoldingLock{}, 2, "lock-6")
	if err != nil || cleared.Revision != 3 || len(cleared.Locks) != 0 {
		t.Fatalf("cleared = %+v err %v", cleared, err)
	}
}

func TestReducePortfolioRefusesWhenLocksAreUnreadable(t *testing.T) {
	s := &Server{}
	res := &rpc.TradeProposalReducePortfolioResult{}
	cands, blockers := s.reducePortfolioSelect(t.Context(), rpc.TradeProposalReducePortfolioParams{Mode: rpc.ReduceModeLongs, Percent: 25}, reduceScopeBook(), res)
	if len(cands) != 0 || scopeBlockerCode(blockers) != "locks_unavailable" {
		t.Fatalf("unreadable keep list = %+v %+v, want the sweep blocked", cands, blockers)
	}
}

func scopeBlockerCode(blockers []rpc.TradingBlocker) string {
	if len(blockers) == 0 {
		return ""
	}
	return blockers[0].Code
}

func TestMandateReductionLeavesALockedLineOut(t *testing.T) {
	pos := reductionRoleBook(100)
	policy := budgetTestPolicy(rpc.BudgetReductionModeActive, 0, 0)
	in := mandateReductionInput{Input: &mandate.Input{Legs: []mandate.Leg{{ID: mandatebook.ContractLegID(990002), Symbol: "SYNTH", Underlying: "SYNTH", Kind: mandate.KindStock, Quantity: 100, Multiplier: 1}}}}
	candidates, _, _ := (&proposalEngine{}).mandateCandidates(policy, in, pos, optionExitTestTime())
	if len(candidates) != 1 {
		t.Fatalf("precondition: the unlocked stock is a candidate, got %d", len(candidates))
	}
	in.Locked = func(conID int) bool { return conID == 990002 }
	candidates, leftOut, _ := (&proposalEngine{}).mandateCandidates(policy, in, pos, optionExitTestTime())
	if len(candidates) != 0 || len(leftOut) != 1 || !strings.Contains(leftOut[0], "locked") {
		t.Fatalf("locked line: candidates %d, left out %q; want it left out and said why", len(candidates), leftOut)
	}
}

func TestMandateInputWithTradesMovesOnlyTheTradedLines(t *testing.T) {
	in := mandate.Input{Legs: []mandate.Leg{{ID: mandatebook.ContractLegID(1), Quantity: 100}, {ID: mandatebook.ContractLegID(1), Quantity: 20}, {ID: mandatebook.ContractLegID(3), Quantity: -50}, {ID: mandatebook.ContractLegID(9), Quantity: 4}}}
	out := mandatebook.WithTrades(in, map[int]float64{1: -25, 3: 50, 77: -1})
	if out.Legs[0].Quantity != 75 || out.Legs[1].Quantity != 20 || out.Legs[2].Quantity != 0 || out.Legs[3].Quantity != 4 {
		t.Fatalf("legs = %+v", out.Legs)
	}
	if in.Legs[0].Quantity != 100 {
		t.Fatal("the kept input must not change")
	}
	res := &rpc.TradeProposalReducePortfolioResult{}
	(&Server{}).reduceMandateScores(t.Context(), res, nil)
	if res.IndexLossBeforeBase != nil || res.IndexLossUnknown == "" || res.IndexShockPct != mandate.IndexShockPct {
		t.Fatalf("no mandate = %+v, want the loss unknown and said why", res)
	}
}

// A plan says it is one: its legs read planned, never blocked for want of a
// token, and its total is the planned legs' marks (found live).
func TestReducePlanSaysItIsAPlan(t *testing.T) {
	row := reduceTestStockRow(100)
	row.MarketValue, row.MarketValueBase = 2500, new(2400.0)
	srv, _ := newReducePreviewTestServer(t, row)
	res, err := srv.reducePortfolioPreview(t.Context(), rpc.TradeProposalReducePortfolioParams{Mode: rpc.ReduceModeLongs, Percent: 25, PlanOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.PlanOnly || res.Accepted || res.LegCount != 1 || res.BlockedCount != 0 || res.TotalNotional != 600 || res.Legs[0].PreviewToken != "" || res.Legs[0].SubmitEligible {
		t.Fatalf("plan = %+v, want one planned leg, no token, total 600", res)
	}
}
