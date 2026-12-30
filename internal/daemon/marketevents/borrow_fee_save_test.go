// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"context"
	"encoding/json"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The stored fees are the whole of IBKR's file and a week of its rates. In the
// session they are written when a refresh began to fail, and not because a new
// file, or the same file or failure, was read.
func TestBorrowFeesAreStoredForAFailureAndNotForAnotherReading(t *testing.T) {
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
	if got := refresh(borrowFeeRetryAfter); got != 1 {
		t.Fatalf("a new file: revision %d, want 1", got)
	}
	failure = NewBorrowFeeFetchError(rpc.SourceFailureTimeout, rpc.SourceFailureStageFTPControlConnect, true)
	if got := refresh(borrowFeeFreshFor); got != 2 {
		t.Fatalf("the first failure: revision %d, want 2", got)
	}
	if got := refresh(borrowFeeRetryAfter); got != 2 {
		t.Fatalf("the same failure again: revision %d, want 2", got)
	}
	failure = NewBorrowFeeFetchError(rpc.SourceFailureAuthenticationRejected, rpc.SourceFailureStageFTPAuthenticate, true)
	if got := refresh(borrowFeeRetryAfter); got != 3 {
		t.Fatalf("another failure: revision %d, want 3", got)
	}

	// The stop stores the last attempt, so a restart keeps its wait.
	if got := refresh(borrowFeeRetryAfter); got != 3 {
		t.Fatalf("that failure again: revision %d, want 3", got)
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

// feeDays is a store, its cache and an IBKR that publishes a file at each
// quarter hour, by the clock of a synctest bubble.
type feeDays struct {
	t         *testing.T
	store     *corestore.Store
	cache     *Cache
	downloads int
	failure   error
}

// inFeeDays runs test in a bubble that stands one second into the US session
// of Monday 2026-06-08, which ends at 20:00 UTC.
func inFeeDays(t *testing.T, test func(d *feeDays)) {
	synctest.Test(t, func(t *testing.T) {
		d := &feeDays{t: t, store: openMarketTestCoreStore(t)}
		d.sleepTo(time.Date(2026, 6, 8, 13, 30, 1, 0, time.UTC))
		d.start()
		test(d)
	})
}

func (d *feeDays) sleepTo(at time.Time) { time.Sleep(time.Until(at)) }

// start puts a new cache on the store. Without a stop before it, that is what
// a crash leaves.
func (d *feeDays) start() {
	d.t.Helper()
	d.cache = New(Options{Now: time.Now, Sources: Sources{BorrowFees: func(context.Context, string) (BorrowFeeEntry, error) {
		d.downloads++
		if d.failure != nil {
			return BorrowFeeEntry{}, d.failure
		}
		at := d.published()
		return BorrowFeeEntry{AsOf: at, SourceURL: "ftp://synthetic.invalid/usa.txt", Symbols: map[string]BorrowFeeRecord{
			"SYNA": {Symbol: "SYNA", Currency: "USD", ConID: "91001", FeeRate: 60 + float64(at.Unix()/900%97), Available: 1500}}}, nil
	}}})
	if err := d.cache.UseCoreStore(d.store); err != nil {
		d.t.Fatal(err)
	}
}

// clock is the daemon's own call, which needs no reader of the fees.
func (d *feeDays) clock() {
	d.t.Helper()
	if err := d.cache.SaveBorrowFeesAfterClose(d.t.Context()); err != nil {
		d.t.Fatal(err)
	}
}

func (d *feeDays) published() time.Time { return time.Now().UTC().Truncate(15 * time.Minute) }

// serves reads the fees and their dates, and both must be of the file of want.
func (d *feeDays) serves(want time.Time) rpc.SourceHealth {
	d.t.Helper()
	entry, health, err := d.cache.BorrowFees(d.t.Context())
	if err != nil || !entry.AsOf.Equal(want) {
		d.t.Fatalf("at %v: the fees are of %v (%v), want %v", time.Now().UTC(), entry.AsOf, err, want)
	}
	dates := d.cache.BorrowFeeDates(BorrowFeeEntry{})
	if newest := dates[len(dates)-1]; !newest.AsOf.Equal(want) || newest.Rows["SYNA"].Rate != entry.Symbols["SYNA"].FeeRate {
		d.t.Fatalf("at %v: the newest date is %+v, want the file of %v", time.Now().UTC(), newest, want)
	}
	return health
}

// session reads the fees once for each file from now to the close at 20:00 UTC,
// and returns the time of the last file.
func (d *feeDays) session() (last time.Time) {
	d.t.Helper()
	for ; time.Now().UTC().Hour() < 20; time.Sleep(15 * time.Minute) {
		before := d.downloads
		last = d.published()
		d.serves(last)
		d.clock()
		if d.downloads != before+1 {
			d.t.Fatalf("at %v: %d downloads, want one", time.Now().UTC(), d.downloads-before)
		}
	}
	return last
}

// stored is the revision on the disk and the time of its file.
func (d *feeDays) stored() (int64, time.Time) {
	d.t.Helper()
	doc, ok, err := d.store.GetStateDocument(d.t.Context(), borrowFeesScope, borrowFeesStateKind)
	if err != nil || !ok {
		d.t.Fatalf("stored fees: ok=%v err=%v", ok, err)
	}
	var state borrowFeesState
	if err := json.Unmarshal(doc.JSON, &state); err != nil || state.LastGood == nil {
		d.t.Fatalf("stored fees: %+v, %v", state, err)
	}
	return doc.Revision, state.LastGood.AsOf
}

func (d *feeDays) wantStored(revision int64, file time.Time) {
	d.t.Helper()
	if r, at := d.stored(); r != revision || !at.Equal(file) {
		d.t.Fatalf("at %v: revision %d has the file of %v, want revision %d with that of %v", time.Now().UTC(), r, at, revision, file)
	}
}

// IBKR's file is new every quarter hour. Every reader gets the newest, and the
// disk gets the session's last one, after the close.
func TestBorrowFeesAreStoredOnceAfterTheClose(t *testing.T) {
	inFeeDays(t, func(d *feeDays) {
		first := d.published()
		d.clock()
		last := d.session()
		d.wantStored(1, first)
		d.clock()
		d.wantStored(2, last)
		for _, wait := range []time.Duration{time.Second, time.Hour, 16 * time.Hour} {
			time.Sleep(wait)
			d.serves(last)
			d.clock()
			d.wantStored(2, last)
		}

		// The next session begins within a day of that save and stores nothing.
		d.sleepTo(time.Date(2026, 6, 9, 13, 30, 1, 0, time.UTC))
		tuesday := d.session()
		d.wantStored(2, last)
		d.clock()
		d.wantStored(3, tuesday)
	})
}

func TestBorrowFeesAfterACrash(t *testing.T) {
	t.Run("after the close", func(t *testing.T) {
		inFeeDays(t, func(d *feeDays) {
			last := d.session()
			d.clock()
			d.start()
			before := d.downloads
			if health := d.serves(last); health.Status != rpc.SourceStatusOK || d.downloads != before {
				d.t.Fatalf("%d downloads, %+v; want the session's last file as it was", d.downloads-before, health)
			}
			d.wantStored(2, last)
		})
	})
	t.Run("in the session", func(t *testing.T) {
		inFeeDays(t, func(d *feeDays) {
			for range 4 {
				d.serves(d.published())
				time.Sleep(15 * time.Minute)
			}
			d.start()
			before := d.downloads
			d.serves(d.published())
			if d.downloads != before+1 {
				d.t.Fatalf("%d downloads, want one at once", d.downloads-before)
			}
		})
	})
	t.Run("in the session and a start after the close", func(t *testing.T) {
		inFeeDays(t, func(d *feeDays) {
			monday := d.session()
			d.clock()
			d.sleepTo(time.Date(2026, 6, 9, 13, 30, 1, 0, time.UTC))
			d.session()
			d.start()
			if health := d.serves(monday); health.Status != rpc.SourceStatusStale {
				d.t.Fatalf("the file of an earlier session reads as %+v", health)
			}
		})
	})
}

func TestBorrowFeesAfterAnOrderlyStop(t *testing.T) {
	inFeeDays(t, func(d *feeDays) {
		last := d.session()
		if err := d.store.SaveHeldDocuments(d.t.Context()); err != nil {
			d.t.Fatal(err)
		}
		d.wantStored(2, last)
		// The stop left nothing to write after the close.
		d.start()
		d.serves(last)
		d.clock()
		d.wantStored(2, last)
	})
}

func TestTheFirstBorrowFeeFailureIsStoredWithTheNewestFile(t *testing.T) {
	inFeeDays(t, func(d *feeDays) {
		d.serves(d.published())
		time.Sleep(15 * time.Minute)
		newest := d.published()
		d.serves(newest)
		time.Sleep(15 * time.Minute)
		d.failure = NewBorrowFeeFetchError(rpc.SourceFailureTimeout, rpc.SourceFailureStageFTPControlConnect, true)
		d.serves(newest)
		d.wantStored(2, newest)
		// That write left nothing held, so the close has nothing to write.
		d.sleepTo(time.Date(2026, 6, 8, 20, 0, 1, 0, time.UTC))
		d.serves(newest)
		d.clock()
		d.wantStored(2, newest)
	})
}

// A save after the close that fails changes no answer and is tried again.
func TestAFailedSaveAfterTheCloseIsTriedAgain(t *testing.T) {
	inFeeDays(t, func(d *feeDays) {
		last := d.session()
		closed := openMarketTestCoreStore(d.t)
		if err := closed.Close(); err != nil {
			d.t.Fatal(err)
		}
		d.cache.authority = closed
		if err := d.cache.SaveBorrowFeesAfterClose(d.t.Context()); err == nil {
			d.t.Fatal("a save on a closed store reported no error")
		}
		if health := d.serves(last); health.Status != rpc.SourceStatusOK || health.RefreshState != rpc.SourceRefreshNotDue || health.LastFailure != nil {
			d.t.Fatalf("the failed save shows in %+v", health)
		}
		d.cache.authority = d.store
		d.clock()
		d.wantStored(2, last)
	})
}
