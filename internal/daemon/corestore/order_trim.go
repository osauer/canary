// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package corestore

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"time"
)

// maxTrimmedOrderAnswers bounds one TrimOrderAnswers transaction, which holds
// the write lock order writes wait for.
const maxTrimmedOrderAnswers = 2000

// TrimOrderAnswers deletes the broker's answers about waiting orders at the
// given sequences, in batches that never part the two sequences of a pair. It
// is the one runtime exception to the order record being append-only, for
// answers the caller found superfluous (orderbook.ClosedOrderRepeats): a
// sequence that is anything but an acknowledgement or a status of a waiting
// order rolls its batch back. Each batch lifts and restores the two delete
// guards inside its transaction.
func (s *Store) TrimOrderAnswers(ctx context.Context, pairs [][2]int64, now time.Time) (deleted int, err error) {
	for batch := range slices.Chunk(pairs, maxTrimmedOrderAnswers/2) {
		seqs := make([]int64, 0, 2*len(batch))
		for _, pair := range batch {
			seqs = append(seqs, pair[:]...)
		}
		if err := s.criticalMutation(ctx, func(tx *sql.Tx) error { return trimOrderAnswersTx(ctx, tx, seqs, now) }); err != nil {
			return deleted, fmt.Errorf("trim order answers: %w", err)
		}
		deleted += len(seqs)
	}
	return deleted, nil
}

func trimOrderAnswersTx(ctx context.Context, tx *sql.Tx, seqs []int64, now time.Time) error {
	guarded := []string{"order_events", "event_log"}
	for _, table := range guarded {
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER `+table+`_no_delete`); err != nil {
			return fmt.Errorf("suspend %s delete guard: %w", table, err)
		}
	}
	for _, seq := range seqs {
		for _, statement := range []string{
			`DELETE FROM order_events WHERE event_seq=? AND type IN ('broker-acknowledged','status-updated') AND status IN ('PreSubmitted','Submitted')`,
			`DELETE FROM event_log WHERE event_seq=? AND event_type IN ('broker-acknowledged','status-updated')`,
		} {
			result, err := tx.ExecContext(ctx, statement, seq)
			if err != nil {
				return err
			}
			n, err := result.RowsAffected()
			if err != nil {
				return err
			}
			if n != 1 {
				return fmt.Errorf("event %d is not a waiting order's answer", seq)
			}
		}
	}
	for _, table := range guarded {
		if _, err := tx.ExecContext(ctx, appendOnlyDeleteTrigger(table)); err != nil {
			return fmt.Errorf("restore %s delete guard: %w", table, err)
		}
	}
	_, err := advanceHeadTx(ctx, tx, 0, now.UTC())
	return err
}
