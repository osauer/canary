// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/rpc"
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
