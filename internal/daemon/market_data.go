// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/daemon/marketread"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

func (s *Server) handleMarketSnapshot(ctx context.Context, req *rpc.Request) (*rpc.MarketSnapshotResult, error) {
	reads := s.brokerReads()
	if reads == nil {
		return nil, s.sessionUnavailableError()
	}
	binding, ok := reads.Capture()
	if !ok {
		return nil, s.sessionUnavailableError()
	}
	positions, err := s.handlePositionsList(ctx, &rpc.Request{Params: json.RawMessage(`{}`)})
	if err != nil {
		return nil, err
	}
	if positions.Authority == nil || positions.Authority.Availability != rpc.AccountDataAvailable || positions.Authority.Freshness != rpc.AccountDataFreshnessCurrent {
		return nil, errors.New("current holdings scope unavailable")
	}
	result := &rpc.MarketSnapshotResult{AsOf: time.Now(), Authority: positions.Authority, CoverageStatus: "complete"}
	result.Instruments = marketread.References()
	for _, g := range positions.ByUnderlying {
		if !rpc.ExpectsMarketDataGroup(g) {
			continue
		}
		contract, ok := rpc.UnderlyingMarketContract(g)
		if !ok {
			continue
		}
		if len(result.Underlyings) >= 12 {
			result.Truncated = true
			result.CoverageStatus = "partial"
			break
		}
		result.Underlyings = append(result.Underlyings, rpc.MarketInstrument{Key: g.Underlying, Name: g.Underlying, Underlying: g.Underlying, Kind: "underlying", Quote: &rpc.Quote{Contract: contract}})
	}
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	fetch := func(item *rpc.MarketInstrument) {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
			item.Quote = nil
			item.Error = "request expired"
			return
		}
		defer func() { <-sem }()

		if item.Kind == "future" {
			q := item.Quote.Contract
			c, err := reads.FrontContract(ctx, broker.Instrument{Symbol: q.Symbol, SecType: "FUT", Venue: q.Exchange, Currency: q.Currency}, time.Now())
			if err != nil {
				item.Quote = nil
				item.Error = marketRowError(reads.Kind(), *item, err)
				return
			}
			conID, _ := c.IDInt()
			item.Quote.Contract = rpc.ContractParams{ConID: conID, Symbol: c.Symbol, SecType: c.SecType, Exchange: c.Venue, Currency: c.Currency, Expiry: c.Expiry, LocalSymbol: c.LocalSymbol, TradingClass: c.TradingClass, Multiplier: c.Multiplier}
			item.Name += " · " + c.LocalSymbol
		}
		raw, _ := json.Marshal(rpc.QuoteSnapshotParams{Contract: item.Quote.Contract, TimeoutMs: 2000})
		q, err := s.handleQuoteSnapshot(ctx, &rpc.Request{Params: raw})
		item.Quote = q
		if err != nil {
			item.Error = marketRowError(reads.Kind(), *item, err)
		}
	}
	for i := range result.Instruments {
		wg.Go(func() { fetch(&result.Instruments[i]) })
	}
	for i := range result.Underlyings {
		wg.Go(func() { fetch(&result.Underlyings[i]) })
	}
	wg.Wait()
	markMarketSnapshotCoverage(result)
	// Never attach holdings-derived scope across a broker-session transition.
	current, err := s.handlePositionsList(ctx, &rpc.Request{Params: json.RawMessage(`{}`)})
	if err != nil || !reads.Current(binding) || current.Authority == nil || current.Authority.Availability != rpc.AccountDataAvailable || current.Authority.Freshness != rpc.AccountDataFreshnessCurrent || current.Authority.Scope != result.Authority.Scope {
		return nil, errors.New("portfolio scope changed during market observation")
	}
	s.followSnapshotHistory(result)
	return result, nil
}

// followSnapshotHistory keeps 1D and 1Y history warm for the rows the broker
// priced. A position ConID alone does not prove IBKR still defines the
// contract: a delisted holding comes back as a stale shell carrying it, and
// following that shell would re-ask IBKR for a definition every session.
// Opening a chart still registers interest through the history request.
func (s *Server) followSnapshotHistory(result *rpc.MarketSnapshotResult) {
	charts := s.charts()
	for _, list := range [][]rpc.MarketInstrument{result.Instruments, result.Underlyings} {
		for _, item := range list {
			if item.Quote != nil && item.Quote.Contract.ConID > 0 && marketInstrumentCovered(item) {
				charts.Follow(rpc.MarketHistoryParams{Contract: item.Quote.Contract, Range: "1D"})
				charts.Follow(rpc.MarketHistoryParams{Contract: item.Quote.Contract, Range: "1Y"})
			}
		}
	}
}

// markMarketSnapshotCoverage marks the snapshot partial when a row has no
// price to display and names the rows served from IBKR's delayed feed.
func markMarketSnapshotCoverage(result *rpc.MarketSnapshotResult) {
	for _, list := range [][]rpc.MarketInstrument{result.Instruments, result.Underlyings} {
		for _, r := range list {
			if !marketInstrumentCovered(r) {
				result.CoverageStatus = "partial"
			} else if r.Quote.Price != nil && quotes.HasDelayedFeed(r.Quote) {
				result.Delayed = append(result.Delayed, r.Name)
			}
		}
	}
}

// marketInstrumentCovered reports whether a row supplies a price to display.
// A current price or a regular close covers it. So does a previous close
// from IBKR's delayed feed, which off-session is all the delayed-frozen feed
// of an unentitled index carries: delayed prices are accepted with their
// labels, and the quote keeps data_type prev_close, its feed_type,
// price_source and delayed_feed warning. An error, a stale quote, or a
// live-feed row with nothing but a previous close is still missing.
func marketInstrumentCovered(r rpc.MarketInstrument) bool {
	q := r.Quote
	if r.Error != "" || q == nil || q.Stale {
		return false
	}
	if q.QuotePrice != nil || q.RegularClose != nil {
		return true
	}
	return quotes.HasDelayedFeed(q) && q.PriceSource == "prev_close" && q.Price != nil && q.PrevClose != nil
}

// charts reads chart history for the daemon, from its record and its broker.
func (s *Server) charts() charthistory.Reader {
	h := charthistory.Reader{
		Cache:       &s.marketCaches.charts,
		Store:       s.coreStore,
		Clock:       s.gatewayLogClock,
		Route:       normaliseStockQuoteContract,
		Fetch:       s.fetchMarketHistoryDays,
		ContractIDs: s.opendBroker.opend == nil,
		HoldSession: s.holdSession,
		JoinsOutage: s.logGatewayDependency,
		BarFarmDown: s.historicalBarFarmOutage,
	}
	if s.testSeams.marketHistoryFetchForTest != nil {
		h.Fetch = s.testSeams.marketHistoryFetchForTest
	}
	if s.logger != nil {
		h.Warnf, h.Infof, h.Debugf = s.logger.Warnf, s.logger.Infof, s.logger.Debugf
	}
	return h
}

// holdSession captures the broker session the daemon holds now and returns
// what reports whether it is still current.
func (s *Server) holdSession() func() bool {
	session := s.brokerSession()
	var binding broker.SessionBinding
	if session != nil {
		binding, _ = session.Capture()
	}
	return func() bool {
		if s.testSeams.marketHistorySessionCurrentForTest != nil {
			return s.testSeams.marketHistorySessionCurrentForTest(binding)
		}
		return session != nil && session.Current(binding)
	}
}

func (s *Server) startMarketHistoryRefresh(ctx context.Context) {
	s.marketCaches.marketLoopWG.Go(func() { s.charts().KeepCurrent(ctx) })
}

func (s *Server) handleMarketHistory(ctx context.Context, req *rpc.Request) (*rpc.MarketHistoryResult, error) {
	var p rpc.MarketHistoryParams
	if err := decodeFor(api.MarketHistory, req.Params, &p); err != nil {
		return nil, err
	}
	return s.charts().Serve(ctx, p)
}

func (s *Server) fetchMarketHistoryDays(ctx context.Context, p rpc.MarketHistoryParams, tailDays int, now time.Time) (*rpc.MarketHistoryResult, error) {
	return charthistory.ReadBars(ctx, normaliseStockQuoteContract, p, tailDays, now, func(ctx context.Context, in broker.Instrument, days int, interval string, timeout time.Duration) (broker.BarSeries, error) {
		a := s.brokerReads()
		if a == nil {
			return broker.BarSeries{}, s.sessionUnavailableError()
		}
		// The session the read ran in is captured once and used for both
		// the continuity check and the data-health observation.
		binding, ok := a.Capture()
		if !ok {
			return broker.BarSeries{}, s.sessionUnavailableError()
		}
		series, err := a.ChartBars(ctx, in, days, interval, timeout)
		if !a.Current(binding) {
			// The read was cut by a lost broker session: a symptom of the
			// gateway incident, which logGatewayDependency joins.
			return broker.BarSeries{}, s.brokerUnavailable("broker session changed during history read")
		}
		s.marketCaches.dataHealth.RecordHistoryRead(len(series.Bars) > 0, err, a, binding, s.orderNow, s.historicalBarFarmOutage)
		return series, err
	})
}
