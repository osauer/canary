// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammastore

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

func openTestCoreStore(t *testing.T) *corestore.Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(dir, "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	return store
}

// The carried open-interest document keeps only what the gamma compute would
// still read: a contract past its settlement or observed outside the carry
// window is dropped on the next save. Before 2026-12 nothing was ever dropped
// and every expired SPX/SPY contract stayed in the document for good.
func TestGammaOpenInterestSaveDropsWhatNoReadWouldCarry(t *testing.T) {
	store := NewOpenInterestStore(openTestCoreStore(t))
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC) // 10:00 New York
	rec := func(expiry string, observed time.Time) OIRecord {
		return OIRecord{Underlying: "SPY", TradingClass: "SPY", Expiry: expiry, ExpiryYMD: expiry, Strike: 600, Right: "C", OpenInterest: 100, ObservedAt: observed, SourceStatus: "observed"}
	}
	if err := store.SaveMerged(map[string]OIRecord{
		"expired": rec("20261204", now.Add(-48*time.Hour)),
		"aged":    rec("20261218", now.Add(-oiCarryMaxAge-time.Hour)),
		"carried": rec("20261218", now.Add(-24*time.Hour)),
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMerged(map[string]OIRecord{"fresh": rec("20261211", now)}); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got["carried"].OpenInterest != 100 || got["fresh"].OpenInterest != 100 {
		t.Fatalf("kept %d records %v, want only the carried and the fresh one", len(got), got)
	}
	for key := range got {
		if !ValidCarriedOI(got[key], now) {
			t.Fatalf("kept %s, which no read would carry", key)
		}
	}
}

// Gamma computes for different scopes can overlap, and an abandoned one can
// finish late. A save from an older compute keeps a newer compute's records.
func TestGammaOpenInterestSaveFromAnOlderComputeKeepsNewerRecords(t *testing.T) {
	store := NewOpenInterestStore(openTestCoreStore(t))
	now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
	rec := func(observed time.Time) OIRecord {
		return OIRecord{Underlying: "SPX", TradingClass: "SPXW", Expiry: "20261218", ExpiryYMD: "20261218", Strike: 6000, Right: "P", OpenInterest: 100, ObservedAt: observed, SourceStatus: "observed"}
	}
	if err := store.SaveMerged(map[string]OIRecord{"newer": rec(now), "shared": rec(now)}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMerged(map[string]OIRecord{"older": rec(now.Add(-10 * time.Minute)), "shared": rec(now.Add(-10 * time.Minute))}); err != nil {
		t.Fatal(err)
	}
	got, err := store.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !got["newer"].ObservedAt.Equal(now) || !got["shared"].ObservedAt.Equal(now) {
		t.Fatalf("records after an older save = %v, want the newer ones kept", got)
	}
}
