// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
)

// Retention windows for daemon.db. Only transient prepared-proposal documents
// and consumed preview-token tombstones are pruned. The observation ledger,
// the permanent audit tables (order_events, event_log, statement history) and
// option-chains.db are never pruned: observations are the audit record,
// recorded chains cannot be refetched and Edge exit replay reads them.
// Owner instruction 2026-12-09 07:06 CET.
// Observation and option-chain pruning removed, clock check added: owner go 2026-12-09 08:39 CET after review.
const (
	retentionTransientProposalWindow = 30 * 24 * time.Hour
	// retentionClockEvidenceWindow is how recent the newest stored
	// observation must be for the pass to trust the clock and delete anything.
	retentionClockEvidenceWindow = 180 * 24 * time.Hour
	retentionSweepEvery          = 24 * time.Hour
)

func (s *Server) startDataRetentionLoop(ctx context.Context) {
	if s == nil || ctx == nil || ctx.Err() != nil || !s.productionStateDatabase || s.coreStore == nil {
		return
	}
	s.retentionLoopWG.Go(func() {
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
	}
}
