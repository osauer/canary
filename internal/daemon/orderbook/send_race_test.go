// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The broker can answer before the local send returns, so its error is
// journaled ahead of "send-completed". The local return says only that the
// bytes were written; it once hid the error, and an order the broker had
// refused to work stayed "pending" with nothing asking to check it.
func TestABrokerErrorBeforeTheSendReturnsIsNotHidden(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	event := func(kind, attempt string, action corestore.ActionKind) OrderJournalEvent {
		return OrderJournalEvent{Type: kind, OrderRef: "ref1", ReservedOrderID: 42, ClientID: 15, Account: "U1234567", Endpoint: "127.0.0.1:4001", Mode: "live",
			Symbol: "SYNA", SecType: "STK", ConID: 900001, Action: "BUY", OrderType: "LMT", TIF: "GTC", Quantity: 10, LimitPrice: 50, AttemptID: attempt, ActionKind: action}
	}
	for _, action := range []corestore.ActionKind{corestore.ActionPlace, corestore.ActionExercise} {
		for _, code := range []int{103, 110, 135, 200, 201, 202, 321, 354, 10089} {
			t.Run(fmt.Sprintf("%s-%d", action, code), func(t *testing.T) {
				staged := event(OrderJournalEventSendAttempted, "a", action)
				returned := event(OrderJournalEventSendCompleted, "a", action)
				refused := event(OrderJournalEventBrokerError, "", "")
				refused.ErrorCode, refused.Message = code, "broker error"
				read := func(events ...OrderJournalEvent) rpc.OrderView {
					for i := range events {
						events[i].At = base.Add(time.Duration(i) * time.Second)
					}
					views := everyRead(t, events)
					if len(views) != 1 {
						t.Fatalf("%d orders, want 1", len(views))
					}
					return views[0]
				}
				want, got := read(staged, returned, refused), read(staged, refused, returned)
				type shown struct {
					lifecycle, sendState, status string
					open, modify, cancel         bool
					code                         int
				}
				of := func(v rpc.OrderView) shown {
					return shown{v.LifecycleStatus, v.SendState, v.Status, v.Open, v.ModifyEligible, v.CancelEligible, v.LastErrorCode}
				}
				if of(got) != of(want) {
					t.Fatalf("error before the send returned: %+v\nerror after it:                 %+v", of(got), of(want))
				}
			})
		}
	}
}

// The broker can refuse a change to a working order, a price off its grid for
// one, and leave the order working on its old terms. The refusal is about the
// request: the order needs a check, is not closed, and follows what the broker
// says next.
func TestARefusedChangeDoesNotCloseTheWorkingOrder(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	event := func(kind, attempt string, action corestore.ActionKind) OrderJournalEvent {
		return OrderJournalEvent{Type: kind, OrderRef: "ref1", ReservedOrderID: 42, ClientID: 15, Account: "U1234567", Endpoint: "127.0.0.1:4001", Mode: "live",
			Symbol: "SYNA", SecType: "STK", ConID: 900001, Action: "SELL", OrderType: "LMT", TIF: "GTC", Quantity: 10, LimitPrice: 50, AttemptID: attempt, ActionKind: action}
	}
	working := event(OrderJournalEventBrokerAcknowledged, "", "")
	working.Status, working.Remaining, working.SendState = "Submitted", 10, OrderSendStateBrokerAcknowledged
	read := func(t *testing.T, events ...OrderJournalEvent) rpc.OrderView {
		t.Helper()
		for i := range events {
			events[i].At = base.Add(time.Duration(i) * time.Second)
		}
		views := everyRead(t, events)
		if len(views) != 1 {
			t.Fatalf("%d orders, want 1", len(views))
		}
		return views[0]
	}
	for _, request := range []struct {
		kind   string
		action corestore.ActionKind
	}{{OrderJournalEventModifyRequested, corestore.ActionModify}, {OrderJournalEventCancelRequested, corestore.ActionCancel}} {
		for _, code := range []int{103, 110, 201} {
			for _, returnedFirst := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s-%d-returned-first-%v", request.action, code, returnedFirst), func(t *testing.T) {
					asked := event(request.kind, "b", request.action)
					returned := event(OrderJournalEventSendCompleted, "b", request.action)
					refused := event(OrderJournalEventBrokerError, "", "")
					refused.ErrorCode, refused.Status, refused.Message = code, "Rejected", "broker error"
					events := []OrderJournalEvent{event(OrderJournalEventSendAttempted, "a", corestore.ActionPlace), event(OrderJournalEventSendCompleted, "a", corestore.ActionPlace), working, asked, returned, refused}
					if !returnedFirst {
						events[4], events[5] = events[5], events[4]
					}
					got := read(t, events...)
					if !got.Open || got.LifecycleStatus != rpc.OrderLifecycleUnknownReconcileRequired || got.LastErrorCode != code {
						t.Fatalf("after the refusal: open=%v %s, error %d; want open, unknown, %d", got.Open, got.LifecycleStatus, got.LastErrorCode, code)
					}
					if got = read(t, append(events, working)...); !got.Open || got.LifecycleStatus != rpc.OrderLifecycleSubmitted {
						t.Fatalf("the broker reports it working: open=%v %s, want open, submitted", got.Open, got.LifecycleStatus)
					}
					gone := event(OrderJournalEventStatusUpdated, "", "")
					gone.Status = "Cancelled"
					if got = read(t, append(events, gone)...); got.Open || got.LifecycleStatus != rpc.OrderLifecycleCancelled {
						t.Fatalf("the broker reports it cancelled: open=%v %s, want closed, cancelled", got.Open, got.LifecycleStatus)
					}
				})
			}
		}
	}
	// Without a change under way, the same error ends the order.
	refused := event(OrderJournalEventBrokerError, "", "")
	refused.ErrorCode, refused.Status = 201, "Rejected"
	if got := read(t, event(OrderJournalEventSendAttempted, "a", corestore.ActionPlace), event(OrderJournalEventSendCompleted, "a", corestore.ActionPlace), refused); got.Open || got.LifecycleStatus != rpc.OrderLifecycleRejected {
		t.Fatalf("a refused new order: open=%v %s, want closed, rejected", got.Open, got.LifecycleStatus)
	}
}

// The broker can repeat a change's new terms in an openOrder and refuse the
// change afterwards. The order it had reported working stays open on its old
// terms, however often the refusal is repeated, and ends only on the broker's
// final status. A rejection with no change sent ends the order.
func TestAChangeRefusedAfterItsEchoKeepsTheOrderOpen(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	event := func(kind, attempt string, action corestore.ActionKind, quantity, limit float64) OrderJournalEvent {
		return OrderJournalEvent{Type: kind, OrderRef: "ref1", ReservedOrderID: 42, ClientID: 15, Account: "U1234567", Endpoint: "127.0.0.1:4001", Mode: "live",
			Symbol: "SYNA", SecType: "STK", ConID: 900001, Action: "SELL", OrderType: "LMT", TIF: "GTC", Quantity: quantity, LimitPrice: limit, AttemptID: attempt, ActionKind: action}
	}
	working := func(quantity, limit float64) OrderJournalEvent {
		e := event(OrderJournalEventBrokerAcknowledged, "", "", quantity, limit)
		e.Status, e.Remaining, e.SendState = "Submitted", quantity, OrderSendStateBrokerAcknowledged
		return e
	}
	status := func(name string) OrderJournalEvent {
		e := event(OrderJournalEventStatusUpdated, "", "", 0, 0)
		e.Status = name
		return e
	}
	refused := event(OrderJournalEventBrokerError, "", "", 60, 51) // a rejection may name the terms it refuses
	refused.ErrorCode, refused.Status, refused.Message = 201, "Rejected", "broker error"
	ownRefusal := refused
	ownRefusal.Quantity, ownRefusal.LimitPrice = 100, 50
	place := []OrderJournalEvent{event(OrderJournalEventSendAttempted, "a", corestore.ActionPlace, 100, 50), event(OrderJournalEventSendCompleted, "a", corestore.ActionPlace, 100, 50), working(100, 50)}
	review := []OrderJournalEvent{event(OrderJournalEventPreviewed, "", corestore.ActionPlace, 60, 51), event(OrderJournalEventTokenConfirmed, "", corestore.ActionModify, 60, 51)}
	change := []OrderJournalEvent{review[0], review[1], event(OrderJournalEventModifyRequested, "b", corestore.ActionModify, 60, 51), event(OrderJournalEventSendCompleted, "b", corestore.ActionModify, 60, 51)}
	unsent := event(OrderJournalEventSendError, "b", corestore.ActionModify, 60, 51)
	unsent.SendDisposition = ibkrlib.SendDispositionDefinitelyUnsent
	early := status("Submitted") // a fill reported before the change is answered
	early.Filled, early.Remaining = 10, 90
	partial := status("Submitted")
	partial.Filled, partial.Remaining = 10, 50
	second := []OrderJournalEvent{event(OrderJournalEventModifyRequested, "c", corestore.ActionModify, 40, 52), event(OrderJournalEventSendCompleted, "c", corestore.ActionModify, 40, 52)}
	cancel := []OrderJournalEvent{event(OrderJournalEventCancelRequested, "d", corestore.ActionCancel, 0, 0), event(OrderJournalEventSendCompleted, "d", corestore.ActionCancel, 0, 0)}

	for _, tc := range []struct {
		name      string
		events    []OrderJournalEvent
		open      bool
		lifecycle string
		limit     float64
		remaining float64
	}{
		{"echo then refusal", slices.Concat(place, change, []OrderJournalEvent{working(60, 51), refused}), true, rpc.OrderLifecycleUnknownReconcileRequired, 50, 100},
		{"repeated refusal", slices.Concat(place, change, []OrderJournalEvent{working(60, 51), refused, refused}), true, rpc.OrderLifecycleUnknownReconcileRequired, 50, 100},
		{"a fill in between stays", slices.Concat(place, change, []OrderJournalEvent{early, refused}), true, rpc.OrderLifecycleUnknownReconcileRequired, 50, 90},
		{"two changes, both refused", slices.Concat(place, change, second, []OrderJournalEvent{refused, refused}), true, rpc.OrderLifecycleUnknownReconcileRequired, 50, 100},
		{"never working, a cancel sent", slices.Concat(place[:2], []OrderJournalEvent{status("PendingSubmit")}, cancel, []OrderJournalEvent{ownRefusal}), false, rpc.OrderLifecycleRejected, 50, 0},
		{"then reported working", slices.Concat(place, change, []OrderJournalEvent{working(60, 51), refused, working(100, 50)}), true, rpc.OrderLifecycleSubmitted, 50, 100},
		{"then cancelled", slices.Concat(place, change, []OrderJournalEvent{working(60, 51), refused, status("Cancelled")}), false, rpc.OrderLifecycleCancelled, 50, 100},
		{"then no longer listed", slices.Concat(place, change, []OrderJournalEvent{working(60, 51), refused, event(OrderJournalEventReconciledAbsent, "", "", 0, 0)}), false, rpc.OrderLifecycleClosedReconciled, 50, 100},
		{"a status before the next openOrder", slices.Concat(place, change, []OrderJournalEvent{refused, status("Submitted")}), true, rpc.OrderLifecycleSubmitted, 50, 100},
		{"no change sent", slices.Concat(place, []OrderJournalEvent{ownRefusal}), false, rpc.OrderLifecycleRejected, 50, 100},
		{"only reviewed", slices.Concat(place, review), true, rpc.OrderLifecycleSubmitted, 50, 100},
		{"never left", slices.Concat(place, change[:3], []OrderJournalEvent{unsent}), true, rpc.OrderLifecycleSubmitted, 50, 100},
		{"the change never left", slices.Concat(place, change[:3], []OrderJournalEvent{unsent, ownRefusal}), false, rpc.OrderLifecycleRejected, 50, 100},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := newOrderReadState(nil)
			for i := range tc.events {
				tc.events[i].At = base.Add(time.Duration(i) * time.Second)
				next, ok := state.apply(tc.events[i : i+1])
				if !ok {
					next = newOrderReadState(tc.events[:i+1])
				}
				state = next
			}
			for how, views := range map[string][]rpc.OrderView{"whole": everyRead(t, tc.events), "appended": state.views} {
				if len(views) != 1 {
					t.Fatalf("%s: %d orders, want 1", how, len(views))
				}
				v := views[0]
				if v.Open != tc.open || v.LifecycleStatus != tc.lifecycle || v.LimitPrice != tc.limit || v.Quantity != 100 || v.Remaining != tc.remaining {
					t.Errorf("%s: open=%v %s limit %g quantity %g remaining %g; want open=%v %s %g 100 %g", how, v.Open, v.LifecycleStatus, v.LimitPrice, v.Quantity, v.Remaining, tc.open, tc.lifecycle, tc.limit, tc.remaining)
				}
			}
		})
	}
}

// Once an order has filled on a change's repeated terms the change is in
// force: a rejection that arrives later leaves the order to check, on those
// terms.
func TestAFilledChangeIsNotUndoneByALateRejection(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	event := func(kind, attempt string, action corestore.ActionKind, quantity, limit float64) OrderJournalEvent {
		return OrderJournalEvent{Type: kind, OrderRef: "ref1", ReservedOrderID: 42, ClientID: 15, Account: "U1234567", Endpoint: "127.0.0.1:4001", Mode: "live",
			Symbol: "SYNA", SecType: "STK", ConID: 900001, Action: "BUY", OrderType: "LMT", TIF: "GTC", Quantity: quantity, LimitPrice: limit, AttemptID: attempt, ActionKind: action}
	}
	working := func(limit, filled float64) OrderJournalEvent {
		e := event(OrderJournalEventBrokerAcknowledged, "", "", 100, limit)
		e.Status, e.Filled, e.Remaining, e.SendState = "Submitted", filled, 100-filled, OrderSendStateBrokerAcknowledged
		return e
	}
	refused := event(OrderJournalEventBrokerError, "", "", 0, 0)
	refused.ErrorCode, refused.Status = 201, "Rejected"
	events := []OrderJournalEvent{event(OrderJournalEventSendAttempted, "a", corestore.ActionPlace, 100, 50), event(OrderJournalEventSendCompleted, "a", corestore.ActionPlace, 100, 50), working(50, 0),
		event(OrderJournalEventModifyRequested, "b", corestore.ActionModify, 100, 60), event(OrderJournalEventSendCompleted, "b", corestore.ActionModify, 100, 60), working(60, 0), working(60, 20), refused}
	for i := range events {
		events[i].At = base.Add(time.Duration(i) * time.Second)
	}
	v := everyRead(t, events)[0]
	if !v.Open || v.LifecycleStatus != rpc.OrderLifecycleUnknownReconcileRequired || v.LimitPrice != 60 || v.Filled != 20 || v.Remaining != 80 {
		t.Fatalf("open=%v %s limit %g filled %g remaining %g; want open, to check, 60, 20, 80", v.Open, v.LifecycleStatus, v.LimitPrice, v.Filled, v.Remaining)
	}
}
