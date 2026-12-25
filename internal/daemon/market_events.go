// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"

	"github.com/osauer/canary/v5/internal/daemon/marketevents"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

func (s *Server) installMarketEventCache() {
	s.marketCaches.marketEvents = marketevents.New(s.marketEventOptions())
}

// marketEventOptions binds the market-event cache to this daemon.
func (s *Server) marketEventOptions() marketevents.Options {
	o := marketevents.Options{
		Now: s.now, NoIBKRHosts: s.opendBroker.opend != nil, Offline: s.sim.simulator,
		StreamHealth: classifyPortfolioStreamHealth, PositionsInScope: cachedPositionsMatchBrokerScope,
	}
	if s.logger != nil {
		o.Infof, o.Warnf = s.logger.Infof, s.logger.Warnf
	}
	return o
}

func (s *Server) handleMarketEventsSnapshot(ctx context.Context, req *rpc.Request) (*rpc.MarketEventsResult, error) {
	var p rpc.MarketEventsParams
	if err := decodeFor(api.MarketEventsSnapshot, req.Params, &p); err != nil {
		return nil, err
	}
	symbols := marketevents.NormalizeSymbols(append(p.Symbols, p.Symbol))
	if len(symbols) == 0 {
		pos, err := s.handlePositionsList(ctx, &rpc.Request{})
		if err != nil {
			return nil, err
		}
		symbols = s.canonicalMarketEventSymbols(s.analysisPositions(pos, s.now()))
	}
	res := s.marketEventsForSymbols(ctx, symbols)
	return &res, nil
}

// canonicalMarketEventSymbols derives the held-name market-event scope of pos
// with rpc.MarketEventScope, remembers it as the scope whose reads record
// source health and returns its symbols. Callers pass the daemon's analysis
// positions.
func (s *Server) canonicalMarketEventSymbols(pos *rpc.PositionsResult) []string {
	if s.marketCaches.marketEvents == nil {
		s.installMarketEventCache()
	}
	symbols, unquoted := rpc.MarketEventScope(pos)
	symbols = marketevents.NormalizeSymbols(symbols)
	s.marketCaches.marketEvents.RememberCanonicalScope(symbols, marketevents.NormalizeSymbols(unquoted), s.currentBrokerStateScope())
	return symbols
}

func (s *Server) marketEventsForSymbols(ctx context.Context, symbols []string) rpc.MarketEventsResult {
	if s.marketCaches.marketEvents == nil {
		s.installMarketEventCache()
	}
	symbols = marketevents.NormalizeSymbols(symbols)
	_, canonical := s.marketCaches.marketEvents.ScopeFor(symbols, s.currentBrokerStateScope())
	connector := s.gatewayConnector()
	a := s.adapterFor(connector)
	// Fence the whole acquisition. Capturing after it would attach a late
	// old-session inventory result to a newly connected broker session.
	binding, _ := a.Capture()
	var hold marketevents.HoldLine
	if subs := s.marketCaches.subs; subs != nil {
		hold = subs.Hold
	}
	result := s.marketCaches.marketEvents.Snapshot(ctx, symbols, hold, connector, s.currentBrokerStateScope)
	if canonical {
		s.marketCaches.dataHealth.RecordEvents(result, sessionOf(a), binding, s.orderNow)
	}
	return result
}
