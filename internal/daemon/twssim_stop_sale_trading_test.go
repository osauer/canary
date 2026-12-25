// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// A close of the whole SYNA holding beside Canary's own trailing stop on it,
// over the real wire. The stop is born in its own one-cancels-all group and
// the sale joins it, so the stop stays as it is at the broker: nothing is
// shrunk or cancelled to admit the sale, and the sale carries the order ID
// the daemon reserved for it before it looked at the stop.
func TestSimulatedTWSCloseBesideCanarysOwnStopLeavesTheStopWorking(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	syna := rpc.ContractParams{ConID: 900001, Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	held, ok := d.sim.Book().Position(900001)
	if !ok || held.Quantity <= 0 {
		t.Fatalf("the simulator holds no SYNA: %+v", held)
	}
	qty := int(held.Quantity)

	pct := 5.0
	stopPreview, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "SELL", Contract: syna,
		Quantity: qty, OrderType: rpc.OrderTypeTRAIL, TIF: "GTC", Trail: &rpc.OrderTrailSpec{OffsetType: "percent", TrailingPercent: &pct, InitialStopPrice: 47}})
	if rerr != nil || !stopPreview.TokenMinted {
		t.Fatalf("stop preview: %+v minted=%t", rerr, stopPreview.TokenMinted)
	}
	stop, rerr := d.place(stopPreview.PreviewToken)
	if rerr != nil || !stop.Accepted || stop.OCAGroup == "" {
		t.Fatalf("stop place: %+v %+v, want it accepted in its own group", rerr, stop)
	}
	d.waitStatus(stop.OrderRef, func(v rpc.OrderView) bool { return v.Open && v.SendState == orderbook.OrderSendStateBrokerAcknowledged })
	if _, _, err := d.srv.brokerOpenOrderInventory(t.Context(), true); err != nil {
		t.Fatalf("open orders: %v", err)
	}

	limit := 60.0
	salePreview, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "SELL", Contract: syna,
		Quantity: qty, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	if rerr != nil || !salePreview.TokenMinted {
		t.Fatalf("sale preview: %+v minted=%t", rerr, salePreview.TokenMinted)
	}
	sale, rerr := d.place(salePreview.PreviewToken)
	if rerr != nil || !sale.Accepted {
		t.Fatalf("sale place: %+v %+v", rerr, sale)
	}
	if sale.OCAGroup != stop.OCAGroup {
		t.Fatalf("sale group %q, want the stop's %q", sale.OCAGroup, stop.OCAGroup)
	}
	d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return v.SendState == orderbook.OrderSendStateBrokerAcknowledged })

	sent := d.realPlaces()
	if len(sent) != 2 {
		t.Fatalf("transmitted placeOrder frames: %d, want the stop and the sale and no change of the stop", len(sent))
	}
	if s, c := sent[0], sent[1]; s.OrderID != stop.ReservedOrderID || s.OrderType != rpc.OrderTypeTRAIL || s.OcaGroup != stop.OCAGroup ||
		c.OrderID != sale.ReservedOrderID || c.OrderType != "LMT" || c.Action != "SELL" || c.Quantity != float64(qty) || c.OcaGroup != stop.OCAGroup {
		t.Fatalf("frames: stop %+v, sale %+v", s, c)
	}
	if n := d.cancels(); n != 0 {
		t.Fatalf("%d cancels went to the broker, want none", n)
	}
	if o := brokerOrder(t, d.sim, stop.ReservedOrderID); o.Quantity != float64(qty) {
		t.Fatalf("the stop at the broker: %+v, want it still for %d", o, qty)
	}
	if view := d.status(stop.OrderRef).Order; !view.Open || view.Quantity != float64(qty) {
		t.Fatalf("the stop's record: %s", orderLine(view))
	}
}
