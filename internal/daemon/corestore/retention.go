// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrRetentionClockUnverified reports a retention pass that deleted nothing
// because the newest stored observation is older than ClockEvidenceAfter.
// Obeying the caller's clock would then mean that nothing was recorded for the
// whole evidence window, so either the clock or the store is not to be
// trusted.
var ErrRetentionClockUnverified = errors.New("corestore: retention clock is not confirmed by stored observations")

// RetentionOptions configures one retention pass over daemon.db. Only
// transient state document kinds and expired preview-token tombstones are
// pruned. The observation ledger and the permanent audit tables (event_log,
// order_events, statement history) are never touched: the ledger is the audit
// record, it holds fill quotes, scorecard decisions, setup markouts and
// earnings proofs that are read years back or by id, and its delete guard is
// lifted only by a migration (internal-docs/design/authority-contract-cache-bloat.md).
// Owner instruction 2026-12-09 07:06 CET. Until 2026-12-09 08:39 CET the pass
// also deleted every observation older than 180 days, whatever its kind.
type RetentionOptions struct {
	// StateDocumentKinds lists transient state_documents kinds eligible for
	// age-based pruning when updated_at precedes StateDocumentBefore.
	StateDocumentKinds  []string
	StateDocumentBefore time.Time

	// PreviewTokenBefore prunes consumed_preview_tokens rows consumed before
	// this cutoff. Zero disables preview-token pruning.
	PreviewTokenBefore time.Time

	// ClockEvidenceAfter is the clock check for the whole pass and is
	// required: when the newest stored observation is older than it, nothing
	// is deleted and PruneRetention returns ErrRetentionClockUnverified. A
	// store with no observations is not pruned either.
	ClockEvidenceAfter time.Time
}

// RetentionReport summarizes rows removed by one PruneRetention pass.
type RetentionReport struct {
	StateDocumentsDeleted int64
	PreviewTokensDeleted  int64
}

// TotalDeleted reports the total number of rows removed across all tiers.
func (r RetentionReport) TotalDeleted() int64 {
	return r.StateDocumentsDeleted + r.PreviewTokensDeleted
}

// PruneRetention removes expired rows according to opts while preserving every
// append-only trigger and schema manifest object. No write transaction commits
// when nothing qualifies, and none opens when the clock check fails
// (ErrRetentionClockUnverified).
func (s *Store) PruneRetention(ctx context.Context, opts RetentionOptions) (RetentionReport, error) {
	if s == nil || s.db == nil {
		return RetentionReport{}, fmt.Errorf("core store is not open")
	}
	var report RetentionReport
	if opts.ClockEvidenceAfter.IsZero() {
		return report, errorsf("retention clock evidence cutoff is required")
	}
	evidenceCutoffMs := opts.ClockEvidenceAfter.UTC().UnixMilli()

	// Clock check, before any candidate is collected. It bounds one failure:
	// a clock that has jumped ahead of everything the store holds. Some
	// observations are stamped by this machine, so an append made under the
	// wrong clock satisfies the check afterwards. A store with no observation
	// has no evidence either way; it is left alone without an error, since a
	// new install has nothing aged to prune.
	var newestObsMs sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(observed_at_ms) FROM observations`).Scan(&newestObsMs); err != nil {
		return report, fmt.Errorf("read newest observation for retention clock check: %w", err)
	}
	if !newestObsMs.Valid {
		return report, nil
	}
	if newestObsMs.Int64 < evidenceCutoffMs {
		return report, fmt.Errorf("%w: newest observation %s is older than %s",
			ErrRetentionClockUnverified,
			time.UnixMilli(newestObsMs.Int64).UTC().Format(time.RFC3339),
			opts.ClockEvidenceAfter.UTC().Format(time.RFC3339))
	}

	// Pre-check candidate keys outside a write transaction so an idle sweep
	// performs zero SQLite writes and does not advance the authority head.
	type stateDocKey struct {
		scopeKey string
		kind     string
	}
	var staleDocs []stateDocKey
	if !opts.StateDocumentBefore.IsZero() && len(opts.StateDocumentKinds) > 0 {
		cutoff := opts.StateDocumentBefore.UTC()
		for _, kind := range opts.StateDocumentKinds {
			kind = strings.TrimSpace(kind)
			if kind == "" {
				continue
			}
			if err := validateKey("state kind", kind, 128); err != nil {
				return report, err
			}
			rows, err := s.db.QueryContext(ctx, `SELECT scope_key, updated_at FROM state_documents WHERE kind=?`, kind)
			if err != nil {
				return report, fmt.Errorf("list state documents for retention (%s): %w", kind, err)
			}
			for rows.Next() {
				var scopeKey, updatedRaw string
				if err := rows.Scan(&scopeKey, &updatedRaw); err != nil {
					_ = rows.Close()
					return report, fmt.Errorf("scan state document retention row: %w", err)
				}
				updatedAt, err := parseTime(updatedRaw)
				if err != nil {
					continue
				}
				if updatedAt.Before(cutoff) {
					staleDocs = append(staleDocs, stateDocKey{scopeKey: scopeKey, kind: kind})
				}
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return report, fmt.Errorf("iterate state document retention rows: %w", err)
			}
			_ = rows.Close()
		}
	}

	var staleTokens [][]byte
	if !opts.PreviewTokenBefore.IsZero() {
		cutoff := opts.PreviewTokenBefore.UTC()
		rows, err := s.db.QueryContext(ctx, `SELECT token_digest, consumed_at FROM consumed_preview_tokens`)
		if err != nil {
			return report, fmt.Errorf("list preview tokens for retention: %w", err)
		}
		for rows.Next() {
			var digest []byte
			var consumedRaw string
			if err := rows.Scan(&digest, &consumedRaw); err != nil {
				_ = rows.Close()
				return report, fmt.Errorf("scan preview token retention row: %w", err)
			}
			consumedAt, err := parseTime(consumedRaw)
			if err != nil {
				continue
			}
			if consumedAt.Before(cutoff) {
				cp := make([]byte, len(digest))
				copy(cp, digest)
				staleTokens = append(staleTokens, cp)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return report, fmt.Errorf("iterate preview token retention rows: %w", err)
		}
		_ = rows.Close()
	}

	if len(staleDocs) == 0 && len(staleTokens) == 0 {
		return report, nil
	}

	err := s.criticalMutation(ctx, func(tx *sql.Tx) error {
		for _, doc := range staleDocs {
			res, err := tx.ExecContext(ctx, `DELETE FROM state_documents WHERE scope_key=? AND kind=?`, doc.scopeKey, doc.kind)
			if err != nil {
				return fmt.Errorf("delete expired state document %s/%s: %w", doc.scopeKey, doc.kind, err)
			}
			if n, err := res.RowsAffected(); err == nil {
				report.StateDocumentsDeleted += n
			}
		}

		if len(staleTokens) > 0 {
			if _, err := tx.ExecContext(ctx, `DROP TRIGGER consumed_preview_tokens_no_delete`); err != nil {
				return fmt.Errorf("suspend preview token delete guard: %w", err)
			}
			for _, digest := range staleTokens {
				res, err := tx.ExecContext(ctx, `DELETE FROM consumed_preview_tokens WHERE token_digest=?`, digest)
				if err != nil {
					return fmt.Errorf("delete expired preview token: %w", err)
				}
				if n, err := res.RowsAffected(); err == nil {
					report.PreviewTokensDeleted += n
				}
			}
			if _, err := tx.ExecContext(ctx, appendOnlyDeleteTrigger("consumed_preview_tokens")); err != nil {
				return fmt.Errorf("restore preview token delete guard: %w", err)
			}
		}

		if report.TotalDeleted() > 0 {
			if _, err := advanceHeadTx(ctx, tx, 0, time.Now().UTC()); err != nil {
				return fmt.Errorf("advance authority head after retention prune: %w", err)
			}
		}
		return nil
	})
	return report, err
}
