package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v3/internal/daemon/corestore"
)

// Tiered retention policy windows for daemon.db and option-chains.db.
// Permanent audit tables (order_events, event_log, statement history) are
// intentionally excluded from automated deletion.
// Owner instruction 2026-12-09 07:06 CET.
const (
	retentionTransientProposalWindow = 30 * 24 * time.Hour
	retentionObservationWindow       = 180 * 24 * time.Hour
	retentionOptionChainWindow       = 180 * 24 * time.Hour
	retentionSweepEvery              = 24 * time.Hour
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
			ObservationBefore:   now.Add(-retentionObservationWindow),
		})
		if err != nil {
			if ctx.Err() == nil {
				s.logger.Warnf("data retention: daemon.db prune failed: %v", err)
			}
		} else if report.TotalDeleted() > 0 {
			s.logger.Infof("data retention: pruned daemon.db rows (state_documents=%d, preview_tokens=%d, observations=%d)",
				report.StateDocumentsDeleted, report.PreviewTokensDeleted, report.ObservationsDeleted)
		}
	}
	if store, err := s.chainRecorderStoreHandle(ctx, false); err != nil {
		if ctx.Err() == nil {
			s.logger.Warnf("data retention: option-chains.db open failed: %v", err)
		}
	} else if store != nil {
		cutoffDate := now.UTC().Add(-retentionOptionChainWindow).Format("2006-01-02")
		deleted, err := store.PruneRunsBefore(ctx, cutoffDate)
		if err != nil {
			if ctx.Err() == nil {
				s.logger.Warnf("data retention: option-chains.db prune failed: %v", err)
			}
		} else if deleted > 0 {
			s.logger.Infof("data retention: pruned %d expired option-chain run(s) before %s", deleted, cutoffDate)
		}
	}
}
