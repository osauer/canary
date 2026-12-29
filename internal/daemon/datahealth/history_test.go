// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

// successPersistEvery is the wait in the save rule of the diagnostics.
const successPersistEvery = 10 * time.Minute

// A receipt clock that moves on every check is not a transition: alone it is
// persisted at most every successPersistEvery, while a state change
// is persisted on the next check. Before 2026-12 the whole diagnostics
// document was rewritten every 30 s for a moved last_success.
func TestDataHealthReceiptClockAloneIsPersistedOnTheSlowerClock(t *testing.T) {
	s, core, now := &Ledger{}, newLedgerStore(t), time.Date(2026, 9, 11, 21, 0, 0, 0, time.UTC)
	at := now
	clock := func() time.Time { return at }
	revision := func() int64 {
		t.Helper()
		rev, _, _, err := core.StateDocumentDigest(t.Context(), "data-health-diagnostics", historyKind)
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	observe := func(state string) {
		s.record(rpc.DataSourceHealth{ID: QuoteSource, Name: "IBKR quote feed", State: state, DataType: "live", CheckedAt: at, ReceivedAt: at, ValidUntil: at.Add(time.Minute)}, nil, broker.SessionBinding{}, false, clock())
		s.PersistHistory(t.Context(), core, clock)
	}

	observe("current")
	first := revision()
	if first == 0 {
		t.Fatal("first observation was not persisted")
	}
	at = at.Add(30 * time.Second)
	observe("current")
	if got := revision(); got != first {
		t.Fatalf("a moved receipt clock alone was persisted at once: revision %d -> %d", first, got)
	}
	at = at.Add(30 * time.Second)
	observe("limited")
	transition := revision()
	if transition != first+1 {
		t.Fatalf("a state transition was not persisted on the next check: revision %d, want %d", transition, first+1)
	}
	at = at.Add(successPersistEvery + time.Second)
	observe("limited")
	if got := revision(); got != transition+1 {
		t.Fatalf("a receipt clock was not persisted after the slower clock: revision %d, want %d", got, transition+1)
	}
}
