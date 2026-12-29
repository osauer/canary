// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/marketevents"
)

// The daemon's own stop writes what a save rule has held back: the store then
// has the last reading, though that reading brought nothing new.
func TestAnOrderlyStopWritesHeldDocuments(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	store, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	open := time.Date(2026, 6, 8, 14, 0, 0, 0, time.UTC)
	now := open
	fees := marketevents.New(marketevents.Options{Now: func() time.Time { return now }, Sources: marketevents.Sources{
		BorrowFees: func(context.Context, string) (marketevents.BorrowFeeEntry, error) {
			return marketevents.BorrowFeeEntry{AsOf: open.Add(-10 * time.Minute), SourceURL: "synthetic",
				Symbols: map[string]marketevents.BorrowFeeRecord{"SYNA": {Symbol: "SYNA", FeeRate: 65, Available: 1500}}}, nil
		}}})
	if err := fees.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	stored := func(s *corestore.Store) string {
		t.Helper()
		doc, ok, err := s.GetStateDocument(context.Background(), "market/events/borrow-fees", "borrow_fees.current.v1")
		if err != nil || !ok {
			t.Fatalf("stored fees: ok=%v err=%v", ok, err)
		}
		return string(doc.JSON)
	}
	for _, at := range []time.Time{open, open.Add(6 * time.Minute)} {
		now = at
		if _, _, err := fees.BorrowFees(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	const last = `"completed_at":"2026-06-08T14:06:00Z"`
	if got := stored(store); strings.Contains(got, last) {
		t.Fatalf("the second reading of one file was stored at once: %s", got)
	}
	s := &Server{coreStore: store, now: func() time.Time { return now }}
	s.Stop()

	reopened, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	if got := stored(reopened); !strings.Contains(got, last) {
		t.Fatalf("after an orderly stop the store has %s, want the last reading", got)
	}
}
