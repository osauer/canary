// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
)

// Retention windows for daemon.db. Transient prepared-proposal documents and
// consumed preview-token tombstones are pruned by age. Of the order record only
// the repeated answers of a closed order go (orderbook.ClosedOrderRepeats). The
// observation ledger, every other event, the statement history and
// option-chains.db are never pruned: observations are the audit record,
// recorded chains cannot be refetched and Edge exit replay reads them.
const (
	retentionTransientProposalWindow = 30 * 24 * time.Hour
	// retentionClockEvidenceWindow is how recent the newest stored
	// observation must be for the pass to trust the clock and delete anything.
	retentionClockEvidenceWindow = 180 * 24 * time.Hour
	retentionSweepEvery          = 24 * time.Hour
	// closedOrderSettled is how long an order must have been closed before its
	// repeated answers go: a late report can still reopen or correct one.
	closedOrderSettled = 7 * 24 * time.Hour
)

func (s *Server) startDataRetentionLoop(ctx context.Context) {
	if s == nil || ctx == nil || ctx.Err() != nil || !s.storage.productionStateDatabase || s.coreStore == nil {
		return
	}
	s.storage.retentionLoopWG.Go(func() {
		s.runDataRetentionPass(ctx, s.now())
		ticker := time.NewTicker(retentionSweepEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.runDataRetentionPass(ctx, s.now())
			}
		}
	})
}

func (s *Server) runDataRetentionPass(ctx context.Context, now time.Time) {
	if s == nil || ctx == nil || ctx.Err() != nil {
		return
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	if s.coreStore != nil {
		report, err := s.coreStore.PruneRetention(ctx, corestore.RetentionOptions{
			StateDocumentKinds:  []string{preparedProposalKind, preparedBundleKind},
			StateDocumentBefore: now.Add(-retentionTransientProposalWindow),
			PreviewTokenBefore:  now.Add(-retentionTransientProposalWindow),
			ClockEvidenceAfter:  now.Add(-retentionClockEvidenceWindow),
		})
		switch {
		case errors.Is(err, corestore.ErrRetentionClockUnverified):
			s.logger.Warnf("data retention: nothing pruned, the clock (%s) is not trusted: %v", now.UTC().Format(time.RFC3339), err)
		case err != nil:
			if ctx.Err() == nil {
				s.logger.Warnf("data retention: daemon.db prune failed: %v", err)
			}
		case report.TotalDeleted() > 0:
			s.logger.Infof("data retention: pruned daemon.db rows (state_documents=%d, preview_tokens=%d)",
				report.StateDocumentsDeleted, report.PreviewTokensDeleted)
		}
		if err == nil {
			s.trimClosedOrders(ctx, now)
		}
	}
}

// trimClosedOrders deletes what orders closed for closedOrderSettled no longer
// need of the broker's repeated answers.
func (s *Server) trimClosedOrders(ctx context.Context, now time.Time) {
	var events []orderbook.StoredOrderEvent
	const pageSize = 2_000
	for after := int64(0); ; {
		page, err := s.coreStore.LoadOrderEvents(ctx, corestore.OrderQuery{AfterEventSeq: after, Limit: pageSize})
		if err != nil {
			if ctx.Err() == nil {
				s.logger.Warnf("data retention: order events could not be read, no order trimmed: %v", err)
			}
			return
		}
		for _, record := range page {
			ev, err := orderbook.DecodeCoreOrderEvent(record)
			if err != nil {
				s.logger.Warnf("data retention: no order trimmed: %v", err)
				return
			}
			events = append(events, orderbook.StoredOrderEvent{Seq: record.EventSeq, Event: ev})
			after = record.EventSeq
		}
		if len(page) < pageSize {
			break
		}
	}
	deleted, err := s.coreStore.TrimOrderAnswers(ctx, orderbook.ClosedOrderRepeats(events, now.Add(-closedOrderSettled)), now)
	if err != nil && ctx.Err() == nil {
		s.logger.Warnf("data retention: %v", err)
	}
	if deleted > 0 {
		s.orders.orderJournal.HistoryTrimmed()
		s.logger.Infof("data retention: removed %d repeated broker answers of closed orders", deleted)
	}
}
