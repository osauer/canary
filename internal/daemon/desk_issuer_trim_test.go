// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// deskIssuerTrim is rule 1's trim as the engine makes it.
func deskIssuerTrim(t *testing.T, engine *proposalEngine) rpc.TradeProposal {
	t.Helper()
	policy := policyfiles.DefaultProtection()
	policy.Buckets.RiskReduction.MaxOrderNotional = 1e9
	_, status := (*protectionPolicyManager)(nil).Active()
	acct, pos := issuerTestBook(450)
	rows := engine.riskReductionProposals(t.Context(), policy, status, acct, pos, rpc.TradeProposalSourceFingerprints{}, time.Date(2026, 9, 26, 15, 0, 0, 0, time.UTC))
	if len(rows) != 1 || rows[0].Action != rpc.OrderActionSell || rows[0].Issuer == "" {
		t.Fatalf("rule 1's trim: %+v", rows)
	}
	rows[0].Revision = "r1"
	return rows[0]
}

// Desk's controller sends reductions under its standing mandate. A sale
// rule 1 proposes is not among them, whatever smaller sales its row carries,
// and neither is a sale of that bucket whose rule cannot be told. Every other
// row the controller could send passes, one that carries rule 1's smaller
// trim included.
func TestDeskMandateNeverSendsRule1sTrim(t *testing.T) {
	server := &Server{}
	engine := &proposalEngine{server: server}
	trim := deskIssuerTrim(t, engine)
	as := func(change func(*rpc.TradeProposal)) rpc.TradeProposal {
		p := trim
		change(&p)
		return p
	}
	other := func(bucket string) rpc.TradeProposal {
		return as(func(p *rpc.TradeProposal) { p.Bucket, p.Issuer = bucket, "" })
	}
	submit := func(p rpc.TradeProposal) []rpc.TradingBlocker {
		grant := &deskExecutionGrant{Key: p.Key, Revision: p.Revision, Class: deskExecutionClass(p)}
		server.brokerWrites.deskExecutionGrant.Store(grant)
		defer server.brokerWrites.deskExecutionGrant.Store(nil)
		return engine.deskSubmitBlockers(p, grant, deskExecutionStrategyEpisode(p))
	}

	budget := other(rpc.TradeProposalBucketBudgetReduction)
	budget.Key, budget.Quantity = "budget", trim.Quantity-1
	merged := []rpc.TradeProposal{trim, budget}
	mergeSameContractProposals(merged, nil)
	if len(merged[0].Covers) != 1 {
		t.Fatalf("rule 1's larger trim does not carry the budget sale: %+v", merged)
	}
	for name, tc := range map[string]struct {
		row  rpc.TradeProposal
		want string
	}{
		"rule 1's trim":                       {trim, "rule 1 (issuer concentration) proposed it for AAA"},
		"rule 1's trim carrying another rule": {merged[0], "rule 1 (issuer concentration) proposed it for AAA"},
		"the issuer is missing":               {as(func(p *rpc.TradeProposal) { p.Issuer = "" }), "cannot tell whether rule 1"},
		"the issuer is blank":                 {as(func(p *rpc.TradeProposal) { p.Issuer = " " }), "cannot tell whether rule 1"},
		"a single-name put with no issuer": {as(func(p *rpc.TradeProposal) {
			p.Issuer, p.Contract.SecType, p.Contract.Right = "", "OPT", "P"
		}), "cannot tell whether rule 1"},
	} {
		t.Run(name, func(t *testing.T) {
			b := submit(tc.row)
			if len(b) != 1 || b[0].Code != rpc.DeskBlockerOwnerReview || !strings.Contains(b[0].Message, tc.want) || !strings.Contains(b[0].Message, "needs your confirmation") {
				t.Fatalf("under the standing mandate: %+v", b)
			}
		})
	}

	budget.Quantity = trim.Quantity + 1
	merged = []rpc.TradeProposal{trim, budget}
	mergeSameContractProposals(merged, nil)
	if len(merged[1].Covers) != 1 {
		t.Fatalf("the larger budget sale does not carry rule 1's trim: %+v", merged)
	}
	strategy := func(bucket string) rpc.TradeProposal {
		p := other(bucket)
		p.Core = &rpc.TradeProposalCore{Session: "2026-10-01", Strategy: "syn-trend", Terms: rpc.CoreRowTerms{Episode: "strategy:syn-trend:2026-09"}}
		return p
	}
	stop, loss := other(rpc.TradeProposalBucketTrailingStop), other(rpc.TradeProposalBucketOptionLossExit)
	stop.OrderType, loss.OptionExit = rpc.OrderTypeTRAIL, &rpc.TradeProposalOptionExit{Kind: risk.OptionExitActionLoss}
	for name, row := range map[string]rpc.TradeProposal{
		"a mandate cut":                        other(rpc.TradeProposalBucketMandateReduction),
		"a core rebalance":                     strategy(rpc.TradeProposalBucketCoreRebalance),
		"a strategy rebalance":                 strategy(rpc.TradeProposalBucketStrategyRebalance),
		"a trailing stop":                      stop,
		"a loss exit":                          loss,
		"an expiry close":                      other(rpc.TradeProposalBucketOptionExpiryClose),
		"theta hygiene":                        other(rpc.TradeProposalBucketThetaHygiene),
		"a budget sale carrying rule 1's trim": merged[1],
	} {
		t.Run(name, func(t *testing.T) {
			if b := submit(row); len(b) != 0 {
				t.Fatalf("refused: %+v", b)
			}
		})
	}
	if got := engine.automaticBucket(trim); got != "" {
		t.Fatalf("Canary's own scheduler takes rule 1's trim as %q", got)
	}
}

// The refusal comes before the journal, so the sale's episode stays free and
// nothing is recorded as tried. Rule 12's sale of index protection keeps its
// own refusal, inside the attempt.
func TestDeskExecutionSubmitRefusesRule1sTrimBeforeTheJournal(t *testing.T) {
	s, scope := deskExecutionTestServer(t)
	e := notFoundEngine(s)
	s.engines.tradeProposals = e
	trim := deskIssuerTrim(t, e)
	hedge := e.rulebookPolicy().HedgeSymbols[0]
	put := trim
	put.Issuer, put.Contract = "", rpc.ContractParams{ConID: 9941, Symbol: hedge, SecType: "OPT", Right: "P", Expiry: "20270115", Strike: 400, Multiplier: 100}
	put.Key = proposalrow.Key(put.Bucket, put.Contract, put.Action)
	e.snapshot = rpc.TradeProposalSnapshot{Kind: rpc.TradeProposalSnapshotKind, Revision: "r1", AccountID: scope.Account, AccountMode: scope.Mode, Proposals: []rpc.TradeProposal{trim, put}}
	e.revalidateForTest = nil
	e.resolve = func(_ context.Context, key, _ string) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
		p, _ := proposalrow.Served(e.snapshot, key)
		return p, nil, nil
	}
	full := installDeskMandate(t, s, scope, "full", true)
	for _, tc := range []struct {
		request, key, code, recorded string
	}{
		{"req-trim", trim.Key, rpc.DeskBlockerOwnerReview, rpc.DeskOutcomeAbsent},
		{"req-put", put.Key, deskBlockerProtectionOwnerOnly, rpc.DeskOutcomeRefused},
	} {
		item := rpc.DeskExecutionItem{RequestID: tc.request, EpisodeID: tc.request, Intent: rpc.DeskExecutionIntent{Class: rpc.DeskClassReduce, Proposal: &rpc.DeskExecutionProposal{Key: tc.key, Revision: "r1"}}}
		got, err := deskExecutionSubmit(t, s, rpc.DeskExecutionSubmitParams{Automatic: &full, Items: []rpc.DeskExecutionItem{item}})
		if err != nil || got.Receipts[0].Outcome != rpc.DeskOutcomeRefused || got.Receipts[0].Blockers[0].Code != tc.code {
			t.Fatalf("%s: %+v %v", tc.request, got, err)
		}
		if r := deskExecutionLookup(t, s, tc.request)[0]; r.Outcome != tc.recorded {
			t.Fatalf("%s is recorded as %+v, want %s", tc.request, r, tc.recorded)
		}
	}
}
