// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The broker can answer before the local send returns, so its error is
// journaled ahead of "send-completed". The local return says only that the
// bytes were written; it once hid the error, and an order the broker had
// refused to work stayed "pending" with nothing asking to check it.
func TestABrokerErrorBeforeTheSendReturnsIsNotHidden(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 12, 1, 15, 0, 0, 0, time.UTC)
	event := func(kind, attempt string, action corestore.ActionKind) orderJournalEvent {
		return orderJournalEvent{Type: kind, OrderRef: "ref1", ReservedOrderID: 42, ClientID: 15, Account: "U1234567", Endpoint: "127.0.0.1:4001", Mode: "live",
			Symbol: "SYNA", SecType: "STK", ConID: 900001, Action: "BUY", OrderType: "LMT", TIF: "GTC", Quantity: 10, LimitPrice: 50, AttemptID: attempt, ActionKind: action}
	}
	for _, action := range []corestore.ActionKind{corestore.ActionPlace, corestore.ActionExercise} {
		for _, code := range []int{103, 110, 135, 200, 201, 202, 321, 354, 10089} {
			t.Run(fmt.Sprintf("%s-%d", action, code), func(t *testing.T) {
				staged := event(orderJournalEventSendAttempted, "a", action)
				returned := event(orderJournalEventSendCompleted, "a", action)
				refused := event(orderJournalEventBrokerError, "", "")
				refused.ErrorCode, refused.Message = code, "broker error"
				read := func(events ...orderJournalEvent) rpc.OrderView {
					for i := range events {
						events[i].At = base.Add(time.Duration(i) * time.Second)
					}
					views := buildOrderViews(events)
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
	event := func(kind, attempt string, action corestore.ActionKind) orderJournalEvent {
		return orderJournalEvent{Type: kind, OrderRef: "ref1", ReservedOrderID: 42, ClientID: 15, Account: "U1234567", Endpoint: "127.0.0.1:4001", Mode: "live",
			Symbol: "SYNA", SecType: "STK", ConID: 900001, Action: "SELL", OrderType: "LMT", TIF: "GTC", Quantity: 10, LimitPrice: 50, AttemptID: attempt, ActionKind: action}
	}
	working := event(orderJournalEventBrokerAcknowledged, "", "")
	working.Status, working.Remaining, working.SendState = "Submitted", 10, orderSendStateBrokerAcknowledged
	read := func(t *testing.T, events ...orderJournalEvent) rpc.OrderView {
		t.Helper()
		for i := range events {
			events[i].At = base.Add(time.Duration(i) * time.Second)
		}
		views := buildOrderViews(events)
		if len(views) != 1 {
			t.Fatalf("%d orders, want 1", len(views))
		}
		return views[0]
	}
	for _, request := range []struct {
		kind   string
		action corestore.ActionKind
	}{{orderJournalEventModifyRequested, corestore.ActionModify}, {orderJournalEventCancelRequested, corestore.ActionCancel}} {
		for _, code := range []int{103, 110, 201} {
			for _, returnedFirst := range []bool{true, false} {
				t.Run(fmt.Sprintf("%s-%d-returned-first-%v", request.action, code, returnedFirst), func(t *testing.T) {
					asked := event(request.kind, "b", request.action)
					returned := event(orderJournalEventSendCompleted, "b", request.action)
					refused := event(orderJournalEventBrokerError, "", "")
					refused.ErrorCode, refused.Status, refused.Message = code, "Rejected", "broker error"
					events := []orderJournalEvent{event(orderJournalEventSendAttempted, "a", corestore.ActionPlace), event(orderJournalEventSendCompleted, "a", corestore.ActionPlace), working, asked, returned, refused}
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
					gone := event(orderJournalEventStatusUpdated, "", "")
					gone.Status = "Cancelled"
					if got = read(t, append(events, gone)...); got.Open || got.LifecycleStatus != rpc.OrderLifecycleCancelled {
						t.Fatalf("the broker reports it cancelled: open=%v %s, want closed, cancelled", got.Open, got.LifecycleStatus)
					}
				})
			}
		}
	}
	// Without a change under way, the same error ends the order.
	refused := event(orderJournalEventBrokerError, "", "")
	refused.ErrorCode, refused.Status = 201, "Rejected"
	if got := read(t, event(orderJournalEventSendAttempted, "a", corestore.ActionPlace), event(orderJournalEventSendCompleted, "a", corestore.ActionPlace), refused); got.Open || got.LifecycleStatus != rpc.OrderLifecycleRejected {
		t.Fatalf("a refused new order: open=%v %s, want closed, rejected", got.Open, got.LifecycleStatus)
	}
}
