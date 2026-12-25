// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisioncloses

import (
	"encoding/json"
	"testing"
	"time"

	edgecore "github.com/osauer/canary/v5/internal/edge"
)

func TestEdgeBarCacheMigratesV1WithoutInventingContractProof(t *testing.T) {
	now := time.Date(2026, time.August, 27, 12, 0, 0, 0, time.UTC)
	legacy := EdgeCloses{
		Version: 1, LastFullRevalidation: now.Add(-time.Hour),
		Contracts: map[string]edgeSeries{"1": {ConID: 1, FetchedAt: now.Add(-time.Hour)}},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	cache, err := DecodeEdgeCloses(raw)
	if err != nil {
		t.Fatal(err)
	}
	series := cache.Contracts["1"]
	if cache.Version != edgeClosesVersion || !series.FullRevalidatedAt.IsZero() || cache.MarketContext == nil {
		t.Fatalf("migrated cache invented contract proof: %+v", cache)
	}
	lookback, fetch := refreshPlan(now, false, series)
	if !fetch || lookback != FullLookbackDays {
		t.Fatalf("migrated series plan=(lookback=%d fetch=%v)", lookback, fetch)
	}
}

// A switch to another account or mode starts the bar cache afresh, as it
// always did, but an option's closes are set aside, not dropped: the broker
// deletes them at expiry and they can never be fetched again. They come back
// when the first account does, and are never handed to another account's
// analysis.
func TestEdgeBarCacheKeepsOptionClosesAcrossAScopeSwitch(t *testing.T) {
	day := time.Date(2026, 3, 2, 0, 0, 0, 0, time.UTC)
	live := EdgeCloses{Version: edgeClosesVersion, ScopeFingerprint: "live", LastFullRevalidation: day,
		Contracts: map[string]edgeSeries{
			"1": {ConID: 1, Symbol: "SYNX", Bars: []edgecore.DailyBar{{ConID: 1, Day: day, Close: 100}}},
			"2": {ConID: 2, Option: true, Bars: []edgecore.DailyBar{{ConID: 2, Day: day, Close: 2.4}}},
		},
		MarketContext: map[string]edgeSeries{"SPY": {Symbol: "SPY"}}}

	paper := EdgeClosesForScope(live, "paper")
	if paper.ScopeFingerprint != "paper" || len(paper.Contracts) != 0 || len(paper.MarketContext) != 0 || !paper.LastFullRevalidation.IsZero() {
		t.Fatalf("the other scope did not start afresh: %+v", paper)
	}
	if kept := paper.Parked["live"]; len(kept) != 1 || kept["2"].Bars[0].Close != 2.4 {
		t.Fatalf("the option's closes were not set aside: %+v", paper.Parked)
	}

	back := EdgeClosesForScope(paper, "live")
	if got := back.Contracts["2"]; len(back.Contracts) != 1 || !got.Option || got.Bars[0].Close != 2.4 {
		t.Fatalf("the option's closes did not come back: %+v", back.Contracts)
	}
	if len(back.Parked["live"]) != 0 {
		t.Fatalf("restored closes are still set aside: %+v", back.Parked)
	}
	if same := EdgeClosesForScope(live, "live"); len(same.Contracts) != 2 || len(same.Parked) != 0 {
		t.Fatalf("an unchanged scope lost or parked series: %+v", same)
	}
}
