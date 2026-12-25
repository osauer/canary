// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// repeatedOrderJournal is a working stop whose acknowledgement and status the
// broker repeats unchanged, as a long-lived order's journal is.
func repeatedOrderJournal(repeats int) []orderJournalEvent {
	base := time.Date(2026, 11, 1, 14, 0, 0, 0, time.UTC)
	event := func(i int, kind, status string) orderJournalEvent {
		return orderJournalEvent{Version: orderJournalFileVersion, At: base.Add(time.Duration(i) * time.Second), Type: kind, OrderRef: "ref1", ReservedOrderID: 1001, ClientID: 15, clientIDPresent: true,
			Account: "U1234567", Endpoint: "127.0.0.1:4001", Mode: "live", Symbol: "SYNA", SecType: "STK", ConID: 900001, Exchange: "SMART", Currency: "USD",
			Action: "SELL", OrderType: "TRAIL", TIF: "GTC", Quantity: 10, Remaining: 10, Status: status, PermID: 70001,
			Trail: &rpc.OrderTrailSpec{InitialStopPrice: 90}, ActionKind: corestore.ActionPlace}
	}
	events := []orderJournalEvent{event(0, orderJournalEventSendAttempted, "")}
	for i := range repeats {
		events = append(events, event(2*i+1, orderJournalEventBrokerAcknowledged, "Submitted"), event(2*i+2, orderJournalEventStatusUpdated, "Submitted"))
	}
	return events
}

func TestOrderReadCacheHoldsRepeatedEventsOnce(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	events := repeatedOrderJournal(3000)
	if err := srv.orders.orderJournal.AppendAll(events); err != nil {
		t.Fatal(err)
	}
	stored, err := srv.orders.orderJournal.LoadEvents(0)
	if err != nil || len(stored) != len(events) {
		t.Fatalf("stored %d events, want %d: %v", len(stored), len(events), err)
	}
	stored = nil
	before := retainedHeap()
	if _, err := srv.loadOrderReadProjection(); err != nil {
		t.Fatal(err)
	}
	held := int64(retainedHeap()) - int64(before)
	perEvent := held / int64(len(events))
	if perEvent > 200 {
		t.Fatalf("the cache holds %d bytes for each of %d events that repeat three bodies", perEvent, len(events))
	}
	runtime.KeepAlive(srv)
}

// Sharing bodies changes nothing a reader sees, and what a reader does with
// its copy never reaches another reader.
func TestRepeatedOrderRowsReadBackExactly(t *testing.T) {
	t.Parallel()
	events := repeatedOrderJournal(50)
	filled := events[len(events)-1]
	filled.At, filled.Status, filled.Filled, filled.Remaining = filled.At.Add(time.Second), "Filled", 10, 0
	back := events[2]
	back.At = filled.At.Add(-time.Hour) // a broker clock that went back
	events = append(events, filled, back)
	var rows []timedRow[orderJournalEvent]
	for _, ev := range events {
		rows = appendJournalRow(rows, ev)
	}
	if got := journalEventsOf(rows); !reflect.DeepEqual(got, events) {
		t.Fatal("journal rows do not read back as the events they were made of")
	}
	byKey := buildOrderEventsByKey(events)
	if len(byKey) != 1 {
		t.Fatalf("%d orders, want 1", len(byKey))
	}
	shared := orderJournalRows(rows)
	if got := slices.Collect(shared.all()); !reflect.DeepEqual(got, events) {
		t.Fatal("the shared rows do not read forward as the events")
	}
	reversed := slices.Collect(shared.backward())
	slices.Reverse(reversed)
	if !reflect.DeepEqual(reversed, events) {
		t.Fatal("the shared rows do not read backward as the events")
	}
	for key := range byKey {
		got := byKey.events(key)
		want := make([]rpc.OrderEvent, len(events))
		for i, ev := range events {
			want[i] = orderEventFromJournal(ev)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatal("an order's events do not read back exactly")
		}
		if one := slices.Collect(byKey.of(key)); !reflect.DeepEqual(one, want) || !byKey.latestAt(key).Equal(want[len(want)-1].At) {
			t.Fatal("an order's shared events do not read as its own")
		}
		got[1].Trail.InitialStopPrice, got[1].Status = 1, "edited"
		if again := byKey.events(key); !reflect.DeepEqual(again, want) {
			t.Fatal("one reader's edit reached the retained events")
		}
	}
}

// Orders, proposals and commitments each ask for the whole journal. Every one
// of those reads once decoded it from the database again.
func TestWholeJournalReadsDecodeOnlyWhatIsNew(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	journal := srv.orders.orderJournal
	events := repeatedOrderJournal(1000)
	if err := journal.AppendAll(events); err != nil {
		t.Fatal(err)
	}
	read := func(want int) []orderJournalEvent {
		t.Helper()
		got, err := journal.LoadEvents(0)
		if err != nil || len(got) != want {
			t.Fatalf("read %d events, want %d: %v", len(got), want, err)
		}
		return got
	}
	first := read(len(events))
	if warm := testing.AllocsPerRun(3, func() { read(len(events)) }); warm > float64(len(events)) {
		t.Fatalf("an unchanged journal of %d events costs %.0f allocations to read again", len(events), warm)
	}

	// An appended event is in the very next read, and a reader's own slice is
	// not the retained journal.
	first[1].Status = "edited"
	last := events[len(events)-1]
	last.At, last.Status, last.Filled = last.At.Add(time.Second), "Filled", 10
	if err := journal.Append(last); err != nil {
		t.Fatal(err)
	}
	again := read(len(events) + 1)
	if again[1].Status != "Submitted" || again[len(again)-1].Status != "Filled" {
		t.Fatalf("after an append: event 1 %q, newest %q", again[1].Status, again[len(again)-1].Status)
	}
	if tail, err := journal.LoadEvents(2); err != nil || len(tail) != 2 || tail[1].Status != "Filled" {
		t.Fatalf("the latest two events: %+v, %v", tail, err)
	}

	// Another database is another journal, and a closed one is not readable.
	other := openTestCoreStore(t, filepath.Join(privateTestDir(t), "daemon.db"))
	if err := journal.UseCoreStore(other); err != nil {
		t.Fatal(err)
	}
	read(0)
	if views, _, err := srv.loadOrderViews(); err != nil || len(views) != 0 {
		t.Fatalf("an empty journal shows %d orders: %v", len(views), err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := journal.LoadEvents(0); err == nil {
		t.Fatal("a journal whose database is closed still reads")
	}
}

// A read of an unchanged journal costs its orders, not its events: the
// frequent readers once copied the whole history each time.
func TestOrderReadsDoNotCopyTheHistory(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	events := repeatedOrderJournal(20_000)
	if err := srv.orders.orderJournal.AppendAll(events); err != nil {
		t.Fatal(err)
	}
	// One copied event is several hundred bytes.
	limit := int64(len(events)) * 10
	for name, read := range map[string]func() error{
		"orders and events": func() error { _, _, err := srv.loadOrderViews(); return err },
		"order checks":      func() error { _, err := srv.readOrderJournal(); return err },
		"open orders":       func() error { _, ok := srv.journalOrderViewsForInventory(); return okError(ok) },
		"integrity": func() error {
			_, _, _, err := srv.loadOrderViewsReconciledWithHealth(t.Context())
			return err
		},
	} {
		if err := read(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		cost := testing.Benchmark(func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_ = read()
			}
		}).AllocedBytesPerOp()
		if cost > limit {
			t.Errorf("%s: %d bytes for an unchanged journal of %d events, want at most %d", name, cost, len(events), limit)
		}
	}
}

func okError(ok bool) error {
	if !ok {
		return errOrderJournalAbsent
	}
	return nil
}

// Checks that decide on an order read what the journal says. Display infers
// that an old DAY order has expired; that inference never frees shares, cash
// or a strategy for another order.
func TestOrderChecksDoNotReadAnInferredExpiry(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	placed := srv.orderNow().AddDate(0, 0, -7)
	ev := orderJournalEvent{At: placed, Version: orderJournalFileVersion, Type: orderJournalEventBrokerAcknowledged, OrderRef: "old-day", ReservedOrderID: 77, ClientID: 31, Account: "DU1234567",
		Endpoint: "127.0.0.1:4002", Mode: "paper", Symbol: "SYNA", SecType: "STK", ConID: 900001, Exchange: "SMART", Currency: "USD", Action: "SELL", OrderType: "LMT", TIF: "DAY", Quantity: 10,
		Remaining: 10, LimitPrice: 50, Status: "Submitted", SendState: orderSendStateBrokerAcknowledged}
	if err := srv.orders.orderJournal.Append(ev); err != nil {
		t.Fatal(err)
	}
	shown, _, err := srv.loadOrderViews()
	if err != nil || len(shown) != 1 || shown[0].Open {
		t.Fatalf("display of a week-old DAY order: %+v, %v; want it inferred closed", shown, err)
	}
	journal, err := srv.readOrderJournal()
	if err != nil || len(journal.views) != 1 || !journal.views[0].Open || len(journal.rows) != 1 {
		t.Fatalf("order checks read %+v, %v; want the order still open", journal.views, err)
	}
	inventory, ok := srv.journalOrderViewsForInventory()
	if !ok || len(inventory.views) != 1 || !inventory.views[0].Open {
		t.Fatalf("the inventory reads %+v; want the order still open", inventory.views)
	}
}

func retainedHeap() uint64 {
	runtime.GC()
	runtime.GC()
	var stats runtime.MemStats
	runtime.ReadMemStats(&stats)
	return stats.HeapAlloc
}
