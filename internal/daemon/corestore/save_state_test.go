// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	savedScope = "market/synthetic"
	savedKind  = "synthetic.v1"
)

// savedReadings is a paced rule over every shape a path can take: a field, a
// field in each entry of a map, and one in each element of a list.
var savedReadings = saveRule{every: 5 * time.Minute, times: []string{
	"read_at", "days.*.as_of", "days.*.rows.*.seen_at",
}}

// reading is one document that says figure, read at at.
func reading(at time.Time, figure int) []byte {
	stamp := at.Format(time.RFC3339)
	return fmt.Appendf(nil, `{"version":1,"read_at":%q,"days":{"d1":{"as_of":%q,"rows":[{"figure":%d,"seen_at":%q}]}}}`, stamp, stamp, figure, stamp)
}

func storedDocument(t *testing.T, s *Store) StateDocument {
	t.Helper()
	doc, ok, err := s.GetStateDocument(t.Context(), savedScope, savedKind)
	if err != nil || !ok {
		t.Fatalf("stored document: ok=%v err=%v", ok, err)
	}
	return doc
}

// saver saves payloads under rule as one caller does, holding the revision the
// last save returned.
func saver(t *testing.T, s *Store, rule saveRule) func(at time.Time, payload []byte) StateDocument {
	var revision int64
	return func(at time.Time, payload []byte) StateDocument {
		t.Helper()
		doc, err := s.saveUnder(t.Context(), rule, at, StateDocumentCAS{ScopeKey: savedScope, Kind: savedKind, ExpectedRevision: revision, JSON: payload})
		if err != nil {
			t.Fatal(err)
		}
		revision = doc.Revision
		return doc
	}
}

func TestIdenticalBytesAreWrittenOnce(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	for name, rule := range map[string]saveRule{"on change": {}, "paced": savedReadings} {
		t.Run(name, func(t *testing.T) {
			s, _ := openTestStore(t)
			save := saver(t, s, rule)
			first := save(at, reading(at, 1))
			head, err := s.AuthorityHead(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			again := save(at.Add(time.Hour), reading(at, 1))
			if again.Revision != first.Revision || !again.UpdatedAt.Equal(first.UpdatedAt) || string(again.JSON) != string(reading(at, 1)) {
				t.Fatalf("the same bytes: revision %d at %v, want the stored %d at %v", again.Revision, again.UpdatedAt, first.Revision, first.UpdatedAt)
			}
			if now, err := s.AuthorityHead(t.Context()); err != nil || now != head {
				t.Fatalf("the same bytes moved the authority from %+v to %+v (%v)", head, now, err)
			}
		})
	}
}

func TestANewReadingOfTheSameFiguresWaitsForThePace(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	save := saver(t, s, savedReadings)
	start := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	save(start, reading(start, 1))
	for _, after := range []time.Duration{time.Minute, 2 * time.Minute, 4*time.Minute + 59*time.Second} {
		if doc := save(start.Add(after), reading(start.Add(after), 1)); doc.Revision != 1 || doc.JSON != nil {
			t.Fatalf("%v later: revision %d, document %s; want it held", after, doc.Revision, doc.JSON)
		}
	}
	if got := string(storedDocument(t, s).JSON); got != string(reading(start, 1)) {
		t.Fatalf("a held reading reached the store: %s", got)
	}
	at := start.Add(5 * time.Minute)
	if doc := save(at, reading(at, 1)); doc.Revision != 2 || string(storedDocument(t, s).JSON) != string(reading(at, 1)) {
		t.Fatalf("at the pace: revision %d, want the reading stored", doc.Revision)
	}
	// The pace starts again, and a clock set back does not hold a save until
	// it has caught up.
	if doc := save(at.Add(time.Minute), reading(at.Add(time.Minute), 1)); doc.Revision != 2 {
		t.Fatalf("a minute after a paced save: revision %d, want 2", doc.Revision)
	}
	if doc := save(start, reading(start, 1)); doc.Revision != 3 {
		t.Fatalf("a clock set back: revision %d, want 3", doc.Revision)
	}
	// No time at all asks for the write, and the pace runs on from it.
	doc := save(time.Time{}, reading(at, 1))
	if doc.Revision != 4 {
		t.Fatalf("a save without a time: revision %d, want 4", doc.Revision)
	}
	if next := save(doc.UpdatedAt.Add(time.Minute), reading(start, 1)); next.Revision != 4 {
		t.Fatalf("a minute after it: revision %d, want 4", next.Revision)
	}
}

func TestAChangedFigureIsWrittenAtOnce(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	save := saver(t, s, savedReadings)
	start := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	save(start, reading(start, 1))
	save(start.Add(time.Second), reading(start.Add(time.Second), 1))
	at := start.Add(2 * time.Second)
	if doc := save(at, reading(at, 2)); doc.Revision != 2 || string(storedDocument(t, s).JSON) != string(reading(at, 2)) {
		t.Fatalf("a changed figure: revision %d, want it stored at once", doc.Revision)
	}
	// A field no rule names is a change, and so is one that went away.
	extra := []byte(strings.Replace(string(reading(at, 2)), `"version":1`, `"version":1,"added":0`, 1))
	if doc := save(at, extra); doc.Revision != 3 {
		t.Fatalf("a new field: revision %d, want 3", doc.Revision)
	}
	if doc := save(at, reading(at, 2)); doc.Revision != 4 {
		t.Fatalf("a field that went away: revision %d, want 4", doc.Revision)
	}
	// What was held before the change must not come back at the stop.
	if err := s.SaveHeldDocuments(t.Context()); err != nil || storedDocument(t, s).Revision != 4 {
		t.Fatalf("the stop wrote an overtaken document: revision %d, %v", storedDocument(t, s).Revision, err)
	}
}

// A reader of the newest document sees the reading that waits, and never one
// that a write past the pace has overtaken.
func TestTheNewestDocumentIsTheOneThatWaits(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	save := saver(t, s, savedReadings)
	newest := func(revision int64, want []byte) {
		t.Helper()
		doc, ok, err := s.NewestStateDocument(t.Context(), savedScope, savedKind)
		if err != nil || !ok || doc.Revision != revision || string(doc.JSON) != string(want) {
			t.Fatalf("newest document: revision %d, %s, ok=%v err=%v; want revision %d, %s", doc.Revision, doc.JSON, ok, err, revision, want)
		}
	}
	if _, ok, err := s.NewestStateDocument(t.Context(), savedScope, savedKind); ok || err != nil {
		t.Fatalf("an empty store: ok=%v err=%v", ok, err)
	}
	start := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	save(start, reading(start, 1))
	newest(1, reading(start, 1))
	later := start.Add(time.Minute)
	save(later, reading(later, 1))
	newest(1, reading(later, 1))
	if _, err := s.CompareAndSwapStateDocument(t.Context(), StateDocumentCAS{ScopeKey: savedScope, Kind: savedKind, ExpectedRevision: 1, JSON: reading(later, 2)}); err != nil {
		t.Fatal(err)
	}
	newest(2, reading(later, 2))
}

func TestAHeldDocumentIsWrittenAtTheStop(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	save := saver(t, s, savedReadings)
	start := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	save(start, reading(start, 1))
	save(start.Add(time.Minute), reading(start.Add(time.Minute), 1))
	last := start.Add(2 * time.Minute)
	save(last, reading(last, 1))
	if err := s.SaveHeldDocuments(t.Context()); err != nil {
		t.Fatal(err)
	}
	if doc := storedDocument(t, s); doc.Revision != 2 || string(doc.JSON) != string(reading(last, 1)) {
		t.Fatalf("after the stop: revision %d, %s; want the last reading", doc.Revision, doc.JSON)
	}
	if err := s.SaveHeldDocuments(t.Context()); err != nil || storedDocument(t, s).Revision != 2 {
		t.Fatalf("a second stop wrote again: revision %d, %v", storedDocument(t, s).Revision, err)
	}
	// Nothing would write a document held from here on.
	late := last.Add(time.Second)
	if doc, err := s.saveUnder(t.Context(), savedReadings, late, StateDocumentCAS{ScopeKey: savedScope, Kind: savedKind, ExpectedRevision: 2, JSON: reading(late, 1)}); err != nil || doc.Revision != 3 {
		t.Fatalf("a reading after the stop: revision %d, %v; want it written", doc.Revision, err)
	}
}

// The pace of a document written before a restart runs from its stored time.
// The stop has little time, and a large document is one a source supplies again.
func TestTheStopWritesTheSmallestHeldDocumentFirst(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	at := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	sizes := []int{400, 3, 90, 1}
	for _, size := range sizes {
		scope := fmt.Sprintf("market/%d", size)
		var revision int64
		for i := range 2 {
			stamp := at.Add(time.Duration(i) * time.Second).Format(time.RFC3339)
			payload := fmt.Appendf(nil, `{"read_at":%q,"text":%q}`, stamp, strings.Repeat("x", size))
			doc, err := s.saveUnder(t.Context(), savedReadings, at.Add(time.Duration(i)*time.Second), StateDocumentCAS{ScopeKey: scope, Kind: savedKind, ExpectedRevision: revision, JSON: payload})
			if err != nil {
				t.Fatal(err)
			}
			revision = doc.Revision
		}
	}
	if err := s.SaveHeldDocuments(t.Context()); err != nil {
		t.Fatal(err)
	}
	slices.Sort(sizes)
	var last time.Time
	for _, size := range sizes {
		doc, _, err := s.GetStateDocument(t.Context(), fmt.Sprintf("market/%d", size), savedKind)
		if err != nil || doc.Revision != 2 || doc.UpdatedAt.Before(last) {
			t.Fatalf("size %d: revision %d at %v, after one at %v (%v)", size, doc.Revision, doc.UpdatedAt, last, err)
		}
		last = doc.UpdatedAt
	}
}

func TestTheFirstSaveAfterARestartReadsTheStoredDocument(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	at := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	stored, err := s.CompareAndSwapStateDocument(t.Context(), StateDocumentCAS{ScopeKey: savedScope, Kind: savedKind, JSON: reading(at, 1)})
	if err != nil {
		t.Fatal(err)
	}
	save := func(after time.Duration, figure int) int64 {
		t.Helper()
		now := stored.UpdatedAt.Add(after)
		doc, err := s.saveUnder(t.Context(), savedReadings, now, StateDocumentCAS{ScopeKey: savedScope, Kind: savedKind, ExpectedRevision: 1, JSON: reading(now, figure)})
		if err != nil {
			t.Fatal(err)
		}
		return doc.Revision
	}
	if got := save(time.Minute, 1); got != 1 {
		t.Fatalf("a new reading of the stored figures: revision %d, want it held", got)
	}
	if got := save(2*time.Minute, 2); got != 2 {
		t.Fatalf("a changed figure: revision %d, want 2", got)
	}
}

func TestAStaleRevisionConflictsWhateverTheBytesSay(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	for name, rule := range map[string]saveRule{"on change": {}, "paced": savedReadings, "every call": {everyCall: "a test"}} {
		t.Run(name, func(t *testing.T) {
			s := openObservedStore(t)
			save := saver(t, s, rule)
			save(at, reading(at, 1))
			save(at, reading(at, 2))
			for _, payload := range [][]byte{reading(at, 2), reading(at.Add(time.Second), 2), reading(at, 3)} {
				_, err := s.saveUnder(t.Context(), rule, at, StateDocumentCAS{ScopeKey: savedScope, Kind: savedKind, ExpectedRevision: 1, JSON: payload})
				if !errors.Is(err, ErrRevisionConflict) {
					t.Fatalf("a stale revision with %s: %v, want a conflict", payload, err)
				}
			}
			if got := storedDocument(t, s); got.Revision != 2 || string(got.JSON) != string(reading(at, 2)) || !s.Health().Ready {
				t.Fatalf("the conflicts left revision %d, %s, health %+v", got.Revision, got.JSON, s.Health())
			}
			// A caller ahead of the store proves a lost write, which blocks it.
			_, err := s.saveUnder(t.Context(), rule, at, StateDocumentCAS{ScopeKey: savedScope, Kind: savedKind, ExpectedRevision: 3, JSON: reading(at, 2)})
			if !errors.Is(err, ErrRevisionConflict) || s.Health().Ready {
				t.Fatalf("a lost write: %v, health %+v; want the store blocked", err, s.Health())
			}
		})
	}
}

// A send that asks for its record first must not pass a blocked store because
// the record happens to say nothing new.
func TestABlockedStoreRefusesIdenticalBytes(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	save := saver(t, s, saveRule{})
	at := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	first := save(at, reading(at, 1))
	s.latchHealth("a_test")
	again := StateDocumentCAS{ScopeKey: savedScope, Kind: savedKind, ExpectedRevision: first.Revision, JSON: reading(at, 1)}
	if _, err := s.saveUnder(t.Context(), saveRule{}, at, again); !errors.Is(err, ErrBlocked) {
		t.Fatalf("a blocked store: %v, want ErrBlocked", err)
	}
	// Without a time a paced save asks for its record on the disk as well.
	if _, err := s.saveUnder(t.Context(), savedReadings, time.Time{}, again); !errors.Is(err, ErrBlocked) {
		t.Fatalf("a paced save without a time on a blocked store: %v, want ErrBlocked", err)
	}
}

func TestEveryCallWritesWhereTheRuleSaysSo(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	save := saver(t, s, saveRule{everyCall: "a test"})
	at := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	save(at, reading(at, 1))
	if doc := save(at, reading(at, 1)); doc.Revision != 2 {
		t.Fatalf("the same bytes: revision %d, want 2", doc.Revision)
	}
}

func TestAnUndeclaredKindIsRefused(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	_, err := s.SaveStateDocument(t.Context(), time.Now(), StateDocumentCAS{ScopeKey: savedScope, Kind: savedKind, JSON: []byte(`{}`)})
	if err == nil || !strings.Contains(err.Error(), savedKind) || !strings.Contains(err.Error(), "save_rules.go") {
		t.Fatalf("an undeclared kind: %v; want a refusal that names it and where to declare it", err)
	}
	if _, ok, err := s.GetStateDocument(t.Context(), savedScope, savedKind); err != nil || ok {
		t.Fatalf("an undeclared kind was stored: %v, %v", ok, err)
	}
}

// A condition on the commit cannot be shown by a save that may not commit.
func TestACommitConditionNeedsARuleThatAlwaysWrites(t *testing.T) {
	t.Parallel()
	s, _ := openTestStore(t)
	head, err := s.AuthorityHead(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 9, 24, 15, 0, 0, 0, time.UTC)
	for _, update := range []StateDocumentCAS{
		{ScopeKey: savedScope, Kind: savedKind, JSON: reading(at, 1), ExpectedHead: &head},
		{ScopeKey: savedScope, Kind: savedKind, JSON: reading(at, 1), UpdatedAtNotBefore: at},
	} {
		if _, err := s.saveUnder(t.Context(), saveRule{}, at, update); err == nil {
			t.Fatalf("accepted %+v under a rule that may not write", update)
		}
		if _, err := s.saveUnder(t.Context(), saveRule{everyCall: "a test"}, at, update); err != nil {
			t.Fatal(err)
		}
		if head, err = s.AuthorityHead(t.Context()); err != nil {
			t.Fatal(err)
		}
		if _, err := s.db.Exec(`DELETE FROM state_documents`); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEveryDeclaredRuleIsWhole(t *testing.T) {
	t.Parallel()
	for kind, rule := range saveRules {
		if (len(rule.times) > 0) != (rule.every > 0) {
			t.Errorf("%s: a pace needs the fields it applies to, and they need a pace", kind)
		}
		if rule.everyCall != "" && rule.every > 0 {
			t.Errorf("%s: a kind that every call writes has no pace", kind)
		}
	}
}
