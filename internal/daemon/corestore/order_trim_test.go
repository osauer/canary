// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"slices"
	"testing"
	"time"
)

// Only waiting orders' answers can be trimmed, a refused batch changes nothing,
// and afterwards the guards stand and the store opens.
func TestTrimOrderAnswersDeletesOnlyWaitingAnswers(t *testing.T) {
	t.Parallel()
	store, path := openTestStore(t)
	waiting, filled := map[string]any{"status": "PreSubmitted"}, map[string]any{"status": "Filled"}
	seqs, err := store.AppendOrderEvents(t.Context(), []OrderEventRecord{
		orderMessage(t, "a", 0, 0, "send-attempted", nil),
		orderMessage(t, "a", 1, time.Minute, "broker-acknowledged", waiting),
		orderMessage(t, "a", 2, time.Minute, "status-updated", waiting),
		orderMessage(t, "a", 3, 2*time.Minute, "status-updated", filled),
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, seq := range map[string]int64{"a send": seqs[0], "a fill": seqs[3], "no event": seqs[3] + 100} {
		if n, err := store.TrimOrderAnswers(t.Context(), [][2]int64{{seqs[1], seq}}, repeatStart); err == nil || n != 0 {
			t.Errorf("%s: %d deleted, %v; want the batch refused", name, n, err)
		}
	}
	if got := storedOrderKeys(t, store); len(got) != 4 {
		t.Fatalf("a refused batch left %q", got)
	}
	before, err := store.AuthorityHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if n, err := store.TrimOrderAnswers(t.Context(), [][2]int64{{seqs[1], seqs[2]}}, repeatStart); err != nil || n != 2 {
		t.Fatalf("%d deleted, %v", n, err)
	}
	if got := storedOrderKeys(t, store); !slices.Equal(got, []string{"a-0", "a-3"}) {
		t.Fatalf("kept %q", got)
	}
	after, err := store.AuthorityHead(t.Context())
	if err != nil || after.HeadGeneration != before.HeadGeneration+1 || after.LastEventSeq != before.LastEventSeq {
		t.Fatalf("head %+v after %+v, %v", after, before, err)
	}
	for _, table := range []string{"order_events", "event_log"} {
		if _, err := store.db.ExecContext(t.Context(), `DELETE FROM `+table); err == nil {
			t.Fatalf("%s accepted a delete after the trim", table)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Open(t.Context(), Options{Path: path, MinimumHead: &after})
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	_ = reopened.Close()
}
