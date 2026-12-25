// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// repeatedStopJournal is a working stop whose acknowledgement and status the
// broker repeats unchanged, as a long-lived order's journal is.
func repeatedStopJournal(repeats int) []OrderJournalEvent {
	base := time.Date(2026, 11, 1, 14, 0, 0, 0, time.UTC)
	event := func(i int, kind, status string) OrderJournalEvent {
		return OrderJournalEvent{Version: orderJournalFileVersion, At: base.Add(time.Duration(i) * time.Second), Type: kind, OrderRef: "ref1", ReservedOrderID: 1001, ClientID: 15, ClientIDPresent: true,
			Account: "U1234567", Endpoint: "127.0.0.1:4001", Mode: "live", Symbol: "SYNA", SecType: "STK", ConID: 900001, Exchange: "SMART", Currency: "USD",
			Action: "SELL", OrderType: "TRAIL", TIF: "GTC", Quantity: 10, Remaining: 10, Status: status, PermID: 70001,
			Trail: &rpc.OrderTrailSpec{InitialStopPrice: 90}, ActionKind: corestore.ActionPlace}
	}
	events := []OrderJournalEvent{event(0, OrderJournalEventSendAttempted, "")}
	for i := range repeats {
		events = append(events, event(2*i+1, OrderJournalEventBrokerAcknowledged, "Submitted"), event(2*i+2, OrderJournalEventStatusUpdated, "Submitted"))
	}
	return events
}

// Sharing bodies changes nothing a reader sees, and what a reader does with
// its copy never reaches another reader.
func TestRepeatedOrderRowsReadBackExactly(t *testing.T) {
	t.Parallel()
	events := repeatedStopJournal(50)
	filled := events[len(events)-1]
	filled.At, filled.Status, filled.Filled, filled.Remaining = filled.At.Add(time.Second), "Filled", 10, 0
	back := events[2]
	back.At = filled.At.Add(-time.Hour) // a broker clock that went back
	events = append(events, filled, back)
	var rows []TimedRow[OrderJournalEvent]
	for _, ev := range events {
		rows = appendJournalRow(rows, ev)
	}
	if got := JournalEventsOf(rows); !reflect.DeepEqual(got, events) {
		t.Fatal("journal rows do not read back as the events they were made of")
	}
	byKey := BuildOrderEventsByKey(events)
	if len(byKey) != 1 {
		t.Fatalf("%d orders, want 1", len(byKey))
	}
	shared := OrderJournalRows(rows)
	if got := slices.Collect(shared.All()); !reflect.DeepEqual(got, events) {
		t.Fatal("the shared rows do not read forward as the events")
	}
	reversed := slices.Collect(shared.Backward())
	slices.Reverse(reversed)
	if !reflect.DeepEqual(reversed, events) {
		t.Fatal("the shared rows do not read backward as the events")
	}
	for key := range byKey {
		got := byKey.Events(key)
		want := make([]rpc.OrderEvent, len(events))
		for i, ev := range events {
			want[i] = orderEventFromJournal(ev)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatal("an order's events do not read back exactly")
		}
		if one := slices.Collect(byKey.Of(key)); !reflect.DeepEqual(one, want) || !byKey.LatestAt(key).Equal(want[len(want)-1].At) {
			t.Fatal("an order's shared events do not read as its own")
		}
		got[1].Trail.InitialStopPrice, got[1].Status = 1, "edited"
		if again := byKey.Events(key); !reflect.DeepEqual(again, want) {
			t.Fatal("one reader's edit reached the retained events")
		}
	}
}
