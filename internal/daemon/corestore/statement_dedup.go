// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"math"
)

func summarizeStatementVersionDedup(ctx context.Context, q contextQueryer, m migration) (StatementVersionDedupSummary, error) {
	if m.maintenance == nil || m.maintenance.StatementDedup == nil ||
		*m.maintenance.StatementDedup != statementVersionDedupSelector {
		return StatementVersionDedupSummary{}, errorsf("invalid statement dedup selector")
	}
	summary := StatementVersionDedupSummary{
		MigrationVersion: m.version,
		MigrationName:    m.name,
		Selector:         *m.maintenance.StatementDedup,
	}
	h := sha256.New()
	h.Write([]byte("canary.statement-version-dedup.v1\x00"))
	removed := []*int64{&summary.RemovedEquityDayRows, &summary.RemovedRecordRows, &summary.RemovedMetadataRows}
	for i, t := range statementVersionDedupTables {
		h.Write([]byte(t.table))
		h.Write([]byte{0})
		// The record and metadata tables arrive with migrations 7 and 8; a
		// source older than that has nothing in them to remove.
		var present int
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name=?`, t.table).Scan(&present); err != nil {
			return StatementVersionDedupSummary{}, err
		}
		if present == 0 {
			continue
		}
		rows, err := q.QueryContext(ctx, `SELECT `+t.id+`,length(raw_json),raw_sha256 FROM `+t.table+
			statementVersionDedupMatchClause(t.table, t.id, t.identity)+` ORDER BY `+t.id)
		if err != nil {
			return StatementVersionDedupSummary{}, err
		}
		for rows.Next() {
			var id, payloadBytes int64
			var digest []byte
			if err := rows.Scan(&id, &payloadBytes, &digest); err != nil {
				rows.Close()
				return StatementVersionDedupSummary{}, err
			}
			if id < 1 || payloadBytes < 0 || len(digest) != sha256.Size {
				rows.Close()
				return StatementVersionDedupSummary{}, errorsf("invalid statement version identity, size, or digest")
			}
			var identity [8]byte
			binary.BigEndian.PutUint64(identity[:], uint64(id))
			h.Write(identity[:])
			h.Write(digest)
			if *removed[i] == math.MaxInt64 || payloadBytes > math.MaxInt64-summary.RemovedPayloadBytes {
				rows.Close()
				return StatementVersionDedupSummary{}, errorsf("statement dedup summary counter overflow")
			}
			*removed[i]++
			summary.RemovedPayloadBytes += payloadBytes
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return StatementVersionDedupSummary{}, err
		}
		if err := rows.Close(); err != nil {
			return StatementVersionDedupSummary{}, err
		}
	}
	summary.OrderedDigestSHA256 = hex.EncodeToString(h.Sum(nil))
	return summary, nil
}

// statementVersionDedupExpectedRows is the summarized row count for one of
// the migration's DELETE statements, or -1 for a statement it does not know.
func statementVersionDedupExpectedRows(summary StatementVersionDedupSummary, stmt string) int64 {
	removed := []int64{summary.RemovedEquityDayRows, summary.RemovedRecordRows, summary.RemovedMetadataRows}
	for i, t := range statementVersionDedupTables {
		if stmt == `DELETE FROM `+t.table+statementVersionDedupMatchClause(t.table, t.id, t.identity) {
			return removed[i]
		}
	}
	return -1
}

func statementVersionDedupRemovedRows(summary StatementVersionDedupSummary) bool {
	return summary.RemovedEquityDayRows > 0 || summary.RemovedRecordRows > 0 || summary.RemovedMetadataRows > 0
}

func verifyStatementVersionDedupAbsent(ctx context.Context, q contextQueryRower, selector StatementVersionDedupSelector) error {
	if selector != statementVersionDedupSelector {
		return errorsf("invalid statement dedup selector")
	}
	for _, t := range statementVersionDedupTables {
		var remaining int64
		if err := q.QueryRowContext(ctx, `SELECT count(*) FROM `+t.table+statementVersionDedupMatchClause(t.table, t.id, t.identity)).Scan(&remaining); err != nil {
			return err
		}
		if remaining != 0 {
			return fmt.Errorf("corestore: statement dedup still matches %d %s rows", remaining, t.table)
		}
	}
	return nil
}
