// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The journal says what became of one token's send. An order is called unsent
// only when nothing was staged or the send provably put nothing on the wire;
// everything else that did not visibly arrive stays unclear.
func TestTheJournalSaysWhatBecameOfASend(t *testing.T) {
	t.Parallel()
	ev := func(typ, token, ref string) orderbook.OrderJournalEvent {
		return orderbook.OrderJournalEvent{Type: typ, PreviewTokenID: token, OrderRef: ref}
	}
	attempt := ev(orderbook.OrderJournalEventSendAttempted, "tok", "ref")
	old := ev(orderbook.OrderJournalEventSendError, "tok", "err")
	unsent, uncertain := old, old
	unsent.SendDisposition = ibkrlib.SendDispositionDefinitelyUnsent
	uncertain.SendDisposition = "uncertain"
	acknowledged := ev(orderbook.OrderJournalEventBrokerAcknowledged, "tok", "ack")
	for _, tc := range []struct {
		name    string
		token   string
		events  []orderbook.OrderJournalEvent
		want    orderSendOutcome
		wantRef string
	}{
		{"no token", " ", []orderbook.OrderJournalEvent{ev(orderbook.OrderJournalEventSendCompleted, " ", "x")}, orderSendNone, ""},
		{"no events", "tok", nil, orderSendNone, ""},
		{"another token's send", "tok", []orderbook.OrderJournalEvent{ev(orderbook.OrderJournalEventSendCompleted, "other", "x")}, orderSendNone, ""},
		{"staged only", "tok", []orderbook.OrderJournalEvent{attempt}, orderSendUnclear, "ref"},
		{"completed", "tok", []orderbook.OrderJournalEvent{attempt, ev(orderbook.OrderJournalEventSendCompleted, "tok", "done")}, orderSendReached, "done"},
		{"acknowledged", "tok", []orderbook.OrderJournalEvent{attempt, acknowledged}, orderSendReached, "ack"},
		{"a status without a completion", "tok", []orderbook.OrderJournalEvent{attempt, ev(orderbook.OrderJournalEventStatusUpdated, "tok", "st")}, orderSendReached, "st"},
		{"failed, provably unsent", "tok", []orderbook.OrderJournalEvent{attempt, unsent}, orderSendFailedUnsent, "err"},
		{"failed, an old row that says no more", "tok", []orderbook.OrderJournalEvent{attempt, old}, orderSendFailedUnsent, "err"},
		{"failed, perhaps sent", "tok", []orderbook.OrderJournalEvent{uncertain}, orderSendUnclear, "err"},
		{"failed, perhaps sent, then acknowledged", "tok", []orderbook.OrderJournalEvent{attempt, uncertain, acknowledged}, orderSendReached, "ack"},
	} {
		if got, ref := orderJournalSendOutcome(tc.events, tc.token); got != tc.want || ref != tc.wantRef {
			t.Errorf("%s: outcome %d for %q, want %d for %q", tc.name, got, ref, tc.want, tc.wantRef)
		}
	}
}
