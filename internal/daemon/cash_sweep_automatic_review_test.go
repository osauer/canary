// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/rpc"
)

func reviewSweepRow(t *testing.T, now time.Time, cash float64) rpc.TradeProposal {
	t.Helper()
	policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
	plan := cashplan.PlanFor(policy, cashSweepTestInput(map[string]float64{"USD": cash}), now)
	cashplan.ResolveBills(context.Background(), usBillSource(now), policy.Cash.Sweep, &plan, now)
	return cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, cashSweepCurrencyOf(t, plan, "USD"))
}

func TestCashSweepAmountChangeGetsANewNoticeAndVetoWindow(t *testing.T) {
	rig := newAutomaticTestRig(t, `pre_authorised = ["cash_sweep"]`)
	row := reviewSweepRow(t, rig.now, 10000)
	revision := rig.install(row)
	rig.engine.reconcileAutomatic(context.Background())
	old := rig.record(row.Key, revision)
	rig.notice(old)
	rig.advance(20 * time.Minute)
	row = reviewSweepRow(t, rig.now, 60000)
	next := rig.install(row)
	rig.engine.reconcileAutomatic(context.Background())
	if next == revision || rig.record(row.Key, revision).State != rpc.TradeProposalAutomaticSuperseded {
		t.Fatal("a changed sweep order kept the old automatic window")
	}
	rec := rig.record(row.Key, next)
	if rec.Quantity != row.Quantity || !rec.NoticedAt.IsZero() || rec.SubmitAt.Before(rig.now.Add(30*time.Minute)) {
		t.Fatalf("new sweep did not receive a full notice/window: %+v", rec)
	}
	// The same whole order units keep the record and window despite cash
	// changing by one currency unit.
	row = reviewSweepRow(t, rig.now, 60001)
	if same := rig.install(row); same != next {
		t.Fatal("sub-unit cash movement changed the order revision")
	}
	rig.engine.reconcileAutomatic(context.Background())
	if !rig.record(row.Key, next).CreatedAt.Equal(rec.CreatedAt) {
		t.Fatal("unchanged order restarted its automatic window")
	}
}

func TestCashSweepSameOrderReappearingAfterATerminalRecordGetsANewWindow(t *testing.T) {
	rig := newAutomaticTestRig(t, `pre_authorised = ["cash_sweep"]`)
	row := reviewSweepRow(t, rig.now, 10000)
	revision := rig.install(row)
	rig.engine.reconcileAutomatic(context.Background())
	if err := rig.engine.automatic.update(context.Background(), func(records map[string]*automaticSubmissionRecord) []automaticSubmissionEvent {
		records[automaticRecordKey(row.Key, revision)].State = rpc.TradeProposalAutomaticSubmitted
		return []automaticSubmissionEvent{{Type: automaticEventSubmitted, Key: row.Key, Revision: revision}} // without one nothing is saved
	}); err != nil {
		t.Fatal(err)
	}
	if got := rig.record(row.Key, revision).State; got != rpc.TradeProposalAutomaticSubmitted {
		t.Fatalf("the first order's record is %s", got)
	}
	// The order disappears after filling; later cash arrives and the same
	// bill and capped whole-unit quantity become eligible again.
	rig.install()
	rig.engine.reconcileAutomatic(context.Background())
	rig.restart()
	row = reviewSweepRow(t, rig.now, 10000)
	next := rig.install(row)
	rig.engine.reconcileAutomatic(context.Background())
	if next == revision || rig.record(row.Key, next).State != rpc.TradeProposalAutomaticPending {
		t.Fatal("the old terminal record prevented a new sweep order")
	}
	// Restarting during this new episode cannot manufacture another window
	// or erase its existing notice/outcome identity.
	rec := rig.record(row.Key, next)
	rig.restart()
	if restored := rig.install(row); restored != next {
		t.Fatal("unchanged sweep changed its episode across restart")
	}
	rig.engine.reconcileAutomatic(context.Background())
	if !rig.record(row.Key, next).CreatedAt.Equal(rec.CreatedAt) {
		t.Fatal("restart recreated the same sweep episode")
	}
}

func TestCashSweepSourceOutageCannotManufactureANewEpisode(t *testing.T) {
	rig := newAutomaticTestRig(t, `pre_authorised = ["cash_sweep"]`)
	row := reviewSweepRow(t, rig.now, 10000)
	revision := rig.install(row)
	rig.engine.reconcileAutomatic(context.Background())
	rec := rig.record(row.Key, revision)
	_, status := rig.server.policies.protectionPolicies.Active()
	retained, ok := rig.engine.preserveSnapshotOnRefreshFailure(rig.scope, rpc.AutoTradeStatus{}, status,
		[]rpc.TradingBlocker{{Code: "account_unavailable", Message: "synthetic broker read outage"}}, false)
	if !ok || retained.Revision != revision || len(retained.Proposals) != 1 || len(retained.Blockers) == 0 {
		t.Fatalf("source outage erased the reviewed episode: %+v", retained)
	}
	rig.engine.reconcileAutomatic(context.Background())
	if rig.record(row.Key, revision).State != rpc.TradeProposalAutomaticSuperseded {
		t.Fatal("blocked source retained an actionable automatic record")
	}
	// The same order after source recovery keeps its revision; the
	// superseded record, which sent nothing, yields to a fresh one with a
	// full window and its own notice rather than leaving the sweep dead at
	// this revision. Nothing is retried: the old window is not reused.
	rig.advance(20 * time.Minute)
	if restored := rig.install(row); restored != revision {
		t.Fatal("same order after source recovery manufactured a new episode")
	}
	rig.engine.reconcileAutomatic(context.Background())
	got := rig.record(row.Key, revision)
	if got.State != rpc.TradeProposalAutomaticPending || !got.CreatedAt.Equal(rig.now) || got.SubmitAt.Before(rig.now.Add(30*time.Minute)) || !got.NoticedAt.IsZero() || got.Quantity != rec.Quantity {
		t.Fatalf("source recovery record = %+v, want a fresh pending window for the same quantity", got)
	}
	rig.advance(15 * time.Minute)
	rig.cycle()
	if rig.revalidations != 0 {
		t.Fatal("source recovery reused the superseded window and attempted an order")
	}
}

// The order of a list is its ranking, which follows market prices. Two rows
// that change places are the same orders: a sweep keeps its notice and window,
// and one the owner vetoed stays vetoed. A list an older build stored, whose
// revision bound the ranking, keeps its identity too.
func TestCashSweepKeepsItsRecordWhenOtherRowsChangePlaces(t *testing.T) {
	for _, vetoed := range []bool{false, true} {
		for _, older := range []bool{false, true} {
			t.Run(fmt.Sprintf("vetoed %t, stored by an older build %t", vetoed, older), func(t *testing.T) {
				rig := newAutomaticTestRig(t, `pre_authorised = ["cash_sweep"]`)
				first, second := rig.thetaProposal(), rig.stopProposal()
				if first.Key < second.Key {
					first, second = second, first
				}
				// An earlier, other sweep: this one's revision is chained to it.
				rig.install(first, second, reviewSweepRow(t, rig.now, 60000))
				sweep := reviewSweepRow(t, rig.now, 10000)
				revision := rig.install(first, second, sweep)
				rig.engine.reconcileAutomatic(t.Context())
				if vetoed {
					if res, err := rig.engine.Veto(t.Context(), rpc.TradeProposalVetoParams{Key: sweep.Key, Revision: revision, Origin: rpc.OrderOriginHumanTTY}); err != nil || !res.Accepted {
						t.Fatalf("veto: %+v %v", res, err)
					}
				}
				want := rig.record(sweep.Key, revision)
				if older {
					_, status := rig.server.policies.protectionPolicies.Active()
					rig.engine.mu.Lock()
					rig.engine.snapshot.EffectiveRevision = proposalrow.RankedListRevision(status.EffectiveFingerprint, rpc.TradeProposalSourceFingerprints{}, rig.scope, rig.engine.snapshot.Proposals)
					rig.engine.mu.Unlock()
				}
				rig.advance(5 * time.Minute)
				if next := rig.install(second, first, sweep); next != revision {
					t.Errorf("two rows changed places and the sweep became a new order")
				}
				rig.engine.reconcileAutomatic(t.Context())
				if got := rig.record(sweep.Key, revision); got.State != want.State || !got.CreatedAt.Equal(want.CreatedAt) {
					t.Errorf("the sweep's record is %s since %s, want %s since %s", got.State, got.CreatedAt, want.State, want.CreatedAt)
				}
			})
		}
	}
}
