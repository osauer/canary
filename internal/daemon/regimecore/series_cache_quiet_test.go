// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/earnings"
)

// A fetch failure that repeats on every attempt is one incident: the first
// attempt warns, repeats stay quiet, a changed failure warns again, and
// the recovery bookends with the attempt count. (DTB3 once logged the same
// month-start failure 146 times in a day.)
func TestRegimeSeriesCacheRepeatedFailureWarnsOnce(t *testing.T) {
	var warned []string
	cache := NewSeriesCache(func(format string, args ...any) {
		warned = append(warned, fmt.Sprintf(format, args...))
	})
	if err := cache.UseCoreStore(openTestCoreStore(t, filepath.Join(privateTestDir(t), "daemon.db"))); err != nil {
		t.Fatal(err)
	}
	// Each read below happens after the refusal backoff has lapsed, so every
	// one of them asks the publisher.
	clock := time.Now()
	cache.now = func() time.Time {
		clock = clock.Add(earnings.SourceRefusalRetryMax + time.Minute)
		return clock
	}
	recent := []SeriesPoint{{Date: clock.Add(-24 * time.Hour), Value: 4.0}}
	cache.Put("DTB3", recent, clock.Add(-13*time.Hour)) // outside fresh window, inside fallback age

	empty := errors.New("month 202610: treasury XML contained no usable 13-week bill observations")
	failing := func(context.Context, string) ([]SeriesPoint, error) { return nil, empty }
	for range 5 {
		if _, err := cache.Fetch(context.Background(), "DTB3", failing); err != nil {
			t.Fatalf("fetch with fallback: %v", err)
		}
	}
	if len(warned) != 1 || !strings.Contains(warned[0], "serving cached series") {
		t.Fatalf("repeated failure warnings = %v, want exactly one", warned)
	}

	// A different failure is a new incident.
	timeout := errors.New("Get treasury: context deadline exceeded")
	if _, err := cache.Fetch(context.Background(), "DTB3", func(context.Context, string) ([]SeriesPoint, error) { return nil, timeout }); err != nil {
		t.Fatalf("fetch with fallback: %v", err)
	}
	if len(warned) != 2 || !strings.Contains(warned[1], "deadline exceeded") {
		t.Fatalf("changed failure not warned: %v", warned)
	}
	// Its repeats stay quiet too.
	for range 3 {
		_, _ = cache.Fetch(context.Background(), "DTB3", func(context.Context, string) ([]SeriesPoint, error) { return nil, timeout })
	}
	if len(warned) != 2 {
		t.Fatalf("repeat of the changed failure warned: %v", warned)
	}

	// Recovery bookends with every attempt since the publisher last
	// answered: a failure whose text changes (FRED has alternated a timeout
	// and a 403) is still one outage.
	fresh := []SeriesPoint{{Date: clock.Add(-2 * time.Hour), Value: 4.1}}
	got, err := cache.Fetch(context.Background(), "DTB3", func(context.Context, string) ([]SeriesPoint, error) { return fresh, nil })
	if err != nil || len(got) != 1 {
		t.Fatalf("recovered fetch: len %d err %v", len(got), err)
	}
	if len(warned) != 3 || !strings.Contains(warned[2], "recovered after 9 failed attempts") {
		t.Fatalf("recovery bookend missing or wrong: %v", warned)
	}

	// A one-off failure followed by success needs no bookend.
	cache.Put("DTB3", fresh, clock.Add(-13*time.Hour))
	_, _ = cache.Fetch(context.Background(), "DTB3", failing)
	_, _ = cache.Fetch(context.Background(), "DTB3", func(context.Context, string) ([]SeriesPoint, error) { return fresh, nil })
	if len(warned) != 4 || !strings.Contains(warned[3], "serving cached series") {
		t.Fatalf("one-off failure handling: %v", warned)
	}

	// Series are independent incidents.
	if _, err := cache.Fetch(context.Background(), "RIFSPPFAAD90NB", failing); err == nil {
		t.Fatal("fetch with no fallback: want error")
	}
	if len(warned) != 5 || !strings.Contains(warned[4], "no usable cached fallback") {
		t.Fatalf("other series not warned on first failure: %v", warned)
	}
}
