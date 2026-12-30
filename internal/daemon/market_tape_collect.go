// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Catch up on startup, then capture every ten minutes from close+15m through
// close+3h, allowing the existing breadth sweep to finish. Collection does not
// keep an otherwise idle daemon alive between passes. The fixed basket uses the
// existing paced history lane; the broad constituent sweep is never duplicated.
func (s *Server) startMarketTapeCollection(ctx context.Context) {
	// The tape joins on IBKR contract ids, so under OpenD each pass would spend
	// history quota on names it then discards.
	if s.coreStore == nil || s.opendBroker.opend != nil {
		return
	}
	if _, err := markettape.UpdateArchiveStatus(ctx, s.coreStore, time.Now(), false); err != nil {
		s.marketCaches.marketTapeArchiveFailed.Store(true)
	}
	s.marketCaches.marketLoopWG.Go(func() {
		ticker := time.NewTicker(10 * time.Minute)
		defer ticker.Stop()
		var lastAttempt time.Time
		for {
			now := time.Now()
			if markettape.CollectionDue(lastAttempt, now) {
				s.awaitPendingDial(ctx)
				if s.collectMarketTape(ctx, func(ctx context.Context) (*rpc.MarketTapeResult, error) {
					// Refresh the fixed benchmark/basket histories on the paced lane,
					// without registering all-day interactive chart interest.
					return s.buildAndArchiveMarketTape(ctx, rpc.MarketTapeParams{Sessions: 60}, s.charts().Request)
				}) {
					lastAttempt = now
				}
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	})
}

// awaitPendingDial waits while a connect is under way and has no session yet.
// Collection starts before the daemon's first connect: a pass that overtakes
// it reads nothing, or only the legs whose reads came late enough, and a
// session's first record is permanent. With no connect under way, or once it
// has failed, it returns, so an outage still shows as a failed collection.
// It reads the session's state without starting a reconnect.
func (s *Server) awaitPendingDial(ctx context.Context) {
	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()
	for s.gatewayDialPending() && !s.gatewaySessionReady() {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (s *Server) collectMarketTape(ctx context.Context, read func(context.Context) (*rpc.MarketTapeResult, error)) bool {
	s.marketCaches.marketTapeCollecting.Store(true)
	defer s.marketCaches.marketTapeCollecting.Store(false)
	readCtx, cancel := context.WithTimeout(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground), charthistory.RefreshWindow)
	defer cancel()
	result, err := read(readCtx)
	if err != nil || result == nil || result.Archive == nil || result.Archive.Status == "collection_failed" {
		s.marketCaches.marketTapeArchiveFailed.Store(true)
		if s.logger != nil && ctx.Err() == nil {
			s.logger.Warnf("market tape: archive collection failed; retrying on the next collection pass")
		}
		return false
	}
	s.marketCaches.marketTapeArchiveFailed.Store(false)
	if len(result.Sessions) == 0 {
		return false
	}
	return markettape.IsComplete(result.Sessions[len(result.Sessions)-1])
}
