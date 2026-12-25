// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/setups"
)

func TestSetupProfileWaitHonorsCancellation(t *testing.T) {
	var cache Bars
	if err := cache.lock(t.Context()); err != nil {
		t.Fatal(err)
	}
	defer cache.unlock()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if !errors.Is(cache.lock(ctx), context.Canceled) {
		t.Fatal("cache blocked cancellation")
	}
}

func TestSetupFetchRangesAreSingleBoundedReads(t *testing.T) {
	ny := newYork(t)
	_, window, err := SessionWindows(time.Date(2026, 9, 30, 10, 17, 0, 0, ny), 20)
	if err != nil {
		t.Fatal(err)
	}
	ranges := fetchRanges(window)
	covered := 0
	for _, r := range ranges {
		if r[1].Sub(r[0]) > ReadSpan || !r[1].After(r[0]) {
			t.Fatalf("range %v exceeds one bounded read", r)
		}
		for _, w := range window {
			if !w.Open.Before(r[0]) && !w.Close.After(r[1]) {
				covered++
			}
		}
	}
	if covered != 20 || len(ranges) != 1 {
		t.Fatalf("ranges %d covered %d sessions", len(ranges), covered)
	}
	if got := fetchRanges(window[18:]); len(got) != 1 {
		t.Fatalf("adjacent sessions use %d reads", len(got))
	}
	// Sessions further apart than one read may span are read separately.
	_, long, err := SessionWindows(time.Date(2026, 9, 30, 10, 17, 0, 0, ny), 40)
	if err != nil {
		t.Fatal(err)
	}
	if got := fetchRanges([]setups.Session{long[0], long[39]}); len(got) != 2 {
		t.Fatalf("distant sessions use %d reads", len(got))
	}
}

func TestSetupMissMemoryIsBounded(t *testing.T) {
	var cache Bars
	at := time.Date(2026, 9, 30, 14, 0, 0, 0, time.UTC)
	for i := range missLimit + 10 {
		cache.rememberMiss(strconv.Itoa(i), "2026-09-30", "baseline_bars_incomplete", at.Add(time.Duration(i)*time.Millisecond))
	}
	if len(cache.misses) != missLimit {
		t.Fatalf("misses = %d", len(cache.misses))
	}
	if _, ok := cache.miss("0", "2026-09-30", at); ok {
		t.Fatal("oldest miss survived the bound")
	}
	// Expired entries are dropped before anything live.
	cache.rememberMiss("late", "2026-09-30", "baseline_bars_incomplete", at.Add(missTTL+time.Minute))
	if len(cache.misses) != 1 {
		t.Fatalf("expired misses kept: %d", len(cache.misses))
	}
}

func TestSetupProfileEvictionPrefersRowsOutsideTheLiveSession(t *testing.T) {
	live := "2026-09-30"
	p := Bars{live: live, today: map[string]bool{}, rows: map[string]*baselineRow{}}
	for i := range 18 {
		key := fmt.Sprintf("live%02d", i)
		p.today[key] = true
		p.rows[key] = &baselineRow{session: live, used: uint64(10 + i)}
	}
	p.today["live18"], p.today["live19"] = true, true
	p.rows["stale"] = &baselineRow{session: "2026-09-29", used: 30}
	p.rows["replay"] = &baselineRow{session: "2026-09-15", used: 40}
	// At capacity a live row evicts the least recently used row outside the
	// live session, however recently live rows were used.
	if !p.admit(live) || p.rows["stale"] != nil || len(p.rows) != 19 {
		t.Fatalf("first eviction kept %v", slices.Sorted(maps.Keys(p.rows)))
	}
	p.rows["live18"] = &baselineRow{session: live, used: 50}
	if !p.admit(live) || p.rows["replay"] != nil {
		t.Fatalf("second eviction kept %v", slices.Sorted(maps.Keys(p.rows)))
	}
	p.rows["live19"] = &baselineRow{session: live, used: 51}
	// Only live rows remain: a replay is served without being kept, and a
	// live row past the bound replaces the least recently used live row.
	if p.admit("2026-09-15") || len(p.rows) != 20 {
		t.Fatal("a replay evicted a live profile")
	}
	if !p.admit(live) || p.rows["live00"] != nil || len(p.rows) != 19 {
		t.Fatalf("live eviction kept %v", slices.Sorted(maps.Keys(p.rows)))
	}
	// The bound follows the distinct contracts evaluated in the live session
	// up to 40.
	for i := range 25 {
		p.today[fmt.Sprintf("extra%02d", i)] = true
	}
	if p.capacity() != 40 {
		t.Fatalf("capacity = %d", p.capacity())
	}
	p.today = map[string]bool{"a": true}
	if p.capacity() != 20 {
		t.Fatalf("capacity = %d", p.capacity())
	}
}
