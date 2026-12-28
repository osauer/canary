// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"context"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

func trailingAnswer(at time.Duration, stop float64) []OrderJournalEvent {
	events := answerAt(at, "PreSubmitted")
	for i := range events {
		events[i].Trail = &rpc.OrderTrailSpec{OffsetType: rpc.OrderTrailOffsetPercent, TrailingPercent: new(5.0), InitialStopPrice: stop}
	}
	return events
}

func storedAs(events []OrderJournalEvent) []StoredOrderEvent {
	out := make([]StoredOrderEvent, len(events))
	for i := range events {
		out[i] = StoredOrderEvent{Seq: int64(i + 1), Event: events[i]}
	}
	return out
}

func without(events []OrderJournalEvent, repeats [][2]int64) (kept []OrderJournalEvent) {
	for i := range events {
		if !slices.ContainsFunc(repeats, func(pair [2]int64) bool { return slices.Contains(pair[:], int64(i+1)) }) {
			kept = append(kept, events[i])
		}
	}
	return kept
}

// A closed order keeps how its stop was set, where it stood at the end, one
// answer a day between, and everything else that happened to it. The order
// reads the same, and a second pass finds nothing.
func TestAClosedOrderKeepsWhatStillSaysSomething(t *testing.T) {
	hour := time.Hour
	var events []OrderJournalEvent
	add := func(evs ...OrderJournalEvent) { events = append(events, evs...) }
	add(answerEvent(-time.Minute, OrderJournalEventSendAttempted, "")) // 1
	add(trailingAnswer(0, 50)...)                                      // 2 3 first
	add(trailingAnswer(hour, 51)...)                                   // 4 5 goes
	add(trailingAnswer(2*hour, 51)...)                                 // 6 7 goes
	add(trailingAnswer(24*hour, 52)...)                                // 8 9 next day
	add(trailingAnswer(25*hour, 53)...)                                // 10 11 last before the change
	add(answerEvent(26*hour, OrderJournalEventModifyRequested, ""))    // 12
	add(trailingAnswer(27*hour, 53)...)                                // 13 14 first after it
	add(trailingAnswer(28*hour, 54)...)                                // 15 16 goes
	smaller := trailingAnswer(29*hour, 54)
	smaller[0].Quantity, smaller[1].Quantity = 5, 5
	add(trailingAnswer(28*hour+time.Minute, 55)...) // 17 18 last of its terms
	add(smaller...)                                 // 19 20 other terms
	filled := answerEvent(30*hour, OrderJournalEventStatusUpdated, "Filled")
	filled.Filled, filled.Remaining, filled.SendState = 5, 0, OrderSendStateTerminal
	add(filled) // 21

	closedBefore := answerStart.Add(31 * hour)
	seqs := ClosedOrderRepeats(storedAs(events), closedBefore)
	if want := [][2]int64{{4, 5}, {6, 7}, {15, 16}}; !slices.Equal(seqs, want) {
		t.Fatalf("superfluous %v, want %v", seqs, want)
	}
	kept := without(events, seqs)
	if before, after := BuildOrderViews(events), BuildOrderViews(kept); !reflect.DeepEqual(before, after) {
		t.Fatalf("the order reads differently:\n%+v\n%+v", before, after)
	}
	if again := ClosedOrderRepeats(storedAs(kept), closedBefore); len(again) != 0 {
		t.Fatalf("a second pass found %v", again)
	}
	if early := ClosedOrderRepeats(storedAs(events), answerStart.Add(30*hour)); len(early) != 0 {
		t.Fatalf("an order that closed too recently lost %v", early)
	}
	if open := ClosedOrderRepeats(storedAs(events[:len(events)-1]), closedBefore.AddDate(1, 0, 0)); len(open) != 0 {
		t.Fatalf("an open order lost %v", open)
	}
}

// Another order's events between two answers do not matter, and an open order
// beside a closed one is left whole.
func TestTrimmingOneOrderLeavesTheOthers(t *testing.T) {
	var events []OrderJournalEvent
	for i := range 6 {
		events = append(events, answerAt(time.Duration(i)*time.Minute, "PreSubmitted")...)
		other := answerAt(time.Duration(i)*time.Minute+10*time.Second, "PreSubmitted")
		for j := range other {
			other[j].OrderRef, other[j].ReservedOrderID, other[j].PermID = "ref-2", 1002, 78
		}
		events = append(events, other...)
	}
	cancelled := answerEvent(time.Hour, OrderJournalEventStatusUpdated, "Cancelled")
	cancelled.SendState = OrderSendStateTerminal
	events = append(events, cancelled)
	seqs := ClosedOrderRepeats(storedAs(events), answerStart.AddDate(0, 0, 1))
	if len(seqs) != 4 {
		t.Fatalf("superfluous %v, want the four middle answers of the closed order", seqs)
	}
	for _, pair := range seqs {
		for _, seq := range pair {
			if ref := events[seq-1].OrderRef; ref != "ref-1" {
				t.Fatalf("event %d of the open order %s would go", seq, ref)
			}
		}
	}
}

// A cleanup that stops between two of its writes leaves every answer whole,
// however the answers of two orders interleave, and the next one finishes it.
func TestACleanupThatStopsLeavesNoHalfAnswer(t *testing.T) {
	ctx, stop := context.WithCancel(t.Context())
	trimming := false
	journal := openObservedTestJournal(t, func(corestore.AuthorityHead) error {
		if trimming {
			stop()
		}
		return nil
	})
	store, err := journal.CoreStore()
	if err != nil {
		t.Fatal(err)
	}
	events := answerAt(0, "PreSubmitted")
	for i := range 1100 {
		at := time.Duration(i+1) * 10 * time.Second
		one, other := answerAt(at, "PreSubmitted"), answerAt(at, "PreSubmitted")
		for j := range other {
			other[j].OrderRef, other[j].ReservedOrderID, other[j].PermID = "ref-2", 1002, 78
		}
		events = append(events, one[0], other[0], one[1], other[1])
	}
	for _, last := range events[len(events)-2:] {
		last.At, last.Status, last.SendState = last.At.Add(time.Minute), "Cancelled", OrderSendStateTerminal
		events = append(events, last)
	}
	if err := journal.AppendAll(events); err != nil {
		t.Fatal(err)
	}
	stored := func() (out []StoredOrderEvent) {
		t.Helper()
		page, err := store.LoadOrderEvents(t.Context(), corestore.OrderQuery{Limit: 10_000})
		if err != nil {
			t.Fatal(err)
		}
		for _, record := range page {
			ev, err := DecodeCoreOrderEvent(record)
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, StoredOrderEvent{Seq: record.EventSeq, Event: ev})
		}
		return out
	}
	closedBefore := answerStart.AddDate(0, 0, 1)
	before := stored()
	trimming = true
	deleted, err := store.TrimOrderAnswers(ctx, ClosedOrderRepeats(before, closedBefore), closedBefore)
	if err == nil || deleted == 0 {
		t.Fatalf("%d deleted, %v; want a cleanup that stopped midway", deleted, err)
	}
	left := stored()
	if len(left) != len(before)-deleted {
		t.Fatalf("%d of %d events left after %d were deleted", len(left), len(before), deleted)
	}
	open := map[string]time.Time{}
	for _, ev := range left {
		ref := ev.Event.OrderRef
		switch {
		case ev.Event.Type == OrderJournalEventBrokerAcknowledged:
			if _, waits := open[ref]; waits {
				t.Fatalf("event %d of %s: the acknowledgement before it lost its status", ev.Seq, ref)
			}
			open[ref] = ev.Event.At
		case ev.Event.Status != "Cancelled":
			if at, waits := open[ref]; !waits || ev.Event.At.Sub(at) != time.Second {
				t.Fatalf("event %d of %s: the status lost its acknowledgement", ev.Seq, ref)
			}
			delete(open, ref)
		}
	}
	if _, err := store.TrimOrderAnswers(t.Context(), ClosedOrderRepeats(left, closedBefore), closedBefore); err != nil {
		t.Fatal(err)
	}
	// The first and the last answer of each order and its cancellation.
	if end := stored(); len(end) != 10 {
		t.Fatalf("the next cleanup left %d events, want 10", len(end))
	}
}
