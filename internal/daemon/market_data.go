// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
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
	result.Instruments = marketReferences()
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
		defer wg.Done()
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
		wg.Add(1)
		go fetch(&result.Instruments[i])
	}
	for i := range result.Underlyings {
		wg.Add(1)
		go fetch(&result.Underlyings[i])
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
				charts.rememberMarketHistory(rpc.MarketHistoryParams{Contract: item.Quote.Contract, Range: "1D"})
				charts.rememberMarketHistory(rpc.MarketHistoryParams{Contract: item.Quote.Contract, Range: "1Y"})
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

func marketHistoryWindow(r string, now time.Time) (int, string, error) {
	switch r {
	case "1D":
		return 1, "5 mins", nil
	case "5D":
		return 7, "30 mins", nil
	case "1M":
		return 31, "1 day", nil
	case "6M":
		return 186, "1 day", nil
	case "YTD":
		return now.YearDay(), "1 day", nil
	case "1Y":
		return 366, "1 day", nil
	case "5Y":
		return 1830, "1 day", nil
	default:
		return 0, "", errBadRequest("supported ranges: 1D, 5D, 1M, 6M, YTD, 1Y, 5Y")
	}
}

// charts reads chart history for the daemon, from its record and its broker.
func (s *Server) charts() chartReader {
	h := chartReader{
		Cache:       &s.marketCaches.charts,
		Store:       s.coreStore,
		Clock:       s.now,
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
	s.marketCaches.marketLoopWG.Go(func() { s.charts().refreshMarketHistory(ctx) })
}

func (s *Server) handleMarketHistory(ctx context.Context, req *rpc.Request) (*rpc.MarketHistoryResult, error) {
	var p rpc.MarketHistoryParams
	if err := decodeFor(api.MarketHistory, req.Params, &p); err != nil {
		return nil, err
	}
	return s.charts().serveMarketHistory(ctx, p)
}

func (s *Server) fetchMarketHistoryDays(ctx context.Context, p rpc.MarketHistoryParams, tailDays int, now time.Time) (*rpc.MarketHistoryResult, error) {
	return fetchRetainedMarketHistory(ctx, normaliseStockQuoteContract, p, tailDays, now, func(ctx context.Context, in broker.Instrument, days int, interval string, timeout time.Duration) (broker.BarSeries, error) {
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
		s.observeHistorySource(len(series.Bars) > 0, err, a, binding)
		return series, err
	})
}

// fetchRetainedMarketHistory is fetchMarketHistory for the retained record:
// a 1D read also keeps the earlier days the broker sent while finding its
// session. The record holds twenty venue dates, and an intraday baseline
// needs the prior sessions; without them it rested only on the days a series
// happened to survive in the chart cache. Selection still serves the session
// alone.
func fetchRetainedMarketHistory(ctx context.Context, route chartRoute, p rpc.MarketHistoryParams, tailDays int, now time.Time, fetch func(context.Context, broker.Instrument, int, string, time.Duration) (broker.BarSeries, error)) (*rpc.MarketHistoryResult, error) {
	return readMarketHistoryBars(ctx, route, p, tailDays, now, fetch, true)
}

func readMarketHistoryBars(ctx context.Context, route chartRoute, p rpc.MarketHistoryParams, tailDays int, now time.Time, fetch func(context.Context, broker.Instrument, int, string, time.Duration) (broker.BarSeries, error), keepPadded bool) (*rpc.MarketHistoryResult, error) {
	days, interval, err := marketHistoryWindow(p.Range, now)
	if err != nil {
		return nil, err
	}
	if p.Range == "1D" {
		// SMART has no venue calendar until the broker resolves the contract.
		// Six days cover the supported holiday/weekend closures without a
		// second resolution request (at most 1,728 five-minute time slots).
		// Selection below uses the resolved venue, not this padded lookback.
		days = 6
	}
	if tailDays > 0 {
		days = min(days, tailDays)
	} else if tailDays < 0 {
		days = min(1830, -tailDays)
	}
	if isOptionQuoteContract(p.Contract) {
		return nil, errBadRequest("price history currently supports underlyings; option history is not supplied")
	}
	contract, echo, _, err := route(p.Contract)
	if err != nil {
		return nil, err
	}
	switch contract.SecType {
	case "STK", "IND", "CASH", "FUT":
	default:
		return nil, errBadRequest("unsupported history security type")
	}
	series, err := fetch(ctx, brokerIBKR.Instrument(contract), days, interval, 25*time.Second)
	bars := series.Bars
	echo.ConID, _ = series.Instrument.IDInt()
	echo.Exchange = series.Instrument.Venue
	echo.PrimaryExch = series.Instrument.Primary
	echo.LocalSymbol = series.Instrument.LocalSymbol
	echo.TradingClass = series.Instrument.TradingClass

	if err != nil {
		return nil, err
	}
	if len(bars) == 0 {
		return nil, errors.New("history unavailable: no observed bars")
	}
	result := &rpc.MarketHistoryResult{Contract: echo, Range: p.Range, Interval: interval, Source: historyProviderOf(series.Instrument) + " historical bars · " + series.WhatToShow, AsOf: now, CoverageStatus: "available"}
	result.TimestampKind = "instant"
	if interval == "1 day" {
		result.TimestampKind = "session_date"
	}
	result.PriceBasis = series.WhatToShow
	result.RegularHoursOnly = interval == "1 day"
	p.Contract = echo
	result.RequestedStart = historyRequestStart(p, now)
	if tailDays < 0 {
		result.RequestedStart = now.AddDate(0, 0, -days)
	}
	if tailDays > 0 && now.AddDate(0, 0, -days).After(result.RequestedStart) {
		result.RequestedStart = now.AddDate(0, 0, -days)
	}
	if p.Range == "1D" && len(bars) > 0 && bars[len(bars)-1].Time.Before(result.RequestedStart) {
		// The broker answered but holds no bar of the day being selected.
		// No venue calendar names the last session of a closed venue; the
		// newest bar does. A US day starts at the open (04:00 for a stock's
		// premarket) before its first bar prints, and IBKR's delayed feed
		// trails the market by up to twenty minutes, so an unentitled index
		// has no bar of the new session for that long. Serve the day ending
		// at the newest bar, as selectStoredHistory does for recorded
		// history, instead of refusing bars just supplied: a refused read
		// keeps the record's fetch clock and backs its refresh off, so the
		// series was served refresh due past its first delayed bar.
		// Selection still labels the result the previous window.
		result.RequestedStart = historyRequestStart(p, bars[len(bars)-1].Time)
	}
	if interval == "1 day" {
		start := result.RequestedStart
		result.RequestedStart = time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	}
	if len(bars) > ibkrlib.ChartMaxBars {
		return nil, errors.New("history exceeds bounded series size")
	}
	for _, b := range bars {
		cutoff := result.RequestedStart
		if interval == "1 day" {
			cutoff = time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.UTC)
		}
		// A bad clock refuses the response; a bad price refuses it only inside
		// the window. IBKR answers a sparse OTC read with older sessions, and
		// one zero close from 2024 refused a year of valid MOTS bars.
		invalidTime := b.Time.IsZero() || b.Time.After(now.Add(time.Minute))
		if !invalidTime && b.Time.Before(cutoff) {
			// See fetchRetainedMarketHistory; a bad price there is dropped.
			if !keepPadded || p.Range != "1D" || math.IsNaN(b.Close) || math.IsInf(b.Close, 0) || b.Close <= 0 {
				continue
			}
		}
		if invalidTime || math.IsNaN(b.Close) || math.IsInf(b.Close, 0) || b.Close <= 0 {
			at := b.Time.UTC().Format(time.RFC3339)
			if interval == "1 day" {
				at = b.Time.UTC().Format(time.DateOnly)
			}
			return nil, fmt.Errorf("invalid historical observation %s: open %g high %g low %g close %g volume %d", at, b.Open, b.High, b.Low, b.Close, b.Volume)
		}
		point := rpc.MarketHistoryPoint{At: b.Time, Value: b.Close}
		if validHistoryRange(b.Open, b.High, b.Low, b.Close) {
			point.Open, point.High, point.Low = new(b.Open), new(b.High), new(b.Low)
		}
		if b.Volume >= 0 && series.WhatToShow == "TRADES" {
			v := int64(b.Volume)
			point.Volume = &v
		}
		if len(result.Points) > 0 && !point.At.After(result.Points[len(result.Points)-1].At) {
			return nil, errors.New("unordered historical observations")
		}
		result.Points = append(result.Points, point)
	}
	if len(result.Points) == 0 {
		return nil, errors.New("no observations within requested range")
	}
	result.Start = result.Points[0].At
	result.End = result.Points[len(result.Points)-1].At
	return result, nil
}

func marketHistoryStart(r string, now time.Time) time.Time {
	switch r {
	case "1D":
		return now.AddDate(0, 0, -1)
	case "5D":
		return now.AddDate(0, 0, -7)
	case "1M":
		return marketHistoryMonthsBefore(now, 1)
	case "6M":
		return marketHistoryMonthsBefore(now, 6)
	case "YTD":
		return time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	case "1Y":
		return marketHistoryMonthsBefore(now, 12)
	case "5Y":
		return marketHistoryMonthsBefore(now, 60)
	}
	return now
}

// Clamp to the destination month end instead of normalizing an impossible date
// into the following month and silently shortening the requested history.
func marketHistoryMonthsBefore(now time.Time, months int) time.Time {
	first := time.Date(now.Year(), now.Month(), 1, now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location()).AddDate(0, -months, 0)
	lastDay := first.AddDate(0, 1, -1).Day()
	return time.Date(first.Year(), first.Month(), min(now.Day(), lastDay), now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
}

// historyProviderOf names the broker that answered, in the reader's word.
func historyProviderOf(in broker.Instrument) string {
	if in.Broker.Normalized() == broker.KindOpenD {
		return "OpenD"
	}
	return "IBKR"
}
