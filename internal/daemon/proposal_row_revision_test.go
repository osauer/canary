// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A cash sweep sized from free cash moves on every refresh while net
// liquidation value moves. That must move the list and the sweep row, never
// a stop the owner is confirming: a trailing stop was once refused
// stale_revision because the sweep re-sized between prepare and submit.
func TestRowRevisionStandsWhenAnotherRowMoves(t *testing.T) {
	now := cashSweepTestNow()
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	fp := rpc.Fingerprint{Key: "p"}
	sources := rpc.TradeProposalSourceFingerprints{Positions: &rpc.Fingerprint{Version: "positions-fp-v1", Key: "sha256:a"}}
	rows := func(cash float64) []rpc.TradeProposal {
		plan := cashplan.PlanFor(policy, cashSweepTestInput(map[string]float64{"USD": cash}), now)
		cashplan.ResolveBills(context.Background(), usBillSource(now), policy.Cash.Sweep, &plan, now)
		out := []rpc.TradeProposal{{Key: "trailing_stop:1", Bucket: rpc.TradeProposalBucketTrailingStop, Quantity: 100, PositionEffect: rpc.OrderPositionEffectClose}}
		for _, cp := range plan.Currencies {
			if cp.Side != "" {
				out = append(out, cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, sources, now, plan, cp))
			}
		}
		return out
	}
	before, after := rows(60000), rows(61000)
	if len(before) != 2 || len(after) != 2 {
		t.Fatalf("rows = %d and %d, want a stop and a sweep each", len(before), len(after))
	}
	if proposalrow.ListRevision(fp, sources, scope, before) == proposalrow.ListRevision(fp, sources, scope, after) {
		t.Fatal("a changed sweep order did not move the list revision")
	}
	stop := proposalrow.RowRevision(fp, sources, scope, before[0])
	if stop != proposalrow.RowRevision(fp, sources, scope, after[0]) {
		t.Fatal("the sweep's new size moved the stop's revision")
	}
	if proposalrow.RowRevision(fp, sources, scope, before[1]) == proposalrow.RowRevision(fp, sources, scope, after[1]) {
		t.Fatal("the sweep's new size left its own row revision")
	}
	if stop == proposalrow.ListRevision(fp, sources, scope, before[:1]) {
		t.Fatal("a row revision collides with the one-row list revision")
	}
	// The row still binds what the list binds: its own size, the policy and
	// the position evidence.
	smaller := before[0]
	smaller.Quantity = 50
	if proposalrow.RowRevision(fp, sources, scope, smaller) == stop {
		t.Fatal("a changed stop quantity did not move its revision")
	}
	if proposalrow.RowRevision(rpc.Fingerprint{Key: "q"}, sources, scope, before[0]) == stop {
		t.Fatal("a changed policy did not move the row revision")
	}
	moved := rpc.TradeProposalSourceFingerprints{Positions: &rpc.Fingerprint{Version: "positions-fp-v1", Key: "sha256:b"}}
	if proposalrow.RowRevision(fp, moved, scope, before[0]) == stop {
		t.Fatal("changed positions did not move the row revision")
	}
}

// Preview and submit resolve a key against its own row revision: the list
// revision is not a row's, and a missing key is reported as missing.
func TestCachedProposalResolvesByRowRevision(t *testing.T) {
	now := cashSweepTestNow()
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	e := &proposalEngine{now: func() time.Time { return now }}
	e.scope = func() stateio.BrokerScope { return scope }
	e.snapshot = rpc.TradeProposalSnapshot{Kind: rpc.TradeProposalSnapshotKind, AsOf: now, Revision: "sha256:list", AccountID: scope.Account, AccountMode: scope.Mode,
		Proposals: []rpc.TradeProposal{{Key: "trailing_stop:1", Revision: "sha256:row", State: rpc.TradeProposalStateGenerated, Bucket: rpc.TradeProposalBucketTrailingStop, Quantity: 100, PositionEffect: rpc.OrderPositionEffectClose}}}
	cases := []struct{ key, revision, want string }{
		{"trailing_stop:1", "sha256:row", ""},
		{"trailing_stop:1", "sha256:list", "stale_revision"},
		{"trailing_stop:2", "sha256:row", "proposal_not_found"},
	}
	for _, c := range cases {
		prop, blockers, handled := e.fastPathCachedProposal(c.key, c.revision)
		if !handled {
			t.Fatalf("%s@%s: the cached stop was not served", c.key, c.revision)
		}
		got := ""
		if len(blockers) > 0 {
			got = blockers[0].Code
		}
		if got != c.want {
			t.Fatalf("%s@%s: blocker = %q, want %q", c.key, c.revision, got, c.want)
		}
		if c.want == "" && prop.Key != c.key {
			t.Fatalf("%s@%s: served %q", c.key, c.revision, prop.Key)
		}
	}
	if !proposalUnblocked(e.snapshot, e.snapshot.Proposals[0]) {
		t.Fatal("a served row at its own revision reads as blocked")
	}
	foreign := e.snapshot.Proposals[0]
	foreign.Revision = "sha256:list"
	if proposalUnblocked(e.snapshot, foreign) {
		t.Fatal("a row at the list revision reads as served")
	}
}
