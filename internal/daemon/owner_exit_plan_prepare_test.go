// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

// exitPlanPrepareBroker is the broker a plan is prepared against, each answer
// one a test can spoil.
type exitPlanPrepareBroker struct {
	option, stock rpc.ContractParams
	optionErr     error
	stockErr      error
	held          float64
	heldErr       error
	line          []rpc.PositionView
}

// newExitPlanPrepareRig is the queue rig eleven minutes before the US open
// on 2026-09-28, with 20 SYNA calls held and none of them a strategy's leg.
func newExitPlanPrepareRig(t *testing.T) (*automaticTestRig, *exitPlanPrepareBroker) {
	t.Helper()
	rig := newQueueTestRig(t)
	b := &exitPlanPrepareBroker{held: 20,
		option: rpc.ContractParams{ConID: 910001, Symbol: "SYNA", SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: "20261120", Strike: 55, Right: "C", Multiplier: 100},
		stock:  rpc.ContractParams{ConID: 900001, Symbol: "SYNA", SecType: "STK", Exchange: "SMART", PrimaryExch: "NASDAQ", Currency: "USD"}}
	seams := &rig.server.testSeams
	seams.orderContractResolverForTest = func(_ context.Context, c rpc.ContractParams, _ time.Duration) (rpc.ContractParams, error) {
		if c.SecType == "STK" {
			return b.stock, b.stockErr
		}
		return b.option, b.optionErr
	}
	seams.orderPreviewPositionImpact = func(_ context.Context, _ rpc.ContractParams, _ string, qty int) (rpc.OrderPositionImpact, error) {
		return rpc.OrderPositionImpact{Before: b.held, After: b.held - float64(qty), Effect: rpc.OrderPositionEffectReduce}, b.heldErr
	}
	seams.heldOptionRowsForTest = func(string) ([]rpc.PositionView, error) { return b.line, nil }
	return rig, b
}

func exitPlanPrepareParams(rig *automaticTestRig) rpc.TradeProposalQueuePrepareParams {
	return rpc.TradeProposalQueuePrepareParams{OwnerOrder: true, AccountID: rig.scope.Account, AccountMode: rig.scope.Mode,
		ExitPlan: &rpc.QueuedExitPlanParams{Contract: rpc.ContractParams{ConID: 910001, SecType: "OPT"}, WaitMinutes: 20,
			FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 4.20}, Trail: &rpc.QueuedPlanTrail{TrailPercent: 3, InitialStopPrice: 49.50}}}
}

// exitPlanRefusal prepares p and returns the one blocker that refused it.
func exitPlanRefusal(t *testing.T, rig *automaticTestRig, p rpc.TradeProposalQueuePrepareParams) rpc.TradingBlocker {
	t.Helper()
	out, err := rig.engine.QueuePrepare(t.Context(), p)
	if err != nil || out.Accepted || out.Plan != nil || len(out.Blockers) != 1 || !out.AsOf.Equal(rig.now) {
		t.Fatalf("want one refusal, got %+v, %v", out, err)
	}
	return out.Blockers[0]
}

// A plan that is wrong in many ways names the first in a fixed order: the
// request on its own terms, then the account, the freeze, the option, the
// session, the stock and last the position. Each step mends only what the
// one before named.
func TestExitPlanPrepareRefusalPrecedence(t *testing.T) {
	rig, b := newExitPlanPrepareRig(t)
	goodOption, goodStock := b.option, b.stock
	p := exitPlanPrepareParams(rig)
	plan := p.ExitPlan
	p.Key, p.AccountID = "a proposal", "another account"
	plan.Trail = nil
	plan.FirstSale = &rpc.QueuedPlanFirstSale{Quantity: 0}
	plan.WaitMinutes, plan.Validity = 0, "forever"
	plan.Contract = rpc.ContractParams{SecType: "STK"}
	b.optionErr, b.stockErr, b.heldErr = errors.New("no such option"), errors.New("no such stock"), errors.New("positions unread")
	b.option.Right, b.held = "P", 0
	rig.server.policies.platformSettings = &platformSettingsStore{}
	trading := &rig.server.policies.platformSettings.data.Trading
	trading.Freeze = new(true)
	for _, step := range []struct {
		code, says string
		mend       func()
	}{
		{"queue_request_invalid", "cannot be combined", func() { p.Key = "" }},
		{"queue_request_invalid", "needs its trail", func() { plan.Trail = &rpc.QueuedPlanTrail{TrailPercent: 51} }},
		{"queue_request_invalid", "trail percent must be above 0", func() { plan.Trail.TrailPercent = 3 }},
		{"queue_stop_missing", "starting stop", func() { plan.Trail.InitialStopPrice, plan.Trail.CutPrice = 49.50, 50 }},
		{"queue_request_invalid", "takes no trail percent", func() { plan.Trail.TrailPercent = 0 }},
		{"queue_request_invalid", "first sale needs a quantity", func() { plan.FirstSale.Quantity, plan.StartInMinutes = 20, new(-1) }},
		{"queue_wait_invalid", "starts now or within", func() { plan.StartInMinutes = nil }},
		{"queue_wait_invalid", "wait after the open must be between", func() { plan.WaitMinutes = 1 }},
		{"queue_contract_inexact", "exact contract id", func() { plan.Contract = rpc.ContractParams{ConID: 910001, SecType: "opt "} }},
		{"queue_request_invalid", "validity is day", func() { plan.Validity = "gtc" }},
		{"queue_request_invalid", "cannot carry over", func() { plan.Trail.CutPrice, plan.Trail.TrailPercent = 0, 3 }},
		{"queued_scope_mismatch", "connected account", func() { p.AccountID = rig.scope.Account }},
		{rpc.ReadinessTradingFrozen, "", func() { trading.Freeze = nil }},
		{previewContractUnresolvedCode, "no such option", func() { b.optionErr = nil; b.option = goodStock }},
		{"queue_contract_inexact", "one held single-leg option", func() { b.option = goodOption; b.option.Right, b.option.Symbol = "P", "SPX" }},
		{"queue_right_unsupported", "a put is not covered", func() { b.option.Right = "C" }},
		{"queue_underlying_unsupported", "is an index", func() { b.option = goodOption; b.option.Expiry = "" }},
		{"queue_wait_invalid", "at least the market's opening offset", func() { plan.WaitMinutes = 20 }},
		{"queue_underlying_unresolved", "", func() { b.stockErr = nil }},
		{"queue_contract_inexact", "last trading day is not known", func() { b.option = goodOption }},
		{previewPositionUnavailableCode, "positions unread", func() { b.heldErr = nil }},
		{"queue_position_invalid", "whole contracts", func() { b.held = 20.5 }},
		{"queue_position_invalid", "whole contracts", func() { b.held = 20 }},
		{"queue_quantity", "below the held quantity", func() { plan.FirstSale.Quantity = 10 }},
	} {
		got := exitPlanRefusal(t, rig, p)
		if got.Code != step.code || !strings.Contains(got.Message, step.says) {
			t.Fatalf("want %s %q, got %+v", step.code, step.says, got)
		}
		step.mend()
	}
	if out, err := rig.engine.QueuePrepare(t.Context(), p); err != nil || !out.Accepted {
		t.Fatalf("the mended plan is refused: %+v, %v", out, err)
	}
}

// The day plan: a first sale and a trail on the whole line, both from the
// wait after the open, the sale inside its send window and the trail to the
// close.
func TestExitPlanPrepareDayTerms(t *testing.T) {
	rig, b := newExitPlanPrepareRig(t)
	out, err := rig.engine.QueuePrepare(t.Context(), exitPlanPrepareParams(rig))
	if err != nil || !out.Accepted || out.Plan == nil || len(out.Plan.Queues) != 2 || len(out.Plan.QueuedRefs) != 2 {
		t.Fatalf("prepare: %+v, %v", out, err)
	}
	first, trail := out.Plan.Queues[0], out.Plan.Queues[1]
	start := time.Date(2026, 9, 28, 13, 50, 0, 0, time.UTC)
	if out.Plan.PlanDigest != exitPlanDigest([]string{first.TermsDigest, trail.TermsDigest}) {
		t.Fatal("the plan digest is not its records' digests, first sale first")
	}
	for i, q := range out.Plan.Queues {
		terms := q.Terms
		link := terms.OwnerOrder.Plan
		if q.State != rpc.QueuedAuthPrepared || terms.Version != queuedPlanTermsVersion || terms.Contract != b.option || terms.PositionQuantity != 20 || terms.Action != "SELL" ||
			terms.AccountID != rig.scope.Account || terms.AccountMode != rig.scope.Mode || !terms.NotBefore.Equal(start) || terms.SessionDate != "2026-09-28" ||
			!terms.ArmDeadline.Equal(rig.now.Add(queuedArmWindow)) || terms.PolicyFingerprint.Key == "" || terms.MaxSpreadPctOfMid <= 0 ||
			link.PlanID != out.Plan.PlanID || link.WaitMinutes != 20 || link.StartInMinutes != nil || link.Validity != "" || link.ValidUntil != "" || link.ResumeWaitMinutes != 0 {
			t.Fatalf("record %d: %+v", i, terms)
		}
		if rig.queued(terms.QueueID).TermsDigest != q.TermsDigest {
			t.Fatalf("record %d is not stored under its digest", i)
		}
	}
	if t1 := first.Terms; t1.Key != "owner:910001:SELL:first_sale" || t1.MaxQuantity != 10 || t1.PositionEffect != "reduce" || t1.WorstPrice != 4.20 || t1.ReferenceMark != 4.20 ||
		t1.Style != "midpoint_bounded" || !t1.NotAfter.Equal(start.Add(queuedSendWindow)) || t1.OwnerOrder.StockTrail != nil {
		t.Fatalf("first sale: %+v", t1)
	}
	line := trail.Terms.OwnerOrder.StockTrail
	if t2 := trail.Terms; t2.Key != "owner:910001:SELL:trail" || t2.MaxQuantity != 20 || t2.PositionEffect != "close" || t2.WorstPrice != 0 || t2.Style != rpc.QueuedAuthStyleStockTrail ||
		!t2.NotAfter.Equal(time.Date(2026, 9, 28, 20, 0, 0, 0, time.UTC)) || line == nil || line.Underlying != b.stock || line.TrailPercent != 3 || line.InitialStopPrice != 49.50 ||
		!line.WholeLine || line.Cut != nil {
		t.Fatalf("trail: %+v %+v", t2, line)
	}
	// A newer sheet replaces both records of the one never armed.
	again, err := rig.engine.QueuePrepare(t.Context(), exitPlanPrepareParams(rig))
	if err != nil || !again.Accepted {
		t.Fatalf("second prepare: %+v, %v", again, err)
	}
	for _, q := range out.Plan.Queues {
		if r := rig.queued(q.Terms.QueueID); r.State != rpc.QueuedAuthCancelled || r.ReasonCode != queuedReasonSuperseded {
			t.Fatalf("the unarmed sheet stands: %+v", r)
		}
	}
}

// A carry-over plan is version 4 with its last session and the wait of each
// later one; a cut plan is version 5 with its two levels and no trail.
func TestExitPlanPrepareCarryOverAndCutTerms(t *testing.T) {
	rig, _ := newExitPlanPrepareRig(t)
	p := exitPlanPrepareParams(rig)
	p.ExitPlan.FirstSale, p.ExitPlan.Validity = nil, "3d"
	out, err := rig.engine.QueuePrepare(t.Context(), p)
	if err != nil || !out.Accepted || len(out.Plan.Queues) != 1 {
		t.Fatalf("carry-over: %+v, %v", out, err)
	}
	terms := out.Plan.Queues[0].Terms
	if link := terms.OwnerOrder.Plan; terms.Version != queuedPlanSessionsTermsVersion || link.Validity != "3d" || link.ValidUntil != "2026-09-30" || link.ResumeWaitMinutes != 20 ||
		!terms.NotAfter.Equal(time.Date(2026, 9, 30, 20, 0, 0, 0, time.UTC)) {
		t.Fatalf("carry-over terms: %+v %+v", terms, link)
	}
	p.ExitPlan.Validity, p.ExitPlan.Trail = "", &rpc.QueuedPlanTrail{InitialStopPrice: 49.50, CutPrice: 50.25}
	out, err = rig.engine.QueuePrepare(t.Context(), p)
	if err != nil || !out.Accepted {
		t.Fatalf("cut: %+v, %v", out, err)
	}
	terms = out.Plan.Queues[0].Terms
	if cut := terms.OwnerOrder.StockTrail.Cut; terms.Version != queuedPlanCutTermsVersion || cut == nil || cut.Level != 50.25 || cut.Closes != queuedCutCloses || cut.PeriodMinutes != queuedCutPeriodMinutes {
		t.Fatalf("cut terms: %+v", terms)
	}
}

// During the session a plan starts now or in the minutes it gives; past its
// wait, a plan with a first sale must say which.
func TestExitPlanPrepareInsideTheSession(t *testing.T) {
	rig, _ := newExitPlanPrepareRig(t)
	p := exitPlanPrepareParams(rig)
	p.ExitPlan.WaitMinutes, p.ExitPlan.StartInMinutes = 0, new(5)
	if got := exitPlanRefusal(t, rig, p); got.Code != "queue_wait_invalid" || !strings.Contains(got.Message, "while the session is open") {
		t.Fatalf("start_in_minutes before the open: %+v", got)
	}
	rig.now = time.Date(2026, 9, 28, 15, 0, 0, 0, time.UTC)
	out, err := rig.engine.QueuePrepare(t.Context(), p)
	if err != nil || !out.Accepted {
		t.Fatalf("in session: %+v, %v", out, err)
	}
	for _, q := range out.Plan.Queues {
		if start := q.Terms.OwnerOrder.Plan.StartInMinutes; !q.Terms.NotBefore.Equal(rig.now.Add(5*time.Minute)) || start == nil || *start != 5 {
			t.Fatalf("start: %+v", q.Terms)
		}
	}
	p = exitPlanPrepareParams(rig)
	if got := exitPlanRefusal(t, rig, p); got.Code != "queue_not_offered" {
		t.Fatalf("past the wait with a first sale: %+v", got)
	}
	p.ExitPlan.FirstSale = nil
	out, err = rig.engine.QueuePrepare(t.Context(), p)
	if err != nil || !out.Accepted || !out.Plan.Queues[0].Terms.NotBefore.Equal(rig.now) {
		t.Fatalf("a trail past the wait starts now: %+v, %v", out, err)
	}
	rig.now = time.Date(2026, 9, 28, 19, 58, 0, 0, time.UTC)
	p = exitPlanPrepareParams(rig)
	p.ExitPlan.WaitMinutes, p.ExitPlan.StartInMinutes = 0, new(10)
	if got := exitPlanRefusal(t, rig, p); got.Code != "queue_session_unknown" {
		t.Fatalf("a start after the close: %+v", got)
	}
}

// One live intent per contract and side: an armed plan refuses another, and
// nothing of the refused one is stored.
func TestExitPlanPrepareBesideALiveIntent(t *testing.T) {
	rig, _ := newExitPlanPrepareRig(t)
	out, err := rig.engine.QueuePrepare(t.Context(), exitPlanPrepareParams(rig))
	if err != nil || !out.Accepted {
		t.Fatalf("prepare: %+v, %v", out, err)
	}
	for _, q := range out.Plan.Queues {
		if err := rig.engine.queued.update(t.Context(), rig.now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
			return []queuedAuthEvent{records[q.Terms.QueueID].transition(queuedEventArmed, rpc.QueuedAuthArmed, rig.now)}
		}); err != nil {
			t.Fatal(err)
		}
	}
	stored := len(rig.engine.queued.list())
	if got := exitPlanRefusal(t, rig, exitPlanPrepareParams(rig)); got.Code != queuedIntentExistsCode {
		t.Fatalf("a second plan beside an armed one: %+v", got)
	}
	if n := len(rig.engine.queued.list()); n != stored {
		t.Fatalf("the refused plan stored records: %d, had %d", n, stored)
	}
}
