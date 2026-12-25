// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

const hedgeTrimFoldConID = 9951

// hedgeTrimFoldRow is a synthetic unblocked sale of qty of one hedge-listed
// put, held 10 strong, for the named bucket. The risk-reduction row names no
// issuer, so it is rule 12's trim.
func hedgeTrimFoldRow(bucket string, qty int, orderType string) rpc.TradeProposal {
	hedge := risk.DefaultRulebookPolicy().HedgeSymbols[0]
	return rpc.TradeProposal{
		Key: bucket + ":synthetic-put", Revision: "r1", State: rpc.TradeProposalStateGenerated, Bucket: bucket, Symbol: hedge, SecType: "OPT",
		Action: rpc.OrderActionSell, Quantity: qty, MaxQuantity: 10, PositionQuantity: 10, PositionEffect: rpc.OrderPositionEffectReduce, OrderType: orderType,
		Contract: rpc.ContractParams{ConID: hedgeTrimFoldConID, Symbol: hedge, SecType: "OPT", Right: "P", Expiry: "20270115", Strike: 400, Multiplier: 100},
		Reason:   bucket + " reason",
	}
}

// With the engine's own channels and the governor pre-authorised: a sale of a
// hedge-listed put is never automatic, so the governor's row waits for the
// owner, folds under the trim and is not stranded, and the card that is left
// is outside the pre-authorised vocabulary. On another underlying the
// governor's row stays Canary's own order.
func TestHedgeTrimFoldUnderAPreAuthorisedGovernor(t *testing.T) {
	rig := newAutomaticTestRig(t, `pre_authorised = ["budget_reduction"]`)
	rig.server.coreStore = rig.core
	e := rig.engine
	if hedge := e.rulebookPolicy().HedgeSymbols[0]; hedge != risk.DefaultRulebookPolicy().HedgeSymbols[0] {
		t.Fatalf("the rig's hedge symbol %q is not the fixture's", hedge)
	}
	rows := []rpc.TradeProposal{hedgeTrimFoldRow(rpc.TradeProposalBucketBudgetReduction, 7, rpc.OrderTypeLMT), hedgeTrimFoldRow(rpc.TradeProposalBucketRiskReduction, 7, rpc.OrderTypeLMT)}
	e.mergeSameContract(rows)
	got := approvableFor(rows, hedgeTrimFoldConID)
	if len(got) != 1 || !proposalrow.IsHedgeTrim(got[0]) || len(got[0].Covers) != 1 || got[0].Covers[0].Automatic || rows[0].CoveredBy != rows[1].Key {
		t.Fatalf("rows = %+v", rows)
	}
	if bucket := e.automaticBucket(got[0]); bucket != "" {
		t.Fatalf("the folded card maps to the pre-authorised bucket %q", bucket)
	}
	e.mu.Lock()
	merged := len(e.mergedAutomatic)
	e.mu.Unlock()
	if merged != 0 {
		t.Fatalf("the merge counted %d row(s) of a hedge-listed put as automatic", merged)
	}

	single := sameContractRow(rpc.TradeProposalBucketBudgetReduction, 7, 7, rpc.OrderTypeLMT)
	single.Revision = "r1"
	if ch := e.sameContractChannels()(single); ch != proposalrow.Automatic {
		t.Fatalf("a single-name governor row has channel %d, want automatic: the rig does not exercise the pre-authorised path", ch)
	}
}
