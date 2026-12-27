// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A reading that repeats the last one but for its clocks is not committed
// every minute; it is after five. A figure that changed commits at the next
// minute as before, so a restart reads the same last equity either way.
func TestRiskCapitalRepeatedReadingWaitsFiveMinutes(t *testing.T) {
	st, _, now := recoveryStore(t)
	st.mu.Lock()
	defer st.mu.Unlock()
	revision := func() int64 {
		t.Helper()
		rev, _, ok, err := st.core.StateDocumentDigest(t.Context(), st.scopeKey, stateio.StateKindRiskCapital)
		if err != nil || !ok {
			t.Fatalf("risk capital document: ok=%v err=%v", ok, err)
		}
		return rev
	}
	stored := func() StateFileV1 {
		t.Helper()
		doc, ok, err := loadRiskCapitalDocumentForTest(t, st)
		if err != nil || !ok {
			t.Fatalf("stored state: ok=%v err=%v", ok, err)
		}
		return doc.State
	}
	// read is one account read a minute after the last: every clock moves.
	read := func(equity, mark float64) {
		t.Helper()
		*now = now.Add(persistEvery + time.Second)
		day := now.UTC().Format("2006-01-02")
		st.state.LastEquityBase, st.state.LastEquityAsOf = equity, *now
		st.state.DailyEquity = map[string]float64{day: equity}
		st.state.DailyValuation = map[string]rpc.ReconRuntimeValuation{day: {AsOf: *now, EquityBase: equity,
			Currencies: map[string]rpc.ReconNativeValuation{"USD": {Equity: equity, FXRate: 1, FXObservedAt: *now}},
			Positions:  []rpc.ReconPositionValuation{{ConID: 1, Currency: "USD", ObservedAt: *now}}}}
		st.state.OwnerSleeve = &MandateOwnerSleeveStateV1{Version: 1, Seeded: true, MachinePnL: mark, LastAt: *now}
		if err := st.persistLocked(false); err != nil {
			t.Fatal(err)
		}
	}
	read(241000, 10)
	start, at := revision(), *now
	for range 3 {
		read(241000, 10)
	}
	if got := revision(); got != start {
		t.Fatalf("three repeats of one reading took the document from revision %d to %d", start, got)
	}
	if s := stored(); s.LastEquityBase != 241000 || !s.LastEquityAsOf.Equal(at) {
		t.Fatalf("a restart reads %v as of %s, want the unchanged reading as first saved", s.LastEquityBase, s.LastEquityAsOf)
	}
	// A figure moved, though not the equity: the sleeve's machine result.
	read(241000, 11)
	if got := revision(); got != start+1 {
		t.Fatalf("a changed sleeve result was not committed: revision %d, want %d", got, start+1)
	}
	read(240500, 11)
	if s := stored(); s.LastEquityBase != 240500 || !s.LastEquityAsOf.Equal(*now) {
		t.Fatalf("a restart reads %v as of %s, want the changed equity at once", s.LastEquityBase, s.LastEquityAsOf)
	}
	// Repeats again: the clocks are committed once five minutes have passed.
	last := revision()
	for range 4 {
		read(240500, 11)
	}
	if got := revision(); got != last {
		t.Fatalf("a repeat was committed before five minutes: revision %d, want %d", got, last)
	}
	read(240500, 11)
	if got := revision(); got != last+1 {
		t.Fatalf("after five minutes the reading's time was not committed: revision %d, want %d", got, last+1)
	}
	if s := stored(); !s.LastEquityAsOf.Equal(*now) {
		t.Fatalf("stored reading is as of %s, want %s", s.LastEquityAsOf, *now)
	}
}

// The state is compared once a minute however often the account is read, and
// a figure that changes in between is committed within that minute.
func TestRiskCapitalRepeatIsComparedOnceAMinute(t *testing.T) {
	st, _, now := recoveryStore(t)
	st.mu.Lock()
	defer st.mu.Unlock()
	if err := st.persistLocked(true); err != nil {
		t.Fatal(err)
	}
	*now = now.Add(persistEvery + time.Second)
	looked := *now
	for range 50 {
		if err := st.persistLocked(false); err != nil {
			t.Fatal(err)
		}
		if !st.repeatSeenAt.Equal(looked) {
			t.Fatalf("the state was compared again at %s, %s after the last look", st.repeatSeenAt, st.repeatSeenAt.Sub(looked))
		}
		*now = now.Add(time.Second)
	}
	st.state.LastEquityBase = 238000
	*now = looked.Add(persistEvery)
	if err := st.persistLocked(false); err != nil {
		t.Fatal(err)
	}
	if st.committed.State.LastEquityBase != 238000 {
		t.Fatal("a changed equity was not committed within a minute of the last look")
	}
}

// BenchmarkRiskCapitalAccountRead is an account read that repeats the last
// one, on a state with 45 days of valuations.
func BenchmarkRiskCapitalAccountRead(b *testing.B) {
	now := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	st := &Store{now: func() time.Time { return now }}
	st.state = StateFileV1{Version: StateVer, DailyEquity: map[string]float64{}, DailyValuation: map[string]rpc.ReconRuntimeValuation{}}
	for d := range 45 {
		day := now.AddDate(0, 0, -d)
		v := rpc.ReconRuntimeValuation{AsOf: day, EquityBase: 1, Currencies: map[string]rpc.ReconNativeValuation{"USD": {Equity: 1, FXRate: 1}}}
		for c := range 15 {
			v.Positions = append(v.Positions, rpc.ReconPositionValuation{ConID: int64(c + 1), Currency: "USD", AssetClass: "STK", ObservedAt: day})
		}
		st.state.DailyEquity[day.Format(time.DateOnly)], st.state.DailyValuation[day.Format(time.DateOnly)] = 1, v
	}
	st.committed = cloneRiskCapitalDocument(st.sqliteDocumentLocked())
	raw, _ := json.Marshal(st.committed)
	b.Run("compare", func(b *testing.B) {
		b.ReportMetric(float64(len(raw))/1000, "KB-state")
		for b.Loop() {
			st.repeatsCommittedLocked()
		}
	})
	b.Run("read", func(b *testing.B) {
		for b.Loop() {
			st.repeatStandsLocked()
		}
	})
}

// An orderly stop commits what the pace held back, the reading's time
// included, and writes nothing when nothing was held back.
func TestRiskCapitalOrderlyStopCommitsTheHeldReading(t *testing.T) {
	st, _, now := recoveryStore(t)
	if err := st.SaveUnsaved(); err != nil {
		t.Fatal(err)
	}
	before, _, _ := loadRiskCapitalRevisionForTest(t, st)
	st.mu.Lock()
	*now = now.Add(20 * time.Second)
	st.state.LastEquityBase, st.state.LastEquityAsOf = 239000, *now
	err := st.persistLocked(false)
	st.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if held, _, _ := loadRiskCapitalRevisionForTest(t, st); held != before {
		t.Fatalf("the test needs a held reading: revision %d, want %d", held, before)
	}
	for range 2 {
		if err := st.SaveUnsaved(); err != nil {
			t.Fatal(err)
		}
	}
	after, doc, _ := loadRiskCapitalRevisionForTest(t, st)
	if after != before+1 || doc.State.LastEquityBase != 239000 || !doc.State.LastEquityAsOf.Equal(*now) {
		t.Fatalf("after the stop: revision %d (want %d), equity %v as of %s", after, before+1, doc.State.LastEquityBase, doc.State.LastEquityAsOf)
	}
}

func loadRiskCapitalRevisionForTest(t *testing.T, st *Store) (int64, SQLiteDocument, bool) {
	t.Helper()
	revision, _, ok, err := st.core.StateDocumentDigest(t.Context(), st.scopeKey, stateio.StateKindRiskCapital)
	if err != nil {
		t.Fatal(err)
	}
	doc, _, err := loadRiskCapitalDocumentForTest(t, st)
	if err != nil {
		t.Fatal(err)
	}
	return revision, doc, ok
}

func loadRiskCapitalDocumentForTest(t *testing.T, st *Store) (SQLiteDocument, bool, error) {
	t.Helper()
	doc, ok, err := st.core.GetStateDocument(t.Context(), st.scopeKey, stateio.StateKindRiskCapital)
	if err != nil || !ok {
		return SQLiteDocument{}, ok, err
	}
	var out SQLiteDocument
	err = stateio.DecodeStrictJSON(doc.JSON, &out)
	return out, true, err
}
