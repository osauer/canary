package corestore

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"
)

// RetentionOptions configures one tiered retention pass over daemon.db.
// Transient state document kinds, expired preview-token tombstones, and aged
// observations may be pruned while permanent audit tables (event_log,
// order_events, statement history) remain untouched.
// Owner instruction 2026-12-09 07:06 CET.
type RetentionOptions struct {
	// StateDocumentKinds lists transient state_documents kinds eligible for
	// age-based pruning when updated_at precedes StateDocumentBefore.
	StateDocumentKinds  []string
	StateDocumentBefore time.Time

	// PreviewTokenBefore prunes consumed_preview_tokens rows consumed before
	// this cutoff. Zero disables preview-token pruning.
	PreviewTokenBefore time.Time

	// ObservationBefore prunes observations with observed_at_ms before this
	// cutoff while always keeping the newest observation per (scope_key, kind).
	// Zero disables observation pruning.
	ObservationBefore time.Time
}

// RetentionReport summarizes rows removed by one PruneRetention pass.
type RetentionReport struct {
	StateDocumentsDeleted int64
	PreviewTokensDeleted  int64
	ObservationsDeleted   int64
}

// TotalDeleted reports the total number of rows removed across all tiers.
func (r RetentionReport) TotalDeleted() int64 {
	return r.StateDocumentsDeleted + r.PreviewTokensDeleted + r.ObservationsDeleted
}

// PruneRetention removes expired rows according to opts while preserving every
// append-only trigger, schema manifest object, and newest observation per
// (scope_key, kind). No write transaction commits when nothing qualifies.
func (s *Store) PruneRetention(ctx context.Context, opts RetentionOptions) (RetentionReport, error) {
	if s == nil || s.db == nil {
		return RetentionReport{}, fmt.Errorf("core store is not open")
	}
	var report RetentionReport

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

	var pruneObs bool
	var obsCutoffMs int64
	if !opts.ObservationBefore.IsZero() {
		obsCutoffMs = opts.ObservationBefore.UTC().UnixMilli()
		var hasOld int
		err := s.db.QueryRowContext(ctx, `SELECT EXISTS(
			SELECT 1 FROM observations o
			WHERE o.observed_at_ms < ?
			  AND o.observation_id < (
			      SELECT MAX(o2.observation_id)
			      FROM observations o2
			      WHERE o2.scope_key = o.scope_key AND o2.kind = o.kind
			  )
		)`, obsCutoffMs).Scan(&hasOld)
		if err != nil {
			return report, fmt.Errorf("check aged observations for retention: %w", err)
		}
		pruneObs = hasOld == 1
	}

	if len(staleDocs) == 0 && len(staleTokens) == 0 && !pruneObs {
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

		if pruneObs {
			if _, err := tx.ExecContext(ctx, `DROP TRIGGER observations_no_delete`); err != nil {
				return fmt.Errorf("suspend observations delete guard: %w", err)
			}
			res, err := tx.ExecContext(ctx, `DELETE FROM observations
				WHERE observed_at_ms < ?
				  AND observation_id NOT IN (
				      SELECT MAX(observation_id) FROM observations GROUP BY scope_key, kind
				  )`, obsCutoffMs)
			if err != nil {
				return fmt.Errorf("delete aged observations: %w", err)
			}
			if n, err := res.RowsAffected(); err == nil {
				report.ObservationsDeleted = n
			}
			if _, err := tx.ExecContext(ctx, appendOnlyDeleteTrigger("observations")); err != nil {
				return fmt.Errorf("restore observations delete guard: %w", err)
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
