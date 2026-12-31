// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"testing"
	"time"
)

// The work reading reports what the store saved since it was last read: saves
// and size per document type, and rows and bytes per event and observation
// type newer than the cursor it is given.
func TestWorkCountsReportsSavesAndNewRowsByType(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := t.Context()
	start, err := s.WorkCounts(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(start.Events) != 0 || len(start.Observations) != 0 {
		t.Fatalf("a reading without a cursor counted rows: %+v", start)
	}

	payload := []byte(`{"version":1,"value":42}`)
	doc, err := s.CompareAndSwapStateDocument(ctx, StateDocumentCAS{ScopeKey: "market/a", Kind: "synthetic.v1", JSON: payload})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompareAndSwapStateDocument(ctx, StateDocumentCAS{ScopeKey: "market/a", Kind: "synthetic.v1", ExpectedRevision: doc.Revision, JSON: payload}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.CompareAndSwapStateDocument(ctx, StateDocumentCAS{ScopeKey: "market/b", Kind: "synthetic.v1", JSON: payload}); err != nil {
		t.Fatal(err)
	}
	event := func(key string) EventInput {
		return EventInput{ScopeKey: "daemon", EventKey: key, Type: "synthetic_event", Action: "record", Origin: "daemon", OccurredAt: time.Unix(1_800_000_000, 0), PayloadJSON: []byte(`{"n":1}`)}
	}
	if _, err := s.AppendEvents(ctx, []EventInput{event("one"), event("two")}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendObservation(ctx, ObservationInput{ScopeKey: "market/a", Source: "synthetic", Kind: "synthetic_observation", ObservedAt: time.Unix(1_800_000_000, 0), ContentType: "application/json", Payload: []byte(`{"n":22}`)}); err != nil {
		t.Fatal(err)
	}

	got, err := s.WorkCounts(ctx, &start.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	if got.Store != start.Store || got.Store == "" {
		t.Fatalf("store identity = %q then %q, want one non-empty identity", start.Store, got.Store)
	}
	if got.Commits-start.Commits != 5 {
		t.Fatalf("commits grew by %d, want 5", got.Commits-start.Commits)
	}
	var synthetic DocumentWork
	for _, d := range got.Documents {
		if d.Kind == "synthetic.v1" {
			synthetic = d
		}
	}
	if want := (DocumentWork{Kind: "synthetic.v1", Documents: 2, Saves: 3, Bytes: int64(2 * len(payload))}); synthetic != want {
		t.Fatalf("documents = %+v, want %+v", synthetic, want)
	}
	if want := []RowWork{{Type: "synthetic_event", Rows: 2, Bytes: 14}}; len(got.Events) != 1 || got.Events[0] != want[0] {
		t.Fatalf("events = %+v, want %+v", got.Events, want)
	}
	if want := (RowWork{Type: "synthetic_observation", Rows: 1, Bytes: 8}); len(got.Observations) != 1 || got.Observations[0] != want {
		t.Fatalf("observations = %+v, want %+v", got.Observations, want)
	}
	if got.DatabaseBytes <= 0 {
		t.Fatalf("database size = %d, want the file's size", got.DatabaseBytes)
	}

	// Nothing new after the last cursor: the next reading counts no row.
	again, err := s.WorkCounts(ctx, &got.Cursor)
	if err != nil {
		t.Fatal(err)
	}
	if len(again.Events) != 0 || len(again.Observations) != 0 || again.Cursor != got.Cursor {
		t.Fatalf("a second reading counted rows again: %+v", again)
	}
}

// A reading is a read: it saves nothing, so the commit counter stays where it
// was however often the store is read.
func TestWorkCountsLeavesTheCommitCounterUnchanged(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	ctx := t.Context()
	if _, err := s.CompareAndSwapStateDocument(ctx, StateDocumentCAS{ScopeKey: "market/a", Kind: "synthetic.v1", JSON: []byte(`{"v":1}`)}); err != nil {
		t.Fatal(err)
	}
	before, err := s.AuthorityHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var cursor *WorkCursor
	for range 50 {
		counts, err := s.WorkCounts(ctx, cursor)
		if err != nil {
			t.Fatal(err)
		}
		cursor = &counts.Cursor
	}
	after, err := s.AuthorityHead(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Fatalf("50 readings moved the head from %+v to %+v", before, after)
	}
}
