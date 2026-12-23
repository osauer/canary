// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/rpc"
)

// refreshAll runs one background refresh of the targets to its end.
func refreshAll(t *testing.T, c *Cache, targets []RefreshTarget) {
	t.Helper()
	c.KickRefreshTargets(t.Context(), targets)
	deadline := time.Now().Add(10 * time.Second)
	for {
		c.mu.Lock()
		idle := len(c.inflight) == 0 && !c.secondaryRechecking
		c.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the refresh never finished")
		}
		time.Sleep(time.Millisecond)
	}
}

// A subscription added after a not-entitled answer is noticed within the
// hour, also across a restart, although each name's own retry is a day away.
// The check is one account read an hour however many names ask for it, and it
// writes nothing while the answer stays no.
func TestNewWSHSubscriptionIsNoticedWithinTheHour(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "refused", http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 10, 31, 10, 0, 0, 0, time.UTC)
	access := SecondaryNotEntitled
	var fetches, probes atomic.Int32
	targets := []RefreshTarget{{Symbol: "SYNTHA"}, {Symbol: "SYNTHB"}}
	start := func() *Cache {
		cache := NewCacheMemory(nil, nil)
		cache.fetchURL = srv.URL + "/%s"
		cache.clock = func() time.Time { return now }
		if err := cache.SetSecondaryProvider(WSHProvider, func(context.Context, string) (ProviderFetchResult, error) {
			fetches.Add(1)
			return ProviderFetchResult{Status: rpc.EarningsStatusDate, Entry: Entry{Date: "2026-11-20", ObservedAt: now}}, nil
		}); err != nil {
			t.Fatal(err)
		}
		cache.SetSecondaryEntitlementProbe(func(context.Context) SecondaryAccess {
			probes.Add(1)
			return access
		})
		if err := cache.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
		return cache
	}
	refresh := func(cache *Cache) {
		for range 3 {
			refreshAll(t, cache, targets)
		}
	}
	check := func(step string, wantProbes, wantFetches int32) {
		t.Helper()
		if probes.Load() != wantProbes || fetches.Load() != wantFetches {
			t.Fatalf("%s: %d checks and %d WSH requests, want %d and %d", step, probes.Load(), fetches.Load(), wantProbes, wantFetches)
		}
	}

	cache := start()
	refresh(cache)
	check("first refresh", 1, 0)
	asked := cache.symbols["SYNTHA"].Providers[WSHProvider].LastAttempt.AttemptedAt
	now = now.Add(30 * time.Minute)
	refresh(cache)
	check("half an hour on, the answer holds", 1, 0)
	now = now.Add(31 * time.Minute)
	refresh(cache)
	check("an hour on, still without it", 2, 0)
	if got := cache.symbols["SYNTHA"].Providers[WSHProvider].LastAttempt.AttemptedAt; !got.Equal(asked) {
		t.Fatalf("an unchanged answer rewrote the name's attempt at %s", got)
	}

	access = SecondaryEntitled
	now = now.Add(time.Minute)
	restarted := start()
	refresh(restarted)
	check("after a restart with the subscription", 3, 2)
	if view, ok := restarted.Resolution("SYNTHA"); !ok || view.Status != rpc.EarningsStatusDate || view.Entry.Date != "2026-11-20" {
		t.Fatalf("SYNTHA = %+v, want the WSH date", view)
	}
}
