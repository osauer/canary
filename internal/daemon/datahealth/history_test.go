// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// savesOf counts the saves of the named data-health documents.
func savesOf(t *testing.T, core *corestore.Store, kinds ...string) (saves int64) {
	t.Helper()
	for _, kind := range kinds {
		revision, _, _, err := core.StateDocumentDigest(t.Context(), "data-health-diagnostics", kind)
		if err != nil {
			t.Fatal(err)
		}
		saves += revision
	}
	return saves
}

// A receipt clock that moves on every check is not a transition: alone it is
// persisted at most as often as its save rule says, while a state change
// is persisted on the next check. Before 2026-12 the whole diagnostics
// document was rewritten every 30 s for a moved last_success.
func TestDataHealthReceiptClockAloneIsPersistedOnTheSlowerClock(t *testing.T) {
	s, core, now := &Ledger{}, newLedgerStore(t), time.Date(2026, 9, 11, 21, 0, 0, 0, time.UTC)
	at := now
	clock := func() time.Time { return at }
	revision := func() int64 { return savesOf(t, core, historyKind, recentKind) }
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
		return savesOf(t, core, historyKind, recentKind)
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
	if err := core.SaveHeldDocuments(t.Context()); err != nil {
		t.Fatal(err)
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

// Some source changes state every few minutes of a day. Such a change is on
// the disk at the next check without the week of history being written again,
// and a start after a crash finds it.
func TestDataHealthTransitionIsStoredWithoutTheWholeHistory(t *testing.T) {
	core, at := newLedgerStore(t), time.Date(2026, 9, 11, 21, 0, 0, 0, time.UTC)
	clock := func() time.Time { return at }
	revision := func() int64 { return savesOf(t, core, historyKind) }
	observe := func(s *Ledger, state string) {
		row := rpc.DataSourceHealth{ID: "synthetic:a", Name: "Synthetic", State: state, CheckedAt: at, ReceivedAt: at}
		s.RecordRetained(&row, at)
		s.PersistHistory(t.Context(), core, clock)
	}
	states := func(s *Ledger) (out []string) {
		t.Helper()
		row, ok := s.Observed("synthetic:a", at)
		if !ok || s.HistoryLost() {
			t.Fatalf("no history of the source: found %t, lost %t", ok, s.HistoryLost())
		}
		for i, h := range row.History {
			if i > 0 && h.At.Before(row.History[i-1].At) {
				t.Fatalf("transitions out of order: %+v", row.History)
			}
			out = append(out, h.State)
		}
		return out
	}

	first := &Ledger{}
	observe(first, "current")
	saved := revision()
	for i := range 6 {
		at = at.Add(5 * time.Minute)
		observe(first, []string{"limited", "current"}[i%2])
	}
	if got := revision(); got != saved {
		t.Fatalf("six transitions in half an hour wrote the whole history %d times", got-saved)
	}

	// A crash, and another within the hour: nothing is lost or told twice.
	want := []string{"current", "limited", "current", "limited", "current", "limited", "current", "unknown"}
	at = at.Add(time.Minute)
	second := &Ledger{}
	second.LoadHistory(core, time.Time{}, clock)
	if got := states(second); !slices.Equal(got, want) {
		t.Fatalf("after a crash: %v, want %v", got, want)
	}
	at = at.Add(time.Minute)
	observe(second, "limited")
	at = at.Add(time.Minute)
	third := &Ledger{}
	third.LoadHistory(core, time.Time{}, clock)
	want = append(want, "limited", "unknown")
	if got := states(third); !slices.Equal(got, want) {
		t.Fatalf("after a second crash: %v, want %v", got, want)
	}

	// The next whole save has them all, and so does the next start.
	at = at.Add(time.Hour)
	observe(third, "current")
	want = append(want, "current")
	if got := revision(); got != saved+1 {
		t.Fatalf("the history was saved %d times when its wait was over, want once", got-saved)
	}
	raw, _, err := stateio.LoadMarketState(core, "data-health-diagnostics", historyKind)
	if err != nil {
		t.Fatal(err)
	}
	var stored []diagnostic
	if err := json.Unmarshal(raw, &stored); err != nil || len(stored) != 1 || len(stored[0].Transitions) != len(want) {
		t.Fatalf("the whole history has %+v, want %d transitions: %v", stored, len(want), err)
	}
	at = at.Add(time.Minute)
	fourth := &Ledger{}
	fourth.LoadHistory(core, time.Time{}, clock)
	if got := states(fourth); !slices.Equal(got, append(want, "unknown")) {
		t.Fatalf("after the whole save: %v, want %v and a gap", got, want)
	}
}
