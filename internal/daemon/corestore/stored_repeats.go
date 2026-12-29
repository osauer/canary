// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
)

// storedRepeatPruneMigrationVersion is migration 14's version. The migration
// spells it as a literal, as migration 9 does.
const storedRepeatPruneMigrationVersion = 14

var storedRepeatPruneSelector = StoredRepeatPruneSelector{Predicate: "unchanged_order_answers_and_instruments.v1"}

// repeatedOrderAnswerClause selects the broker's unchanged answers about an
// order that waits unfilled. An answer is an acknowledgement and the status
// within two seconds after it; both go or both stay, because an order's view
// takes its last event, send state and hold reason from whichever came last.
//
// An answer goes when it equals the answer just before it, but for the time,
// with no other event of that order between them, and that one lies in the same
// five minutes of the clock. So each order keeps its first answer, every change,
// everything else that happened, and proof every five minutes that the broker
// still reported it, which is inside the ten minutes the reconcile grace looks
// back. A kept answer has a different or an older one before it, so a second
// run finds nothing.
func repeatedOrderAnswerClause() string {
	return ` WHERE event_seq IN (
       SELECT event_seq FROM (
         SELECT event_seq, event_type, answer, bucket,
                lag(answer, 1) OVER same_order AS prior_answer,
                lag(answer, 2) OVER same_order AS earlier_answer,
                lag(event_type, 2) OVER same_order AS earlier_type,
                lag(bucket, 2) OVER same_order AS earlier_bucket
           FROM (
             SELECT event_seq, scope_key, order_ref, event_type,
                    CASE WHEN event_type = 'status-updated' AND prior_type = 'broker-acknowledged' AND at_ms - prior_ms BETWEEN 0 AND 2000 THEN prior_body || body
                         WHEN event_type = 'broker-acknowledged' AND next_type = 'status-updated' AND next_ms - at_ms BETWEEN 0 AND 2000 THEN body || next_body END AS answer,
                    CASE WHEN event_type = 'status-updated' THEN prior_ms ELSE at_ms END / 300000 AS bucket
               FROM (
                 SELECT event_seq, scope_key, order_ref, event_type, at_ms, body,
                        lag(event_type) OVER same_order AS prior_type, lag(at_ms) OVER same_order AS prior_ms, lag(body) OVER same_order AS prior_body,
                        lead(event_type) OVER same_order AS next_type, lead(at_ms) OVER same_order AS next_ms, lead(body) OVER same_order AS next_body
                   FROM (
                     SELECT event_seq, scope_key, event_type, occurred_at_ms AS at_ms,
                            json_extract(payload_json, '$.order_ref') AS order_ref,
                            CASE WHEN event_type IN ('broker-acknowledged', 'status-updated')
                                  AND json_extract(payload_json, '$.version') = 1
                                  AND json_extract(payload_json, '$.order_ref') IS NOT NULL
                                  AND json_extract(payload_json, '$.status') IN ('PreSubmitted', 'Submitted')
                                  AND coalesce(json_extract(payload_json, '$.filled'), 0) = 0
                                  AND coalesce(json_extract(payload_json, '$.exec_id'), '') = ''
                                  AND coalesce(json_extract(payload_json, '$.error_code'), 0) = 0
                                 THEN json_remove(payload_json, '$.at') END AS body
                       FROM event_log
                      WHERE event_type IN ('previewed', 'token-confirmed', 'send-attempted', 'send-completed', 'send-error',
                                           'broker-error', 'broker-acknowledged', 'status-updated', 'modify-requested',
                                           'cancel-requested', 'reconciled-unknown', 'reconciled-absent'))
                 WINDOW same_order AS (PARTITION BY scope_key, order_ref ORDER BY event_seq)))
         WINDOW same_order AS (PARTITION BY scope_key, order_ref ORDER BY event_seq))
        WHERE answer = prior_answer AND answer = earlier_answer AND event_type = earlier_type AND bucket = earlier_bucket)`
}

// repeatedInstrumentClause selects the versions of an instrument's details that
// repeat an earlier version's content under a later report's date.
const repeatedInstrumentClause = ` WHERE record_kind = 'instrument' AND record_version_id NOT IN (
       SELECT min(record_version_id) FROM statement_record_versions
        WHERE record_kind = 'instrument' GROUP BY scope_key, record_key, account_key, raw_sha256)`

func storedRepeatPruneStatements() []string {
	return []string{
		`DROP TRIGGER order_events_no_delete`,
		`DELETE FROM order_events` + repeatedOrderAnswerClause(),
		appendOnlyDeleteTrigger("order_events"),
		`DROP TRIGGER event_log_no_delete`,
		`DELETE FROM event_log` + repeatedOrderAnswerClause(),
		appendOnlyDeleteTrigger("event_log"),
		`DROP TRIGGER statement_record_versions_no_delete`,
		`DELETE FROM statement_record_versions` + repeatedInstrumentClause,
		appendOnlyDeleteTrigger("statement_record_versions"),
	}
}

// storedRepeatPruneMigration is migration 14. The daemon asks for the open
// orders about once a minute, and every unchanged answer was stored as two
// events; every daily report listed every instrument again under its own date.
func storedRepeatPruneMigration() migration {
	selector := storedRepeatPruneSelector
	statements := storedRepeatPruneStatements()
	var destructive []string
	for _, statement := range statements {
		if isDestructiveStatement(statement) {
			destructive = append(destructive, statement)
		}
	}
	return migration{
		version:    14,
		name:       "stored_repeat_prune",
		statements: statements,
		destructive: &destructiveApproval{
			removes: "IBKR's unchanged answers about a waiting order, of which one every five minutes stays, and unchanged instrument details stored again with a later statement",
			reason: "The broker's answer about a waiting order was stored about once a minute even when only its time had changed, which made order events the largest class left in event_log, and each daily report stored every instrument's unchanged details again. " +
				"This exception drops only the delete guards of order_events, event_log and statement_record_versions, deletes only whole version-1 answers (an acknowledgement and its status) about an unfilled waiting order that equal the answer just before in the same five minutes, and instrument versions whose content an earlier version holds, and recreates the identical guards in the same transaction. " +
				"Every change, fill, error, send, cancel and preview stays, as does an answer every five minutes, which is what readers of an order's last-seen time need. " +
				"What leaves is the exact time of the answers between.",
			statements: destructive,
		},
		maintenance: &migrationMaintenance{
			StoredRepeats:      &selector,
			CompactCandidate:   true,
			RetireSourceBackup: true,
		},
	}
}

// Migration 14 compares every broker answer with the ones before it, and SQLite
// sorts and buffers those answers in files in its temporary directory. On
// stores of 10,000 to 40,000 answer events the files peaked at up to 10 bytes
// for each byte of answers, and up to 13 more for each byte of the order with
// the most of them, whatever else the store held. The factors leave a little
// over that. The statements themselves are part of the migration's checksum in
// every upgraded store, so they cannot be made to need less.
const (
	storedRepeatSortPerAnswerByte       = 12
	storedRepeatSortPerLargestOrderByte = 14
)

// UpgradeTemporaryBytes estimates the space the pending migrations of the
// authority at path need in SQLite's temporary directory, beside the copies the
// upgrade keeps next to the authority. It reads the authority only. A store
// without broker answers, or past migration 14, needs none worth counting.
func UpgradeTemporaryBytes(ctx context.Context, path string) (uint64, error) {
	before, err := snapshotReadOnlySidecars(path)
	if err != nil {
		return 0, err
	}
	db, err := sql.Open("sqlite", sqliteDSN(path, defaultBusyTimeout, true))
	if err != nil {
		return 0, err
	}
	db.SetMaxOpenConns(1)
	needed, err := storedRepeatSortBytes(ctx, db)
	if err := errors.Join(err, db.Close(), cleanupNewReadOnlySidecars(path, before)); err != nil {
		return 0, fmt.Errorf("size the upgrade's temporary files: %w", err)
	}
	return needed, nil
}

func storedRepeatSortBytes(ctx context.Context, db *sql.DB) (uint64, error) {
	var version int
	if err := db.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return 0, err
	}
	if version >= storedRepeatPruneMigrationVersion {
		return 0, nil
	}
	// Read in storage order and summed here: a GROUP BY would sort through a
	// temporary file itself.
	rows, err := db.QueryContext(ctx, `SELECT e.scope_key, coalesce(o.order_ref, ''), length(e.payload_json)
  FROM event_log e CROSS JOIN order_events o ON o.event_seq = e.event_seq
 WHERE e.event_type IN ('broker-acknowledged', 'status-updated')`)
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	type order struct{ scope, ref string }
	orders := map[order]uint64{}
	var all, largest uint64
	for rows.Next() {
		var key order
		var size uint64
		if err := rows.Scan(&key.scope, &key.ref, &size); err != nil {
			return 0, err
		}
		all += size
		orders[key] += size
		largest = max(largest, orders[key])
	}
	return all*storedRepeatSortPerAnswerByte + largest*storedRepeatSortPerLargestOrderByte, rows.Err()
}

func summarizeStoredRepeatPrune(ctx context.Context, q contextQueryer, m migration) (StoredRepeatPruneSummary, error) {
	if m.maintenance == nil || m.maintenance.StoredRepeats == nil || *m.maintenance.StoredRepeats != storedRepeatPruneSelector {
		return StoredRepeatPruneSummary{}, errorsf("invalid stored-repeat selector")
	}
	summary := StoredRepeatPruneSummary{MigrationVersion: m.version, MigrationName: m.name, Selector: *m.maintenance.StoredRepeats}
	h := sha256.New()
	h.Write([]byte("canary.stored-repeat-prune.v1\x00"))
	collect := func(label, query string, count func(projected int64)) error {
		h.Write([]byte(label))
		h.Write([]byte{0})
		rows, err := q.QueryContext(ctx, query)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, payloadBytes, projected int64
			var digest []byte
			if err := rows.Scan(&id, &payloadBytes, &digest, &projected); err != nil {
				return err
			}
			if id < 1 || payloadBytes < 0 || len(digest) != sha256.Size || payloadBytes > math.MaxInt64-summary.RemovedPayloadBytes {
				return fmt.Errorf("corestore: invalid %s identity, size, or digest", label)
			}
			var identity [8]byte
			binary.BigEndian.PutUint64(identity[:], uint64(id))
			h.Write(identity[:])
			h.Write(digest)
			summary.RemovedPayloadBytes += payloadBytes
			count(projected)
		}
		return rows.Err()
	}
	if err := collect("event_log", `SELECT event_seq, length(payload_json), payload_sha256,
       EXISTS (SELECT 1 FROM order_events o WHERE o.event_seq = event_log.event_seq)
  FROM event_log`+repeatedOrderAnswerClause()+` ORDER BY event_seq`, func(projected int64) {
		summary.RemovedEventRows++
		summary.RemovedOrderEventRows += projected
	}); err != nil {
		return StoredRepeatPruneSummary{}, err
	}
	// The version table arrives with migration 7. Migration 9 removes exact
	// repeats under one date itself, so a source from before it counts only what
	// is left for this one.
	var present int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_schema WHERE type='table' AND name='statement_record_versions'`).Scan(&present); err != nil {
		return StoredRepeatPruneSummary{}, err
	}
	h.Write([]byte("statement_record_versions\x00"))
	if present != 0 {
		if err := collect("instrument", `SELECT record_version_id, length(raw_json), raw_sha256, 0
  FROM statement_record_versions`+repeatedInstrumentClause+`
   AND record_version_id IN (SELECT min(record_version_id) FROM statement_record_versions
        WHERE record_kind = 'instrument' GROUP BY scope_key, record_key, account_key, effective_at, raw_sha256)
 ORDER BY record_version_id`, func(int64) { summary.RemovedInstrumentRows++ }); err != nil {
			return StoredRepeatPruneSummary{}, err
		}
	} else {
		h.Write([]byte("instrument\x00"))
	}
	summary.OrderedDigestSHA256 = hex.EncodeToString(h.Sum(nil))
	return summary, nil
}

// storedRepeatPruneExpectedRows is the summarized row count for one of the
// migration's DELETE statements, or -1 for a statement it does not know.
func storedRepeatPruneExpectedRows(summary StoredRepeatPruneSummary, stmt string) int64 {
	statements := storedRepeatPruneStatements()
	switch stmt {
	case statements[1]:
		return summary.RemovedOrderEventRows
	case statements[4]:
		return summary.RemovedEventRows
	case statements[7]:
		return summary.RemovedInstrumentRows
	}
	return -1
}

func storedRepeatPruneRemovedRows(summary StoredRepeatPruneSummary) bool {
	return summary.RemovedEventRows > 0 || summary.RemovedInstrumentRows > 0
}

func verifyStoredRepeatPruneAbsent(ctx context.Context, q contextQueryRower, selector StoredRepeatPruneSelector) error {
	if selector != storedRepeatPruneSelector {
		return errorsf("invalid stored-repeat selector")
	}
	var events, instruments int64
	if err := q.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM event_log`+repeatedOrderAnswerClause()+`), (SELECT count(*) FROM statement_record_versions`+repeatedInstrumentClause+`)`).Scan(&events, &instruments); err != nil {
		return err
	}
	if events != 0 || instruments != 0 {
		return fmt.Errorf("corestore: stored-repeat prune still matches %d events and %d instrument versions", events, instruments)
	}
	return nil
}
