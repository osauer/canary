// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// N1. An order marked to work outside regular hours, driven through the real
// preview and place path against the simulated broker. At night it is
// refused before any frame is sent; a preview taken in after-hours cannot be
// placed once the night session has begun; in the pre-market it is sent as a
// DAY limit carrying the mark, and stays the owner's to cancel.
func TestSimulatedTWSOutsideHoursOrderNeverWorksAtNight(t *testing.T) {
	clearSimulationAtEnd(t)
	now := time.Now()
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{Open: now.Add(-time.Hour), Close: now.Add(6 * time.Hour)})
	d := startSimDesk(t, twssim.Options{}, true)
	limit := 50.10
	marked := func() (rpc.OrderPreviewResult, *rpc.Error) {
		return dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "BUY",
			Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 10,
			OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY", OutsideRTH: true})
	}
	refusedForTheNight := func(what string, rerr *rpc.Error) {
		t.Helper()
		if rerr == nil || !strings.Contains(rerr.Message, "would work in the night session") {
			t.Fatalf("%s: %+v, want the outside-hours refusal", what, rerr)
		}
		if strings.Contains(rerr.Message, "requires an open market session") || strings.Contains(rerr.Message, "regular session is closed") {
			t.Fatalf("%s reads as a closed-session refusal: %s", what, rerr.Message)
		}
	}

	// Night: refused at preview, nothing sent, not even a WhatIf.
	marketcal.SimulateSessionPhase(string(marketcal.PhaseOvernight))
	_, rerr := marked()
	refusedForTheNight("night preview", rerr)
	if frames := d.allPlaces(); len(frames) != 0 {
		t.Fatalf("a refused night preview sent %d order frames", len(frames))
	}

	// After-hours: the preview stands. The night begins before it is placed.
	marketcal.SimulateSessionPhase(string(marketcal.PhasePostMarket))
	preview, rerr := marked()
	if rerr != nil || preview.PreviewToken == "" {
		t.Fatalf("after-hours preview: %+v", rerr)
	}
	marketcal.SimulateSessionPhase(string(marketcal.PhaseOvernight))
	_, rerr = d.place(preview.PreviewToken)
	refusedForTheNight("placing an after-hours preview at night", rerr)
	if sent := d.realPlaces(); len(sent) != 0 {
		t.Fatalf("an order was transmitted at night: %+v", sent)
	}

	// Pre-market: sent once, as a DAY limit with the mark.
	marketcal.SimulateSessionPhase(string(marketcal.PhasePreMarket))
	preview, rerr = marked()
	if rerr != nil {
		t.Fatalf("pre-market preview: %+v", rerr)
	}
	placed, rerr := d.place(preview.PreviewToken)
	if rerr != nil || !placed.Accepted {
		t.Fatalf("pre-market place: %+v", rerr)
	}
	sent := d.realPlaces()
	if len(sent) != 1 || !sent[0].OutsideRTH || sent[0].TIF != "DAY" || sent[0].OrderType != "LMT" {
		t.Fatalf("pre-market frames: %+v", sent)
	}
	d.waitStatus(placed.OrderRef, func(v rpc.OrderView) bool {
		return v.OutsideRTH && v.LifecycleStatus != rpc.OrderLifecycleExpiredInferred
	})
}

// N2. A day limit order placed by hand in TWS with the outside-hours mark. A
// change to it through the TWS order control at night is refused as a result
// carrying the outside-hours blocker, and no frame is sent; the same change
// is no longer refused for the hours once the pre-market has begun.
func TestSimulatedTWSHandOrderChangeNeverWorksAtNight(t *testing.T) {
	clearSimulationAtEnd(t)
	now := time.Now()
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{Open: now.Add(-time.Hour), Close: now.Add(6 * time.Hour)})
	d := startSimDesk(t, twssim.Options{}, true)
	if err := enableTWSOrderControl(t, d.srv, rpc.OrderOriginHumanTTY); err != nil {
		t.Fatalf("enable the TWS order control: %v", err)
	}
	// The desk's account is live, so the control waits for its paper proof.
	if _, err := d.srv.recordTWSOrderControlPaperProof(t.Context(), rpc.OrderOriginHumanTTY); err != nil {
		t.Fatalf("record the paper proof: %v", err)
	}
	// The simulator does not model the client-0 bind a control run makes, so
	// the run itself is counted here instead of driven; everything before it
	// (gates, journal, the broker's open-order inventory) is the real path.
	runs := 0
	d.srv.testSeams.twsOrderControlRun = func(_ context.Context, _ ibkrlib.TWSOrderControlConfig, action string, target ibkrlib.TWSOrderControlTarget, _ ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error) {
		runs++
		return ibkrlib.TWSOrderControlReceipt{Action: action, PermID: target.PermID, Outcome: ibkrlib.TWSOrderControlRefused}, ibkrlib.ErrTWSOrderControlRefused
	}
	if _, err := d.sim.AddOutsideHoursOrder(planSYNA, "BUY", 10, 50.10); err != nil {
		t.Fatal(err)
	}
	var hand rpc.OrderView
	// An order placed by another client reaches the daemon only with its next
	// open-order request, and one answer is reused for
	// protectionOrderSnapshotRefreshEvery, which the simulator's clock ages:
	// the scenario lets that time pass rather than waiting it out.
	d.driveUntil("the hand order in the open-order list", 2*protectionOrderSnapshotRefreshEvery, func() bool {
		open, rerr := dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
		if rerr != nil {
			return false
		}
		for _, v := range open.Untracked {
			if v.ConID == planSYNA && v.OutsideRTH && v.PermID != 0 {
				hand = v
				return true
			}
		}
		return false
	})
	change := func(id string) rpc.OrderTWSControlResult {
		t.Helper()
		res, rerr := dispatchJSON[rpc.OrderTWSControlResult](t, d.srv, rpc.MethodOrderTWSModify, rpc.OrderTWSControlParams{
			RequestID: id, PermID: hand.PermID, Origin: rpc.OrderOriginPairedDevice,
			Terms: rpc.OrderTWSControlTerms{ConID: hand.ConID, Symbol: hand.Symbol, SecType: hand.SecType, Action: hand.Action,
				Quantity: hand.Quantity, OrderType: hand.OrderType, LimitPrice: hand.LimitPrice, TIF: hand.TIF},
			Replacement: &rpc.OrderTWSControlReplacement{Quantity: 5, LimitPrice: 50.00}})
		if rerr != nil {
			t.Fatalf("change %s: %+v", id, rerr)
		}
		return res
	}
	hasNightBlocker := func(res rpc.OrderTWSControlResult) bool {
		for _, b := range res.Blockers {
			if b.Code == previewOutsideHoursCode {
				return true
			}
		}
		return false
	}

	marketcal.SimulateSessionPhase(string(marketcal.PhaseOvernight))
	res := change("night-change")
	if res.Accepted || res.Outcome != rpc.TWSOrderControlOutcomeRefused || !hasNightBlocker(res) {
		t.Fatalf("night change of a marked hand order: %+v, want the outside-hours refusal", res)
	}
	if frames := d.allPlaces(); runs != 0 || len(frames) != 0 {
		t.Fatalf("a refused night change reached the broker: %d control runs, %d order frames", runs, len(frames))
	}

	marketcal.SimulateSessionPhase(string(marketcal.PhasePreMarket))
	if res := change("pre-market-change"); hasNightBlocker(res) || runs != 1 {
		t.Fatalf("pre-market change of a marked hand order: %+v, %d control runs, want it to reach the run", res, runs)
	}
}

// A day limit buy placed by hand in TWS is raised through the TWS order
// control. A price that takes it past the order cap is refused before the
// control connection opens; one inside the cap, and one that lowers the
// order's value, reach it.
func TestSimulatedTWSHandOrderRaiseIsHeldToTheOrderCap(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	if err := enableTWSOrderControl(t, d.srv, rpc.OrderOriginHumanTTY); err != nil {
		t.Fatalf("enable the TWS order control: %v", err)
	}
	if _, err := d.srv.recordTWSOrderControlPaperProof(t.Context(), rpc.OrderOriginHumanTTY); err != nil {
		t.Fatalf("record the paper proof: %v", err)
	}
	// The simulator has no client-0 bind: the run is counted, and its
	// first-byte guard is asked, which is what a send would do.
	var guards []error
	d.srv.testSeams.twsOrderControlRun = func(_ context.Context, cfg ibkrlib.TWSOrderControlConfig, action string, target ibkrlib.TWSOrderControlTarget, _ ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error) {
		guard, release := cfg.NewWireGuard()
		defer release()
		guards = append(guards, guard())
		return ibkrlib.TWSOrderControlReceipt{Action: action, PermID: target.PermID, Outcome: ibkrlib.TWSOrderControlRefused}, ibkrlib.ErrTWSOrderControlRefused
	}
	if _, err := d.sim.AddOutsideOrder(planSYNA, "BUY", 10, 45); err != nil {
		t.Fatal(err)
	}
	var hand rpc.OrderView
	d.driveUntil("the hand order in the open-order list", 2*protectionOrderSnapshotRefreshEvery, func() bool {
		open, rerr := dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
		if rerr != nil {
			return false
		}
		for _, v := range open.Untracked {
			if v.ConID == planSYNA && v.PermID != 0 {
				hand = v
				return true
			}
		}
		return false
	})
	change := func(id string, price float64) rpc.OrderTWSControlResult {
		t.Helper()
		res, rerr := dispatchJSON[rpc.OrderTWSControlResult](t, d.srv, rpc.MethodOrderTWSModify, rpc.OrderTWSControlParams{
			RequestID: id, PermID: hand.PermID, Origin: rpc.OrderOriginPairedDevice,
			Terms: rpc.OrderTWSControlTerms{ConID: hand.ConID, Symbol: hand.Symbol, SecType: hand.SecType, Action: hand.Action,
				Quantity: hand.Quantity, OrderType: hand.OrderType, LimitPrice: hand.LimitPrice, TIF: hand.TIF},
			Replacement: &rpc.OrderTWSControlReplacement{Quantity: 10, LimitPrice: price}})
		if rerr != nil {
			t.Fatalf("change %s: %+v", id, rerr)
		}
		return res
	}
	limits := d.srv.orderLimitsInForce("")
	if res := change("past-the-cap", limits.CapBase); len(guards) != 0 || len(res.Blockers) == 0 || res.Blockers[0].Code != previewRiskLimitCode {
		t.Fatalf("a raise to ten times the cap: %+v, %d control runs, want %s and none", res, len(guards), previewRiskLimitCode)
	}
	if res := change("inside-the-cap", 46); len(guards) != 1 || guards[0] != nil {
		t.Fatalf("a raise inside the cap: %+v, guards %v, want one run the guard passes", res, guards)
	}
	if res := change("lower", 44); len(guards) != 2 || guards[1] != nil {
		t.Fatalf("a lower price: %+v, guards %v, want a second run the guard passes", res, guards)
	}
	if frames := d.allPlaces(); len(frames) != 0 {
		t.Fatalf("%d order frames reached the broker outside the control run", len(frames))
	}
}
