// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The stored fees are the whole of IBKR's file and a week of its rates. They
// are written when IBKR published a new file or a refresh began to fail, and
// not because the same file, or the same failure, was read once more.
func TestBorrowFeesAreStoredForANewFileAndNotForAnotherReading(t *testing.T) {
	open := time.Date(2026, 6, 8, 14, 0, 0, 0, time.UTC)
	now, fileAt, rate, downloads := open, open.Add(-10*time.Minute), 65.0, 0
	var failure error
	sources := Sources{BorrowFees: func(context.Context, string) (BorrowFeeEntry, error) {
		downloads++
		if failure != nil {
			return BorrowFeeEntry{}, failure
		}
		return BorrowFeeEntry{AsOf: fileAt, SourceURL: "ftp://ftp3.interactivebrokers.com/usa.txt",
			Symbols: map[string]BorrowFeeRecord{"SYNA": {Symbol: "SYNA", Currency: "USD", ConID: "91001", FeeRate: rate, Available: 1500}}}, nil
	}}
	store := openMarketTestCoreStore(t)
	start := func() *Cache {
		t.Helper()
		c := New(Options{Now: func() time.Time { return now }, Sources: sources})
		if err := c.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
		return c
	}
	c := start()
	// refresh reads the fees after a wait, sees one download, and returns the
	// stored revision.
	refresh := func(after time.Duration) int64 {
		t.Helper()
		now = now.Add(after)
		before := downloads
		if _, _, err := c.BorrowFees(t.Context()); err != nil && failure == nil {
			t.Fatal(err)
		}
		if downloads != before+1 {
			t.Fatalf("at %v: %d downloads, want one", now, downloads-before)
		}
		doc, ok, err := store.GetStateDocument(t.Context(), borrowFeesScope, borrowFeesStateKind)
		if err != nil || !ok {
			t.Fatalf("stored fees: ok=%v err=%v", ok, err)
		}
		return doc.Revision
	}
	if got := refresh(0); got != 1 {
		t.Fatalf("the first file: revision %d, want 1", got)
	}
	// The file ages past 15 minutes before IBKR replaces it, and is read again.
	if got := refresh(6 * time.Minute); got != 1 {
		t.Fatalf("the same file read again: revision %d, want 1", got)
	}
	if got := refresh(borrowFeeRetryAfter); got != 1 {
		t.Fatalf("the same file read a third time: revision %d, want 1", got)
	}
	fileAt, rate = now.Add(borrowFeeRetryAfter-time.Minute), 66
	if got := refresh(borrowFeeRetryAfter); got != 2 {
		t.Fatalf("a new file: revision %d, want 2", got)
	}
	failure = NewBorrowFeeFetchError(rpc.SourceFailureTimeout, rpc.SourceFailureStageFTPControlConnect, true)
	if got := refresh(borrowFeeFreshFor); got != 3 {
		t.Fatalf("the first failure: revision %d, want 3", got)
	}
	if got := refresh(borrowFeeRetryAfter); got != 3 {
		t.Fatalf("the same failure again: revision %d, want 3", got)
	}
	failure = NewBorrowFeeFetchError(rpc.SourceFailureAuthenticationRejected, rpc.SourceFailureStageFTPAuthenticate, true)
	if got := refresh(borrowFeeRetryAfter); got != 4 {
		t.Fatalf("another failure: revision %d, want 4", got)
	}

	// The stop stores the last attempt, so a restart keeps its wait.
	if got := refresh(borrowFeeRetryAfter); got != 4 {
		t.Fatalf("that failure again: revision %d, want 4", got)
	}
	if err := store.SaveHeldDocuments(t.Context()); err != nil {
		t.Fatal(err)
	}
	c = start()
	now = now.Add(borrowFeeRetryAfter - time.Second)
	before := downloads
	_, health, _ := c.BorrowFees(t.Context())
	if downloads != before || health.RefreshState != rpc.SourceRefreshFetchFailedBackoff {
		t.Fatalf("after an orderly restart: %d downloads, %+v; want the wait kept", downloads-before, health)
	}
}

// A document an older version wrote is replaced on load through the same save.
func TestTheFirstBorrowFeeDocumentIsUpgradedOnLoad(t *testing.T) {
	store := openMarketTestCoreStore(t)
	raw := []byte(`{"version":1,"entry":{"fetched_at":"2026-06-08T14:00:00Z","as_of":"2026-06-08T13:50:00Z","source_url":"synthetic","symbols":{"SYNA":{"symbol":"SYNA","rebate_rate":0,"fee_rate":65,"available":1}}}}`)
	if _, err := store.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{ScopeKey: borrowFeesScope, Kind: borrowFeesStateKind, JSON: raw}); err != nil {
		t.Fatal(err)
	}
	c := New(Options{Now: func() time.Time { return time.Date(2026, 6, 8, 14, 1, 0, 0, time.UTC) }})
	if err := c.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	if doc, _, err := store.GetStateDocument(t.Context(), borrowFeesScope, borrowFeesStateKind); err != nil || doc.Revision != 2 || c.borrowFees.Symbols["SYNA"].FeeRate != 65 {
		t.Fatalf("after the load: revision %d, %+v, %v", doc.Revision, c.borrowFees, err)
	}
}
