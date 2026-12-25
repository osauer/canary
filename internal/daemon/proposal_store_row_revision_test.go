// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A refreshed snapshot persists with rows at their own revisions. An
// installed daemon once could not save any refresh for 25 minutes because
// the store still demanded every row equal the list revision, and kept
// serving the pre-restart snapshot.
func TestProposalStorePersistsRowsAtTheirOwnRevisions(t *testing.T) {
	now := time.Date(2026, 9, 30, 14, 0, 0, 0, time.UTC)
	snap := rpc.TradeProposalSnapshot{Kind: rpc.TradeProposalSnapshotKind, SchemaVersion: rpc.TradeProposalSnapshotSchemaVersion, AsOf: now,
		Revision: "sha256:list", AccountID: "DU1234567", AccountMode: "paper",
		Proposals: []rpc.TradeProposal{
			{Key: "trailing_stop:1", Revision: "sha256:row", State: rpc.TradeProposalStateGenerated, Bucket: rpc.TradeProposalBucketTrailingStop, Quantity: 100, PositionEffect: rpc.OrderPositionEffectClose},
			{Key: "cash_sweep:1", Revision: "sha256:list", State: rpc.TradeProposalStateGenerated, Bucket: rpc.TradeProposalBucketCashSweep, Quantity: 1000, PositionEffect: rpc.OrderPositionEffectOpen},
		}}
	if !proposallog.ProposalsValid(snap) {
		t.Fatal("a snapshot with rows at their own revisions reads as malformed")
	}
	blank := snap
	blank.Proposals = []rpc.TradeProposal{{Key: "trailing_stop:1", Bucket: rpc.TradeProposalBucketTrailingStop}}
	if proposallog.ProposalsValid(blank) {
		t.Fatal("a row without a revision reads as well-formed")
	}
	sweep := snap
	sweep.Proposals = []rpc.TradeProposal{{Key: "cash_sweep:1", Revision: "sha256:row", Bucket: rpc.TradeProposalBucketCashSweep}}
	if proposallog.ProposalsValid(sweep) {
		t.Fatal("a sweep row off the list revision reads as well-formed")
	}
	ctx := context.Background()
	core := openMarketTestCoreStore(t)
	if err := initializeCleanProposalOpportunityAuthority(ctx, core, time.Now().UTC()); err != nil {
		t.Fatalf("initialize clean authority: %v", err)
	}
	store := newProposalStore(nil, time.Now)
	if _, _, err := store.bindCore(ctx, core); err != nil {
		t.Fatalf("bind core: %v", err)
	}
	if err := store.SaveCurrentWithEvents(ctx, snap, nil); err != nil {
		t.Fatalf("persist a refreshed snapshot: %v", err)
	}
	loaded, err := store.LoadCurrent()
	if err != nil {
		t.Fatalf("load current: %v", err)
	}
	if loaded.Revision != snap.Revision || len(loaded.Proposals) != 2 || loaded.Proposals[0].Revision != "sha256:row" || loaded.Proposals[1].Revision != "sha256:list" {
		t.Fatalf("loaded snapshot = %+v", loaded)
	}
}
