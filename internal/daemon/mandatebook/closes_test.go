// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// steadySession is a broker session that never changes.
type steadySession struct{}

func (steadySession) Capture() (broker.SessionBinding, bool) { return broker.SessionBinding{}, true }
func (steadySession) Current(broker.SessionBinding) bool     { return true }

// The session budget is read, checked and written under one lock, so however
// many callers ask at once, one attempt is due. The race detector reads every
// other entry beside it.
func TestMandateHistoryStoreGrantsOneAttemptAtOnce(t *testing.T) {
	now := time.Date(2026, 10, 16, 22, 0, 0, 0, time.UTC)
	core := openMarketTestCoreStore(t)
	access := StoreAccess{Core: core, Warnf: func(string, ...any) {}, Infof: func(string, ...any) {}}
	need := BindNeed(SeriesNeed{Key: "u:SYNX", Contract: rpc.ContractParams{Symbol: "SYNX", SecType: "STK", Currency: "USD"}, Market: marketcal.MarketUSEquity})
	other := BindNeed(SeriesNeed{Key: "u:SYNY", Contract: rpc.ContractParams{ConID: 7, Symbol: "SYNY", SecType: "STK", Currency: "USD"}})
	last, _, _ := LastSessions(now, marketcal.MarketUSEquity)
	var st CloseStore
	var due atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if completed, ok := st.Begin(context.Background(), access, steadySession{}, need, now); ok {
				if completed != last {
					t.Errorf("the attempt is for %s, want %s", completed, last)
				}
				due.Add(1)
			}
		})
		wg.Go(func() {
			st.Request(now, other)
			_ = st.Requests(now)
			_ = st.Save(context.Background(), access, &CloseSeries{Version: SeriesVersion, Key: other.Key, Contract: other.Contract, Dates: []string{last}, Closes: []float64{100}, FetchedAt: now})
			_ = st.ForNeed(context.Background(), access, other)
			_ = st.AgreedFor(other)
			st.Fail(context.Background(), access, other, now, errors.New("synthetic unavailable"))
			_, _ = st.Failure(access, other.Key)
			st.Served(context.Background(), access, other)
		})
	}
	wg.Wait()
	if due.Load() != 1 {
		t.Fatalf("%d attempts due at once, want 1", due.Load())
	}
	st.Finish(context.Background(), access, need, last)
	if _, ok := st.Begin(context.Background(), access, steadySession{}, need, now.Add(ReadRetryAfter-time.Second)); ok {
		t.Fatal("a failed attempt was retried before its time")
	}
	if _, ok := st.Begin(context.Background(), access, steadySession{}, need, now.Add(ReadRetryAfter)); !ok {
		t.Fatal("a failed attempt was not retried")
	}
}

// A series read from daemon.db keeps the revision it was stored at, under the
// key it was found by, so the next write replaces that document and no other.
func TestASeriesKeepsTheRevisionItWasStoredAt(t *testing.T) {
	now := time.Date(2026, 10, 16, 22, 0, 0, 0, time.UTC)
	core := openMarketTestCoreStore(t)
	access := StoreAccess{Core: core, Warnf: func(string, ...any) {}, Infof: func(string, ...any) {}}
	last, previous, _ := LastSessions(now, marketcal.MarketUSEquity)
	old := CloseSeries{Version: SeriesVersion, Key: "u:SYNX", Contract: rpc.ContractParams{Symbol: "SYNX", SecType: "STK", Currency: "USD"}, Dates: []string{previous, last}, Closes: []float64{99, 100}, FetchedAt: now}
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	doc, err := core.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{ScopeKey: SeriesScopeKey(old.Key), Kind: SeriesStateKind, JSON: raw})
	if err != nil {
		t.Fatal(err)
	}
	var st CloseStore
	if got := st.Get(t.Context(), access, old.Key); got == nil || st.revisions[old.Key] != doc.Revision {
		t.Fatalf("series %+v at revision %d, want the stored one at %d", got, st.revisions[old.Key], doc.Revision)
	}
	need := BindNeed(SeriesNeed{Key: old.Key, Contract: old.Contract})
	fresh := old
	fresh.Key, fresh.Closes = need.Key, []float64{99, 120}
	if err := st.Save(t.Context(), access, &fresh); err != nil {
		t.Fatal(err)
	}
	var again CloseStore // a daemon restart
	if got := again.ForNeed(t.Context(), access, need); got == nil || got.Closes[1] != 120 || again.revisions[need.Key] == 0 {
		t.Fatalf("series %+v at revision %d, want the fresh one with its revision", got, again.revisions[need.Key])
	}
}

// An older build could keep the bar of a session still open at its read. Such a
// document is served without that bar, or not at all when it holds nothing
// else, and either way the store knows the revision the next write replaces.
func TestAnIncompleteSeriesKeepsItsRevisionToo(t *testing.T) {
	fetched := time.Date(2026, 10, 19, 15, 0, 0, 0, time.UTC) // Monday, during the US session
	for _, tc := range []struct {
		name   string
		dates  []string
		closes []float64
		kept   int
	}{
		{"mixed", []string{"2026-10-16", "2026-10-19"}, []float64{99, 100}, 1},
		{"only-incomplete", []string{"2026-10-19"}, []float64{100}, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			core := openMarketTestCoreStore(t)
			access := StoreAccess{Core: core, Warnf: func(string, ...any) {}, Infof: func(string, ...any) {}}
			old := CloseSeries{Version: SeriesVersion, Key: "u:SYNX", Contract: rpc.ContractParams{Symbol: "SYNX", SecType: "STK", Currency: "USD"}, Dates: tc.dates, Closes: tc.closes, FetchedAt: fetched}
			raw, err := json.Marshal(old)
			if err != nil {
				t.Fatal(err)
			}
			doc, err := core.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{ScopeKey: SeriesScopeKey(old.Key), Kind: SeriesStateKind, JSON: raw})
			if err != nil {
				t.Fatal(err)
			}
			var st CloseStore
			got := st.Get(t.Context(), access, old.Key)
			if tc.kept == 0 && got != nil || tc.kept > 0 && (got == nil || len(got.Dates) != tc.kept) {
				t.Fatalf("served %+v, want %d completed closes", got, tc.kept)
			}
			if st.revisions[old.Key] != doc.Revision {
				t.Fatalf("revision %d, want the stored %d", st.revisions[old.Key], doc.Revision)
			}
		})
	}
}
