// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

func (s *Server) handleMarketTape(ctx context.Context, req *rpc.Request) (*rpc.MarketTapeResult, error) {
	var p rpc.MarketTapeParams
	if err := decodeFor(api.MarketTape, req.Params, &p); err != nil {
		return nil, err
	}
	p, err := rpc.NormalizeMarketTapeParams(p)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	if p.History {
		result, err := markettape.ReadHistory(ctx, s.coreStore, p, now)
		if err == nil && s.marketCaches.marketTapeArchiveFailed.Load() {
			result.Archive.Status = "collection_failed"
		}
		return result, err
	}
	return s.buildAndArchiveMarketTape(ctx, p, func(ctx context.Context, p rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
		if p.Contract.Symbol != "SPX" && p.Contract.Symbol != "QQQ" {
			return s.charts().RetainedOrRequested(ctx, p, now)
		}
		raw, _ := json.Marshal(p)
		return s.handleMarketHistory(ctx, &rpc.Request{Params: raw})
	})
}

func (s *Server) buildAndArchiveMarketTape(ctx context.Context, p rpc.MarketTapeParams, read func(context.Context, rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error)) (*rpc.MarketTapeResult, error) {
	contracts := markettape.Contracts()
	history := make([]*rpc.MarketHistoryResult, len(contracts))
	var wg sync.WaitGroup
	for i, contract := range contracts {
		wg.Go(func() {
			// Reuse bounded/coalesced acquisition and the existing durable cache.
			// A failed leg stays unavailable without disclosing raw broker errors.
			history[i], _ = read(ctx, rpc.MarketHistoryParams{Contract: contract, Range: "6M"})
		})
	}
	breadth, _ := s.buildBreadthSPX(&rpc.Request{Params: json.RawMessage(`{"history_days":90}`)}, false)
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	var companies func([]string, time.Time) map[string]*spx.Companies
	if s.breadthLane.breadth != nil {
		companies = s.breadthLane.breadth.TapeCompanies
	}
	result, err := markettape.Measure(ctx, s.coreStore, p, now, history, breadth, companies)
	if err != nil {
		return nil, err
	}
	result.Archive, err = markettape.Archive(ctx, s.coreStore, result)
	s.marketCaches.marketTapeArchiveFailed.Store(err != nil)
	if err != nil {
		result.Archive = &rpc.MarketTapeArchiveStatus{Status: "collection_failed"}
		result.Notes = append(result.Notes, "Daily archive could not be saved; the displayed observations are not confirmed retained.")
	}
	return result, nil
}
