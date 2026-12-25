// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"reflect"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Without a permanent ID a callback pairs only on its own socket: by its
// reference, else by its order ID with a client ID it named itself, and never
// with a row that carries another reference. An open row goes before an ended
// one under the same order ID; two that are equally good are no answer.
func TestCallbackWithoutAPermanentIDPairsOnlyOnItsOwnSocket(t *testing.T) {
	t.Parallel()
	const here, there = "127.0.0.1:4002", "127.0.0.1:7497"
	row := func(endpoint, ref string, orderID int, open bool) rpc.OrderView {
		return rpc.OrderView{Endpoint: endpoint, ClientID: 31, Account: "DU1234567", Mode: "paper", OrderRef: ref, ReservedOrderID: orderID, Open: open}
	}
	base := orderbook.OrderJournalEvent{Type: orderbook.OrderJournalEventBrokerError, Endpoint: here, ClientID: 31, ClientIDPresent: true, Account: "DU1234567", Mode: "paper"}
	for _, tc := range []struct {
		name    string
		ref     string
		orderID int
		client  bool
		views   []rpc.OrderView
		want    string
	}{
		{"the reference on this socket", "ord-a", 0, true, []rpc.OrderView{row(here, "ord-a", 7, true)}, "ord-a"},
		{"the reference, no client ID named", "ord-a", 0, false, []rpc.OrderView{row(here, "ord-a", 7, true)}, "ord-a"},
		{"the reference on another socket", "ord-a", 7, true, []rpc.OrderView{row(there, "ord-a", 7, true)}, ""},
		{"the order ID on this socket", "", 7, true, []rpc.OrderView{row(here, "ord-a", 7, true)}, "ord-a"},
		{"the order ID, no client ID named", "", 7, false, []rpc.OrderView{row(here, "ord-a", 7, true)}, ""},
		{"the order ID on another socket", "", 7, true, []rpc.OrderView{row(there, "ord-a", 7, true)}, ""},
		{"the order ID of a row with another reference", "ord-b", 7, true, []rpc.OrderView{row(here, "ord-a", 7, true)}, ""},
		{"an open row before an ended one", "", 7, true, []rpc.OrderView{row(here, "ord-old", 7, false), row(here, "ord-a", 7, true)}, "ord-a"},
		{"one ended row", "", 7, true, []rpc.OrderView{row(here, "ord-old", 7, false)}, "ord-old"},
		{"two open rows", "", 7, true, []rpc.OrderView{row(here, "ord-a", 7, true), row(here, "ord-b", 7, true)}, ""},
		{"two ended rows", "", 7, true, []rpc.OrderView{row(here, "ord-a", 7, false), row(here, "ord-b", 7, false)}, ""},
		{"neither reference nor order ID", "", 0, true, []rpc.OrderView{row(here, "ord-a", 0, true)}, ""},
	} {
		ev := base
		ev.OrderRef, ev.ReservedOrderID, ev.ClientIDPresent = tc.ref, tc.orderID, tc.client
		view, ok := orderJournalViewForLifecycleEvent(ev, tc.views)
		if ok != (tc.want != "") || view.OrderRef != tc.want {
			t.Errorf("%s: paired=%t with %q, want %q", tc.name, ok, view.OrderRef, tc.want)
		}
	}
}

// The holder of a permanent ID on another socket is the order only when the
// callback named its client ID itself and nothing it says contradicts the row.
func TestTheHolderOfAPermanentIDMustNotContradictTheCallback(t *testing.T) {
	t.Parallel()
	row := rpc.OrderView{Endpoint: "127.0.0.1:7497", ClientID: 31, Account: "DU1234567", Mode: "paper", OrderRef: "ord-a", ReservedOrderID: 7, PermID: 790001, Open: true}
	base := orderbook.OrderJournalEvent{Type: orderbook.OrderJournalEventStatusUpdated, Endpoint: "127.0.0.1:4002", ClientID: 31, ClientIDPresent: true,
		Account: "DU1234567", Mode: "paper", ReservedOrderID: 7, PermID: 790001}
	for name, tc := range map[string]struct {
		change func(*orderbook.OrderJournalEvent)
		want   bool
	}{
		"nothing contradicts":       {func(*orderbook.OrderJournalEvent) {}, true},
		"no client ID named":        {func(ev *orderbook.OrderJournalEvent) { ev.ClientIDPresent = false }, false},
		"no client ID, same socket": {func(ev *orderbook.OrderJournalEvent) { ev.ClientIDPresent, ev.Endpoint = false, row.Endpoint }, true},
		"another order ID":          {func(ev *orderbook.OrderJournalEvent) { ev.ReservedOrderID = 8 }, false},
		"another reference":         {func(ev *orderbook.OrderJournalEvent) { ev.OrderRef = "ord-b" }, false},
		"another account":           {func(ev *orderbook.OrderJournalEvent) { ev.Account = "DU7654321" }, false},
		"another mode":              {func(ev *orderbook.OrderJournalEvent) { ev.Mode = "live" }, false},
		"another client":            {func(ev *orderbook.OrderJournalEvent) { ev.ClientID = 32 }, false},
	} {
		ev := base
		tc.change(&ev)
		if _, ok := orderJournalViewForLifecycleEvent(ev, []rpc.OrderView{row}); ok != tc.want {
			t.Errorf("%s: paired=%t, want %t", name, ok, tc.want)
		}
	}
}

// What a callback leaves out it takes from its row, and what it says stands.
// An openOrder is the exception: it takes the order's identity and never its
// terms, so an incomplete one cannot acknowledge a change the broker has not
// made.
func TestAnOpenOrderTakesIdentityFromItsRowAndNeverTerms(t *testing.T) {
	t.Parallel()
	view := rpc.OrderView{OrderRef: "ord-a", PreviewTokenID: "tok-a", Source: "src", PurgeID: "purge", LegID: "leg", BypassPreview: true, Account: "DU1234567",
		Endpoint: "127.0.0.1:4002", Mode: "paper", ClientID: 31, ConID: 42, OCAGroup: "group", OCAType: 2, Symbol: "SYNA", SecType: "OPT", Exchange: "SMART",
		PrimaryExch: "ARCA", Currency: "USD", LocalSymbol: "SYNA L", TradingClass: "SYNA", Expiry: "20270115", Strike: 30, Right: "C", Multiplier: 100,
		Action: rpc.OrderActionSell, OrderType: rpc.OrderTypeTRAIL, TIF: rpc.OrderTIFGTC, TriggerMethod: 2, OutsideRTH: true, Quantity: 5, LimitPrice: 1.25,
		Trail: &rpc.OrderTrailSpec{InitialStopPrice: 20, TrailingPercent: new(8.0)}, OpenClose: "C", FixedStopPrice: 19,
		EntryLink: &rpc.StockEntryLink{ParentID: 3}, AttachedStop: &rpc.AttachedStockStop{Price: 19}}
	identity := orderbook.OrderJournalEvent{OrderRef: "ord-a", PreviewTokenID: "tok-a", Source: "src", PurgeID: "purge", LegID: "leg", BypassPreview: true,
		Account: "DU1234567", Endpoint: "127.0.0.1:4002", Mode: "paper", ClientID: 31, ClientIDPresent: true, ConID: 42, OCAGroup: "group", OCAType: 2,
		Symbol: "SYNA", SecType: "OPT", Exchange: "SMART", PrimaryExch: "ARCA", Currency: "USD", LocalSymbol: "SYNA L", TradingClass: "SYNA",
		Expiry: "20270115", Strike: 30, Right: "C", Multiplier: 100, EntryLink: view.EntryLink, AttachedStop: view.AttachedStop}

	acknowledged := orderbook.OrderJournalEvent{Type: orderbook.OrderJournalEventBrokerAcknowledged}
	copyOrderJournalIdentityFromView(&acknowledged, view)
	want := identity
	want.Type = orderbook.OrderJournalEventBrokerAcknowledged
	if !reflect.DeepEqual(acknowledged, want) {
		t.Errorf("openOrder = %+v\nwant %+v", acknowledged, want)
	}

	status := orderbook.OrderJournalEvent{Type: orderbook.OrderJournalEventStatusUpdated}
	copyOrderJournalIdentityFromView(&status, view)
	want = identity
	want.Type = orderbook.OrderJournalEventStatusUpdated
	want.Action, want.OrderType, want.TIF, want.TriggerMethod, want.OutsideRTH = view.Action, view.OrderType, view.TIF, view.TriggerMethod, true
	want.Quantity, want.LimitPrice, want.Trail, want.OpenClose, want.FixedStopPrice = view.Quantity, view.LimitPrice, view.Trail, view.OpenClose, view.FixedStopPrice
	if !reflect.DeepEqual(status, want) {
		t.Errorf("orderStatus = %+v\nwant %+v", status, want)
	}
	if status.Trail == view.Trail {
		t.Error("the event shares the row's trail")
	}

	said := orderbook.OrderJournalEvent{Type: orderbook.OrderJournalEventStatusUpdated, OrderRef: "own", ClientID: 9, ClientIDPresent: true, ConID: 7, OCAGroup: "own", OCAType: 1,
		Action: rpc.OrderActionBuy, Quantity: 2, LimitPrice: 3, TIF: rpc.OrderTIFDay}
	copyOrderJournalIdentityFromView(&said, view)
	if said.OrderRef != "own" || said.ClientID != 9 || said.ConID != 7 || said.OCAGroup != "own" || said.OCAType != 1 || said.Action != rpc.OrderActionBuy ||
		said.Quantity != 2 || said.LimitPrice != 3 || said.TIF != rpc.OrderTIFDay {
		t.Errorf("the row replaced what the broker said: %+v", said)
	}
}

// An execution ends the order only when it fills all of it; one that leaves
// some means the broker has the order. No other event is touched.
func TestAnExecutionEndsAnOrderOnlyWhenItFillsAllOfIt(t *testing.T) {
	t.Parallel()
	normalizeOrderLifecycleJournalEvent(nil)
	for _, tc := range []struct {
		name                        string
		typ, status                 string
		quantity, filled, remaining float64
		wantStatus, wantSend        string
		wantRemaining               float64
	}{
		{"filled whole", orderbook.OrderJournalEventStatusUpdated, "Execution", 5, 5, 1, "Filled", orderbook.OrderSendStateTerminal, 0},
		{"filled in part", orderbook.OrderJournalEventStatusUpdated, "Execution", 5, 2, 3, "Execution", orderbook.OrderSendStateBrokerAcknowledged, 3},
		{"nothing known", orderbook.OrderJournalEventStatusUpdated, "Execution", 0, 2, 0, "Execution", "", 0},
		{"another status", orderbook.OrderJournalEventStatusUpdated, "Submitted", 5, 5, 0, "Submitted", "", 0},
		{"another event", orderbook.OrderJournalEventBrokerAcknowledged, "Execution", 5, 5, 0, "Execution", "", 0},
	} {
		ev := orderbook.OrderJournalEvent{Type: tc.typ, Status: tc.status, Quantity: tc.quantity, Filled: tc.filled, Remaining: tc.remaining}
		normalizeOrderLifecycleJournalEvent(&ev)
		if ev.Status != tc.wantStatus || ev.SendState != tc.wantSend || ev.Remaining != tc.wantRemaining {
			t.Errorf("%s: status %q, send state %q, remaining %g; want %q, %q, %g", tc.name, ev.Status, ev.SendState, ev.Remaining, tc.wantStatus, tc.wantSend, tc.wantRemaining)
		}
	}
}
