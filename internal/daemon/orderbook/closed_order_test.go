// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"reflect"
	"slices"
	"testing"
	"time"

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

func without(events []OrderJournalEvent, seqs []int64) (kept []OrderJournalEvent) {
	for i := range events {
		if !slices.Contains(seqs, int64(i+1)) {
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
	if want := []int64{4, 5, 6, 7, 15, 16}; !slices.Equal(seqs, want) {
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
	if len(seqs) != 8 {
		t.Fatalf("superfluous %v, want the four middle answers of the closed order", seqs)
	}
	for _, seq := range seqs {
		if ref := events[seq-1].OrderRef; ref != "ref-1" {
			t.Fatalf("event %d of the open order %s would go", seq, ref)
		}
	}
}
