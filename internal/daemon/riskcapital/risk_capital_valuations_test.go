// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

const valuationTestDays = 45

func syntheticValuation(at time.Time, equity float64) rpc.ReconRuntimeValuation {
	v := rpc.ReconRuntimeValuation{AsOf: at, BaseCurrency: "EUR", EquityBase: equity,
		Currencies: map[string]rpc.ReconNativeValuation{"USD": {StockValueReported: "1000.00", Equity: equity, FXRate: 0.9, FXObservedAt: at}}}
	for i := range 5 {
		v.Positions = append(v.Positions, rpc.ReconPositionValuation{ConID: int64(1000 + i), Currency: "USD", AssetClass: "STK",
			Quantity: 10, Multiplier: 1, MarketValue: 1234.56, Mark: 123.456, ObservedAt: at})
	}
	return v
}

// agedStore holds 45 days of valuations, of which statements reach all but the
// last two, and one saved minute.
func agedStore(t *testing.T) (*Store, *risk.Constitution, *time.Time) {
	t.Helper()
	st, c, now := recoveryStore(t)
	st.mu.Lock()
	st.state.DailyValuation = map[string]rpc.ReconRuntimeValuation{}
	for i := range valuationTestDays {
		at := now.AddDate(0, 0, -i)
		st.state.DailyEquity[at.Format(time.DateOnly)] = 240000
		st.state.DailyValuation[at.Format(time.DateOnly)] = syntheticValuation(at, 240000)
	}
	st.state.StatementCoverageTo = now.AddDate(0, 0, -2)
	st.state.Overrides = []rpc.OverrideRecord{{Control: "capital.max_unreconciled_days", Active: true, GrantedAt: *now, ExpiresAt: now.Add(24 * time.Hour)}}
	err := st.persistLocked(true)
	st.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	return st, c, now
}

func (st *Store) minute(t *testing.T, c *risk.Constitution, now *time.Time, equity float64) {
	t.Helper()
	*now = now.Add(persistEvery + time.Second)
	v := syntheticValuation(*now, equity)
	st.ObserveWithValuation(equity, MandatePnLReading{}, *now, c, testLiveObserveScope, true, &v)
}

func savedSizes(t *testing.T, st *Store) (commits int64, bytes map[string]int64) {
	t.Helper()
	work, err := st.core.WorkCounts(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	bytes = map[string]int64{}
	for _, d := range work.Documents {
		bytes[d.Kind] = d.Bytes
	}
	return work.Commits, bytes
}

// A minute that moves the account value saves the figures an order is judged
// on and the valuations a statement can still be compared with, not every
// valuation of the past weeks.
func TestAMovingAccountDoesNotSaveSettledValuations(t *testing.T) {
	st, c, now := agedStore(t)
	before, _ := savedSizes(t, st)
	for i := range 5 {
		st.minute(t, c, now, 240100+float64(i))
	}
	commits, bytes := savedSizes(t, st)
	t.Logf("one minute saves %d bytes", bytes[stateio.StateKindRiskCapital])
	if commits-before != 5 {
		t.Errorf("five moving minutes took %d commits, want 5", commits-before)
	}
	doc, _, err := loadRiskCapitalDocumentForTest(t, st)
	if err != nil {
		t.Fatal(err)
	}
	if doc.State.LastEquityBase != 240104 || !doc.State.LastEquityAsOf.Equal(*now) {
		t.Errorf("the disk has equity %v as of %s, want the last minute's", doc.State.LastEquityBase, doc.State.LastEquityAsOf)
	}
	if n := len(doc.State.DailyValuation); n > 10 {
		t.Errorf("each minute saves %d days of valuations, want the ten a statement may still name", n)
	}
}

// reopened is a start on the same database.
func reopened(t *testing.T, st *Store) *Store {
	t.Helper()
	again := &Store{now: st.now}
	if err := again.BindCore(t.Context(), st.core); err != nil {
		t.Fatal(err)
	}
	again.mu.Lock()
	defer again.mu.Unlock()
	if err := again.selectScopeLocked(testLiveObserveScope); err != nil {
		t.Fatal(err)
	}
	return again
}

func sameState(t *testing.T, when string, got, want StateFileV1) {
	t.Helper()
	g, _ := json.Marshal(got)
	w, _ := json.Marshal(want)
	if string(g) != string(w) {
		t.Fatalf("%s the state reads\n%s\nwant\n%s", when, g, w)
	}
}

// A start reads the state exactly as it was saved, settled days included, and
// the document they are in is written when a day joins it, not each minute.
func TestAStartReadsTheSettledValuationsBack(t *testing.T) {
	st, c, now := agedStore(t)
	st.minute(t, c, now, 240100)
	if n := len(st.state.DailyValuation); n != valuationTestDays {
		t.Fatalf("the running store holds %d days, want all %d", n, valuationTestDays)
	}
	sameState(t, "after a crash", reopened(t, st).state, st.state)

	settled := st.settled.revision
	for i := range 5 {
		st.minute(t, c, now, 240200+float64(i))
	}
	if st.settled.revision != settled {
		t.Fatalf("moving minutes took the settled days from revision %d to %d", settled, st.settled.revision)
	}
	// The next statement reaches one day further: that day moves over with it.
	st.mu.Lock()
	st.state.StatementCoverageTo = st.state.StatementCoverageTo.AddDate(0, 0, 1)
	before, _ := savedSizes(t, st)
	err := st.persistLocked(true)
	st.mu.Unlock()
	if err != nil {
		t.Fatal(err)
	}
	if commits, _ := savedSizes(t, st); commits != before+1 || st.settled.revision != settled+1 {
		t.Fatalf("a day that settled took %d commits and revision %d, want one commit and %d", commits-before, st.settled.revision, settled+1)
	}
	again := reopened(t, st)
	sameState(t, "after a day settled", again.state, st.state)
	// Nor does a start write them again.
	again.minute(t, c, now, 240300)
	if again.settled.revision != settled+1 {
		t.Fatalf("a start wrote the settled days again, revision %d", again.settled.revision)
	}
}

// A day that cannot be moved moves nothing: the capital document still has it.
func TestASettledDayMovesWholeOrNotAtAll(t *testing.T) {
	st, _, _ := agedStore(t)
	want := reopened(t, st).state
	st.mu.Lock()
	st.state.StatementCoverageTo = st.state.StatementCoverageTo.AddDate(0, 0, 1)
	st.state.LastEquityBase = 1
	st.settled.revision-- // the write of the settled days conflicts
	err := st.persistLocked(true)
	st.mu.Unlock()
	if err == nil {
		t.Fatal("the conflict was not reported")
	}
	sameState(t, "the running store after the conflict", st.state, want)
	sameState(t, "a start after the conflict", reopened(t, st).state, want)
}

// The build before reads the capital document alone. All that an order is
// judged on is in it, and so is every valuation the next statement can name.
// What that build saves is then read back with the settled days.
func TestTheBuildBeforeReadsEveryFactAnOrderIsJudgedOn(t *testing.T) {
	st, c, now := agedStore(t)
	st.minute(t, c, now, 240100)
	stored, ok, err := st.core.GetStateDocument(t.Context(), st.scopeKey, stateio.StateKindRiskCapital)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	var alone SQLiteDocument
	if err := json.Unmarshal(stored.JSON, &alone); err != nil {
		t.Fatal(err)
	}
	without := st.state
	without.DailyValuation = nil
	got := alone.State
	got.DailyValuation = nil
	sameState(t, "the capital document alone", got, without)
	reached := st.state.StatementCoverageTo.UTC().AddDate(0, 0, -openValuationDays).Format(time.DateOnly)
	for day, sample := range st.state.DailyValuation {
		if kept, ok := alone.State.DailyValuation[day]; day >= reached && (!ok || !reflect.DeepEqual(kept.Positions, sample.Positions)) {
			t.Errorf("the capital document lacks %s, which a statement can still name", day)
		}
	}

	// The build before saves what it read, a new peak with it.
	alone.State.AdjustedPeakBase, alone.State.LastEquityBase = 270000, 270000
	raw, err := json.Marshal(alone)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.core.SaveStateDocument(t.Context(), time.Time{}, corestore.StateDocumentCAS{
		ScopeKey: st.scopeKey, Kind: stateio.StateKindRiskCapital, ExpectedRevision: stored.Revision, JSON: raw,
	}); err != nil {
		t.Fatal(err)
	}
	again := reopened(t, st)
	if again.state.AdjustedPeakBase != 270000 || again.state.LastEquityBase != 270000 || !again.state.BlockLatched ||
		len(again.state.Overrides) != 1 || len(again.state.DailyValuation) != valuationTestDays {
		t.Fatalf("after the build before: peak %v, equity %v, latched %v, %d overrides, %d valuations", again.state.AdjustedPeakBase,
			again.state.LastEquityBase, again.state.BlockLatched, len(again.state.Overrides), len(again.state.DailyValuation))
	}
}
