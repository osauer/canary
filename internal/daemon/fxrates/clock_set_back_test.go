// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxrates

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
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

// The clock can go back while the daemon runs. A rate from the minutes it lost
// is not current then, or it would count as fresh for as long as the clock went
// back.
func TestARateIsNotCurrentAfterTheClockGoesBack(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 9, 23, 14, 0, 0, 0, time.UTC)
	cache := New(func() time.Time { return now })
	cache.Put("EUR", "USD", 0.86)
	if _, _, ok := cache.Get("EUR", "USD", TTL); !ok {
		t.Fatal("a rate just stored is not served")
	}
	now = now.Add(-2 * time.Minute)
	if rate, age, ok := cache.Get("EUR", "USD", TTL); ok {
		t.Errorf("served %v with age %s after the clock went back", rate, age)
	}
}

// A rate stamped after now is what a clock set back leaves behind, not
// corruption: it is not served, the others are, and a broken document is
// still refused.
func TestFXRatesDatedInTheFutureAreDropped(t *testing.T) {
	t.Parallel()
	restart := time.Date(2026, 9, 23, 14, 0, 0, 0, time.UTC)
	seed := func(t *testing.T) *corestore.Store {
		store := openStore(t, storePath(t))
		now := restart.Add(-10 * time.Minute)
		cache := New(func() time.Time { return now })
		if err := cache.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
		cache.Put("EUR", "USD", 0.86)
		now = restart.Add(2 * time.Minute)
		cache.Put("EUR", "GBP", 1.15)
		return store
	}
	attach := func(store *corestore.Store) (*Cache, error) {
		cache := New(func() time.Time { return restart })
		return cache, cache.UseCoreStore(store)
	}

	cache, err := attach(seed(t))
	if err != nil {
		t.Fatalf("a rate from the future stopped the load: %v", err)
	}
	if rate, _, ok := cache.Get("EUR", "USD", TTL); !ok || rate != 0.86 {
		t.Fatalf("the earlier rate was lost with the future one: %v %v", rate, ok)
	}
	if rate, _, ok := cache.Get("EUR", "GBP", TTL); ok {
		t.Fatalf("a rate from the future was served: %v", rate)
	}
	cache.Put("EUR", "GBP", 1.16)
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
		rewriteStateDocument(t, store, authorityScope, stateKind, tc.edit)
		if _, err := attach(store); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}
