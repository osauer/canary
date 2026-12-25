// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/premiumbudget"
	"github.com/osauer/canary/v5/internal/rpc"
)

// ownerQueueRefusal prepares p and returns the one blocker that refused it.
func ownerQueueRefusal(t *testing.T, rig *automaticTestRig, p rpc.TradeProposalQueuePrepareParams) rpc.TradingBlocker {
	t.Helper()
	out, err := rig.engine.QueuePrepare(t.Context(), p)
	if err != nil || out.Accepted || out.Queue != nil || len(out.Blockers) != 1 || !out.AsOf.Equal(rig.now) {
		t.Fatalf("want one refusal, got %+v, %v", out, err)
	}
	return out.Blockers[0]
}

type ownerQueueRefusalStep struct {
	code, says string
	mend       func()
}

func runOwnerQueueRefusals(t *testing.T, rig *automaticTestRig, p *rpc.TradeProposalQueuePrepareParams, steps []ownerQueueRefusalStep) rpc.TradeProposalQueuePrepareResult {
	t.Helper()
	for _, step := range steps {
		got := ownerQueueRefusal(t, rig, *p)
		if got.Code != step.code || !strings.Contains(got.Message, step.says) {
			t.Fatalf("want %s %q, got %+v", step.code, step.says, got)
		}
		step.mend()
	}
	out, err := rig.engine.QueuePrepare(t.Context(), *p)
	if err != nil || !out.Accepted || out.Queue == nil {
		t.Fatalf("the mended order is refused: %+v, %v", out, err)
	}
	return out
}

// An order that is wrong in many ways names the first in a fixed order: the
// account, the freeze, the request, the contract, the session and last the
// position. Each step mends only what the one before named.
func TestOwnerQueuePrepareRefusalPrecedence(t *testing.T) {
	rig := newQueueTestRig(t)
	contractErr, positionErr := errors.New("no such stock"), errors.New("positions unread")
	rig.server.testSeams.orderContractResolverForTest = func(_ context.Context, c rpc.ContractParams, _ time.Duration) (rpc.ContractParams, error) {
		return c, contractErr
	}
	rig.server.testSeams.orderPreviewPositionImpact = func(_ context.Context, _ rpc.ContractParams, _ string, qty int) (rpc.OrderPositionImpact, error) {
		return rpc.OrderPositionImpact{Before: 40, After: 40 - float64(qty), Effect: rpc.OrderPositionEffectReduce}, positionErr
	}
	rig.server.policies.platformSettings = &platformSettingsStore{}
	trading := &rig.server.policies.platformSettings.data.Trading
	trading.Freeze = new(true)
	order := &rpc.OrderPreviewParams{Contract: rpc.ContractParams{Symbol: "SYN", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Action: " sell ", Quantity: 2,
		ReplaceID: "a working order", AttachedStop: &rpc.AttachedStockStop{Price: 20}, LimitPrice: new(0.0)}
	p := &rpc.TradeProposalQueuePrepareParams{OwnerOrder: true, AccountID: "another account", AccountMode: rig.scope.Mode, Key: "a proposal", Order: order}
	rig.now = time.Date(2026, 9, 28, 15, 0, 0, 0, time.UTC)
	out := runOwnerQueueRefusals(t, rig, p, []ownerQueueRefusalStep{
		{"queued_scope_mismatch", "connected account", func() { p.AccountID = rig.scope.Account }},
		{rpc.ReadinessTradingFrozen, "", func() { trading.Freeze = nil }},
		{"queue_request_invalid", "not both", func() { p.Key = "" }},
		{"queue_request_invalid", "new stock or single-leg option", func() { order.ReplaceID = "" }},
		{"protected_add_queue_unsupported", "", func() { order.AttachedStop = nil }},
		{"queue_contract_inexact", "", func() { order.Contract.ConID = 101 }},
		{previewContractUnresolvedCode, "no such stock", func() { contractErr = nil }},
		{"queue_not_offered", "place the order now", func() { rig.now = queuedFixtureNow }},
		{previewPositionUnavailableCode, "positions unread", func() { positionErr = nil }},
		{"queue_reference_mark_missing", "no worst price can be set", func() { order.LimitPrice = new(24.99) }},
	})
	terms := out.Queue.Terms
	if out.Proposal != nil || out.QueuedRef == "" || terms.Version != 2 || terms.Key != "owner:101:SELL" || terms.Bucket != "owner_order" || terms.RevisionAtQueue != "owner" ||
		terms.Action != "SELL" || terms.MaxQuantity != 2 || terms.WorstPrice != 24.99 || terms.Concession != 0 || terms.Style != "midpoint_bounded" || terms.TIF != "DAY" ||
		terms.OwnerOrder == nil || terms.OwnerOrder.OrderType != "LMT" || terms.OwnerOrder.Add || terms.OwnerOrder.FullPosition {
		t.Fatalf("terms: %+v %+v", terms, terms.OwnerOrder)
	}
	if rig.queued(terms.QueueID).State != rpc.QueuedAuthPrepared {
		t.Fatalf("not stored as prepared: %+v", rig.queued(terms.QueueID))
	}
}

// A copied proposal row is refused before its contract is looked at while it
// may not be queued, and lends the order its own limit; a full-position
// mandate then needs a trail and whole long shares.
func TestOwnerQueuePrepareFromARow(t *testing.T) {
	rig := newQueueTestRig(t)
	rig.server.testSeams.orderPreviewPositionImpact = func(_ context.Context, _ rpc.ContractParams, _ string, qty int) (rpc.OrderPositionImpact, error) {
		return rpc.OrderPositionImpact{Before: 40, After: 40 - float64(qty), Effect: rpc.OrderPositionEffectReduce}, nil
	}
	row := rig.trimProposal(10)
	row.LimitPrice = new(24.5)
	p := &rpc.TradeProposalQueuePrepareParams{OwnerOrder: true, AccountID: rig.scope.Account, AccountMode: rig.scope.Mode, Key: row.Key, Quantity: 11}
	shadow := row
	shadow.Shadow = true
	p.Revision = rig.install(shadow)
	if got := ownerQueueRefusal(t, rig, *p); got.Code != premiumbudget.ShadowBlocker().Code {
		t.Fatalf("a shadow row: %+v", got)
	}
	p.Revision = rig.install(row)
	out := runOwnerQueueRefusals(t, rig, p, []ownerQueueRefusalStep{
		{"queue_quantity", "must fit the proposal", func() { p.Quantity = 4 }},
	})
	if terms := out.Queue.Terms; out.Proposal == nil || out.Proposal.Key != row.Key || out.Proposal.Quantity != 4 || out.Proposal.PositionQuantity != 40 ||
		terms.MaxQuantity != 4 || terms.WorstPrice != 24.5 || terms.Bucket != row.Bucket || terms.RevisionAtQueue != p.Revision {
		t.Fatalf("row terms: %+v from %+v", terms, out.Proposal)
	}
	p.FullPosition = true
	if got := ownerQueueRefusal(t, rig, *p); got.Code != "queue_protection_invalid" {
		t.Fatalf("a limit as full-position protection: %+v", got)
	}
}

// One live intent per contract and side.
func TestOwnerQueuePrepareBesideALiveIntent(t *testing.T) {
	rig := newQueueTestRig(t)
	rig.server.testSeams.orderPreviewPositionImpact = func(_ context.Context, _ rpc.ContractParams, _ string, qty int) (rpc.OrderPositionImpact, error) {
		return rpc.OrderPositionImpact{Before: 40, After: 40 - float64(qty), Effect: rpc.OrderPositionEffectReduce}, nil
	}
	p := rpc.TradeProposalQueuePrepareParams{OwnerOrder: true, AccountID: rig.scope.Account, AccountMode: rig.scope.Mode,
		Order: &rpc.OrderPreviewParams{Contract: rpc.ContractParams{ConID: 101, Symbol: "SYN", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Action: "SELL", Quantity: 2, LimitPrice: new(24.99)}}
	first, err := rig.engine.QueuePrepare(t.Context(), p)
	if err != nil || !first.Accepted {
		t.Fatalf("prepare: %+v, %v", first, err)
	}
	second, err := rig.engine.QueuePrepare(t.Context(), p)
	if err != nil || !second.Accepted {
		t.Fatalf("second prepare: %+v, %v", second, err)
	}
	if r := rig.queued(first.Queue.Terms.QueueID); r.State != rpc.QueuedAuthCancelled || r.ReasonCode != queuedReasonSuperseded {
		t.Fatalf("the unarmed sheet stands: %+v", r)
	}
	rig.queueArm(second)
	if got := ownerQueueRefusal(t, rig, p); got.Code != "queued_intent_exists" {
		t.Fatalf("beside an armed order: %+v", got)
	}
}
