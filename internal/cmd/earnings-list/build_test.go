// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package main

import (
	"archive/zip"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/earningsdates"
)

const fixtureCompanies = 1200

var (
	fixtureNow      = time.Date(2026, 12, 19, 16, 0, 0, 0, time.UTC)
	fixtureModified = time.Date(2026, 12, 19, 6, 2, 27, 0, time.UTC)
)

// fixtureSEC serves a ticker map, an archive and a published list, and
// counts what was asked of SEC.
type fixtureSEC struct {
	published   []byte
	archive     []byte
	secRequests atomic.Int32
	downloads   atomic.Int32
	identities  atomic.Int32
}

func newFixtureSEC(t *testing.T) *fixtureSEC {
	t.Helper()
	f := &fixtureSEC{archive: fixtureArchive(t)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/published" {
			f.secRequests.Add(1)
			if r.Header.Get("User-Agent") == identity {
				f.identities.Add(1)
			}
		}
		switch r.URL.Path {
		case "/published":
			if f.published == nil {
				http.NotFound(w, r)
				return
			}
			w.Write(f.published)
		case "/tickers":
			rows := make([][]any, 0, fixtureCompanies+1)
			for cik := 1; cik <= fixtureCompanies; cik++ {
				exchange := "NYSE"
				if cik%2 == 0 {
					exchange = "Nasdaq"
				}
				rows = append(rows, []any{cik, fmt.Sprintf("Company %d", cik), fmt.Sprintf("T%d", cik), exchange})
			}
			rows = append(rows, []any{99999, "Over the counter", "OTCX", "OTC"})
			json.NewEncoder(w).Encode(map[string]any{"fields": []string{"cik", "name", "ticker", "exchange"}, "data": rows})
		case "/archive":
			w.Header().Set("Last-Modified", fixtureModified.Format(http.TimeFormat))
			if r.Method == http.MethodGet {
				f.downloads.Add(1)
				w.Write(f.archive)
			}
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	previous := [3]string{publishedURL, tickerMapURL, archiveURL}
	publishedURL, tickerMapURL, archiveURL = server.URL+"/published", server.URL+"/tickers", server.URL+"/archive"
	t.Cleanup(func() { publishedURL, tickerMapURL, archiveURL = previous[0], previous[1], previous[2] })
	return f
}

// fixtureArchive holds every fixture company with one release and one
// quarterly report, and company 1 with an older page.
func fixtureArchive(t *testing.T) []byte {
	t.Helper()
	var buffer bytes.Buffer
	archive := zip.NewWriter(&buffer)
	write := func(name string, value any) {
		w, err := archive.Create(name)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.NewEncoder(w).Encode(value); err != nil {
			t.Fatal(err)
		}
	}
	for cik := 1; cik <= fixtureCompanies; cik++ {
		key := fmt.Sprintf("CIK%010d", cik)
		files := []map[string]string{}
		if cik == 1 {
			files = append(files, map[string]string{"name": key + "-submissions-001.json", "filingTo": "2024-02-01"})
			write(key+"-submissions-001.json", map[string][]string{
				"accessionNumber":    {"old-8k", "ancient-8k"},
				"filingDate":         {"2024-02-01", "2015-02-01"},
				"reportDate":         {"2024-02-01", "2015-02-01"},
				"acceptanceDateTime": {"2024-02-01T21:30:00.000Z", "2015-02-01T21:30:00.000Z"},
				"form":               {"8-K", "8-K"},
				"items":              {"2.02,9.01", "2.02"},
			})
		}
		write(key+".json", map[string]any{
			"category": "Large accelerated filer",
			"filings": map[string]any{
				"recent": map[string][]string{
					"accessionNumber":    {fmt.Sprintf("%d-10q", cik), fmt.Sprintf("%d-8k", cik), fmt.Sprintf("%d-other", cik)},
					"filingDate":         {"2026-11-03", "2026-11-02", "2026-12-18"},
					"reportDate":         {"2026-09-30", "2026-11-02", ""},
					"acceptanceDateTime": {"2026-11-03T13:05:15.000Z", "2026-11-02T21:30:23.000Z", "2026-12-18T15:00:00.000Z"},
					"form":               {"10-Q", "8-K", "4"},
					"items":              {"", "2.02,9.01", ""},
				},
				"files": files,
			},
		})
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	return buffer.Bytes()
}

func readList(t *testing.T, path string) (*earningsdates.List, []byte) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var list earningsdates.List
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	return &list, raw
}

func TestBuildWritesEveryListedCompany(t *testing.T) {
	sec := newFixtureSEC(t)
	out := filepath.Join(t.TempDir(), "list.json")
	if err := build(t.Context(), io.Discard, out, refreshList, "", fixtureNow); err != nil {
		t.Fatal(err)
	}
	list, _ := readList(t, out)
	if len(list.Companies) != fixtureCompanies {
		t.Fatalf("companies = %d, want %d: the OTC company is left out, every listed one is in", len(list.Companies), fixtureCompanies)
	}
	if list.FilingsThrough != "2026-12-18" || list.HistoryFrom != "2023-09-01" || !list.ArchiveModified.Equal(fixtureModified) {
		t.Fatalf("header = %s through, %s from, %s modified", list.FilingsThrough, list.HistoryFrom, list.ArchiveModified)
	}
	first := list.Companies[0]
	if first.CIK != 1 || len(first.Filings) != 3 {
		t.Fatalf("company 1 = %+v: want the 8-K from its older page, its release and its report, and nothing from before history_from", first)
	}
	if got := first.Filings[2]; got.Accepted != "2026-11-03T13:05:15Z" || got.Form != earningsdates.Form10Q {
		t.Fatalf("latest filing = %+v", got)
	}
	if sec.identities.Load() != sec.secRequests.Load() {
		t.Fatalf("%d of %d requests to SEC carried the job's identity", sec.identities.Load(), sec.secRequests.Load())
	}
}

func TestBuildCarriesThePublishedListForwardWithoutAskingSEC(t *testing.T) {
	sec := newFixtureSEC(t)
	out := filepath.Join(t.TempDir(), "list.json")
	if err := build(t.Context(), io.Discard, out, refreshList, "", fixtureNow); err != nil {
		t.Fatal(err)
	}
	_, published := readList(t, out)
	sec.published = published
	sec.secRequests.Store(0)

	if err := build(t.Context(), io.Discard, out, carry, "", fixtureNow); err != nil {
		t.Fatal(err)
	}
	if _, got := readList(t, out); !bytes.Equal(got, published) || sec.secRequests.Load() != 0 {
		t.Fatalf("a push run must write the published list unchanged and not contact SEC; changed=%v, SEC requests=%d", !bytes.Equal(got, published), sec.secRequests.Load())
	}

	if err := build(t.Context(), io.Discard, out, refreshList, "", fixtureNow.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, got := readList(t, out); !bytes.Equal(got, published) || sec.downloads.Load() != 1 {
		t.Fatalf("a refresh against an archive no newer than the list must keep it and not download; changed=%v, downloads=%d", !bytes.Equal(got, published), sec.downloads.Load())
	}
}

// publishedWithExtraFilings returns the published list with one filing SEC
// does not list added to the first n companies.
func publishedWithExtraFilings(t *testing.T, raw []byte, n int) []byte {
	t.Helper()
	var list earningsdates.List
	if err := json.Unmarshal(raw, &list); err != nil {
		t.Fatal(err)
	}
	list.ArchiveModified = fixtureModified.Add(-24 * time.Hour)
	for i := range n {
		list.Companies[i].Filings = append(list.Companies[i].Filings, earningsdates.Filing{
			Form: earningsdates.Form8K, Filed: "2026-08-01", Report: "2026-08-01", Accepted: "2026-08-01T20:00:00Z", Accession: fmt.Sprintf("withdrawn-%d", i),
		})
		earningsdates.SortFilings(list.Companies[i].Filings)
	}
	encoded, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

func TestBuildRefusesAListThatLostHistory(t *testing.T) {
	sec := newFixtureSEC(t)
	out := filepath.Join(t.TempDir(), "list.json")
	if err := build(t.Context(), io.Discard, out, refreshList, "", fixtureNow); err != nil {
		t.Fatal(err)
	}
	_, built := readList(t, out)

	// 2% of companies hold a filing the archive no longer has: a faulty run,
	// not a withdrawal. The published list must stay and the run must fail.
	sec.published = publishedWithExtraFilings(t, built, fixtureCompanies/50)
	err := build(t.Context(), io.Discard, out, refreshList, "", fixtureNow)
	if err == nil || !strings.Contains(err.Error(), "lost a filing") {
		t.Fatalf("err = %v, want the run refused for lost filings", err)
	}
	if _, got := readList(t, out); !bytes.Equal(bytes.TrimSpace(got), sec.published) {
		t.Fatal("a refused run must leave the published list as the output")
	}

	// A manual replace publishes the new list anyway: the repair when the
	// refusal was SEC's own correction.
	if err := build(t.Context(), io.Discard, out, replaceList, "", fixtureNow); err != nil {
		t.Fatalf("replace must publish the new list: %v", err)
	}
	if list, _ := readList(t, out); len(list.Companies[0].Filings) != 3 || list.DroppedFilings != fixtureCompanies/50 {
		t.Fatalf("replace wrote %d filings for company 1, %d dropped", len(list.Companies[0].Filings), list.DroppedFilings)
	}

	// One withdrawn filing is SEC's correction: the new list is published and
	// counts it.
	sec.published = publishedWithExtraFilings(t, built, 1)
	if err := build(t.Context(), io.Discard, out, refreshList, "", fixtureNow); err != nil {
		t.Fatalf("one withdrawn filing must not stop the list: %v", err)
	}
	if list, _ := readList(t, out); list.DroppedFilings != 1 || len(list.Companies[0].Filings) != 3 {
		t.Fatalf("dropped = %d, company 1 filings = %d; want the withdrawn filing gone and counted", list.DroppedFilings, len(list.Companies[0].Filings))
	}
}

func TestPushRunNeverContactsSEC(t *testing.T) {
	sec := newFixtureSEC(t)
	out := filepath.Join(t.TempDir(), "list.json")
	if err := build(t.Context(), io.Discard, out, carry, "", fixtureNow); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) || sec.secRequests.Load() != 0 {
		t.Fatalf("with no published list a push run writes nothing and asks SEC nothing; stat=%v, SEC requests=%d", err, sec.secRequests.Load())
	}
}

func TestBuildNeverReplacesAListItCannotRead(t *testing.T) {
	sec := newFixtureSEC(t)
	sec.published = []byte(`{"schema_version": 2}`)
	out := filepath.Join(t.TempDir(), "list.json")
	if err := build(t.Context(), io.Discard, out, refreshList, "", fixtureNow); err == nil {
		t.Fatal("a published list of another schema must stop the run, not be overwritten blind")
	}
	if _, err := os.Stat(out); !os.IsNotExist(err) {
		t.Fatalf("nothing may be written when the published list cannot be read: %v", err)
	}
}
