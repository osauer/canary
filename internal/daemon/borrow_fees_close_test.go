// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/marketevents"
)

// The session's last borrow-fee file reaches the disk after the close though
// nobody reads the fees again.
func TestTheDaemonSavesTheLastBorrowFeesAfterTheCloseUnasked(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = store.Close() }()
		fees := marketevents.New(marketevents.Options{Now: time.Now, Sources: marketevents.Sources{
			BorrowFees: func(context.Context, string) (marketevents.BorrowFeeEntry, error) {
				return marketevents.BorrowFeeEntry{AsOf: time.Now().UTC().Truncate(15 * time.Minute), SourceURL: "synthetic",
					Symbols: map[string]marketevents.BorrowFeeRecord{"SYNA": {Symbol: "SYNA", FeeRate: 65, Available: 1500}}}, nil
			}}})
		if err := fees.UseCoreStore(store); err != nil {
			t.Fatal(err)
		}
		for _, at := range []time.Time{
			time.Date(2026, 6, 8, 19, 30, 1, 0, time.UTC),
			time.Date(2026, 6, 8, 19, 45, 1, 0, time.UTC),
		} {
			time.Sleep(time.Until(at))
			if _, _, err := fees.BorrowFees(t.Context()); err != nil {
				t.Fatal(err)
			}
		}
		hasLast := func() bool {
			t.Helper()
			doc, ok, err := store.GetStateDocument(t.Context(), "market/events/borrow-fees", "borrow_fees.current.v1")
			if err != nil || !ok {
				t.Fatalf("stored fees: ok=%v err=%v", ok, err)
			}
			return strings.Contains(string(doc.JSON), `"as_of":"2026-06-08T19:45:00Z"`)
		}

		s := &Server{coreStore: store, now: time.Now}
		s.storage.productionStateDatabase = true
		s.marketCaches.marketEvents = fees
		ctx, cancel := context.WithCancel(t.Context())
		s.startDataHealthChecks(ctx)
		defer s.marketCaches.dataHealthLoopWG.Wait()
		defer cancel()

		time.Sleep(time.Until(time.Date(2026, 6, 8, 19, 59, 0, 0, time.UTC)))
		if hasLast() {
			t.Fatal("the last file was written in the session")
		}
		time.Sleep(2 * time.Minute)
		synctest.Wait()
		if !hasLast() {
			t.Fatal("a minute after the close the last file is not on the disk")
		}
	})
}
