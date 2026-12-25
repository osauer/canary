// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

func openYieldRecordsStore(t *testing.T) *corestore.Store {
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

// The records are read from the store once: a second load keeps what was noted
// since, and what was saved is there for the next daemon.
func TestBondYieldRecordsLoadOnceAndOutliveTheDaemon(t *testing.T) {
	store := openYieldRecordsStore(t)
	day := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	var r bondYieldRecords
	r.load(store)
	r.note(7601, day, bondYieldRecord{Date: "2026-10-12", YieldPct: 2.1})
	r.load(store)
	if len(r.doc.Lines["7601"]) != 1 {
		t.Fatalf("a second load dropped an unsaved record: %+v", r.doc.Lines)
	}
	r.save(t.Context(), store, day)
	var next bondYieldRecords
	next.load(store)
	if got := next.doc.Lines["7601"]; len(got) != 1 || got[0].YieldPct != 2.1 {
		t.Fatalf("the saved record did not come back: %+v", next.doc.Lines)
	}
}

// Positions reads overlap: every load, note and save holds the records' lock.
// Under the race detector this fails when one of them drops it.
func TestBondYieldRecordsHoldTheirLock(t *testing.T) {
	store := openYieldRecordsStore(t)
	day := time.Date(2026, 10, 12, 0, 0, 0, 0, time.UTC)
	var r bondYieldRecords
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			r.load(store)
			r.note(7600+i, day, bondYieldRecord{Date: "2026-10-12", YieldPct: float64(i)})
			r.save(t.Context(), store, day)
		})
	}
	wg.Wait()
	if len(r.doc.Lines) != 8 {
		t.Fatalf("overlapping reads lost a line: %+v", r.doc.Lines)
	}
}
