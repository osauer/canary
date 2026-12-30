// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/regimecore"
)

// A fetch whose newest observation is older than the cached entry's must not
// replace it: the cache keeps the newer copy, re-stamps its fetch time, and
// the caller's read uses the retained series, not the regressed fetch.
func TestRegimeSeriesCacheRefusesRegression(t *testing.T) {
	var warned []string
	cache := newStoredSeriesCache(t, openMarketTestCoreStore(t), func(format string, args ...any) {
		warned = append(warned, fmt.Sprintf(format, args...))
	})
	day := func(d int) time.Time { return time.Date(2026, 8, d, 0, 0, 0, 0, time.UTC) }
	newer := []regimecore.SeriesPoint{{Date: day(1), Value: 4.0}, {Date: day(11), Value: 4.1}}
	older := []regimecore.SeriesPoint{{Date: day(1), Value: 4.0}}

	longAgo := time.Now().Add(-48 * time.Hour)
	if got := cache.Put("DTB3", newer, longAgo); len(got) != 2 {
		t.Fatalf("seed put returned %d points, want 2", len(got))
	}

	got, err := cache.Fetch(context.Background(), "DTB3", func(context.Context, string) ([]regimecore.SeriesPoint, error) {
		return older, nil
	})
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(got) != 2 || !got[len(got)-1].Date.Equal(day(11)) {
		t.Fatalf("fetch returned regressed series (len %d), want retained series ending %s", len(got), day(11))
	}
	if len(warned) == 0 || !strings.Contains(warned[len(warned)-1], "refusing") {
		t.Fatalf("expected a refusal warning, got %v", warned)
	}

	// The kept entry was re-stamped as freshly fetched: the next read serves
	// it from the fresh window without invoking the fetcher.
	got, err = cache.Fetch(context.Background(), "DTB3", func(context.Context, string) ([]regimecore.SeriesPoint, error) {
		return nil, errors.New("fetcher must not run inside the fresh window")
	})
	if err != nil || len(got) != 2 {
		t.Fatalf("post-refusal fetch: len %d err %v, want retained series from fresh cache", len(got), err)
	}
}

// A truncated-but-parsable upstream response is accepted by the CSV fetcher —
// truncation at a row boundary is indistinguishable from real publication lag
// there — and the cache flags it at write time against the declared
// business-daily cadence. This is the cold-cache case the regression guard
// cannot catch: no better entry exists, so without the cadence check the
// short series would be stored as an ordinary fresh success.
func TestRegimeSeriesCacheFlagsBehindCadenceWrite(t *testing.T) {
	stale := time.Now().UTC().AddDate(0, 0, -15)
	body := "observation_date,BAMLH0A0HYM2\n" +
		stale.AddDate(0, 0, -1).Format("2006-01-02") + ",3.10\n" +
		stale.Format("2006-01-02") + ",3.15\n"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, body)
	}))
	defer srv.Close()

	var warned []string
	cache := newStoredSeriesCache(t, openMarketTestCoreStore(t), func(format string, args ...any) {
		warned = append(warned, fmt.Sprintf(format, args...))
	})
	points, err := cache.Fetch(context.Background(), "BAMLH0A0HYM2", func(ctx context.Context, _ string) ([]regimecore.SeriesPoint, error) {
		return regimecore.FetchCSVSeries(ctx, srv.URL, "BAMLH0A0HYM2", "2006-01-02")
	})
	if err != nil || len(points) != 2 {
		t.Fatalf("fetch: len %d err %v, want the short series accepted", len(points), err)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "behind a business-daily publication cadence") ||
		!strings.Contains(warned[0], "may have printed no rate since") {
		t.Fatalf("behind-cadence write not flagged, got %v", warned)
	}
}

// A failed fetch that lands on the cached fallback logs the failure and the
// age of what is being served; a failed fetch with no fallback logs too. The
// silent path is what let a transient upstream failure go undiagnosed.
func TestRegimeSeriesCacheLogsFallback(t *testing.T) {
	var warned []string
	cache := newStoredSeriesCache(t, openMarketTestCoreStore(t), func(format string, args ...any) {
		warned = append(warned, fmt.Sprintf(format, args...))
	})
	recent := []regimecore.SeriesPoint{{Date: time.Now().Add(-24 * time.Hour), Value: 4.0}}
	cache.Put("DTB3", recent, time.Now().Add(-13*time.Hour)) // outside fresh window, inside fallback age

	failing := func(context.Context, string) ([]regimecore.SeriesPoint, error) {
		return nil, errors.New("HTTP 500")
	}
	if _, err := cache.Fetch(context.Background(), "DTB3", failing); err != nil {
		t.Fatalf("fetch with fallback: %v", err)
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "serving cached series") {
		t.Fatalf("fallback warning missing, got %v", warned)
	}

	warned = nil
	if _, err := cache.Fetch(context.Background(), "RIFSPPFAAD90NB", failing); err == nil {
		t.Fatal("fetch with no fallback: want error")
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "no usable cached fallback") {
		t.Fatalf("no-fallback warning missing, got %v", warned)
	}
}
