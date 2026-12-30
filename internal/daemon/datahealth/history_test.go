// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// successPersistEvery is the wait in the save rule of the diagnostics.
const successPersistEvery = time.Hour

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
	for range 5 {
		at = at.Add(10 * time.Minute)
		observe("limited")
		if got := revision(); got != transition {
			t.Fatalf("a moved receipt clock alone was persisted before its wait was over: revision %d -> %d", transition, got)
		}
	}
	at = at.Add(10*time.Minute + time.Second)
	observe("limited")
	if got := revision(); got != transition+1 {
		t.Fatalf("a receipt clock was not persisted after the slower clock: revision %d, want %d", got, transition+1)
	}
}

// A transition a week old leaves the served chronology by age alone. That says
// nothing new of the source, so it is not saved: it leaves the stored copy with
// the source's next transition.
func TestDataHealthTransitionThatAgesOutIsNotSaved(t *testing.T) {
	s, core, start := &Ledger{}, newLedgerStore(t), time.Date(2026, 9, 11, 21, 0, 0, 0, time.UTC)
	at := start
	clock := func() time.Time { return at }
	observe := func(id, state string) rpc.DataSourceHealth {
		row := rpc.DataSourceHealth{ID: id, Name: "Synthetic", State: state, CheckedAt: at, ReceivedAt: at}
		s.RecordRetained(&row, at)
		return row
	}
	revision := func() int64 {
		t.Helper()
		s.PersistHistory(t.Context(), core, clock)
		rev, _, _, err := core.StateDocumentDigest(t.Context(), "data-health-diagnostics", historyKind)
		if err != nil {
			t.Fatal(err)
		}
		return rev
	}
	state := map[bool]string{true: "current", false: "limited"}
	for i := range 10 {
		at = start.Add(time.Duration(i) * time.Minute)
		observe("synthetic:a", state[i%2 == 0])
		revision()
	}
	at = start.Add(historyAge)
	observe("synthetic:b", "current")
	saved := revision()
	for i := range 5 {
		at = start.Add(historyAge + time.Duration(i)*time.Minute + 30*time.Second)
		served := observe("synthetic:a", "limited")
		if want := 9 - i; len(served.History) != want || !served.HistoryTruncated {
			t.Fatalf("minute %d: %d transitions served (truncated %t), want the %d of the last week", i, len(served.History), served.HistoryTruncated, want)
		}
		if got := revision(); got != saved {
			t.Fatalf("minute %d: a transition that only grew too old was saved: revision %d -> %d", i, saved, got)
		}
	}
	at = at.Add(time.Minute)
	observe("synthetic:a", "current")
	if got := revision(); got != saved+1 {
		t.Fatalf("a new transition was not saved at once: revision %d, want %d", got, saved+1)
	}
	raw, _, err := stateio.LoadMarketState(core, "data-health-diagnostics", historyKind)
	if err != nil {
		t.Fatal(err)
	}
	var stored []diagnostic
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatal(err)
	}
	for _, record := range stored {
		if record.ID == "synthetic:a" && (len(record.Transitions) != 5 || !record.Truncated) {
			t.Fatalf("stored %d transitions (truncated %t), want the 4 of the last week and the new one", len(record.Transitions), record.Truncated)
		}
	}
}
