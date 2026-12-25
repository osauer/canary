// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxrates

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

func openStore(t *testing.T, path string) *corestore.Store {
	t.Helper()
	core, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	return core
}

func storePath(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return filepath.Join(dir, "daemon.db")
}

// A rate is served up to the age the caller allows, with that age, and a pair
// has a direction: the other way round is another pair.
func TestARateIsServedByItsAge(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 6, 21, 0, 0, 0, time.UTC)
	cache := New(func() time.Time { return now })
	cache.Put(" eur", "usd ", 0.8)
	now = now.Add(FreshWindow)
	if rate, age, ok := cache.Get("EUR", "USD", FreshWindow); !ok || rate != 0.8 || age != FreshWindow {
		t.Fatalf("at the edge of the window: %v %s %v", rate, age, ok)
	}
	now = now.Add(time.Second)
	if _, _, ok := cache.Get("EUR", "USD", FreshWindow); ok {
		t.Fatal("a rate past the allowed age was served")
	}
	if rate, _, ok := cache.Get("EUR", "USD", TTL); !ok || rate != 0.8 {
		t.Fatalf("the last good rate is gone: %v %v", rate, ok)
	}
	if _, _, ok := cache.Get("USD", "EUR", TTL); ok {
		t.Fatal("a rate was served for the pair turned round")
	}
	cache.Put("EUR", "USD", 0)
	cache.Put("EUR", "USD", -1)
	if rate, _, ok := cache.Get("EUR", "USD", TTL); !ok || rate != 0.8 {
		t.Fatalf("a rate that is not positive replaced the last good one: %v %v", rate, ok)
	}
}

// A live gateway streams a rate of exactly 1 for currencies it has no rate
// for. Harvest leaves those out, and the base currency itself.
func TestHarvestTakesOnlyRealRates(t *testing.T) {
	t.Parallel()
	cache := New(time.Now)
	cache.Harvest(map[string]broker.CurrencyLedger{
		"EUR": {ExchangeRate: 1}, "USD": {ExchangeRate: 0.86}, "GBP": {ExchangeRate: 1}, "CHF": {},
	}, "eur")
	for ccy, want := range map[string]bool{"USD": true, "EUR": false, "GBP": false, "CHF": false} {
		if _, _, ok := cache.Get("EUR", ccy, TTL); ok != want {
			t.Errorf("%s held=%v, want %v", ccy, ok, want)
		}
	}
	cache.Harvest(map[string]broker.CurrencyLedger{"JPY": {ExchangeRate: 0.006}}, " ")
	if _, _, ok := cache.Get("", "JPY", TTL); ok {
		t.Fatal("a rate was kept without a base currency")
	}
}

// MarkDegraded reports a change once, so a log says it once.
func TestADegradedPairIsReportedOnce(t *testing.T) {
	t.Parallel()
	cache := New(time.Now)
	for i, step := range []struct{ degraded, changed bool }{{false, false}, {true, true}, {true, false}, {false, true}, {false, false}} {
		if got := cache.MarkDegraded("EUR", "USD", step.degraded); got != step.changed {
			t.Fatalf("step %d: changed=%v, want %v", i, got, step.changed)
		}
	}
}

// A restart serves the stored rate with the age it has by then. A rate older
// than TTL is not brought back.
func TestRatesSurviveARestartUntilTheyAreTooOld(t *testing.T) {
	t.Parallel()
	path := storePath(t)
	start := time.Date(2026, 11, 6, 21, 0, 0, 0, time.UTC)
	core := openStore(t, path)
	first := New(func() time.Time { return start })
	if err := first.UseCoreStore(core); err != nil {
		t.Fatal(err)
	}
	first.Put("EUR", "USD", 0.8)
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		after time.Duration
		held  bool
	}{{TTL, true}, {TTL + time.Second, false}} {
		core := openStore(t, path)
		now := start.Add(tc.after)
		restarted := New(func() time.Time { return now })
		if err := restarted.UseCoreStore(core); err != nil {
			t.Fatal(err)
		}
		rate, age, ok := restarted.Get("EUR", "USD", 2*TTL)
		if ok != tc.held || ok && (rate != 0.8 || age != tc.after) {
			t.Errorf("%s after the quote: %v, age %s, held=%v; want held=%v", tc.after, rate, age, ok, tc.held)
		}
		if err := core.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A store that refuses warns once, the rates stay served, and its recovery is
// said once.
func TestAFailingStoreWarnsOnceAndKeepsTheRates(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 6, 21, 0, 0, 0, time.UTC)
	path := storePath(t)
	core := openStore(t, path)
	var infos, warns []string
	cache := NewLogged(func() time.Time { return now },
		func(f string, a ...any) { infos = append(infos, fmt.Sprintf(f, a...)) },
		func(f string, a ...any) { warns = append(warns, fmt.Sprintf(f, a...)) })
	if err := cache.UseCoreStore(core); err != nil {
		t.Fatal(err)
	}
	if err := core.Close(); err != nil { // a closed store refuses every save
		t.Fatal(err)
	}
	for _, rate := range []float64{0.80, 0.81, 0.82} {
		cache.Put("EUR", "USD", rate)
		now = now.Add(persistMinInterval)
	}
	if len(warns) != 1 || len(infos) != 0 {
		t.Fatalf("warnings %q, infos %q; want one warning", warns, infos)
	}
	if rate, _, ok := cache.Get("EUR", "USD", TTL); !ok || rate != 0.82 {
		t.Fatalf("rate %v held=%v while the store fails", rate, ok)
	}
	cache.store.authority = openStore(t, path)
	cache.Put("EUR", "USD", 0.9)
	if len(warns) != 1 || len(infos) != 1 {
		t.Fatalf("after recovery: warnings %q, infos %q", warns, infos)
	}
}

// Readers and the account stream share the cache (run with -race).
func TestTheCacheIsSharedSafely(t *testing.T) {
	t.Parallel()
	cache := New(time.Now)
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 100 {
				cache.Put("EUR", "USD", 0.8+float64(i)/100)
				cache.MarkDegraded("EUR", "USD", i%2 == 0)
				if rate, _, ok := cache.Get("EUR", "USD", TTL); !ok || rate < 0.8 || rate > 0.9 {
					t.Errorf("rate %v held=%v", rate, ok)
				}
			}
		})
	}
	wg.Wait()
}
