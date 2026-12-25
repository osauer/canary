// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposallog

import (
	"context"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Whoever works on the database through the store holds the store's lock while
// it does, so no proposal is saved between its read and its write.
func TestProposalStoreHoldsItsLockForWithCore(t *testing.T) {
	core := openTestCore(t)
	store := NewProposals(core, time.Now)
	saved := make(chan error, 1)
	if err := store.WithCore(func(got *corestore.Store) error {
		if got != core {
			t.Errorf("withCore handed out %p, want %p", got, core)
		}
		go func() {
			saved <- store.AppendEvent(Event{Type: "submitted", Key: "k", OrderRef: "synthetic"})
		}()
		select {
		case err := <-saved:
			t.Errorf("an event was written while withCore ran (%v)", err)
			saved <- err
		case <-time.After(50 * time.Millisecond):
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if err := <-saved; err != nil {
		t.Fatal(err)
	}
	if err := NewProposals(nil, time.Now).WithCore(func(got *corestore.Store) error {
		if got != nil {
			t.Error("a store that is not attached handed out a database")
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// A mark recorded before a restart is not recorded again after it, and an
// attachment that cannot read the marks fails.
func TestProposalOutcomesKnowTheirMarksAfterARestart(t *testing.T) {
	core := openTestCore(t)
	at := time.Date(2026, time.September, 21, 14, 0, 0, 0, time.UTC)
	mark := DailyMark(rpc.TradeProposal{Key: "trailing_stop:1", Symbol: "TEST"}, at)
	for range 2 {
		store := NewOutcomes(time.Now)
		if err := store.BindCore(core); err != nil {
			t.Fatal(err)
		}
		if err := store.AppendMark(mark); err != nil {
			t.Fatal(err)
		}
	}
	events, err := core.LoadEvents(context.Background(), corestore.EventQuery{Type: outcomeEventType})
	if err != nil || len(events) != 1 {
		t.Fatalf("%d marks recorded (%v), want one", len(events), err)
	}
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
	if err := NewOutcomes(time.Now).BindCore(core); err == nil {
		t.Fatal("a closed database attached")
	}
}
