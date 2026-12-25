// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/shortinterest"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/xdgcache"
)

func writeShortInterestFile(dir string, publication any) error {
	raw, err := json.Marshal(publication)
	if err != nil {
		return err
	}
	return xdgcache.WriteAtomic(filepath.Join(dir, "short-interest.json"), raw)
}

func TestShortInterestCachedSourceAndFullUniverse(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	s := &Server{now: func() time.Time { return now }}
	s.marketCaches.marketEvents = offlineMarketEventCache(&now)
	pub := shortinterest.Publication{URL: "https://cdn.finra.org/equity/otcmarket/biweekly/shrt20260915.csv", SettlementDate: "2026-09-15", FetchedAt: now.Add(-time.Hour), Rows: []rpc.ShortInterestRow{
		{Symbol: "AAA", Market: "NYSE", Name: "Synthetic Alpha", ShortInterestShares: 100, PreviousShortInterestShares: 50, AverageDailyVolume: 10, DaysToCover: new(10.0), SettlementDate: "2026-09-15"},
		{Symbol: "BBB", Market: "OTC", Name: "Synthetic Beta", ShortInterestShares: 900, AverageDailyVolume: 300, DaysToCover: new(3.0), SettlementDate: "2026-09-15"},
	}}
	read := func(p rpc.ShortInterestScreenParams) *rpc.ShortInterestScreenResult {
		t.Helper()
		p, _ = rpc.NormalizeShortInterestScreenParams(p)
		raw, _ := json.Marshal(p)
		r, err := s.handleShortInterestScreen(t.Context(), &rpc.Request{Params: raw})
		if err != nil {
			t.Fatal(err)
		}
		if err = rpc.ValidateShortInterestScreenResult(*r, p); err != nil {
			t.Fatal(err)
		}
		return r
	}
	if r := read(rpc.ShortInterestScreenParams{}); r.Status != "pending" || len(r.Rows) != 0 {
		t.Fatal(r)
	}
	s.marketCaches.shortInterest.failed = true
	if r := read(rpc.ShortInterestScreenParams{}); r.Status != "unavailable" {
		t.Fatal(r)
	}
	s.marketCaches.shortInterest.publication = pub
	s.marketCaches.shortInterest.failed = false
	r := read(rpc.ShortInterestScreenParams{Limit: 1})
	if r.Status != "available" || r.Total != 2 || r.Matching != 2 || r.Rows[0].Symbol != "BBB" || !r.Truncated || r.Coverage.Unavailable != 1 || r.Coverage.Pending != 1 {
		t.Fatalf("independent full universe %+v", r)
	}
	if r := read(rpc.ShortInterestScreenParams{ListedOnly: true}); r.Matching != 1 || r.Rows[0].Symbol != "AAA" {
		t.Fatal(r)
	}
	if r := read(rpc.ShortInterestScreenParams{MinPrice: 5}); r.Matching != 0 || r.Total != 2 || r.Coverage.Complete {
		t.Fatal("unknown price passed", r)
	}
	s.marketCaches.shortInterest.failed = true
	r = read(rpc.ShortInterestScreenParams{})
	if r.Status != "stale" || len(r.Rows) != 2 || !r.FetchedAt.Equal(pub.FetchedAt) || r.SettlementDate != "2026-09-15" {
		t.Fatal("failed source erased/reclocked publication", r)
	}
	s.marketCaches.shortInterest.failed = false
	// Age alone is not a failure: an old cache waits for its refresh and is
	// never shown as current.
	now = now.Add(49 * time.Hour)
	if r := read(rpc.ShortInterestScreenParams{}); r.Status != "pending" || len(r.Rows) != 0 {
		t.Fatal("old cache shown before its refresh", r)
	}
}

func TestShortInterestDurableCacheAndShutdown(t *testing.T) {
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	s := &Server{socketPath: filepath.Join(dir, "canary.sock"), now: func() time.Time { return now }}
	p := shortinterest.Publication{URL: "https://cdn.finra.org/equity/otcmarket/biweekly/shrt20260915.csv", SettlementDate: "2026-09-15", FetchedAt: now, Rows: []rpc.ShortInterestRow{{Symbol: "AAA", Market: "NYSE", ShortInterestShares: 100, SettlementDate: "2026-09-15"}}}
	if !shortinterest.Valid(p, now) {
		t.Fatal("valid cache rejected")
	}
	if err := writeShortInterestFile(dir, p); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.startShortInterestRefresh(ctx)
	s.marketCaches.marketData.loopWG.Wait()
	if len(s.marketCaches.shortInterest.publication.Rows) != 1 {
		t.Fatal("cache not restored")
	}
	for _, url := range []string{
		"https://example.invalid/?next=" + p.URL,
		p.URL + "?redirect=elsewhere",
		p.URL + "/other",
		`<a href="` + p.URL + `">report</a>`,
		strings.Replace(p.URL, "20260915", "20260115", 1),
	} {
		bad := p
		bad.URL = url
		if shortinterest.Valid(bad, now) {
			t.Fatalf("accepted invalid cached source URL %q", url)
		}
	}
	p.FetchedAt = now.Add(time.Hour)
	if shortinterest.Valid(p, now) {
		t.Fatal("future cache accepted")
	}
}

// A saved publication from a month ago must not be shown, labelled stale,
// to the first reader after a quiet spell: the refresh it triggers has not
// run yet, so nothing has failed.
func TestShortInterestFirstReadAfterQuietSpellWaitsForRefresh(t *testing.T) {
	now := time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	s := &Server{socketPath: filepath.Join(dir, "canary.sock"), now: func() time.Time { return now }}
	s.marketCaches.marketEvents = offlineMarketEventCache(&now)
	saved := shortinterest.Publication{URL: "https://cdn.finra.org/equity/otcmarket/biweekly/shrt20261030.csv", SettlementDate: "2026-10-30", FetchedAt: now.Add(-30 * 24 * time.Hour), Rows: []rpc.ShortInterestRow{{Symbol: "AAA", Market: "NYSE", ShortInterestShares: 100, SettlementDate: "2026-10-30"}}}
	if err := writeShortInterestFile(dir, saved); err != nil {
		t.Fatal(err)
	}
	fresh := shortinterest.Publication{URL: "https://cdn.finra.org/equity/otcmarket/biweekly/shrt20261113.csv", SettlementDate: "2026-11-13", Rows: []rpc.ShortInterestRow{{Symbol: "BBB", Market: "NYSE", ShortInterestShares: 200, SettlementDate: "2026-11-13"}}}
	var fetchErr error
	s.marketCaches.shortInterest.fetch = func(_ context.Context, at time.Time) (shortinterest.Publication, error) {
		p := fresh
		p.FetchedAt = at
		return p, fetchErr
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	s.startShortInterestRefresh(ctx)
	s.marketCaches.marketData.loopWG.Wait()
	read := func() *rpc.ShortInterestScreenResult {
		t.Helper()
		p, _ := rpc.NormalizeShortInterestScreenParams(rpc.ShortInterestScreenParams{})
		raw, _ := json.Marshal(p)
		r, err := s.handleShortInterestScreen(t.Context(), &rpc.Request{Params: raw})
		if err != nil {
			t.Fatal(err)
		}
		if err = rpc.ValidateShortInterestScreenResult(*r, p); err != nil {
			t.Fatal(err, r)
		}
		return r
	}
	if r := read(); r.Status != "pending" || len(r.Rows) != 0 || r.Detail != "Loading the latest FINRA publication." {
		t.Fatalf("first read served the saved publication: %s %s %d rows", r.Status, r.SettlementDate, len(r.Rows))
	}
	s.refreshShortInterestIfDue(t.Context())
	if r := read(); r.Status != "available" || r.SettlementDate != "2026-11-13" || len(r.Rows) != 1 || r.Rows[0].Symbol != "BBB" {
		t.Fatalf("after refresh: %s %s", r.Status, r.SettlementDate)
	}
	// A one-shot read 7h later, refresh due: the recent rows are served as
	// available and the refresh runs behind them.
	now = now.Add(7 * time.Hour)
	if r := read(); r.Status != "available" || r.SettlementDate != "2026-11-13" || len(r.Rows) != 1 {
		t.Fatalf("read 7h after a successful fetch: %s %s", r.Status, r.SettlementDate)
	}
	fresh.URL, fresh.SettlementDate = "https://cdn.finra.org/equity/otcmarket/biweekly/shrt20261128.csv", "2026-11-28"
	fresh.Rows = []rpc.ShortInterestRow{{Symbol: "CCC", Market: "NYSE", ShortInterestShares: 300, SettlementDate: "2026-11-28"}}
	s.refreshShortInterestIfDue(t.Context())
	if r := read(); r.Status != "available" || r.SettlementDate != "2026-11-28" {
		t.Fatalf("background refresh not served: %s %s", r.Status, r.SettlementDate)
	}

	// The same quiet spell, but FINRA cannot be read: the retained
	// publication is shown as stale with the failure named. The clock starts
	// over so later reads stay outside US session hours, where market context
	// enrichment would wait on its own timeouts.
	now = time.Date(2026, 11, 29, 9, 0, 0, 0, time.UTC)
	s = &Server{socketPath: filepath.Join(dir, "canary.sock"), now: func() time.Time { return now }}
	s.marketCaches.marketEvents = offlineMarketEventCache(&now)
	if err := writeShortInterestFile(dir, saved); err != nil {
		t.Fatal(err)
	}
	fetchErr = errors.New("synthetic FINRA outage")
	s.marketCaches.shortInterest.fetch = func(context.Context, time.Time) (shortinterest.Publication, error) {
		return shortinterest.Publication{}, fetchErr
	}
	s.startShortInterestRefresh(ctx)
	s.marketCaches.marketData.loopWG.Wait()
	if r := read(); r.Status != "pending" {
		t.Fatalf("first read before the failed attempt: %s", r.Status)
	}
	s.refreshShortInterestIfDue(t.Context())
	r := read()
	if r.Status != "stale" || r.SettlementDate != "2026-10-30" || len(r.Rows) != 1 || !strings.Contains(r.Detail, "Latest source refresh failed; retained publication shown.") {
		t.Fatalf("after failed refresh: %s %s %q", r.Status, r.SettlementDate, r.Detail)
	}
	// While the reader stays, the failure stands across the 30-minute retry.
	for range 2 {
		now = now.Add(10 * time.Minute)
		read()
	}
	now = now.Add(11 * time.Minute)
	if r := read(); r.Status != "stale" {
		t.Fatalf("continuous demand past the retry: %s", r.Status)
	}
	// A reader returning after the demand lapsed waits for a new attempt
	// instead of seeing the earlier demand's failure.
	now = now.Add(3 * 24 * time.Hour)
	if r := read(); r.Status != "pending" || len(r.Rows) != 0 {
		t.Fatalf("returning reader saw the earlier failure: %s", r.Status)
	}
	s.refreshShortInterestIfDue(t.Context())
	if r := read(); r.Status != "stale" || r.SettlementDate != "2026-10-30" {
		t.Fatalf("after second failed refresh: %s %s", r.Status, r.SettlementDate)
	}

	// A fresh fetch of an old FINRA report is stale by FINRA's own date,
	// with no failure named.
	s.marketCaches.shortInterest.failed = false
	s.marketCaches.shortInterest.publication = shortinterest.Publication{URL: "https://cdn.finra.org/equity/otcmarket/biweekly/shrt20261015.csv", SettlementDate: "2026-10-15", FetchedAt: now.Add(-time.Hour), Rows: []rpc.ShortInterestRow{{Symbol: "AAA", Market: "NYSE", ShortInterestShares: 100, SettlementDate: "2026-10-15"}}}
	s.marketCaches.shortInterest.retry = now.Add(5 * time.Hour)
	if r := read(); r.Status != "stale" || strings.Contains(r.Detail, "refresh failed") || r.SettlementDate != "2026-10-15" {
		t.Fatalf("old FINRA report: %s %q", r.Status, r.Detail)
	}
}
