// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// The broker works Canary's stops: a stop elects when the price reaches it
// and sells, a trailing limit becomes a limit at its stop less its offset,
// and a fill of one member of Canary's one-cancels-all group (type 2,
// reduce with block) reduces the others. SYNA trades at 50.00 with a
// two-cent spread; every figure is invented.

var synaContract = rpc.ContractParams{ConID: 900001, Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}

// previewPlace previews an order and places it, failing the test on a
// refusal.
func (d *simDesk) previewPlace(p rpc.OrderPreviewParams) rpc.OrderPlaceResult {
	d.t.Helper()
	preview, rerr := dispatchJSON[rpc.OrderPreviewResult](d.t, d.srv, rpc.MethodOrderPreview, p)
	if rerr != nil || !preview.TokenMinted {
		d.t.Fatalf("preview %s %s: %+v minted=%t", p.Action, p.OrderType, rerr, preview.TokenMinted)
	}
	placed, rerr := d.place(preview.PreviewToken)
	if rerr != nil || !placed.Accepted {
		d.t.Fatalf("place %s %s: %+v %+v", p.Action, p.OrderType, rerr, placed)
	}
	return placed
}

// E1b. A protected add whose entry fills and whose stop child then fires:
// the stock falls through 47, the broker elects the stop and sells the 10
// at the bid, the position is back to what it was, and the daemon records
// the stop filled.
func TestSimulatedTWSProtectedAddStopFires(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	placed := d.placeProtected(protectedAdd)
	d.waitStatus(placed.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
	d.waitStatus(placed.AttachedStopOrderRef, func(v rpc.OrderView) bool { return v.Status == "Submitted" })
	d.sim.MovePrice(900001, 47.5)
	if stop := d.status(placed.AttachedStopOrderRef).Order; stop.Status != "Submitted" {
		t.Fatalf("the stop fired above its level: %s", orderLine(stop))
	}
	d.sim.MovePrice(900001, 46.9)
	stop := d.waitStatus(placed.AttachedStopOrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
	if stop.Filled != 10 || stop.AvgFillPrice != 46.89 {
		t.Fatalf("the fired stop: %s avg %g", orderLine(stop), stop.AvgFillPrice)
	}
	if p, _ := d.sim.Book().Position(900001); p.Quantity != 100 {
		t.Fatalf("broker position after the stop sold: %+v", p)
	}
	if n := len(d.realPlaces()); n != 2 {
		t.Fatalf("%d transmitted frames, want the pair alone", n)
	}
}

// Canary's own trailing stop on the whole SYNA line, then a sale of 40
// beside it that joins the stop's group and fills at once: the broker
// reduces the stop to the 60 still held, and the daemon's record follows.
// When the stock then falls through the stop, it sells those 60, and the
// account ends flat, never short.
func TestSimulatedTWSCanarysStopShrinksAfterASaleFills(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	pct := 5.0
	stop := d.previewPlace(rpc.OrderPreviewParams{Action: "SELL", Contract: synaContract, Quantity: 100, OrderType: rpc.OrderTypeTRAIL, TIF: "GTC",
		Trail: &rpc.OrderTrailSpec{OffsetType: "percent", TrailingPercent: &pct, InitialStopPrice: 47}})
	if stop.OCAGroup == "" {
		t.Fatalf("the stop was placed outside a group: %+v", stop)
	}
	d.waitStatus(stop.OrderRef, func(v rpc.OrderView) bool { return v.Open && v.SendState == orderbook.OrderSendStateBrokerAcknowledged })
	if _, _, err := d.srv.brokerOpenOrderInventory(t.Context(), true); err != nil {
		t.Fatalf("open orders: %v", err)
	}
	limit := 49.99 // the bid: the sale fills at once
	sale := d.previewPlace(rpc.OrderPreviewParams{Action: "SELL", Contract: synaContract, Quantity: 40, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	if sale.OCAGroup != stop.OCAGroup {
		t.Fatalf("sale group %q, want the stop's %q", sale.OCAGroup, stop.OCAGroup)
	}
	d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
	if o := brokerOrder(t, d.sim, stop.ReservedOrderID); o.Quantity != 60 || !o.Working() {
		t.Fatalf("the stop at the broker after the sale filled: %+v", o)
	}
	// The broker reports the reduction in two frames, openOrder (the
	// quantity) and then orderStatus (the remainder); wait for both.
	view := d.waitStatus(stop.OrderRef, func(v rpc.OrderView) bool { return v.Quantity == 60 && v.Remaining == 60 })
	if !view.Open || view.Remaining != 60 {
		t.Fatalf("the stop's record after the broker reduced it: %s", orderLine(view))
	}
	d.sim.MovePrice(900001, 46)
	d.waitStatus(stop.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" && v.Filled == 60 })
	if p, held := d.sim.Book().Position(900001); held {
		t.Fatalf("after the stop sold: the broker holds %v", p.Quantity)
	}
	if n := d.cancels(); n != 0 {
		t.Fatalf("%d cancels went to the broker, want none", n)
	}
}

// A trailing limit Canary placed: the stock falls through its stop and gaps
// under its limit, so it is elected and rests as a limit, still open, and
// fills once the bid comes back to the limit.
func TestSimulatedTWSTrailingLimitRestsThenFills(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	pct, offset := 5.0, 0.5
	stop := d.previewPlace(rpc.OrderPreviewParams{Action: "SELL", Contract: synaContract, Quantity: 100, OrderType: rpc.OrderTypeTRAILLIMIT, TIF: "GTC",
		Trail: &rpc.OrderTrailSpec{OffsetType: "percent", TrailingPercent: &pct, InitialStopPrice: 47.5, LimitOffset: &offset}})
	d.waitStatus(stop.OrderRef, func(v rpc.OrderView) bool { return v.Open && v.SendState == orderbook.OrderSendStateBrokerAcknowledged })
	sent := d.realPlaces()
	if len(sent) != 1 || sent[0].OrderType != rpc.OrderTypeTRAILLIMIT || sent[0].LmtPriceOffset != offset {
		t.Fatalf("the trailing limit on the wire: %+v", sent)
	}
	d.sim.MovePrice(900001, 46) // through the stop at 47.50 and under its limit, 47.00
	if o := brokerOrder(t, d.sim, stop.ReservedOrderID); o.Status != "Submitted" || o.LimitPrice != 47 {
		t.Fatalf("the elected trailing limit under its limit: %+v", o)
	}
	if v := d.status(stop.OrderRef).Order; !v.Open {
		t.Fatalf("the record of a resting trailing limit: %s", orderLine(v))
	}
	d.sim.MovePrice(900001, 47.2)
	v := d.waitStatus(stop.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Filled" })
	if v.Filled != 100 || v.AvgFillPrice < 47 {
		t.Fatalf("the trailing limit's fill: %s avg %g", orderLine(v), v.AvgFillPrice)
	}
}

// A limit off the contract's price grid is refused by the broker's own
// check at the WhatIf (110, as paper TWS answered for an option), so
// nothing is previewed as sendable and nothing reaches the wire: SYNA's grid
// is one cent (an add), an SEHK line's the HKEX spread table, 0.05 between
// 20 and 100 (an explicit-limit order). The broker's 110 reaches the daemon;
// what the owner reads is logged.
func TestSimulatedTWSBrokerRefusesAPriceOffItsGrid(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	refused := func(what string, preview rpc.OrderPreviewResult, rerr *rpc.Error, before int) {
		t.Helper()
		if rerr == nil && preview.Executable {
			t.Fatalf("%s previewed as sendable", what)
		}
		d.waitFor("the broker's 110 in the daemon's log", 10*time.Second, func() bool {
			return strings.Count(d.log.String(), "code=110") > before
		})
		text := ""
		if rerr != nil {
			text = rerr.Message
		}
		t.Logf("%s, the owner reads: %q; WhatIf %+v", what, text, preview.WhatIf)
	}
	before := strings.Count(d.log.String(), "code=110")
	preview, rerr := d.preview(rpc.AddParams{Contract: rpc.ContractParams{Symbol: "SYNA", Currency: "USD"}, LimitPrice: 50.105, Quantity: 10})
	refused("an add of SYNA at 50.105", preview, rerr, before)

	before = strings.Count(d.log.String(), "code=110")
	limit := 82.53
	preview, rerr = dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "BUY",
		Contract: rpc.ContractParams{ConID: 900701, Symbol: "SYNH", SecType: "STK", Exchange: "SEHK", Currency: "HKD"}, Quantity: 100,
		OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	refused("a buy of SYNH at 82.53", preview, rerr, before)
	if n := len(d.realPlaces()); n != 0 {
		t.Fatalf("%d orders reached the wire", n)
	}
}

// The broker refuses a new price for a working sale and leaves the sale
// working on its old one (assumed broker behaviour). The record stays open and
// asks for a check; the broker's own list of open orders then restores it at its
// old price, and it can be cancelled.
func TestSimulatedTWSRefusedChangeKeepsTheOrderOpen(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	limit, higher := 60.0, 61.0
	terms := rpc.OrderPreviewParams{Action: "SELL", Contract: synaContract, Quantity: 40, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"}
	sale := d.previewPlace(terms)
	d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Submitted" && v.Remaining == 40 })

	terms.LimitPrice, terms.ReplaceID = &higher, sale.OrderRef
	preview, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, terms)
	if rerr != nil || preview.PreviewToken == "" {
		t.Fatalf("preview of the change: %+v %+v", rerr, preview)
	}
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultError, Code: 110, Message: "The price does not conform to the minimum price variation for this contract."})
	if _, rerr := dispatchJSON[rpc.OrderModifyResult](t, d.srv, rpc.MethodOrderModify, rpc.OrderModifyParams{ID: sale.OrderRef, PreviewToken: preview.PreviewToken, Origin: rpc.OrderOriginAgent}); rerr != nil {
		t.Fatalf("order.modify: %+v", rerr)
	}
	v := d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return v.LastErrorCode == 110 })
	if o := brokerOrder(t, d.sim, sale.ReservedOrderID); !o.Working() || o.LimitPrice != limit {
		t.Fatalf("the sale at the broker after the refusal: %+v", o)
	}
	if !v.Open || v.LifecycleStatus != rpc.OrderLifecycleUnknownReconcileRequired {
		t.Fatalf("the record of a sale the broker still works: %s", orderLine(v))
	}
	if _, _, err := d.srv.brokerOpenOrderInventory(t.Context(), true); err != nil {
		t.Fatalf("open orders: %v", err)
	}
	v = d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return v.LifecycleStatus == rpc.OrderLifecycleSubmitted })
	if !v.Open || v.LimitPrice != limit || !v.CancelEligible {
		t.Fatalf("the record once the broker listed its open orders: %s at %g", orderLine(v), v.LimitPrice)
	}
	if _, rerr := dispatchJSON[rpc.OrderCancelResult](t, d.srv, rpc.MethodOrderCancel, rpc.OrderCancelParams{ID: sale.OrderRef, Origin: rpc.OrderOriginAgent}); rerr != nil {
		t.Fatalf("order.cancel: %+v", rerr)
	}
	d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return !v.Open && v.LifecycleStatus == rpc.OrderLifecycleCancelled })
}

// The broker repeats the new price in an openOrder, then refuses it with 201
// and keeps the sale working on its old price (assumed broker behaviour). The
// record goes back to the old price and stays open and cancellable.
func TestSimulatedTWSChangeRefusedAfterItsEchoKeepsTheOrderOpen(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	limit, higher := 60.0, 61.0
	terms := rpc.OrderPreviewParams{Action: "SELL", Contract: synaContract, Quantity: 40, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"}
	sale := d.previewPlace(terms)
	d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return v.Status == "Submitted" && v.Remaining == 40 })

	terms.LimitPrice, terms.ReplaceID = &higher, sale.OrderRef
	preview, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, terms)
	if rerr != nil || preview.PreviewToken == "" {
		t.Fatalf("preview of the change: %+v %+v", rerr, preview)
	}
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultRejectAfterAck})
	if _, rerr := dispatchJSON[rpc.OrderModifyResult](t, d.srv, rpc.MethodOrderModify, rpc.OrderModifyParams{ID: sale.OrderRef, PreviewToken: preview.PreviewToken, Origin: rpc.OrderOriginAgent}); rerr != nil {
		t.Fatalf("order.modify: %+v", rerr)
	}
	v := d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return v.LastErrorCode == 201 })
	if o := brokerOrder(t, d.sim, sale.ReservedOrderID); !o.Working() || o.LimitPrice != limit {
		t.Fatalf("the sale at the broker after the refusal: %+v", o)
	}
	if !v.Open || v.LifecycleStatus != rpc.OrderLifecycleUnknownReconcileRequired || v.LimitPrice != limit {
		t.Fatalf("the record of a sale the broker still works: %s", orderLine(v))
	}
	if _, _, err := d.srv.brokerOpenOrderInventory(t.Context(), true); err != nil {
		t.Fatalf("open orders: %v", err)
	}
	v = d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return v.LifecycleStatus == rpc.OrderLifecycleSubmitted })
	if !v.Open || v.LimitPrice != limit || !v.CancelEligible {
		t.Fatalf("the record once the broker listed its open orders: %s at %g", orderLine(v), v.LimitPrice)
	}
	if _, rerr := dispatchJSON[rpc.OrderCancelResult](t, d.srv, rpc.MethodOrderCancel, rpc.OrderCancelParams{ID: sale.OrderRef, Origin: rpc.OrderOriginAgent}); rerr != nil {
		t.Fatalf("order.cancel: %+v", rerr)
	}
	d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return !v.Open && v.LifecycleStatus == rpc.OrderLifecycleCancelled })
}
