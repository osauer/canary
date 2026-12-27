// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketevents

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr"
)

// The halt feed restamps its own date on every read. Unchanged records are
// saved every unchangedSaveEvery; a new halt is saved at once.
func TestUnchangedHaltsAreNotSavedForTheFeedsOwnStamp(t *testing.T) {
	start := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	now := start
	records := []haltRecord{{Symbol: "SYNA", HaltedAt: start.Add(-time.Hour), ReasonCode: "T1"}}
	c := New(Options{Now: func() time.Time { return now }, Sources: Sources{Halts: func(context.Context) (HaltsEntry, error) {
		return HaltsEntry{AsOf: now, SourceURL: "synthetic", Records: records}, nil
	}}})
	store := openMarketTestCoreStore(t)
	if err := c.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	read := func(at time.Time) int64 {
		now = at
		c.halts.FetchedAt = time.Time{}
		entry, health, err := c.loadHalts(t.Context(), at)
		if err != nil || health.Status != rpc.SourceStatusOK || !entry.AsOf.Equal(at) {
			t.Fatalf("read at %v: as of %v, %+v, %v", at, entry.AsOf, health, err)
		}
		doc, _, err := store.GetStateDocument(t.Context(), haltsScope, HaltsStateKind)
		if err != nil {
			t.Fatal(err)
		}
		return doc.Revision
	}
	first := read(start)
	if got := read(start.Add(5 * time.Minute)); got != first {
		t.Fatalf("unchanged halts were saved: revision %d after %d", got, first)
	}
	records = append(records, haltRecord{Symbol: "SYNB", HaltedAt: start, ReasonCode: "T1"})
	if got := read(start.Add(6 * time.Minute)); got != first+1 {
		t.Fatalf("a new halt: revision %d, want %d", got, first+1)
	}
	if got := read(start.Add(6*time.Minute + unchangedSaveEvery)); got != first+2 {
		t.Fatalf("after %v: revision %d, want %d", unchangedSaveEvery, got, first+2)
	}
}

// The broker resends shortable shares all day. The reading always uses the
// latest tick; the saved record, which nothing is restored from, follows every
// unchangedSaveEvery.
func TestShortableSharesAreSavedAtIntervals(t *testing.T) {
	start := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	now := start
	c := New(Options{Now: func() time.Time { return now }})
	store := openMarketTestCoreStore(t)
	if err := c.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	read := func(at time.Time, shares int64) int64 {
		now = at
		md := &ibkr.MarketData{ShortableObserved: true, ShortableShares: shares, ShortableTickAt: at, DataType: "live"}
		health := c.readBorrowInventory(t.Context(), []string{"SYNTH"}, nil, ibkr.ConnectorSessionBinding{}, &rpc.MarketEventsResult{},
			func() bool { return true }, func(string) *ibkr.MarketData { return md },
			func(context.Context, string) (*ibkr.MarketData, error) { return md, nil })
		if health.Status != rpc.SourceStatusOK || c.shortableReceipts["SYNTH"].ShortableShares != shares {
			t.Fatalf("read at %v: %+v, kept %+v", at, health, c.shortableReceipts["SYNTH"])
		}
		doc, _, err := store.GetStateDocument(t.Context(), borrowInventoryScope, borrowInventoryStateKind)
		if err != nil {
			t.Fatal(err)
		}
		return doc.Revision
	}
	first := read(start, 100)
	if got := read(start.Add(time.Minute), 200); first == 0 || got != first {
		t.Fatalf("a resent tick was saved: revision %d after %d", got, first)
	}
	if got := read(start.Add(unchangedSaveEvery), 300); got != first+1 {
		t.Fatalf("after %v: revision %d, want %d", unchangedSaveEvery, got, first+1)
	}
}
