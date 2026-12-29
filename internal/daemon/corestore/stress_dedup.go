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

// stressDecisionDedupMigrationVersion is migration 12's version. The migration
// spells it as a literal, as migration 9 does.
const stressDecisionDedupMigrationVersion = 12

var stressDecisionDedupSelector = StressDecisionDedupSelector{Predicate: "stress_decision_hourly_unchanged.v1"}

// stressDecisionDedupMatchClause selects every daemon stress decision that
// repeats the one written just before it, in the same UTC hour: same account,
// action, severity, direction, market stage, input health and alert relevance.
// The row that changed any of them stays, as does the first row of each hour,
// which is the hourly heartbeat the journal means to keep. A repeat always has
// a kept row of its hour before it, so a second run finds nothing. A payload
// of another version stays.
func stressDecisionDedupMatchClause() string {
	return ` WHERE event_seq IN (
       SELECT event_seq
         FROM (SELECT event_seq, version, verdict, hour,
                      lag(verdict) OVER (ORDER BY event_seq) AS prior_verdict,
                      lag(hour) OVER (ORDER BY event_seq) AS prior_hour
                 FROM (SELECT event_seq,
                              json_extract(payload_json, '$.v') AS version,
                              json_extract(payload_json, '$.v', '$.account', '$.account_mode', '$.action', '$.severity',
                                           '$.direction', '$.market.regime_posture.stage', '$.input_health',
                                           '$.portfolio_alert_relevant') AS verdict,
                              occurred_at_ms / 3600000 AS hour
                         FROM event_log
                        WHERE scope_key = 'daemon' AND event_type = 'stress_decision'))
        WHERE version = 1 AND verdict = prior_verdict AND hour = prior_hour)`
}

// stressDecisionDedupStatements removes the typed projection rows before the
// events they reference; both deletes read the same unchanged events.
func stressDecisionDedupStatements() []string {
	return []string{
		`DROP TRIGGER stress_transitions_no_delete`,
		`DELETE FROM stress_transitions` + stressDecisionDedupMatchClause(),
		appendOnlyDeleteTrigger("stress_transitions"),
		`DROP TRIGGER event_log_no_delete`,
		`DELETE FROM event_log` + stressDecisionDedupMatchClause(),
		appendOnlyDeleteTrigger("event_log"),
	}
}

// stressDecisionDedupMigration is migration 12. Two evaluators with different
// inputs used to take turns writing the stress journal, and a quote's feed
// label flipped on a closed market, so the journal's "changed since the
// last row" check passed almost every time: hundreds of rows a day under one
// standing verdict, the largest class in event_log.
func stressDecisionDedupMigration() migration {
	selector := stressDecisionDedupSelector
	statements := stressDecisionDedupStatements()
	var destructive []string
	for _, statement := range statements {
		if isDestructiveStatement(statement) {
			destructive = append(destructive, statement)
		}
	}
	return migration{
		version:    12,
		name:       "stress_decision_dedup",
		statements: statements,
		destructive: &destructiveApproval{
			removes: "portfolio stress results with the same verdict as the one before in the same hour, their detailed figures included",
			reason: "The stress journal is meant to hold one row per change of the decision and one an hour, but two evaluators with different inputs alternated in it and a closed market's feed label flipped, so almost every evaluation was stored. " +
				"This exception drops only the delete guards of stress_transitions and event_log, deletes only version-1 daemon stress_decision rows whose account, action, severity, direction, market stage, input health and alert relevance equal the row just before in the same UTC hour, with their typed projection rows, and recreates the identical guards in the same transaction. " +
				"Every change of verdict and the first row of every hour stay, as do unknown payload versions, every other event type, order events and observations. What leaves is the evidence text and figures of the repeats inside an hour. " +
				"No reader uses these rows beyond the startup digest check.",
			statements: destructive,
		},
		maintenance: &migrationMaintenance{
			StressDedup:        &selector,
			CompactCandidate:   true,
			RetireSourceBackup: true,
		},
	}
}

func summarizeStressDecisionDedup(ctx context.Context, q contextQueryer, m migration) (StressDecisionDedupSummary, error) {
	if m.maintenance == nil || m.maintenance.StressDedup == nil || *m.maintenance.StressDedup != stressDecisionDedupSelector {
		return StressDecisionDedupSummary{}, errorsf("invalid stress dedup selector")
	}
	summary := StressDecisionDedupSummary{MigrationVersion: m.version, MigrationName: m.name, Selector: *m.maintenance.StressDedup}
	h := sha256.New()
	h.Write([]byte("canary.stress-decision-dedup.v1\x00"))
	// Migration 6 removes every daemon stress decision, so a source that has
	// yet to run it has none left when this one runs.
	var pruned int
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations WHERE version=6`).Scan(&pruned); err != nil {
		return StressDecisionDedupSummary{}, err
	}
	if pruned == 0 {
		summary.OrderedDigestSHA256 = hex.EncodeToString(h.Sum(nil))
		return summary, nil
	}
	rows, err := q.QueryContext(ctx, `SELECT event_seq,length(payload_json),payload_sha256,
       EXISTS (SELECT 1 FROM stress_transitions t WHERE t.event_seq = event_log.event_seq)
  FROM event_log`+stressDecisionDedupMatchClause()+` ORDER BY event_seq`)
	if err != nil {
		return StressDecisionDedupSummary{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var seq, payloadBytes, projected int64
		var digest []byte
		if err := rows.Scan(&seq, &payloadBytes, &digest, &projected); err != nil {
			return StressDecisionDedupSummary{}, err
		}
		if seq < 1 || payloadBytes < 0 || len(digest) != sha256.Size {
			return StressDecisionDedupSummary{}, errorsf("invalid stress decision identity, size, or digest")
		}
		var identity [8]byte
		binary.BigEndian.PutUint64(identity[:], uint64(seq))
		h.Write(identity[:])
		h.Write(digest)
		if payloadBytes > math.MaxInt64-summary.RemovedPayloadBytes {
			return StressDecisionDedupSummary{}, errorsf("stress dedup summary counter overflow")
		}
		summary.RemovedEventRows++
		summary.RemovedTransitionRows += projected
		summary.RemovedPayloadBytes += payloadBytes
	}
	if err := rows.Err(); err != nil {
		return StressDecisionDedupSummary{}, err
	}
	summary.OrderedDigestSHA256 = hex.EncodeToString(h.Sum(nil))
	return summary, nil
}

func verifyStressDecisionDedupAbsent(ctx context.Context, q contextQueryRower, selector StressDecisionDedupSelector) error {
	if selector != stressDecisionDedupSelector {
		return errorsf("invalid stress dedup selector")
	}
	var remaining int64
	if err := q.QueryRowContext(ctx, `SELECT count(*) FROM event_log`+stressDecisionDedupMatchClause()).Scan(&remaining); err != nil {
		return err
	}
	if remaining != 0 {
		return fmt.Errorf("corestore: stress dedup still matches %d event rows", remaining)
	}
	return nil
}
