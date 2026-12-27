// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"context"
	"database/sql"
	"fmt"
	"os"
)

// WorkCursor is the newest row of each append-only table a work reading has
// counted. The next reading counts only rows after it.
type WorkCursor struct {
	EventSeq          int64 `json:"event_seq"`
	ObservationID     int64 `json:"observation_id"`
	StatementRecordID int64 `json:"statement_record_id"`
	StatementMetaID   int64 `json:"statement_meta_id"`
}

// DocumentWork is one document type's standing: how many documents of the type
// exist, how often they were saved in all (the sum of their revisions) and
// what they hold now. A deleted document takes its saves with it, so Saves can
// fall between two readings.
type DocumentWork struct {
	Kind      string
	Documents int64
	Saves     int64
	Bytes     int64
}

// RowWork is the rows of one type appended after a cursor, and their payload
// bytes.
type RowWork struct {
	Type  string
	Rows  int64
	Bytes int64
}

// WorkCounts is what the store has saved, read from the counters it keeps
// anyway: the commit number, each document's revision and the row ids of the
// append-only tables. Store names the database the counts belong to; counts of
// two databases do not subtract.
type WorkCounts struct {
	Store          string
	Commits        int64
	Documents      []DocumentWork
	Events         []RowWork
	Observations   []RowWork
	Statements     []RowWork
	StatementFiles int64
	Cursor         WorkCursor
	DatabaseBytes  int64
	LogBytes       int64
	UnusedBytes    int64
}

// WorkCounts reads what the store has saved. It writes nothing and does not
// advance the authority head. Rows are counted after the cursor of the
// previous reading; without one it counts no row and returns the cursor to
// continue from, because the first count would otherwise read every table to
// its start.
func (s *Store) WorkCounts(ctx context.Context, after *WorkCursor) (WorkCounts, error) {
	out, err := s.workCounts(ctx, after)
	if err != nil {
		return WorkCounts{}, fmt.Errorf("read stored work: %w", s.latchCorruptRead(err))
	}
	if info, err := os.Stat(s.path); err == nil {
		out.DatabaseBytes = info.Size()
	}
	if info, err := os.Stat(s.path + "-wal"); err == nil {
		out.LogBytes = info.Size()
	}
	return out, nil
}

func (s *Store) workCounts(ctx context.Context, after *WorkCursor) (WorkCounts, error) {
	var out WorkCounts
	tx, err := s.db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return out, err
	}
	defer func() { _ = tx.Rollback() }()
	head, err := readAuthorityHead(ctx, tx)
	if err != nil {
		return out, err
	}
	out.Store, out.Commits = head.AuthorityEpoch, head.HeadGeneration
	rows, err := tx.QueryContext(ctx, `SELECT kind, count(*), sum(revision), sum(length(document_json)) FROM state_documents GROUP BY kind ORDER BY kind`)
	if err != nil {
		return out, err
	}
	for rows.Next() {
		var d DocumentWork
		if err := rows.Scan(&d.Kind, &d.Documents, &d.Saves, &d.Bytes); err != nil {
			_ = rows.Close()
			return out, err
		}
		out.Documents = append(out.Documents, d)
	}
	if err := closeRows(rows); err != nil {
		return out, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM statement_file_versions`).Scan(&out.StatementFiles); err != nil {
		return out, err
	}
	var pages, pageSize int64
	if err := tx.QueryRowContext(ctx, `PRAGMA freelist_count`).Scan(&pages); err != nil {
		return out, err
	}
	if err := tx.QueryRowContext(ctx, `PRAGMA page_size`).Scan(&pageSize); err != nil {
		return out, err
	}
	out.UnusedBytes = pages * pageSize
	for _, table := range []struct {
		rows   *[]RowWork
		cursor *int64
		from   int64
		// query counts the rows after ?1 by type; newest reads the last id.
		query, newest string
	}{
		{&out.Events, &out.Cursor.EventSeq, cursorOf(after).EventSeq,
			`SELECT event_type, count(*), sum(length(payload_json)), max(event_seq) FROM event_log WHERE event_seq > ? GROUP BY event_type ORDER BY event_type`,
			`SELECT COALESCE(max(event_seq), 0) FROM event_log`},
		{&out.Observations, &out.Cursor.ObservationID, cursorOf(after).ObservationID,
			`SELECT kind, count(*), sum(length(payload)), max(observation_id) FROM observations WHERE observation_id > ? GROUP BY kind ORDER BY kind`,
			`SELECT COALESCE(max(observation_id), 0) FROM observations`},
		{&out.Statements, &out.Cursor.StatementRecordID, cursorOf(after).StatementRecordID,
			`SELECT 'statement ' || record_kind, count(*), sum(length(raw_json)), max(record_version_id) FROM statement_record_versions WHERE record_version_id > ? GROUP BY record_kind ORDER BY record_kind`,
			`SELECT COALESCE(max(record_version_id), 0) FROM statement_record_versions`},
		{&out.Statements, &out.Cursor.StatementMetaID, cursorOf(after).StatementMetaID,
			`SELECT 'statement metadata', count(*), sum(length(raw_json)), max(metadata_version_id) FROM statement_metadata_versions WHERE metadata_version_id > ? HAVING count(*) > 0`,
			`SELECT COALESCE(max(metadata_version_id), 0) FROM statement_metadata_versions`},
	} {
		if after == nil {
			if err := tx.QueryRowContext(ctx, table.newest).Scan(table.cursor); err != nil {
				return out, err
			}
			continue
		}
		*table.cursor = table.from
		rows, err := tx.QueryContext(ctx, table.query, table.from)
		if err != nil {
			return out, err
		}
		for rows.Next() {
			var r RowWork
			var newest int64
			if err := rows.Scan(&r.Type, &r.Rows, &r.Bytes, &newest); err != nil {
				_ = rows.Close()
				return out, err
			}
			*table.rows = append(*table.rows, r)
			*table.cursor = max(*table.cursor, newest)
		}
		if err := closeRows(rows); err != nil {
			return out, err
		}
	}
	return out, tx.Commit()
}

func cursorOf(c *WorkCursor) WorkCursor {
	if c == nil {
		return WorkCursor{}
	}
	return *c
}

func closeRows(rows *sql.Rows) error {
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	return rows.Close()
}
