// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/earningsdates"
	"github.com/osauer/canary/v5/internal/rpc"
)

var releaseListNow = time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)

// syntheticReleaseList holds one regular company with a share class, one
// foreign issuer and one recent listing.
func syntheticReleaseList(t *testing.T, builtAt time.Time) []byte {
	t.Helper()
	day := func(value string) time.Time {
		at, err := earningsdates.ParseDate(value)
		if err != nil {
			t.Fatal(err)
		}
		return at
	}
	release := func(end, date, form string) earningsdates.Release {
		return earningsdates.Release{PeriodEnd: day(end), Date: day(date), TimeOfDay: "amc", ReportForm: form, Accession: "synthetic-" + end}
	}
	raw, err := json.Marshal(earningsdates.List{
		SchemaVersion: earningsdates.SchemaVersion, BuiltAt: builtAt, ArchiveModified: builtAt.Add(-time.Hour),
		FilingsThrough: builtAt.AddDate(0, 0, -1).Format(time.DateOnly), Source: earningsdates.Source,
		Companies: []earningsdates.Company{
			{CIK: 1, Symbols: []string{"SYNTH-B"}, Exchange: "NYSE", Category: "Large accelerated filer", Measured: true, Releases: []earningsdates.Release{
				release("2025-12-31", "2026-01-28", earningsdates.Form10K), release("2026-03-31", "2026-04-22", earningsdates.Form10Q),
				release("2026-06-30", "2026-07-22", earningsdates.Form10Q), release("2026-09-30", "2026-10-28", earningsdates.Form10Q),
			}},
			{CIK: 2, Symbols: []string{"SYNTHF"}, Exchange: "Nasdaq", ForeignIssuer: true, Releases: []earningsdates.Release{}},
			{CIK: 3, Symbols: []string{"SYNTHN"}, Exchange: "Nasdaq", Releases: []earningsdates.Release{release("2026-09-30", "2026-10-28", earningsdates.Form10Q)}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func fetchReleases(t *testing.T, l *ReleaseList) {
	t.Helper()
	l.Kick(t.Context())
	deadline := time.Now().Add(10 * time.Second)
	for {
		l.mu.Lock()
		idle := !l.fetching
		l.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the fetch never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestReleaseListGivesExpectedWindowsAndSurvivesARestart(t *testing.T) {
	var requests atomic.Int32
	var asked atomic.Value
	// The kept file's age is its modification time, so this test runs just
	// ahead of the wall clock.
	now := time.Now().Add(time.Minute)
	body := syntheticReleaseListAt(t, now.Add(-time.Hour).UTC().Truncate(time.Second))
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		asked.Store(r.URL.String())
		w.Write(body)
	}))
	defer srv.Close()
	dir := t.TempDir()
	start := func() *ReleaseList {
		l := NewReleaseList(dir, t.Logf)
		l.SetURL(srv.URL + "/list.json")
		l.clock = func() time.Time { return now }
		return l
	}

	list := start()
	if _, gap := list.Expected("SYNTH B", earningsdates.Weekdays); gap != gapNoList {
		t.Fatalf("before the first fetch: gap %q, want %q", gap, gapNoList)
	}
	fetchReleases(t, list)
	fetchReleases(t, list)
	if requests.Load() != 1 || asked.Load() != "/list.json" {
		t.Fatalf("%d requests, last for %v: want one a day, naming no symbol", requests.Load(), asked.Load())
	}
	for symbol, want := range map[string]earningsdates.Gap{
		"synth b": "", "SYNTH.B": "", "SYNTHF": earningsdates.GapForeignIssuer, "SYNTHN": earningsdates.GapNoLastYear, "OTHER": GapNotListed,
	} {
		if _, gap := list.Expected(symbol, earningsdates.Weekdays); gap != want {
			t.Errorf("%s: gap %q, want %q", symbol, gap, want)
		}
	}
	window, _ := list.Expected("SYNTH B", earningsdates.Weekdays)
	if window.Estimate.Format(time.DateOnly) != "2027-01-27" || window.Opens.Format(time.DateOnly) != "2027-01-13" || window.Irregular {
		t.Fatalf("window = %+v, want last year's 28 January plus 52 weeks, ten sessions before", window)
	}

	restarted := start()
	fetchReleases(t, restarted)
	if _, gap := restarted.Expected("SYNTH B", earningsdates.Weekdays); gap != "" || requests.Load() != 1 {
		t.Fatalf("after a restart: gap %q and %d requests, want the kept list and no new request", gap, requests.Load())
	}
	now = now.Add(FreshWindow + time.Minute)
	fetchReleases(t, restarted)
	if requests.Load() != 2 {
		t.Fatalf("a day later: %d requests, want a second", requests.Load())
	}
}

// syntheticReleaseListAt is the list with a build time off the fixed clock;
// its filings stay where they are.
func syntheticReleaseListAt(t *testing.T, builtAt time.Time) []byte {
	t.Helper()
	var list earningsdates.List
	if err := json.Unmarshal(syntheticReleaseList(t, releaseListNow), &list); err != nil {
		t.Fatal(err)
	}
	list.BuiltAt, list.ArchiveModified = builtAt, builtAt.Add(-time.Hour)
	raw, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

// A file that cannot be trusted never replaces the list held, and the reader
// asks less often while it is refused.
func TestReleaseListKeepsTheHeldListOverABadOne(t *testing.T) {
	var body atomic.Value
	body.Store(syntheticReleaseList(t, releaseListNow))
	status := http.StatusOK
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(status)
		w.Write(body.Load().([]byte))
	}))
	defer srv.Close()
	now := releaseListNow.Add(time.Hour)
	list := NewReleaseList("", nil)
	list.SetURL(srv.URL)
	list.clock = func() time.Time { return now }
	fetchReleases(t, list)

	good := body.Load().([]byte)
	for name, bad := range map[string][]byte{
		"another schema":   []byte(strings.Replace(string(good), `"schema_version":1`, `"schema_version":2`, 1)),
		"not JSON":         []byte("<html>"),
		"an older archive": syntheticReleaseList(t, releaseListNow.AddDate(0, 0, -5)),
		"no companies":     []byte(`{"schema_version":1,"filings_through":"2026-12-22"}`),
	} {
		body.Store(bad)
		list.next, list.wait = time.Time{}, 0
		fetchReleases(t, list)
		if _, gap := list.Expected("SYNTH B", earningsdates.Weekdays); gap != "" || !list.failed {
			t.Errorf("%s: gap %q, failed %v; want the held list kept and the fetch failed", name, gap, list.failed)
		}
	}

	body.Store(good)
	status = http.StatusServiceUnavailable
	list.next, list.wait = time.Time{}, 0
	requests.Store(0)
	fetchReleases(t, list)
	now = now.Add(SourceRefusalRetry - time.Second)
	fetchReleases(t, list)
	if requests.Load() != 1 {
		t.Fatalf("inside the first wait: %d requests, want 1", requests.Load())
	}
	now = now.Add(2 * time.Second)
	fetchReleases(t, list)
	now = now.Add(SourceRefusalRetry + time.Second)
	fetchReleases(t, list)
	if requests.Load() != 2 {
		t.Fatalf("the second wait must be longer than the first: %d requests, want 2", requests.Load())
	}

	now = releaseListNow.Add(releaseListTTL + time.Hour)
	if _, gap := list.Expected("SYNTH B", earningsdates.Weekdays); gap != gapNoList {
		t.Fatalf("a list past its limit: gap %q, want it unused", gap)
	}
}

func TestReleaseListHealthRows(t *testing.T) {
	failing := func(sym string) SymbolState {
		at, next := releaseListNow.Add(-time.Minute), releaseListNow.Add(4*time.Hour)
		return SymbolState{Providers: map[string]ProviderState{NasdaqProvider: {LastAttempt: ProviderAttempt{
			Status: rpc.EarningsStatusTransportFailure, AttemptedAt: at, CompletedAt: at, NextAttempt: &next,
			LastFailure: &rpc.SourceFailure{Code: rpc.SourceFailureTransportFailed, Stage: rpc.SourceFailureStageNasdaqRequest, FailedAt: at, Retryable: true},
		}}}}
	}
	cache := NewCacheMemory(nil, nil)
	cache.clock = func() time.Time { return releaseListNow }
	now := releaseListNow
	list := NewReleaseList("", nil)
	list.clock = func() time.Time { return now }

	if row := ReleaseListHealth(list, now); row.State != "not_due" || row.Required {
		t.Fatalf("no name without a date: %+v, want not due and not required", row)
	}
	cache.symbols = map[string]SymbolState{"SYNTH B": failing("SYNTH B"), "OTHER": failing("OTHER")}
	list.failed = true
	list.NoteBook(0, 2)
	if row := ReleaseListHealth(list, now); row.State != "unavailable" || !row.Required || len(row.ProblemIDs) != 1 {
		t.Fatalf("needed and never fetched: %+v, want a source concern", row)
	}
	if row := DataHealth(cache, list, now); row.State != "unavailable" || strings.Contains(row.Receiving, "SEC") {
		t.Fatalf("no list: %+v, want Nasdaq's own failure", row)
	}

	list.failed = false
	if err := list.acceptLocked(syntheticReleaseList(t, now)); err != nil {
		t.Fatal(err)
	}
	list.NoteBook(1, 2)
	row := ReleaseListHealth(list, now)
	if row.State != "current" || !strings.Contains(row.Receiving, "2026-12-22") || !strings.Contains(row.Detail, "1 of 2 held US names") {
		t.Fatalf("list in use: %+v, want current with its date and coverage", row)
	}
	row = DataHealth(cache, list, now)
	if row.State != "limited" || len(row.ProblemIDs) != 1 || row.Failure == nil || !strings.Contains(row.Receiving, "expected dates from SEC filings") {
		t.Fatalf("dates row = %+v, want it to stay a concern and name the list", row)
	}

	now = now.Add(releaseListOverdue + time.Hour)
	if row := ReleaseListHealth(list, now); row.State != "limited" || len(row.ProblemIDs) != 1 || !strings.Contains(row.Receiving, "no newer list") {
		t.Fatalf("a week without a newer list: %+v, want a source concern", row)
	}
}
