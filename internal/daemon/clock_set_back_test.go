// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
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

// A rate stamped after now is what a clock set back leaves behind, not
// corruption: it is not served, the others are, and a broken document is
// still refused.
func TestFXRatesDatedInTheFutureAreDropped(t *testing.T) {
	t.Parallel()
	restart := time.Date(2026, 9, 23, 14, 0, 0, 0, time.UTC)
	seed := func(t *testing.T) *corestore.Store {
		store := openMarketTestCoreStore(t)
		now := restart.Add(-10 * time.Minute)
		cache := newFXRateCache()
		cache.now = func() time.Time { return now }
		if err := cache.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
		cache.put("EUR", "USD", 0.86)
		now = restart.Add(2 * time.Minute)
		cache.put("EUR", "GBP", 1.15)
		return store
	}
	attach := func(store *corestore.Store) (*fxRateCache, error) {
		cache := newFXRateCache()
		cache.now = func() time.Time { return restart }
		return cache, cache.UseCoreStore(store)
	}

	cache, err := attach(seed(t))
	if err != nil {
		t.Fatalf("a rate from the future stopped the load: %v", err)
	}
	if rate, _, ok := cache.get("EUR", "USD", fxCacheTTL); !ok || rate != 0.86 {
		t.Fatalf("the earlier rate was lost with the future one: %v %v", rate, ok)
	}
	if rate, _, ok := cache.get("EUR", "GBP", fxCacheTTL); ok {
		t.Fatalf("a rate from the future was served: %v", rate)
	}
	cache.put("EUR", "GBP", 1.16)
	if again, err := attach(cache.store.authority); err != nil || cache.persistFailing || again.rates["EUR/GBP"].rate != 1.16 {
		t.Fatalf("the rate asked for again was not stored: %v", err)
	}

	for name, tc := range map[string]struct {
		edit func(string) string
		want string
	}{
		"future row with a bad key":       {replaceAllIn("EUR/GBP", "eur/GBP"), "invalid FX rate row"},
		"future row with a negative rate": {replaceAllIn("1.15", "-1.15"), "invalid FX rate row"},
		"unknown version":                 {replaceAllIn(`"version":1`, `"version":9`), "invalid FX rate version 9"},
	} {
		store := seed(t)
		rewriteStateDocument(t, store, fxAuthorityScope, fxStateKind, tc.edit)
		if _, err := attach(store); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}

// borrowFeeHistoryFixture writes the TWS borrow-fee history through its real
// reader under a clock of the test's choosing.
type borrowFeeHistoryFixture struct {
	now     time.Time
	fail    bool
	fetches int
	cache   *marketEventCache
}

func newBorrowFeeHistoryFixture(at time.Time) *borrowFeeHistoryFixture {
	f := &borrowFeeHistoryFixture{now: at}
	c := newMarketEventCache(func() time.Time { return f.now })
	c.readCachedPositions = func() ([]*ibkr.RawPosition, ibkr.PortfolioStreamHealth, error) {
		var book []*ibkr.RawPosition
		for i, symbol := range []string{"SYNA", "SYNB", "SYNC"} {
			book = append(book, &ibkr.RawPosition{Account: "DU123", Position: -50, Contract: ibkr.Contract{
				ConID: 910010 + i, Symbol: symbol, SecType: "STK", Currency: "USD", Exchange: "SMART",
			}})
		}
		return syntheticPortfolioStream(book, f.now)()
	}
	c.fetchHistoricalFeeRates = func(context.Context, ibkr.Contract, int, time.Duration) ([]ibkr.HistoricalBar, error) {
		f.fetches++
		if f.fail {
			return nil, context.DeadlineExceeded
		}
		session, _, _ := regimecore.LastCompletedMarketSession(f.now, marketcal.MarketUSEquity)
		return []ibkr.HistoricalBar{{Date: strings.ReplaceAll(session, "-", ""), Close: 0.25}}, nil
	}
	f.cache = c
	return f
}

func (f *borrowFeeHistoryFixture) read(t *testing.T, at time.Time, symbol string) rpc.MarketEventBorrowFeeCoverage {
	t.Helper()
	f.now = at
	rows, _ := f.cache.heldShortFeeRateCoverage(t.Context(), []string{symbol}, nil,
		func() stateio.BrokerScope { return borrowHealthScope }, at, rpc.SourceHealth{})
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
		rewriteStateDocument(t, store, marketEventFeeRateScope, marketEventFeeRateStateKind, tc.edit)
		if err := newBorrowFeeHistoryFixture(borrowFeeHistoryRestart).cache.UseCoreStore(store); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s from the future: %v, want %q", name, err, tc.want)
		}
	}
}

// The clock is set back two minutes and the daemon restarts: every market
// document written in those two minutes is dated in the future. The daemon
// opens its store, says so once without naming a holding, and serves none of
// it.
func TestDaemonOpensItsStoreAfterTheClockIsSetBack(t *testing.T) {
	dir := shortTempDir(t)
	t.Setenv("XDG_STATE_HOME", dir)
	t.Setenv("XDG_CACHE_HOME", dir)
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":{"announcement":"Earnings announcement* for SYNTH: Feb 2, 2099"},"message":null,"status":{"rCode":200}}`)
	}))
	defer source.Close()

	open := func(log *bytes.Buffer) *Server {
		t.Helper()
		srv := New(Options{
			Config:     &config.Resolved{Gateway: config.Gateway{Host: "127.0.0.1", Port: new(4002), ClientID: new(99)}},
			SocketPath: filepath.Join(dir, "ibkrd.sock"), Version: "test",
			Logger: NewLogger(log, "info"), StateDatabasePath: filepath.Join(dir, "daemon.db"), DisableMacroSources: true,
		})
		if err := srv.openCoreStore(t.Context()); err != nil {
			t.Fatalf("open the store: %v", err)
		}
		return srv
	}

	var before bytes.Buffer
	srv := open(&before)
	later := time.Now().UTC().Add(2 * time.Minute)
	clock := func() time.Time { return later }
	srv.marketCaches.fxRates.now = clock
	srv.marketCaches.fxRates.put("EUR", "USD", 0.86)
	f := newBorrowFeeHistoryFixture(later)
	if err := f.cache.UseCoreStore(srv.coreStore); err != nil {
		t.Fatal(err)
	}
	f.read(t, later, "SYNB")
	if len(f.cache.borrowFeeFallback.LastGood) != 1 {
		t.Fatal("the fixture stored no borrow fee")
	}
	if err := errors.Join(
		f.cache.persistRegSHO(t.Context(), marketEventRegSHOEntry{FetchedAt: later, AsOf: later, SourceURL: "synthetic", Symbols: map[string]marketEventRegSHORecord{"SYNB": {Symbol: "SYNB"}}}),
		f.cache.persistHalts(t.Context(), marketEventHaltsEntry{FetchedAt: later, AsOf: later, SourceURL: "synthetic", Records: []marketEventHaltRecord{{Symbol: "SYNB", HaltedAt: later, ReasonCode: "T1"}}}),
	); err != nil {
		t.Fatal(err)
	}
	srv.earningsState.earnings.SetClockForTest(clock)
	srv.earningsState.earnings.SetFetchURLForTest(source.URL + "/%s")
	srv.earningsState.earnings.RefreshTarget(t.Context(), earnings.RefreshTarget{Symbol: "SYNTH"})
	if state, ok := srv.earningsState.earnings.SymbolStateForTest("SYNTH"); !ok || state.Resolution.Status != rpc.EarningsStatusDate {
		t.Fatalf("the fixture stored no earnings date: %+v", state.Resolution)
	}
	if err := srv.closeCoreStore(); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(before.String(), "future") {
		t.Fatalf("a store with nothing from the future was reported:\n%s", before.String())
	}

	var log bytes.Buffer
	restarted := open(&log)
	defer func() { _ = restarted.closeCoreStore() }()
	if _, _, ok := restarted.marketCaches.fxRates.get("EUR", "USD", fxCacheTTL); ok {
		t.Fatal("a currency rate from the future was served")
	}
	if n := len(restarted.marketCaches.marketEvents.borrowFeeFallback.LastGood); n != 0 {
		t.Fatalf("%d borrow fees from the future were kept", n)
	}
	if events := restarted.marketCaches.marketEvents; len(events.regSHO.Symbols) != 0 || len(events.halts.Records) != 0 {
		t.Fatal("an exchange list from the future was kept")
	}
	// The second provider's refusal stays, so that it is not asked too soon.
	if view, _ := restarted.earningsState.earnings.Resolution("SYNTH"); view.Entry.Date != "" {
		t.Fatalf("an earnings date from the future was served: %+v", view)
	}
	if strings.Count(log.String(), "dated in the future") != 1 ||
		!strings.Contains(log.String(), "currency rates 1, borrow fees 1, exchange lists 2, earnings dates 1") {
		t.Fatalf("want one line with the counts, got:\n%s", log.String())
	}
	for _, name := range []string{"USD", "SYNB", "SYNTH"} {
		if strings.Contains(log.String(), name) {
			t.Fatalf("the log names %s:\n%s", name, log.String())
		}
	}
}
