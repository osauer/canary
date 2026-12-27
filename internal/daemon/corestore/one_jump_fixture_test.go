// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"crypto/sha256"
	"path/filepath"
	"testing"
	"time"
)

// OneJumpSourceVersion is the schema v5.0.0 leaves behind.
const OneJumpSourceVersion = 11

// NewOneJumpStore writes a store as v5.0.0 leaves it, with repeats of every
// kind a later migration removes, the stress decisions and order answers
// interleaved in event_log. Exported to the external test, which may import the
// upgrade coordinator where this package may not.
func NewOneJumpStore(t *testing.T) (string, AuthorityHead) {
	t.Helper()
	path := filepath.Join(privateTempDir(t), "daemon.db")
	store, err := openWithPlan(t.Context(), Options{Path: path}, currentMigrationPlan()[:OneJumpSourceVersion])
	if err != nil {
		t.Fatal(err)
	}
	stress := func(key int, at, action, note string) {
		t.Helper()
		row := stressRow{at: at, account: "DU1", action: action, severity: "watch", health: "ok", version: 1, note: note}
		if _, err := store.AppendEvents(t.Context(), []EventInput{row.event(t, key)}); err != nil {
			t.Fatal(err)
		}
	}
	answer := func(i int, at time.Duration) {
		t.Helper()
		terms := map[string]any{"status": "PreSubmitted"}
		if _, err := store.AppendOrderEvents(t.Context(), []OrderEventRecord{
			orderMessage(t, "a", 2*i, at, "broker-acknowledged", terms),
			orderMessage(t, "a", 2*i+1, at+time.Second, "status-updated", terms),
		}); err != nil {
			t.Fatal(err)
		}
	}
	stress(0, "10:00", "watch", "first")
	answer(0, 0)
	stress(1, "10:04", "watch", "repeat")
	answer(1, time.Minute)
	stress(2, "10:08", "act", "change")
	answer(2, 2*time.Minute)
	stress(3, "10:09", "act", "repeat")

	file := StatementFileRecord{FileKey: "flex-0.xml", SHA256: sha256.Sum256([]byte("0")), Status: "valid"}
	if err := store.ReplaceStatementProjection(t.Context(), "statements", []StatementFileRecord{file}, nil, []StatementRecord{{
		Kind: StatementRecordInstrument, RecordKey: "con-1", AccountKey: "DU1", EffectiveAt: repeatStart, StatementFileKey: file.FileKey,
		StatementFileSHA256: file.SHA256, GeneratedAt: repeatStart, RawJSON: []byte(`{"name":"A"}`)}}, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(t.Context(), `INSERT INTO statement_record_versions
(scope_key,record_kind,record_key,account_key,effective_at,statement_file_key,statement_file_sha256,generated_at,raw_json,raw_sha256,recorded_at)
SELECT scope_key,record_kind,record_key,account_key,?1,statement_file_key,statement_file_sha256,?1,raw_json,raw_sha256,recorded_at
  FROM statement_record_versions WHERE record_kind='instrument'`, formatTime(repeatStart.AddDate(0, 0, 1))); err != nil {
		t.Fatal(err)
	}
	head, err := readAuthorityHead(t.Context(), store.db)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	return path, head
}

// OneJumpContents is what a store made by NewOneJumpStore still holds.
func OneJumpContents(t *testing.T, store *Store) (stress, orders []string, instruments int) {
	t.Helper()
	if err := store.db.QueryRowContext(t.Context(), `SELECT count(*) FROM statement_record_versions WHERE record_kind='instrument'`).Scan(&instruments); err != nil {
		t.Fatal(err)
	}
	return stressNotes(t, store), storedOrderKeys(t, store), instruments
}
