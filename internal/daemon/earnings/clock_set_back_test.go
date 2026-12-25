// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// futureEarnings is a store written partly after the time the cache is opened
// at, as a clock set back leaves it.
type futureEarnings struct {
	restart time.Time
	now     time.Time
	refuse  atomic.Bool
	url     string
}

func newFutureEarnings(t *testing.T) *futureEarnings {
	t.Helper()
	f := &futureEarnings{restart: time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.refuse.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		fmt.Fprintf(w, `{"data":{"announcement":"Earnings announcement* for %s: Feb 2, 2027"},"message":null,"status":{"rCode":200}}`, strings.TrimPrefix(r.URL.Path, "/"))
	}))
	t.Cleanup(srv.Close)
	f.url = srv.URL + "/%s"
	f.now = f.restart
	return f
}

func (f *futureEarnings) emptyStore(t *testing.T) *corestore.Store {
	t.Helper()
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

func (f *futureEarnings) open(t *testing.T, store *corestore.Store) (*Cache, error) {
	t.Helper()
	cache := NewCacheCold(t.TempDir(), nil, nil)
	cache.fetchURL = f.url
	cache.clock = func() time.Time { return f.now }
	if err := cache.SetIdentityFetcher(func(context.Context, string, int) (IdentityFetchResult, error) {
		return IdentityFetchResult{Outcome: IdentityNotApplicable}, nil
	}); err != nil {
		t.Fatal(err)
	}
	return cache, cache.UseCoreStore(store)
}

var futureEarningsFund = RefreshTarget{Symbol: "FUND", ConID: 900301, SecType: "ETF"}

// seed leaves PAST answered before the restart, FUTURE after it, REFUSED with
// a date from the day before and a refusal after the restart, and FUND with
// Nasdaq's answer from before and the broker's from after.
func (f *futureEarnings) seed(t *testing.T) *corestore.Store {
	t.Helper()
	store := f.emptyStore(t)
	f.now = f.restart.Add(-25 * time.Hour)
	cache, err := f.open(t, store)
	if err != nil {
		t.Fatal(err)
	}
	cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "REFUSED"})
	f.now = f.restart.Add(-time.Hour)
	cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "PAST"})
	cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "FUND"})
	f.now = f.restart.Add(2 * time.Minute)
	cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "FUTURE", ConID: 900302, SecType: "STK"})
	cache.RefreshTarget(t.Context(), futureEarningsFund)
	f.refuse.Store(true)
	cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "REFUSED"})
	f.refuse.Store(false)
	if got := cache.symbols["REFUSED"].Providers[NasdaqProvider].LastAttempt.Status; got != rpc.EarningsStatusTransportFailure {
		t.Fatalf("the fixture's refusal is stored as %q", got)
	}
	f.now = f.restart
	return store
}

// Answers dated after now are dropped and asked for again. What was known
// before them stays, and a source that had refused is not asked before its
// full wait has run again.
func TestEarningsDatedInTheFutureAreDropped(t *testing.T) {
	t.Parallel()
	f := newFutureEarnings(t)
	store := f.seed(t)
	cache, err := f.open(t, store)
	if err != nil {
		t.Fatalf("an answer from the future stopped the load: %v", err)
	}
	if view, _ := cache.Resolution("FUTURE"); view.Entry.Date != "" || view.Status == rpc.EarningsStatusNoDatePublished {
		t.Fatalf("an answer from the future was served: %+v", view)
	}
	for _, sym := range []string{"PAST", "REFUSED"} {
		if view, ok := cache.Resolution(sym); !ok || view.Status != rpc.EarningsStatusDate || view.Entry.Date != "2027-02-02" {
			t.Fatalf("%s lost the date known before: %+v", sym, view)
		}
	}
	fund := futureEarningsFund
	if view, ok := cache.ResolutionForIdentity("FUND", fund.ConID, fund.SecType); !ok || view.Status != rpc.EarningsStatusDate || view.Identity != nil {
		t.Fatalf("FUND = %+v, want Nasdaq's answer without the broker's", view)
	}

	due := func(target RefreshTarget, at time.Time) bool {
		return cache.anyRefreshDueLocked(cache.symbols[target.Symbol], target, at)
	}
	if !due(RefreshTarget{Symbol: "FUTURE"}, f.now) || !due(fund, f.now) || due(RefreshTarget{Symbol: "PAST"}, f.now) {
		t.Fatal("want the two dropped answers asked for again, and only those")
	}
	refused := RefreshTarget{Symbol: "REFUSED"}
	if due(refused, f.now.Add(SourceRefusalRetry-time.Second)) || !due(refused, f.now.Add(SourceRefusalRetry)) {
		t.Fatal("a source that refused must be asked again after its wait, not before")
	}

	// The cleaned state can be written: the next answer commits and the next
	// start reads it.
	cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "FUTURE"})
	again, err := f.open(t, store)
	if err != nil {
		t.Fatal(err)
	}
	if view, ok := again.Resolution("FUTURE"); !ok || view.Status != rpc.EarningsStatusDate {
		t.Fatalf("the date asked for again was not stored: %+v", view)
	}
}

// Losing one provider's answer leaves the wait of the other, which refused
// before the restart, as it was.
func TestLostEarningsAnswerKeepsTheOtherProvidersWait(t *testing.T) {
	t.Parallel()
	f := newFutureEarnings(t)
	store := f.emptyStore(t)
	target := RefreshTarget{Symbol: "SYNTH"}
	f.now = f.restart.Add(-5 * time.Minute)
	f.refuse.Store(true)
	cache, err := f.open(t, store)
	if err != nil {
		t.Fatal(err)
	}
	cache.RefreshTarget(t.Context(), target)
	f.now = f.restart.Add(2 * time.Minute)
	withWSH := func(cache *Cache) {
		if err := cache.SetSecondaryProvider(WSHProvider, func(context.Context, string) (ProviderFetchResult, error) {
			return ProviderFetchResult{Status: rpc.EarningsStatusNoDatePublished}, nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	withWSH(cache)
	cache.RefreshTarget(t.Context(), target)
	f.now = f.restart

	restarted, err := f.open(t, store)
	if err != nil {
		t.Fatal(err)
	}
	withWSH(restarted)
	providers := restarted.symbols["SYNTH"].Providers
	refusedUntil := f.restart.Add(-5 * time.Minute).Add(SourceRefusalRetry)
	if !restarted.providerDueLocked(WSHProvider, providers[WSHProvider], f.now) {
		t.Fatal("the provider whose answer was dropped is not asked again")
	}
	if restarted.providerDueLocked(NasdaqProvider, providers[NasdaqProvider], refusedUntil.Add(-time.Second)) ||
		!restarted.providerDueLocked(NasdaqProvider, providers[NasdaqProvider], refusedUntil) {
		t.Fatalf("the refusal's wait changed: %+v", providers[NasdaqProvider].LastAttempt)
	}
}

// The first stored version is held to the same rule.
func TestFirstVersionEarningsDatedInTheFutureAreDropped(t *testing.T) {
	t.Parallel()
	f := newFutureEarnings(t)
	store := f.emptyStore(t)
	if _, err := store.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{
		ScopeKey: AuthorityScope, Kind: earningsStateKind, JSON: []byte(`{"version":1,"entries":{
			"PAST":{"date":"2027-02-02","observed_at":"2026-12-16T14:00:00Z"},
			"FUTURE":{"date":"2027-02-02","observed_at":"2026-12-16T15:02:00Z"}}}`),
	}); err != nil {
		t.Fatal(err)
	}
	cache, err := f.open(t, store)
	if err != nil {
		t.Fatalf("an answer from the future stopped the load: %v", err)
	}
	if len(cache.symbols) != 1 || cache.symbols["PAST"].Resolution.Status != rpc.EarningsStatusDate {
		t.Fatalf("migrated = %+v, want PAST alone", cache.symbols)
	}
}

func TestBrokenEarningsAreRefused(t *testing.T) {
	t.Parallel()
	for name, change := range map[string][3]string{
		"impossible dates": {"2027-02-02", "2027-02-30", "invalid earnings"},
		"unknown version":  {`"version":4`, `"version":9`, "unsupported version 9"},
		"unknown outcomes": {`"status":"transport_failure"`, `"status":"odd"`, "inconsistent earnings resolution"},
	} {
		f := newFutureEarnings(t)
		store := f.seed(t)
		doc, _, err := store.GetStateDocument(t.Context(), AuthorityScope, earningsStateKind)
		if err != nil {
			t.Fatal(err)
		}
		edited := strings.ReplaceAll(string(doc.JSON), change[0], change[1])
		if edited == string(doc.JSON) {
			t.Fatalf("%s: the edit changed nothing", name)
		}
		if _, err := store.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{
			ScopeKey: AuthorityScope, Kind: earningsStateKind, ExpectedRevision: doc.Revision, JSON: []byte(edited),
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := f.open(t, store); err == nil || !strings.Contains(err.Error(), change[2]) {
			t.Errorf("%s: %v, want %q", name, err, change[2])
		}
	}
}
