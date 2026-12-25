// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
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
	cache := NewCacheMemory(nil, nil)
	cache.fetchURL = f.url
	cache.clock = func() time.Time { return f.now }
	if err := cache.SetIdentityFetcher(func(context.Context, string, int) (IdentityFetchResult, error) {
		return IdentityFetchResult{Outcome: identityNotApplicable}, nil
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

// reviewedEvidence is a synthetic operator file reviewed at noon UTC, an hour
// after its one contract was checked.
const reviewedEvidence = `{"version":1,"reviewed_at":"2026-09-26T12:00:00Z","contracts":[{
	"contract":{"con_id":900001,"symbol":"AAA","sec_type":"STK"},
	"issuer":"Synthetic Issuer AAA","cik":"0000900001","classification":"` + TerminalClassEquityCancelled + `",
	"effective_date":"2026-09-23","verified_at":"2026-09-26T11:00:00Z","revalidate_after":"2027-03-25T11:00:00Z",
	"evidence":[
		{"kind":"sec_filing","url":"https://www.sec.gov/Archives/edgar/data/900001/000090000126000001/form15.htm"},
		{"kind":"finra_uniform_practice_advisory","url":"https://www.finra.org/sites/default/files/2026-09/upa-synthetic-aaa.pdf"}]}]}`

// The evidence the operator reviewed is never dropped, so one dated after the
// clock still stops the start, in words that say what to do. Evidence that is
// broken does not blame the clock.
func TestReviewedEarningsEvidenceFromTheFutureNamesTheClock(t *testing.T) {
	t.Parallel()
	const advice = "check the computer's date and time, then start Canary again"
	store := newFutureEarnings(t).emptyStore(t)
	reviewed := time.Date(2026, 9, 26, 12, 0, 0, 0, time.UTC)
	path := filepath.Join(t.TempDir(), "terminal-evidence.json")
	if err := os.WriteFile(path, []byte(reviewedEvidence), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := NewTerminalStore(path).UseCoreStore(t.Context(), store, reviewed); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := NewTerminalStore("").UseCoreStore(t.Context(), store, reviewed); err != nil {
		t.Fatal(err)
	}
	// Set back by two minutes the review is ahead of the clock; by two hours
	// the check of the contract is as well.
	for _, back := range []time.Duration{2 * time.Minute, 2 * time.Hour} {
		err := NewTerminalStore("").UseCoreStore(t.Context(), store, reviewed.Add(-back))
		if err == nil || !strings.Contains(err.Error(), "is dated after this computer's clock") || !strings.Contains(err.Error(), advice) {
			t.Fatalf("set back %s: %v", back, err)
		}
	}
	doc, _, err := store.GetStateDocument(t.Context(), AuthorityScope, TerminalStateKind)
	if err != nil {
		t.Fatal(err)
	}
	broken := strings.ReplaceAll(string(doc.JSON), `"sec_type":"STK"`, `"sec_type":"ODD"`)
	if broken == string(doc.JSON) {
		t.Fatal("the edit changed nothing")
	}
	if _, err := store.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{
		ScopeKey: AuthorityScope, Kind: TerminalStateKind, ExpectedRevision: doc.Revision, JSON: []byte(broken),
	}); err != nil {
		t.Fatal(err)
	}
	if err := NewTerminalStore("").UseCoreStore(t.Context(), store, reviewed); err == nil || strings.Contains(err.Error(), "clock") {
		t.Fatalf("broken evidence: %v, want a refusal that does not blame the clock", err)
	}
}
