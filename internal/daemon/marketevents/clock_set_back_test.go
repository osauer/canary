// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// rewriteStateDocument replaces a stored document with an edited copy.
func rewriteStateDocument(t *testing.T, store *corestore.Store, scope, kind string, edit func(string) string) {
	t.Helper()
	doc, ok, err := store.GetStateDocument(t.Context(), scope, kind)
	if err != nil || !ok {
		t.Fatalf("read %s: ok=%v err=%v", kind, ok, err)
	}
	edited := edit(string(doc.JSON))
	if edited == string(doc.JSON) || !json.Valid([]byte(edited)) {
		t.Fatalf("the edit of %s changed nothing or left no JSON", kind)
	}
	if _, err := store.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{
		ScopeKey: scope, Kind: kind, ExpectedRevision: doc.Revision, JSON: []byte(edited),
	}); err != nil {
		t.Fatal(err)
	}
}

func replaceAllIn(old, replacement string) func(string) string {
	return func(doc string) string { return strings.ReplaceAll(doc, old, replacement) }
}

// borrowFeeHistoryFixture writes the TWS borrow-fee history through its real
// reader under a clock of the test's choosing.
type borrowFeeHistoryFixture struct {
	now     time.Time
	fail    bool
	fetches int
	cache   *Cache
}

func newBorrowFeeHistoryFixture(at time.Time) *borrowFeeHistoryFixture {
	f := &borrowFeeHistoryFixture{now: at}
	f.cache = New(Options{
		Now: func() time.Time { return f.now },
		StreamHealth: func(stateio.BrokerScope, ibkr.PortfolioStreamHealth, time.Time) string {
			return alertshadow.OrderIntegrityHealthCurrent
		},
		PositionsInScope: func([]*ibkr.RawPosition, stateio.BrokerScope) bool { return true },
		Sources: Sources{
			Positions: func() ([]*ibkr.RawPosition, ibkr.PortfolioStreamHealth, error) {
				var book []*ibkr.RawPosition
				for i, symbol := range []string{"SYNA", "SYNB", "SYNC"} {
					book = append(book, &ibkr.RawPosition{Account: "DU123", Position: -50, Contract: ibkr.Contract{
						ConID: 910010 + i, Symbol: symbol, SecType: "STK", Currency: "USD", Exchange: "SMART",
					}})
				}
				return book, ibkr.PortfolioStreamHealth{Account: "DU123", InitialCompletedAt: f.now}, nil
			},
			HistoricalFeeRates: func(context.Context, ibkr.Contract, int, time.Duration) ([]ibkr.HistoricalBar, error) {
				f.fetches++
				if f.fail {
					return nil, context.DeadlineExceeded
				}
				session, _, _ := marketcal.LastCompletedSession(f.now, marketcal.MarketUSEquity)
				return []ibkr.HistoricalBar{{Date: strings.ReplaceAll(session.Date, "-", ""), Close: 0.25}}, nil
			},
		},
	})
	return f
}

func (f *borrowFeeHistoryFixture) read(t *testing.T, at time.Time, symbol string) rpc.MarketEventBorrowFeeCoverage {
	t.Helper()
	f.now = at
	rows, _ := f.cache.heldShortFeeRateCoverage(t.Context(), []string{symbol}, nil,
		func() stateio.BrokerScope { return stateio.BrokerScope{Account: "DU123", Mode: rpc.AccountModePaper} }, at, rpc.SourceHealth{})
	if len(rows) != 1 || rows[0].Symbol != symbol {
		t.Fatalf("%s rows = %+v", symbol, rows)
	}
	return rows[0]
}

// seedBorrowFeeHistory leaves SYNA read before the restart, SYNB read after
// it, and SYNC with a fee from the day before whose next read failed after it.
func seedBorrowFeeHistory(t *testing.T, store *corestore.Store, restart time.Time) {
	t.Helper()
	f := newBorrowFeeHistoryFixture(restart.Add(-24 * time.Hour))
	if err := f.cache.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	f.read(t, restart.Add(-24*time.Hour), "SYNC")
	f.read(t, restart.Add(-10*time.Minute), "SYNA")
	f.read(t, restart.Add(2*time.Minute), "SYNB")
	f.fail = true
	f.read(t, restart.Add(2*time.Minute), "SYNC")
	if f.fetches != 4 {
		t.Fatalf("the fixture made %d reads, want 4", f.fetches)
	}
}

// borrowFeeHistoryRestart is a Wednesday evening in New York, after the close.
var borrowFeeHistoryRestart = time.Date(2026, 9, 23, 22, 0, 0, 0, time.UTC)

// A fee read after now is dropped and asked for again, but not before TWS
// takes the same historical request again: when the read before the restart
// really was is unknown.
func TestBorrowFeeHistoryDatedInTheFutureIsDropped(t *testing.T) {
	t.Parallel()
	restart := borrowFeeHistoryRestart
	store := openMarketTestCoreStore(t)
	seedBorrowFeeHistory(t, store, restart)

	f := newBorrowFeeHistoryFixture(restart)
	if err := f.cache.UseCoreStore(store); err != nil {
		t.Fatalf("a borrow fee from the future stopped the load: %v", err)
	}
	var kept []string
	for _, record := range f.cache.borrowFeeFallback.LastGood {
		kept = append(kept, record.Contract.Symbol)
	}
	slices.Sort(kept)
	if !slices.Equal(kept, []string{"SYNA", "SYNC"}) {
		t.Fatalf("fees kept = %v, want the two read before the restart", kept)
	}

	for _, wait := range []time.Duration{0, 14 * time.Second} {
		if row := f.read(t, restart.Add(wait), "SYNB"); row.FeeRate != nil {
			t.Fatalf("a fee from the future was served: %+v", row)
		}
		if row := f.read(t, restart.Add(wait), "SYNC"); row.FeeRate == nil || row.Status != rpc.BorrowFeeCoverageStale {
			t.Fatalf("the fee from the day before was lost: %+v", row)
		}
	}
	if f.fetches != 0 {
		t.Fatalf("%d requests inside the 15 seconds TWS wants between identical ones", f.fetches)
	}
	for _, symbol := range []string{"SYNB", "SYNC"} {
		if row := f.read(t, restart.Add(15*time.Second), symbol); row.FeeRate == nil || row.LastFailure != nil {
			t.Fatalf("%s was not read again: %+v", symbol, row)
		}
	}
	if f.fetches != 2 {
		t.Fatalf("%d requests after the wait, want one per name", f.fetches)
	}

	// What was written back is a history the next start accepts.
	again := newBorrowFeeHistoryFixture(f.now)
	if err := again.cache.UseCoreStore(store); err != nil || len(again.cache.borrowFeeFallback.LastGood) != 3 {
		t.Fatalf("the rewritten history: %v, %d fees", err, len(again.cache.borrowFeeFallback.LastGood))
	}
}

func TestBrokenBorrowFeeHistoryIsRefused(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		edit func(string) string
		want string
	}{
		"negative fees":            {replaceAllIn(`"fee_rate":0.25`, `"fee_rate":-0.25`), "invalid TWS borrow-fee record"},
		"keys that are no digests": {replaceAllIn(`":{"outcome"`, `x":{"outcome"`), "TWS borrow-fee record without attempt"},
		"unknown version":          {replaceAllIn(`"version":3`, `"version":9`), "invalid TWS borrow-fee envelope"},
	} {
		store := openMarketTestCoreStore(t)
		f := newBorrowFeeHistoryFixture(borrowFeeHistoryRestart.Add(2 * time.Minute))
		if err := f.cache.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
		f.read(t, f.now, "SYNB")
		rewriteStateDocument(t, store, feeRateScope, feeRateStateKind, tc.edit)
		if err := newBorrowFeeHistoryFixture(borrowFeeHistoryRestart).cache.UseCoreStore(store); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s from the future: %v, want %q", name, err, tc.want)
		}
	}
}

// A clock set back while the daemon runs leaves the exchange lists in memory
// dated after now. They are not current then: the source is asked, and if it
// does not answer the list is marked stale.
func TestExchangeListsAreAskedForAfterTheClockIsSetBackWhileRunning(t *testing.T) {
	fetched := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	requests := 0
	now := fetched
	newCache := func() *Cache {
		c := New(Options{Now: func() time.Time { return now }, Sources: Sources{
			RegSHO: func(context.Context, time.Time) (RegSHOEntry, error) {
				requests++
				return RegSHOEntry{}, errors.New("synthetic outage")
			},
			Halts: func(context.Context) (HaltsEntry, error) {
				requests++
				return HaltsEntry{}, errors.New("synthetic outage")
			},
		}})
		c.regSHO = RegSHOEntry{FetchedAt: fetched, AsOf: fetched, SourceURL: "synthetic", Symbols: map[string]RegSHORecord{"SYNA": {Symbol: "SYNA"}}}
		c.halts = HaltsEntry{FetchedAt: fetched, AsOf: fetched, SourceURL: "synthetic", Records: []haltRecord{{Symbol: "SYNA", HaltedAt: fetched, ReasonCode: "T1"}}}
		return c
	}
	for name, load := range map[string]func(*Cache, time.Time) rpc.SourceHealth{
		"short-sale list": func(c *Cache, at time.Time) rpc.SourceHealth {
			_, health, _ := c.loadRegSHO(t.Context(), at)
			return health
		},
		"trading halts": func(c *Cache, at time.Time) rpc.SourceHealth {
			_, health, _ := c.loadHalts(t.Context(), at)
			return health
		},
	} {
		t.Run(name, func(t *testing.T) {
			requests, now = 0, fetched
			c := newCache()
			// A read that began before another one stored the list uses it.
			if health := load(c, fetched.Add(-time.Second)); health.Status != rpc.SourceStatusOK || requests != 0 {
				t.Fatalf("current list: %+v after %d requests", health, requests)
			}
			now = fetched.Add(-time.Hour)
			if health := load(c, now); health.Status != rpc.SourceStatusStale || requests == 0 {
				t.Fatalf("list from the future: %+v after %d requests, want it asked for and stale", health, requests)
			}
		})
	}
}

// The lists of the minutes the clock was set back by are dropped at start.
func TestExchangeListsDatedInTheFutureAreDropped(t *testing.T) {
	t.Parallel()
	restart := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name    string
		fetched time.Time
		dropped int
	}{{"before the restart", restart.Add(-time.Minute), 0}, {"after the restart", restart.Add(2 * time.Minute), 2}} {
		store := openMarketTestCoreStore(t)
		open := func(at time.Time) *Cache {
			c := New(Options{Now: func() time.Time { return at }})
			if err := c.UseCoreStore(store); err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			return c
		}
		before := open(tc.fetched)
		if err := errors.Join(
			before.persistRegSHO(t.Context(), RegSHOEntry{FetchedAt: tc.fetched, AsOf: tc.fetched, SourceURL: "synthetic", Symbols: map[string]RegSHORecord{"SYNA": {Symbol: "SYNA"}}}),
			before.persistHalts(t.Context(), HaltsEntry{FetchedAt: tc.fetched, AsOf: tc.fetched, SourceURL: "synthetic", Records: []haltRecord{{Symbol: "SYNA", HaltedAt: tc.fetched, ReasonCode: "T1"}}}),
		); err != nil {
			t.Fatal(err)
		}
		after := open(restart)
		if _, lists := after.FromFuture(); lists != tc.dropped || (len(after.regSHO.Symbols) == 0) != (tc.dropped > 0) || (len(after.halts.Records) == 0) != (tc.dropped > 0) {
			t.Errorf("%s: %d lists dropped, want %d", tc.name, lists, tc.dropped)
		}
	}
}
