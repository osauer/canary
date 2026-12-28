// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"io"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

// closedAndOpenOrders journals an order the broker reported unchanged for some
// hours before it was cancelled, and one that still waits. It returns the
// waiting order's last report and a time by which the cancelled one is settled.
func closedAndOpenOrders(t *testing.T, srv *Server, repeats int) (waiting orderbook.OrderJournalEvent, settled time.Time) {
	t.Helper()
	srv.logger = NewLogger(io.Discard, "error")
	events := repeatedOrderJournal(repeats)
	cancelled := events[len(events)-1]
	cancelled.At, cancelled.Status, cancelled.SendState = cancelled.At.Add(time.Second), "Cancelled", orderbook.OrderSendStateTerminal
	events = append(events, cancelled)
	for _, ev := range repeatedOrderJournal(2) {
		ev.OrderRef, ev.ReservedOrderID, ev.At = "ref2", 1002, cancelled.At.Add(time.Second)
		if ev.PermID != 0 {
			ev.PermID = 70002
		}
		events = append(events, ev)
	}
	if err := srv.orders.orderJournal.AppendAll(events); err != nil {
		t.Fatal(err)
	}
	return events[len(events)-1], cancelled.At.Add(closedOrderSettled + time.Hour)
}

// After a cleanup the daemon holds in memory what the store holds, and the
// orders read as before. The history is read again once for it: not for a
// cleanup that found nothing, and not for what is written afterwards.
func TestACleanupLeavesTheOrderHistoryInMemoryToo(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	journal := srv.orders.orderJournal
	waiting, settled := closedAndOpenOrders(t, srv, 1500)
	type held struct {
		rows, events int
		views        []rpc.OrderView
		// decoded names the read of the store the rows come from.
		decoded *orderbook.OrderJournalEvent
	}
	read := func() held {
		t.Helper()
		projection, err := srv.loadOrderReadProjection()
		if err != nil {
			t.Fatal(err)
		}
		events, err := journal.LoadEvents(0)
		if err != nil {
			t.Fatal(err)
		}
		return held{rows: len(projection.Rows), events: len(events), views: projection.JournaledViews(), decoded: projection.Rows[0].Body}
	}
	before := read()
	srv.trimClosedOrders(t.Context(), settled)

	fresh := orderbook.NewOrderJournalStore("")
	if err := fresh.UseCoreStore(srv.coreStore); err != nil {
		t.Fatal(err)
	}
	stored, err := fresh.LoadEvents(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(stored) >= before.events {
		t.Fatalf("the cleanup left %d of %d events in the store", len(stored), before.events)
	}
	after := read()
	if after.rows != len(stored) || after.events != len(stored) {
		t.Fatalf("the order views hold %d events and the history %d, the store %d", after.rows, after.events, len(stored))
	}
	if !reflect.DeepEqual(after.views, before.views) {
		t.Fatalf("the orders read differently:\n%+v\n%+v", before.views, after.views)
	}

	srv.trimClosedOrders(t.Context(), settled)
	waiting.At = waiting.At.Add(time.Minute)
	if err := journal.Append(waiting); err != nil {
		t.Fatal(err)
	}
	if later := read(); later.decoded != after.decoded || later.rows != after.rows+1 {
		t.Fatalf("%d events after one more, the history read again: %v", later.rows, later.decoded != after.decoded)
	}
}

// Readers go on while a cleanup removes answers and the broker reports: the
// closed order never reads differently, and the last read holds what the store
// holds.
func TestReadersGoOnThroughACleanup(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	journal := srv.orders.orderJournal
	waiting, settled := closedAndOpenOrders(t, srv, 1500)
	closedOrder := func() (rpc.OrderView, int) {
		projection, err := srv.loadOrderReadProjection()
		if err != nil {
			t.Error(err)
			return rpc.OrderView{}, 0
		}
		for _, view := range projection.JournaledViews() {
			if view.OrderRef == "ref1" {
				return view, len(projection.Rows)
			}
		}
		t.Error("the closed order is gone")
		return rpc.OrderView{}, 0
	}
	want, _ := closedOrder()
	done := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
				}
				if got, _ := closedOrder(); !reflect.DeepEqual(got, want) {
					t.Errorf("the closed order reads\n%+v\nwant\n%+v", got, want)
					return
				}
				if _, err := journal.LoadEvents(0); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	for i := range 20 {
		if i == 10 {
			srv.trimClosedOrders(t.Context(), settled)
		}
		waiting.At = waiting.At.Add(time.Minute)
		if err := journal.Append(waiting); err != nil {
			t.Error(err)
		}
	}
	close(done)
	wg.Wait()
	fresh := orderbook.NewOrderJournalStore("")
	if err := fresh.UseCoreStore(srv.coreStore); err != nil {
		t.Fatal(err)
	}
	stored, err := fresh.LoadEvents(0)
	if err != nil {
		t.Fatal(err)
	}
	if _, rows := closedOrder(); rows != len(stored) {
		t.Fatalf("the last read holds %d events, the store %d", rows, len(stored))
	}
}
