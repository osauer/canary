// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// The kinds are real ones: SaveStateDocuments reads their rules.
const (
	togetherEveryCall = "regime_snapshot.current.v1"
	togetherOnChange  = "regime_snapshot.projections.v1"
	togetherOther     = "rules_regime_stage"
	togetherPaced     = "risk_capital"
)

func together(kind string, revision int64, figure int) StateDocumentCAS {
	return StateDocumentCAS{ScopeKey: savedScope, Kind: kind, ExpectedRevision: revision, JSON: fmt.Appendf(nil, `{"n":%d}`, figure)}
}

func togetherEvent(key string) EventInput {
	return EventInput{ScopeKey: savedScope, EventKey: key, Type: "synthetic", Action: "record", Origin: "daemon",
		OccurredAt: time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC), PayloadJSON: []byte(`{}`)}
}

func headOf(t *testing.T, s *Store) AuthorityHead {
	t.Helper()
	head, err := s.AuthorityHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return head
}

func TestDocumentsSavedTogetherAreOneCommit(t *testing.T) {
	t.Parallel()
	s := openObservedStore(t)
	before := headOf(t, s)
	var told StateDocument
	saved, err := s.SaveStateDocuments(t.Context(), StateCommit{Documents: []StateDocumentCAS{together(togetherEveryCall, 0, 1)}},
		func(docs []StateDocument) (StateCommit, error) {
			told = docs[0]
			return StateCommit{Documents: []StateDocumentCAS{together(togetherOnChange, 0, 1), together(togetherOther, 0, 1)}, Events: []EventInput{togetherEvent("first")}}, nil
		})
	if err != nil || len(saved) != 3 {
		t.Fatalf("saved %d documents: %v", len(saved), err)
	}
	after := headOf(t, s)
	if after.HeadGeneration != before.HeadGeneration+1 || after.LastEventSeq <= before.LastEventSeq {
		t.Fatalf("the head went from %+v to %+v, want one commit with an event", before, after)
	}
	for _, doc := range saved {
		stored, ok, err := s.GetStateDocument(t.Context(), savedScope, doc.Kind)
		if err != nil || !ok || stored.Revision != 1 || !stored.UpdatedAt.Equal(told.UpdatedAt) || !doc.UpdatedAt.Equal(told.UpdatedAt) {
			t.Fatalf("%s is stored as %+v (%v), want revision 1 at the commit time %v the others were told", doc.Kind, stored, err, told.UpdatedAt)
		}
	}

	// Bytes that are stored already stay, except of a kind every call writes.
	saved, err = s.SaveStateDocuments(t.Context(), StateCommit{Documents: []StateDocumentCAS{together(togetherEveryCall, 1, 1), together(togetherOnChange, 1, 1)}}, nil)
	if err != nil || saved[0].Revision != 2 || saved[1].Revision != 1 || !saved[1].UpdatedAt.Equal(told.UpdatedAt) {
		t.Fatalf("repeated bytes saved as %+v: %v", saved, err)
	}
	before = headOf(t, s)
	if _, err := s.SaveStateDocuments(t.Context(), StateCommit{Documents: []StateDocumentCAS{together(togetherOnChange, 1, 1)}}, nil); err != nil || headOf(t, s) != before {
		t.Fatalf("nothing new still moved the head from %+v to %+v (%v)", before, headOf(t, s), err)
	}
}

func TestDocumentsSavedTogetherAreAllOrNone(t *testing.T) {
	t.Parallel()
	refused := errors.New("refused")
	derives := func(commit StateCommit) func([]StateDocument) (StateCommit, error) {
		return func([]StateDocument) (StateCommit, error) { return commit, nil }
	}
	for _, tc := range []struct {
		name   string
		derive func([]StateDocument) (StateCommit, error)
		want   func(error) bool
		latch  string
	}{
		{"a conflict on the last", derives(StateCommit{Documents: []StateDocumentCAS{together(togetherOnChange, 1, 2), together(togetherOther, 0, 2)}}),
			func(err error) bool { return errors.Is(err, ErrRevisionConflict) }, ""},
		{"a lost write on the last", derives(StateCommit{Documents: []StateDocumentCAS{together(togetherOnChange, 1, 2), together(togetherOther, 7, 2)}}),
			func(err error) bool {
				conflict, ok := errors.AsType[*RevisionConflictError](err)
				return ok && conflict.LostWrite()
			}, "lost_write"},
		{"an event that is there", derives(StateCommit{Documents: []StateDocumentCAS{together(togetherOther, 1, 2)}, Events: []EventInput{togetherEvent("first")}}),
			func(err error) bool { return err != nil }, ""},
		{"a refusal", func([]StateDocument) (StateCommit, error) { return StateCommit{}, refused },
			func(err error) bool { return errors.Is(err, refused) }, ""},
		{"a panic", func([]StateDocument) (StateCommit, error) { panic("synthetic") },
			func(err error) bool { return err != nil && strings.Contains(err.Error(), "panicked") }, ""},
		{"a kind without a rule", derives(StateCommit{Documents: []StateDocumentCAS{together(savedKind, 0, 2)}}),
			func(err error) bool { return err != nil && strings.Contains(err.Error(), "has no save rule") }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := openObservedStore(t)
			first := StateCommit{Documents: []StateDocumentCAS{together(togetherEveryCall, 0, 1), together(togetherOnChange, 0, 1), together(togetherOther, 0, 1)}, Events: []EventInput{togetherEvent("first")}}
			if _, err := s.SaveStateDocuments(t.Context(), first, nil); err != nil {
				t.Fatal(err)
			}
			before := headOf(t, s)
			if _, err := s.SaveStateDocuments(t.Context(), StateCommit{Documents: []StateDocumentCAS{together(togetherEveryCall, 1, 2)}}, tc.derive); !tc.want(err) {
				t.Fatalf("err=%v", err)
			}
			if headOf(t, s) != before {
				t.Fatalf("the head moved from %+v to %+v", before, headOf(t, s))
			}
			for _, update := range first.Documents {
				doc, _, err := s.GetStateDocument(t.Context(), savedScope, update.Kind)
				if err != nil || doc.Revision != 1 || string(doc.JSON) != string(update.JSON) {
					t.Fatalf("%s is %+v after the failure (%v), want it as it was", update.Kind, doc, err)
				}
			}
			if health := s.Health(); health.Code != tc.latch {
				t.Fatalf("health %+v, want code %q", health, tc.latch)
			}
			if tc.latch != "" {
				if _, err := s.SaveStateDocuments(t.Context(), StateCommit{Documents: []StateDocumentCAS{together(togetherOnChange, 1, 1)}}, nil); !errors.Is(err, ErrBlocked) {
					t.Fatalf("a blocked store took a save: %v", err)
				}
			}
		})
	}
}

// A document with a pace is written at once when it is saved with others, and
// the reading that waited before it does not replace it at the stop.
func TestAPacedDocumentSavedTogetherDropsTheHeldReading(t *testing.T) {
	t.Parallel()
	s := openObservedStore(t)
	at := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	paced := func(revision int64, minute int) StateDocumentCAS {
		return StateDocumentCAS{ScopeKey: savedScope, Kind: togetherPaced, ExpectedRevision: revision,
			JSON: fmt.Appendf(nil, `{"state":{"last_equity_as_of":%q}}`, at.Add(time.Duration(minute)*time.Minute).Format(time.RFC3339))}
	}
	if _, err := s.SaveStateDocument(t.Context(), at, paced(0, 0)); err != nil {
		t.Fatal(err)
	}
	if doc, err := s.SaveStateDocument(t.Context(), at.Add(time.Minute), paced(1, 1)); err != nil || doc.JSON != nil {
		t.Fatalf("the test needs a held reading: %+v %v", doc, err)
	}
	last := paced(1, 2)
	saved, err := s.SaveStateDocuments(t.Context(), StateCommit{Documents: []StateDocumentCAS{last, together(togetherOnChange, 0, 1)}}, nil)
	if err != nil || saved[0].Revision != 2 {
		t.Fatalf("saved %+v: %v", saved, err)
	}
	if err := s.SaveHeldDocuments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if doc, _, err := s.GetStateDocument(t.Context(), savedScope, togetherPaced); err != nil || string(doc.JSON) != string(last.JSON) {
		t.Fatalf("after the stop the store has %s (%v), want %s", doc.JSON, err, last.JSON)
	}
}
