// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"
)

// documentKey names one stored document.
type documentKey struct{ scope, kind string }

// pacedDocument is what the store remembers of a document whose reading times
// may wait.
type pacedDocument struct {
	// revision and says are the stored document: its revision and the digest
	// of all it says besides its reading times.
	revision int64
	says     [sha256.Size]byte
	// at is when it was stored, by the caller's clock.
	at time.Time
	// held is the newest document that waits, nil when none does.
	held []byte
}

// SaveStateDocument saves update under the rule its kind declares in
// save_rules.go, and is how a state document is written. A caller saves
// whenever it has something to save; the rule decides whether that reaches the
// disk:
//
//   - bytes equal to the stored ones write nothing, and are refused like any
//     others while the store is blocked, unless the kind has a pace and the
//     caller gives a time;
//   - a document that differs only in what its kind names as bookkeeping of
//     its readings is held until its pace is due or the daemon stops;
//   - anything else is written at once.
//
// It returns the stored document. Its Revision is the one to expect at the next
// save, whether or not this one wrote. While update is held, JSON is nil: the
// store still has the older reading, and so does every reader of it but
// NewestStateDocument.
//
// ExpectedRevision is checked on every call, as by CompareAndSwapStateDocument.
// at is the caller's present, which paces the saves; a zero at writes a held
// reading at once, for a caller that needs this one on the disk. An event or observation
// that must land with a document goes through the CompareAndSwap variant that
// carries it, which always writes.
func (s *Store) SaveStateDocument(ctx context.Context, at time.Time, update StateDocumentCAS) (StateDocument, error) {
	rule, ok := saveRules[update.Kind]
	if !ok {
		return StateDocument{}, errNoSaveRule(update.Kind)
	}
	return s.saveUnder(ctx, rule, at, update)
}

func (s *Store) saveUnder(ctx context.Context, rule saveRule, at time.Time, update StateDocumentCAS) (StateDocument, error) {
	if rule.everyCall != "" {
		return s.CompareAndSwapStateDocument(ctx, update)
	}
	if update.ExpectedHead != nil || !update.UpdatedAtNotBefore.IsZero() {
		return StateDocument{}, errorsf("a condition on the commit needs a kind that every call writes")
	}
	// A blocked store says so though the bytes are stored already: a caller
	// that may go on only with its record safe asks by saving it. It also says
	// so before the read below, which waits while the store is proven sound.
	if (rule.every == 0 || at.IsZero()) && !s.Health().Ready {
		return StateDocument{}, ErrBlocked
	}
	s.savesMu.Lock()
	defer s.savesMu.Unlock()
	stored, digest, ok, err := s.stateDocumentHeader(ctx, update.ScopeKey, update.Kind)
	if err != nil {
		return StateDocument{}, err
	}
	key := documentKey{update.ScopeKey, update.Kind}
	current := ok && stored.Revision == update.ExpectedRevision
	if current && digest == sha256.Sum256(update.JSON) {
		if p := s.paced[key]; p != nil {
			p.held = nil
		}
		stored.JSON = bytes.Clone(update.JSON)
		return stored, nil
	}
	if rule.every == 0 {
		return s.CompareAndSwapStateDocument(ctx, update)
	}
	says, err := digestWithout(update.JSON, rule.times)
	if err != nil {
		return StateDocument{}, fmt.Errorf("corestore: read %s/%s: %w", update.ScopeKey, update.Kind, err)
	}
	if current {
		p, err := s.pacedLocked(ctx, key, stored, rule)
		if err != nil {
			return StateDocument{}, err
		}
		// A clock set back counts as due, or nothing would be written until it
		// has caught up.
		if since := at.Sub(p.at); says == p.says && since >= 0 && since < rule.every && !s.stopping {
			p.held = bytes.Clone(update.JSON)
			return stored, nil
		}
	}
	// The first document, a change, a due reading or a conflict. The write
	// tells the last apart, and blocks the store when it proves a lost write.
	saved, err := s.CompareAndSwapStateDocument(ctx, update)
	if err != nil {
		return saved, err
	}
	if at.IsZero() {
		at = saved.UpdatedAt
	}
	s.rememberLocked(key, &pacedDocument{revision: saved.Revision, says: says, at: at})
	return saved, nil
}

// StateCommit is what reaches the disk in one commit: documents, each under
// its own expected revision, and events.
type StateCommit struct {
	Documents []StateDocumentCAS
	Events    []EventInput
}

func (c StateCommit) validate() error {
	for _, update := range c.Documents {
		if err := validateStateCAS(update); err != nil {
			return err
		}
		rule, ok := saveRules[update.Kind]
		if !ok {
			return errNoSaveRule(update.Kind)
		}
		if rule.every != 0 {
			return fmt.Errorf("corestore: state kind %q has a pace; it cannot be saved together with others", update.Kind)
		}
	}
	for _, event := range c.Events {
		if err := validateEventInput(event); err != nil {
			return err
		}
	}
	return nil
}

// SaveStateDocuments saves the documents of commit and its events in one
// commit, all or none, and returns the documents in the given order. Each is
// held to what SaveStateDocument holds it to: a conflict on any one of them, a
// proven lost write included, saves none. A document whose bytes are stored
// already stays as it is, unless every call of its kind writes. A kind with a
// pace is refused: what waits and what must land together exclude each other.
//
// derive, when set, adds what depends on the revisions and the commit time of
// those documents. It runs within the commit, so it must not call the Store,
// which serves one transaction at a time, nor take a lock under which the Store
// is called. Its error saves nothing.
func (s *Store) SaveStateDocuments(ctx context.Context, commit StateCommit, derive func([]StateDocument) (StateCommit, error)) ([]StateDocument, error) {
	if err := commit.validate(); err != nil {
		return nil, err
	}
	var saved []StateDocument
	err := s.stateMutation(ctx, func(tx *sql.Tx, now time.Time) (written bool, lastEventSeq int64, err error) {
		write := func(part StateCommit) error {
			for _, update := range part.Documents {
				doc, stored, err := storedAlreadyTx(ctx, tx, update)
				if err == nil && !stored {
					doc, err = compareAndSwapStateTx(ctx, tx, update, now)
					written = true
				}
				if err != nil {
					return err
				}
				saved = append(saved, doc)
			}
			if len(part.Events) == 0 {
				return nil
			}
			receipts, err := appendEventsTx(ctx, tx, part.Events, now)
			if err != nil {
				return err
			}
			written, lastEventSeq = true, receipts[len(receipts)-1].EventSeq
			return nil
		}
		if err := write(commit); err != nil {
			return false, 0, err
		}
		if derive != nil {
			derived, err := deriveCommit(derive, slices.Clone(saved))
			if err == nil {
				err = derived.validate()
			}
			if err == nil {
				err = write(derived)
			}
			if err != nil {
				return false, 0, err
			}
		}
		return written, lastEventSeq, nil
	})
	return saved, err
}

// deriveCommit turns a panic of derive into an error: it would leave the
// transaction open, and with it the store's only connection.
func deriveCommit(derive func([]StateDocument) (StateCommit, error), saved []StateDocument) (commit StateCommit, err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("corestore: deriving a commit panicked: %v", r)
		}
	}()
	return derive(saved)
}

// storedAlreadyTx reports whether the very bytes of update are stored at the
// revision it expects and its kind has no need to write them again.
func storedAlreadyTx(ctx context.Context, tx *sql.Tx, update StateDocumentCAS) (StateDocument, bool, error) {
	if saveRules[update.Kind].everyCall != "" || update.ExpectedHead != nil || !update.UpdatedAtNotBefore.IsZero() {
		return StateDocument{}, false, nil
	}
	digest := sha256.Sum256(update.JSON)
	var updated string
	err := tx.QueryRowContext(ctx, `SELECT updated_at FROM state_documents WHERE scope_key=? AND kind=? AND revision=? AND document_sha256=?`,
		update.ScopeKey, update.Kind, update.ExpectedRevision, digest[:]).Scan(&updated)
	if errors.Is(err, sql.ErrNoRows) {
		return StateDocument{}, false, nil
	}
	if err != nil {
		return StateDocument{}, false, fmt.Errorf("compare state document: %w", err)
	}
	doc := StateDocument{ScopeKey: update.ScopeKey, Kind: update.Kind, Revision: update.ExpectedRevision, JSON: bytes.Clone(update.JSON)}
	if doc.UpdatedAt, err = parseTime(updated); err != nil {
		return StateDocument{}, false, fmt.Errorf("decode state timestamp: %w", err)
	}
	return doc, true, nil
}

func errNoSaveRule(kind string) error {
	return fmt.Errorf("corestore: state kind %q has no save rule; declare one in internal/daemon/corestore/save_rules.go", kind)
}

// NewestStateDocument is GetStateDocument for a reader that shows when a paced
// document was last read: while a newer reading waits for its pace, its JSON is
// that reading's. The rest is of the stored document. It waits for a paced save
// that is being written; a reader that needs only what no pace holds back uses
// GetStateDocument.
func (s *Store) NewestStateDocument(ctx context.Context, scopeKey, kind string) (StateDocument, bool, error) {
	var held []byte
	var revision int64
	s.savesMu.Lock()
	if p := s.paced[documentKey{scopeKey, kind}]; p != nil {
		held, revision = p.held, p.revision
	}
	s.savesMu.Unlock()
	if held != nil {
		stored, _, ok, err := s.stateDocumentHeader(ctx, scopeKey, kind)
		if err != nil {
			return StateDocument{}, false, err
		}
		// Another revision was written past the pace, and is the newer one.
		if ok && stored.Revision == revision {
			stored.JSON = bytes.Clone(held)
			return stored, true, nil
		}
	}
	return s.GetStateDocument(ctx, scopeKey, kind)
}

// pacedLocked is what the store remembers of the stored document, read from it
// when this process has not saved that revision under a pace. The caller holds
// savesMu.
func (s *Store) pacedLocked(ctx context.Context, key documentKey, stored StateDocument, rule saveRule) (*pacedDocument, error) {
	if p := s.paced[key]; p != nil && p.revision == stored.Revision {
		return p, nil
	}
	doc, ok, err := s.GetStateDocument(ctx, key.scope, key.kind)
	if err != nil {
		return nil, err
	}
	if !ok || doc.Revision != stored.Revision {
		return nil, &RevisionConflictError{Expected: stored.Revision, Actual: doc.Revision, Exists: ok, Document: key.scope + "/" + key.kind}
	}
	says, err := digestWithout(doc.JSON, rule.times)
	if err != nil {
		return nil, fmt.Errorf("corestore: read stored %s/%s: %w", key.scope, key.kind, err)
	}
	p := &pacedDocument{revision: doc.Revision, says: says, at: doc.UpdatedAt}
	s.rememberLocked(key, p)
	return p, nil
}

func (s *Store) rememberLocked(key documentKey, p *pacedDocument) {
	if s.paced == nil {
		s.paced = map[documentKey]*pacedDocument{}
	}
	s.paced[key] = p
}

// SaveHeldDocuments writes every document a pace has held back, and ends all
// holding. The daemon calls it once at an orderly stop, after the work that
// saves documents has ended, so a restart reads each document as it last stood.
// The smallest go first: the large ones are lists a source supplies again, and
// ctx may end while one is written.
func (s *Store) SaveHeldDocuments(ctx context.Context) error {
	s.savesMu.Lock()
	defer s.savesMu.Unlock()
	s.stopping = true
	var failed []error
	waiting := slices.DeleteFunc(slices.Collect(maps.Keys(s.paced)), func(key documentKey) bool { return s.paced[key].held == nil })
	slices.SortFunc(waiting, func(a, b documentKey) int { return len(s.paced[a].held) - len(s.paced[b].held) })
	for _, key := range waiting {
		p := s.paced[key]
		_, err := s.CompareAndSwapStateDocument(ctx, StateDocumentCAS{ScopeKey: key.scope, Kind: key.kind, ExpectedRevision: p.revision, JSON: p.held})
		if conflict, ok := errors.AsType[*RevisionConflictError](err); ok && !conflict.LostWrite() {
			err = nil // a newer document was written past the pace
		}
		if err != nil {
			failed = append(failed, fmt.Errorf("save held %s/%s: %w", key.scope, key.kind, err))
			continue
		}
		p.held = nil
	}
	return errors.Join(failed...)
}

// digestWithout is a digest of all that raw says outside paths.
func digestWithout(raw []byte, paths []string) (digest [sha256.Size]byte, err error) {
	h := sha256.New()
	left := make([][]string, 0, len(paths))
	for _, path := range paths {
		left = append(left, strings.Split(path, "."))
	}
	if err := writeWithout(h, raw, left); err != nil {
		return digest, err
	}
	h.Sum(digest[:0])
	return digest, nil
}

// writeWithout writes raw to h without the values at paths. A value no path
// leads into is written as it stands: one encoder wrote both documents, so
// equal values have equal bytes, and unequal bytes only ever mean one save more.
func writeWithout(h io.Writer, raw json.RawMessage, paths [][]string) error {
	raw = bytes.TrimSpace(raw)
	entry := func(name string, value json.RawMessage) error {
		var below [][]string
		for _, path := range paths {
			if path[0] != name && path[0] != "*" {
				continue
			}
			if len(path) == 1 {
				return nil
			}
			below = append(below, path[1:])
		}
		fmt.Fprintf(h, "%q:", name)
		return writeWithout(h, value, below)
	}
	switch {
	case len(paths) > 0 && bytes.HasPrefix(raw, []byte("{")):
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(raw, &fields); err != nil {
			return err
		}
		io.WriteString(h, "{")
		for _, name := range slices.Sorted(maps.Keys(fields)) {
			if err := entry(name, fields[name]); err != nil {
				return err
			}
		}
		io.WriteString(h, "}")
	case len(paths) > 0 && bytes.HasPrefix(raw, []byte("[")):
		var elements []json.RawMessage
		if err := json.Unmarshal(raw, &elements); err != nil {
			return err
		}
		io.WriteString(h, "[")
		for _, element := range elements {
			if err := entry("*", element); err != nil {
				return err
			}
		}
		io.WriteString(h, "]")
	default:
		h.Write(raw)
		io.WriteString(h, ",")
	}
	return nil
}
