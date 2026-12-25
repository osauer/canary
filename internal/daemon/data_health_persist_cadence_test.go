// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A receipt clock that moves on every check is not a transition: alone it is
// persisted at most every dataHealthSuccessPersistEvery, while a state change
// is persisted on the next check. Before 2026-12 the whole diagnostics
// document was rewritten every 30 s for a moved last_success.
func TestDataHealthReceiptClockAloneIsPersistedOnTheSlowerClock(t *testing.T) {
	s, now := storedServer(t), time.Date(2026, 9, 11, 21, 0, 0, 0, time.UTC)
	clock := now
	s.now = func() time.Time { return clock }
	revision := func() int64 {
		t.Helper()
		rev, _, _, err := s.coreStore.StateDocumentDigest(t.Context(), "data-health-diagnostics", dataHealthHistoryKind)
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	observe := func(state string) {
		s.recordDataHealth(rpc.DataSourceHealth{ID: quoteSourceID, Name: "IBKR quote feed", State: state, DataType: "live", CheckedAt: clock, ReceivedAt: clock, ValidUntil: clock.Add(time.Minute)}, nil, broker.SessionBinding{}, false)
		s.persistDataHealthHistory(t.Context())
	}

	observe("current")
	first := revision()
	if first == 0 {
		t.Fatal("first observation was not persisted")
	}
	clock = clock.Add(30 * time.Second)
	observe("current")
	if got := revision(); got != first {
		t.Fatalf("a moved receipt clock alone was persisted at once: revision %d -> %d", first, got)
	}
	clock = clock.Add(30 * time.Second)
	observe("limited")
	transition := revision()
	if transition != first+1 {
		t.Fatalf("a state transition was not persisted on the next check: revision %d, want %d", transition, first+1)
	}
	clock = clock.Add(dataHealthSuccessPersistEvery + time.Second)
	observe("limited")
	if got := revision(); got != transition+1 {
		t.Fatalf("a receipt clock was not persisted after the slower clock: revision %d, want %d", got, transition+1)
	}
}
