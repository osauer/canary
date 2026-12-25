// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// A completed send's "waiting for broker lifecycle evidence" note ends with
// the broker's first lifecycle event; a broker reason is kept.
func TestSendWaitingNoteEndsWithBrokerEvidence(t *testing.T) {
	sent := OrderJournalEvent{Type: OrderJournalEventSendCompleted, Message: OrderSendAwaitingBrokerMessage}
	for _, tc := range []struct {
		events []OrderJournalEvent
		want   string
	}{
		{[]OrderJournalEvent{sent, {Type: OrderJournalEventStatusUpdated, Status: "Cancelled"}}, ""},
		{[]OrderJournalEvent{sent, {Type: OrderJournalEventBrokerAcknowledged, Status: "Submitted"}}, ""},
		{[]OrderJournalEvent{sent, {Type: OrderJournalEventBrokerError, ErrorCode: 201, Message: "broker error 201: no"}, {Type: OrderJournalEventStatusUpdated, Status: "Inactive"}}, "broker error 201: no"},
	} {
		var v rpc.OrderView
		for _, ev := range tc.events {
			mergeOrderJournalEventIntoView(&v, ev)
		}
		if v.LastMessage != tc.want {
			t.Fatalf("last message %q, want %q", v.LastMessage, tc.want)
		}
	}
}
