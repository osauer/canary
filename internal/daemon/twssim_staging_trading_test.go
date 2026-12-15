// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/marketcal"
	"github.com/osauer/canary/v3/internal/rpc"
	"github.com/osauer/canary/v3/pkg/ibkr/twssim"
)

// An order staged through the real daemon reaches the broker held: the
// placeOrder frame carries no transmit, the broker lists nothing and trades
// nothing, and the order journal holds no row. Once a person transmits it in
// TWS, the staging record follows it to its fill. A second staging review's
// token cannot place, and the freeze refuses staging.
func TestSimulatedTWSStagedOrderWaitsForAPersonsTransmit(t *testing.T) {
	t.Cleanup(marketcal.ClearSimulatedSessions)
	now := time.Now()
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{Open: now.Add(-time.Hour), Close: now.Add(6 * time.Hour)})
	d := startSimDesk(t, twssim.Options{}, true)

	review := func(limit float64) rpc.OrderPreviewResult {
		t.Helper()
		res, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: "BUY",
			Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 10,
			OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
		if rerr != nil || !res.SubmitEligible || res.PreviewTokenScope != rpc.OrderTokenScopeStage {
			t.Fatalf("staging review: %+v, scope %q, eligible %v", rerr, res.PreviewTokenScope, res.SubmitEligible)
		}
		return res
	}
	stage := func(token string) (rpc.OrderStageResult, *rpc.Error) {
		return dispatchJSON[rpc.OrderStageResult](t, d.srv, rpc.MethodOrderStage, rpc.OrderStageParams{PreviewToken: token, Origin: rpc.OrderOriginAgent})
	}
	status := func() rpc.StagingStatus {
		t.Helper()
		st, rerr := dispatchJSON[rpc.StagingStatus](t, d.srv, rpc.MethodStagingStatus, rpc.StagingStatusParams{})
		if rerr != nil {
			t.Fatalf("staging.status: %+v", rerr)
		}
		return st
	}

	// Staged below the bid: a transmitted order works until the market
	// comes to it. The second review is taken first: none passes while an
	// order for the instrument waits.
	first, second := review(49.50), review(49.50)
	staged, rerr := stage(first.PreviewToken)
	if rerr != nil || !staged.Staged || staged.Order.OrderID <= 0 {
		t.Fatalf("order.stage: %+v %+v", rerr, staged)
	}
	sent := d.realPlaces()
	if len(sent) != 1 || sent[0].Transmit || sent[0].OrderID != staged.Order.OrderID || sent[0].OrderRef != staged.Order.OrderRef {
		t.Fatalf("frames at the broker = %+v, want one held order", sent)
	}
	held := d.sim.HeldOrders()
	if len(held) != 1 || held[0].OrderID != staged.Order.OrderID {
		t.Fatalf("held at the broker = %+v", held)
	}
	time.Sleep(time.Second)
	for _, o := range d.sim.Book().Orders() {
		if o.Working() || o.Filled > 0 {
			t.Fatalf("a staged order works or filled at the broker: %+v", o)
		}
	}
	open, rerr := dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
	if rerr != nil || len(open.Orders) != 0 {
		t.Fatalf("orders.open after staging = %+v, %+v; want none", open.Orders, rerr)
	}
	if st := status(); !st.Enabled || st.Waiting != 1 || len(st.Orders) != 1 || st.Orders[0].State != rpc.StagedOrderWaiting {
		t.Fatalf("staging status while waiting = %+v", st)
	}

	// A staging token places nothing.
	if _, rerr := d.place(second.PreviewToken); rerr == nil || !strings.Contains(rerr.Message, "cannot be used for place") {
		t.Fatalf("placing with a staging token: %+v", rerr)
	}
	// One order per instrument waits: no second review, no second line.
	limit := 50.10
	if _, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: "SELL",
		Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 10,
		OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"}); rerr == nil || !strings.Contains(rerr.Message, "already waits in TWS") {
		t.Fatalf("a review while an order for the instrument waits: %+v", rerr)
	}
	if _, rerr := stage(second.PreviewToken); rerr == nil || !strings.Contains(rerr.Message, "already waits in TWS") {
		t.Fatalf("a second staged order in the instrument: %+v", rerr)
	}
	if n := len(d.realPlaces()); n != 1 {
		t.Fatalf("%d order frames after a refused place, want 1", n)
	}

	// The person presses Transmit in TWS.
	if err := d.sim.TransmitHeld(staged.Order.OrderID); err != nil {
		t.Fatal(err)
	}
	// It works at the broker now: the record says transmitted and the
	// journal lists it as open from the transmit on, not only once it fills.
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := status()
		open, rerr = dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
		if rerr == nil && len(st.Orders) == 1 && st.Orders[0].State == rpc.StagedOrderTransmitted && st.Waiting == 0 &&
			len(open.Orders) == 1 && open.Orders[0].OrderRef == staged.Order.OrderRef && open.Orders[0].ReservedOrderID == staged.Order.OrderID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a transmitted, working order: staging %+v, orders.open %+v, %+v", st, open.Orders, rerr)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := d.sim.Fill(staged.Order.OrderID, 0, 0); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		st := status()
		if len(st.Orders) == 1 && st.Orders[0].State == rpc.StagedOrderFilled && st.Waiting == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the staging record did not follow the transmitted order to its fill: %+v", st)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The review left a journal row, as every review does, so the journal
	// follows the order once a person transmitted it: filled and closed,
	// never open or uncertain. The review that staged nothing stays a review.
	open, rerr = dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
	if rerr != nil || len(open.Orders) != 0 {
		t.Fatalf("orders.open after the fill = %+v, %+v; want none", open.Orders, rerr)
	}
	history, rerr := dispatchJSON[rpc.OrdersHistoryResult](t, d.srv, rpc.MethodOrdersHistory, rpc.OrdersHistoryParams{})
	if rerr != nil {
		t.Fatalf("orders.history: %+v", rerr)
	}
	followed := false
	for _, row := range history.Orders {
		if row.Order.Open || row.Order.SendState == orderSendStateSendAttempted {
			t.Fatalf("the journal holds an order as open or uncertain: %+v", row.Order)
		}
		if row.Order.OrderRef == staged.Order.OrderRef {
			followed = row.Order.Status == "Filled"
		} else if row.Order.Status != "" {
			t.Fatalf("a review that staged nothing has a broker status: %+v", row.Order)
		}
	}
	if !followed {
		t.Fatalf("the journal did not follow the transmitted order to its fill: %+v", history.Orders)
	}

	// The freeze refuses staging.
	token := review(50.10).PreviewToken
	d.planFreeze(true)
	if _, rerr := stage(token); rerr == nil || !strings.Contains(strings.ToLower(rerr.Message), "freeze") && !strings.Contains(strings.ToLower(rerr.Message), "frozen") {
		t.Fatalf("staging while frozen: %+v", rerr)
	}
	if n := len(d.realPlaces()); n != 1 {
		t.Fatalf("%d order frames after a frozen stage, want 1", n)
	}
}
