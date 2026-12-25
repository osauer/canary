// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Many readers ask at once for a file that is already old when it arrives.
// One download answers them all, also in a restarted daemon, until the wait of
// fifteen minutes has passed. While the download runs, everything else the
// cache answers stays available: no lock is held across it.
func TestBorrowFeeReadersShareOneDownloadOfAnOldFile(t *testing.T) {
	open := time.Date(2026, 6, 8, 16, 0, 0, 0, time.UTC)
	var clock atomic.Pointer[time.Time]
	clock.Store(&open)
	var downloads atomic.Int32
	started, release := make(chan struct{}, 64), make(chan struct{})
	options := Options{Now: func() time.Time { return *clock.Load() }, Sources: Sources{
		BorrowFees: func(ctx context.Context, _ string) (BorrowFeeEntry, error) {
			downloads.Add(1)
			started <- struct{}{}
			select {
			case <-release:
			case <-ctx.Done():
				return BorrowFeeEntry{}, ctx.Err()
			}
			return BorrowFeeEntry{AsOf: open.Add(-borrowFeeFreshFor - 5*time.Minute), SourceURL: "ftp://synthetic.invalid/usa.txt",
				Symbols: map[string]BorrowFeeRecord{"SYNA": {Symbol: "SYNA", ConID: "91001", Currency: "USD", FeeRate: 65}}}, nil
		},
	}}
	store := openMarketTestCoreStore(t)
	newCache := func() *Cache {
		c := New(options)
		if err := c.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
		return c
	}
	type answer struct {
		symbols int
		health  rpc.SourceHealth
		err     error
	}
	const readers = 16
	ask := func(c *Cache) <-chan answer {
		out := make(chan answer, readers)
		for range readers {
			go func() {
				entry, health, err := c.BorrowFees(t.Context())
				out <- answer{len(entry.Symbols), health, err}
			}()
		}
		return out
	}
	check := func(out <-chan answer, wantDownloads int32) {
		t.Helper()
		for range readers {
			select {
			case a := <-out:
				if a.err != nil || a.symbols != 1 || a.health.Status != rpc.SourceStatusStale || a.health.NextAttempt == nil || BorrowFeePolicyUsable(a.health) {
					t.Fatalf("reader got %d symbols, %+v, %v; want the old file, judged old, with its next attempt", a.symbols, a.health, a.err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("a reader never returned")
			}
		}
		if n := downloads.Load(); n != wantDownloads {
			t.Fatalf("%d downloads for %d readers, want %d", n, readers, wantDownloads)
		}
	}

	cache := newCache()
	out := ask(cache)
	<-started
	free := make(chan struct{})
	go func() {
		defer close(free)
		cache.RememberCanonicalScope([]string{"SYNA"}, nil, stateio.BrokerScope{})
		cache.ScopeFor([]string{"SYNA"}, stateio.BrokerScope{})
		cache.BorrowFeeDates(BorrowFeeEntry{})
		cache.BorrowFeeReceiptAt()
		cache.ClearShortableAbsence()
	}()
	select {
	case <-free:
	case <-time.After(5 * time.Second):
		t.Fatal("a running download holds the cache's lock")
	}
	close(release)
	check(out, 1)

	later := open.Add(borrowFeeRetryAfter - time.Second)
	clock.Store(&later)
	check(ask(cache), 1)
	restarted := newCache()
	check(ask(restarted), 1)
	due := open.Add(borrowFeeRetryAfter)
	clock.Store(&due)
	check(ask(restarted), 2)
}

// The lending screen reads the fee dates while a download replaces them. Run
// with the race detector.
func TestBorrowFeeDatesAreReadBesideDownloads(t *testing.T) {
	open := time.Date(2026, 6, 8, 14, 0, 0, 0, time.UTC)
	var clock atomic.Pointer[time.Time]
	clock.Store(&open)
	cache := New(Options{Now: func() time.Time { return *clock.Load() }, Sources: Sources{
		BorrowFees: func(context.Context, string) (BorrowFeeEntry, error) {
			return BorrowFeeEntry{AsOf: *clock.Load(), SourceURL: "ftp://synthetic.invalid/usa.txt",
				Symbols: map[string]BorrowFeeRecord{"SYNA": {Symbol: "SYNA", ConID: "91001", Currency: "USD", FeeRate: 65}}}, nil
		},
	}})
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
				}
				if dates := cache.BorrowFeeDates(BorrowFeeEntry{}); len(dates) > 5 {
					t.Errorf("five days of files gave %d dates", len(dates))
					return
				}
			}
		})
	}
	for i := range 5 * 18 { // Monday to Friday, a new file whenever the last one aged
		now := open.AddDate(0, 0, i/18).Add(time.Duration(i%18) * (borrowFeeFreshFor + time.Minute))
		clock.Store(&now)
		if entry, _, err := cache.BorrowFees(t.Context()); err != nil || !entry.AsOf.Equal(now) {
			t.Fatalf("download %d: as of %s, %v", i, entry.AsOf, err)
		}
	}
	close(stop)
	wg.Wait()
	if n := HighFeeDates(cache.BorrowFeeDates(BorrowFeeEntry{}), "SYNA", "91001", 50, *clock.Load()); n != 5 {
		t.Fatalf("%d high dates after five days, want 5", n)
	}
}
