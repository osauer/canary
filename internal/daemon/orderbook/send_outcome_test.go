// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"testing"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The journal says what became of one token's send. An order is called unsent
// only when nothing was staged or the send provably put nothing on the wire;
// everything else that did not visibly arrive stays unclear.
func TestTheJournalSaysWhatBecameOfASend(t *testing.T) {
	t.Parallel()
	ev := func(typ, token, ref string) OrderJournalEvent {
		return OrderJournalEvent{Type: typ, PreviewTokenID: token, OrderRef: ref}
	}
	attempt := ev(OrderJournalEventSendAttempted, "tok", "ref")
	old := ev(OrderJournalEventSendError, "tok", "err")
	unsent, uncertain := old, old
	unsent.SendDisposition = ibkrlib.SendDispositionDefinitelyUnsent
	uncertain.SendDisposition = "uncertain"
	acknowledged := ev(OrderJournalEventBrokerAcknowledged, "tok", "ack")
	for _, tc := range []struct {
		name    string
		token   string
		events  []OrderJournalEvent
		want    OrderSendOutcome
		wantRef string
	}{
		{"no token", " ", []OrderJournalEvent{ev(OrderJournalEventSendCompleted, " ", "x")}, OrderSendNone, ""},
		{"no events", "tok", nil, OrderSendNone, ""},
		{"another token's send", "tok", []OrderJournalEvent{ev(OrderJournalEventSendCompleted, "other", "x")}, OrderSendNone, ""},
		{"staged only", "tok", []OrderJournalEvent{attempt}, OrderSendUnclear, "ref"},
		{"completed", "tok", []OrderJournalEvent{attempt, ev(OrderJournalEventSendCompleted, "tok", "done")}, OrderSendReached, "done"},
		{"acknowledged", "tok", []OrderJournalEvent{attempt, acknowledged}, OrderSendReached, "ack"},
		{"a status without a completion", "tok", []OrderJournalEvent{attempt, ev(OrderJournalEventStatusUpdated, "tok", "st")}, OrderSendReached, "st"},
		{"failed, provably unsent", "tok", []OrderJournalEvent{attempt, unsent}, OrderSendFailedUnsent, "err"},
		{"failed, an old row that says no more", "tok", []OrderJournalEvent{attempt, old}, OrderSendFailedUnsent, "err"},
		{"failed, perhaps sent", "tok", []OrderJournalEvent{uncertain}, OrderSendUnclear, "err"},
		{"failed, perhaps sent, then acknowledged", "tok", []OrderJournalEvent{attempt, uncertain, acknowledged}, OrderSendReached, "ack"},
	} {
		if got, ref := OrderJournalSendOutcome(tc.events, tc.token); got != tc.want || ref != tc.wantRef {
			t.Errorf("%s: outcome %d for %q, want %d for %q", tc.name, got, ref, tc.want, tc.wantRef)
		}
	}
}
