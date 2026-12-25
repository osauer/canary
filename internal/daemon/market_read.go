// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/daemon/marketread"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// marketReadCacheFor is how long one read answers every caller. A console
// polling the read then costs the broker one read per window, however many
// pollers there are.
const marketReadCacheFor = 30 * time.Second

// marketReadBudget is how long a read waits for its inputs. What has not
// arrived by then is unavailable with a reason; the slow acquisitions go on
// without the caller and land in a later read.
const marketReadBudget = 5 * time.Second

// marketReadServeLastFor is how old a last good read may be and still answer
// a caller while the next read is in flight.
const marketReadServeLastFor = 5 * time.Minute

// marketReadRetryAfter spaces the background history reads the read starts
// for a series it found missing, so a poller does not ask every window.
const marketReadRetryAfter = 10 * time.Minute

// marketReadQuoteParallel and marketReadQuoteTimeout bound the transient
// quote looks, so all twelve fit inside the budget.
const (
	marketReadQuoteParallel = 6
	marketReadQuoteTimeout  = 1500 * time.Millisecond
)

// marketReadCache holds the last read and the one in flight, the background
// history reads started recently, and the session whose volume baseline was
// seeded. It is memory only: nothing of a read outlives the process.
type marketReadCache struct {
	mu        sync.Mutex
	result    *rpc.MarketReadResult
	at        time.Time
	flight    chan struct{}
	requested map[string]time.Time
	seeded    string
	// scope is the account scope the result was read in.
	scope stateio.BrokerScope
}

// The contracts a read uses, spelled as the daemon's other readers spell
// them so their chart series are shared rather than duplicated.
var (
	marketReadSPX = rpc.ContractParams{Symbol: "SPX", SecType: "IND", Exchange: "CBOE", Currency: "USD"}
	marketReadVIX = rpc.ContractParams{Symbol: "VIX", SecType: "IND", Exchange: "CBOE", Currency: "USD"}
	marketReadSPY = rpc.ContractParams{Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	marketReadNDX = rpc.ContractParams{Symbol: "NDX", SecType: "IND", Exchange: "NASDAQ", Currency: "USD"}
	marketReadQQQ = rpc.ContractParams{Symbol: "QQQ", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	// The index futures roots, spelled as market.snapshot spells them.
	marketReadES = rpc.ContractParams{Symbol: "ES", SecType: "FUT", Exchange: "CME", Currency: "USD"}
	marketReadNQ = rpc.ContractParams{Symbol: "NQ", SecType: "FUT", Exchange: "CME", Currency: "USD"}
)

func (s *Server) handleMarketRead(ctx context.Context, req *rpc.Request) (*rpc.MarketReadResult, error) {
	if err := rpc.ValidateMarketReadParams(req.Params); err != nil {
		return nil, errBadRequest(err.Error())
	}
	cache := &s.marketCaches.marketRead
	// The held block names the account's underlyings, so a read serves only
	// the account scope it was taken in.
	scope := s.currentBrokerStateScope()
	for {
		cache.mu.Lock()
		if cache.result != nil && cache.scope != scope {
			cache.result = nil
		}
		age := s.nowUTC().Sub(cache.at)
		if cache.result != nil && age < marketReadCacheFor {
			result := cache.result
			cache.mu.Unlock()
			return result, nil
		}
		if flight := cache.flight; flight != nil {
			// A read is in flight: a recent last read answers now, its as_of
			// saying when; otherwise wait for the read.
			if cache.result != nil && age < marketReadServeLastFor {
				result := cache.result
				cache.mu.Unlock()
				return result, nil
			}
			cache.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-flight:
			}
			continue
		}
		flight := make(chan struct{})
		cache.flight = flight
		cache.mu.Unlock()
		// One read serves every waiting caller, so the first caller leaving
		// does not cancel it for the rest. It returns at its budget.
		result, err := s.readMarket(context.WithoutCancel(ctx))
		cache.mu.Lock()
		cache.flight = nil
		if err == nil {
			cache.result, cache.at, cache.scope = result, s.nowUTC(), scope
		}
		cache.mu.Unlock()
		close(flight)
		return result, err
	}
}

// readMarket acquires the read's inputs and assembles what has arrived
// within the budget. History comes from the chart cache only: a series the
// cache does not hold, or holds without a bar the read needs, is read in the
// background through the bounded history request on the background pacing
// lane and serves a later read. The intraday series are followed, so the
// refresh worker keeps them current. Quotes are brief looks through the
// broker seam, each line released when read.
func (s *Server) readMarket(ctx context.Context) (*rpc.MarketReadResult, error) {
	now := s.nowUTC()
	sessions, err := markettape.ArchiveCalendar(now.AddDate(0, 0, -45), 46)
	if err != nil {
		return nil, err
	}
	session, prior, state, ok := marketread.Sessions(sessions, now)
	if !ok {
		return nil, fmt.Errorf("US equity session calendar unavailable for %s", now.UTC().Format(time.DateOnly))
	}
	var mu sync.Mutex
	var src marketread.Sources
	set := func(f func()) {
		mu.Lock()
		f()
		mu.Unlock()
	}
	var wg sync.WaitGroup
	charts := s.charts()
	intraday := func(dst **rpc.MarketHistoryResult, c rpc.ContractParams) {
		wg.Go(func() {
			p := rpc.MarketHistoryParams{Contract: c, Range: "1D"}
			charts.Follow(p)
			r, _ := charts.Retained(ctx, p)
			// A missing series, or one the refresh worker has let go stale,
			// is read in the background, at most once per retry window.
			if _, reason := marketread.Intraday(r, c.Symbol, state, now); reason != "" {
				s.requestMarketReadHistory(p, now)
			}
			set(func() { *dst = r })
		})
	}
	// daily serves a daily series from the chart cache; one without the bars
	// the read needs (the prior session's, and once the session has closed
	// its own) is read in the background.
	daily := func(c rpc.ContractParams, follow bool, dst func(*rpc.MarketHistoryResult)) {
		wg.Go(func() {
			p := rpc.MarketHistoryParams{Contract: c, Range: "6M"}
			if follow {
				charts.Follow(p)
			}
			r, _ := charts.Retained(ctx, p)
			if marketread.DailyBar(r, c.Symbol, prior.Date) == nil || state == rpc.MarketReadClosed && marketread.DailyBar(r, c.Symbol, session.Date) == nil {
				s.requestMarketReadHistory(p, now)
			}
			set(func() { dst(r) })
		})
	}
	daily(marketReadSPX, true, func(r *rpc.MarketHistoryResult) { src.SPXDaily = r })
	intraday(&src.SPXIntraday, marketReadSPX)
	intraday(&src.VIXIntraday, marketReadVIX)
	intraday(&src.SPYIntraday, marketReadSPY)
	contracts := marketread.Leaders()
	src.Leaders = make([]marketread.LeaderSource, len(contracts))
	for i, c := range contracts {
		src.Leaders[i].Symbol = c.Symbol
		daily(c, false, func(r *rpc.MarketHistoryResult) { src.Leaders[i].Daily = r })
		wg.Go(func() {
			p := rpc.MarketHistoryParams{Contract: c, Range: "1D"}
			r, _ := charts.Retained(ctx, p)
			// The first bar is the open's fallback where the quote names
			// none. A leader nothing else charts had no bars at all, so
			// its gap went unread all session. In the session
			// a series without that bar is read once in the background; it
			// is not followed, the first bar being all the read needs.
			if state == rpc.MarketReadOpen && marketread.FirstBar(r, c.Symbol, session) == nil {
				s.requestMarketReadHistory(p, now)
			}
			set(func() { src.Leaders[i].Intraday = r })
		})
	}
	reads := s.brokerReads()
	sem := make(chan struct{}, marketReadQuoteParallel)
	quote := func(dst **broker.BriefQuote, c rpc.ContractParams, open bool) {
		if reads == nil && s.testSeams.marketReadLookForTest == nil {
			return
		}
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			var q broker.BriefQuote
			var err error
			if s.testSeams.marketReadLookForTest != nil {
				q, _, err = s.testSeams.marketReadLookForTest(ctx, c)
			} else {
				q, err = reads.BriefQuote(ctx, broker.Instrument{Symbol: c.Symbol, SecType: c.SecType, Currency: c.Currency}, nil, marketReadQuoteTimeout, func(q broker.BriefQuote) bool {
					// A price and the prior close end the look; a company's look
					// also waits for the session open while there is one.
					return (q.Last > 0 || q.Mark > 0) && q.Close > 0 && (!open || q.Open > 0)
				})
			}
			if err == nil || q.Last > 0 || q.Mark > 0 {
				set(func() { *dst = &q })
			}
		})
	}
	quote(&src.SPXQuote, marketReadSPX, false)
	quote(&src.VIXQuote, marketReadVIX, false)
	for i, c := range contracts {
		quote(&src.Leaders[i].Quote, c, state != rpc.MarketReadPre)
	}
	switch state {
	case rpc.MarketReadPre:
		// Before the open the index futures indicate where the session opens.
		future := func(dst **marketread.FutureSource, root rpc.ContractParams) {
			if reads == nil && s.testSeams.marketReadLookForTest == nil {
				return
			}
			wg.Go(func() {
				q, contract, err := s.marketReadFrontLook(ctx, reads, root)
				if err == nil && (q.Last > 0 || q.Mark > 0) {
					set(func() { *dst = &marketread.FutureSource{Contract: contract, Quote: q} })
				}
			})
		}
		future(&src.ES, marketReadES)
		future(&src.NQ, marketReadNQ)
	case rpc.MarketReadOpen:
		quote(&src.NDXQuote, marketReadNDX, false)
		quote(&src.QQQQuote, marketReadQQQ, false)
	}
	s.acquireMarketReadHeld(ctx, reads, contracts, &wg, set, daily, &src)
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	budget := time.NewTimer(marketReadBudget)
	defer budget.Stop()
	select {
	case <-done:
	case <-budget.C:
	case <-ctx.Done():
	}
	// Take what has arrived; anything later is left to the next read.
	mu.Lock()
	got := src
	got.Leaders = append([]marketread.LeaderSource(nil), src.Leaders...)
	got.Held = append([]marketread.HeldSource(nil), src.Held...)
	mu.Unlock()
	out, err := marketread.Assemble(now, sessions, got)
	if err == nil && state != rpc.MarketReadClosed && out.Index.Volume != nil && out.Index.Volume.BaselineSessions < marketread.BaselineMinSessions {
		s.seedMarketReadBaseline(session.Date)
	}
	return out, err
}

// marketReadFrontLook resolves a futures root to its front contract and takes
// one brief quote of it, as market.snapshot does: the resolution with its own
// short timeout and cache, the quote through the transient snapshot, which
// releases its line when read.
func (s *Server) marketReadFrontLook(ctx context.Context, reads broker.Reads, root rpc.ContractParams) (broker.BriefQuote, string, error) {
	if s.testSeams.marketReadLookForTest != nil {
		return s.testSeams.marketReadLookForTest(ctx, root)
	}
	c, err := reads.FrontContract(ctx, broker.Instrument{Symbol: root.Symbol, SecType: "FUT", Venue: root.Exchange, Currency: root.Currency}, s.nowUTC())
	if err != nil {
		return broker.BriefQuote{}, "", err
	}
	conID, _ := c.IDInt()
	contract := rpc.ContractParams{ConID: conID, Symbol: c.Symbol, SecType: c.SecType, Exchange: c.Venue, Currency: c.Currency, Expiry: c.Expiry, LocalSymbol: c.LocalSymbol, TradingClass: c.TradingClass, Multiplier: c.Multiplier}
	raw, err := json.Marshal(rpc.QuoteSnapshotParams{Contract: contract, TimeoutMs: int(marketReadQuoteTimeout / time.Millisecond)})
	if err != nil {
		return broker.BriefQuote{}, c.LocalSymbol, err
	}
	q, err := s.handleQuoteSnapshot(ctx, &rpc.Request{Params: raw})
	if err != nil {
		return broker.BriefQuote{}, c.LocalSymbol, err
	}
	if q == nil {
		return broker.BriefQuote{}, c.LocalSymbol, errors.New("quote absent")
	}
	out := broker.BriefQuote{TradeAt: q.TradeAt, ObservedAt: q.QuotePriceAt}
	if out.ObservedAt.IsZero() {
		out.ObservedAt = q.ReceivedAt
	}
	for _, p := range []*float64{q.Last, q.Mark, q.QuotePrice} {
		if p != nil && charthistory.IsFinitePrice(*p) {
			out.Last = *p
			break
		}
	}
	if q.PrevClose != nil && charthistory.IsFinitePrice(*q.PrevClose) {
		out.Close = *q.PrevClose
	}
	return out, c.LocalSymbol, nil
}

// requestMarketReadHistory reads one series in the background through the
// bounded, coalescing history request, at most once per retry window, on the
// background pacing lane so it never waits ahead of an interactive request.
func (s *Server) requestMarketReadHistory(p rpc.MarketHistoryParams, now time.Time) {
	key, _, err := s.charts().Identity(p)
	if err != nil {
		return
	}
	cache := &s.marketCaches.marketRead
	cache.mu.Lock()
	if at, ok := cache.requested[key]; ok && now.Sub(at) < marketReadRetryAfter {
		cache.mu.Unlock()
		return
	}
	if cache.requested == nil {
		cache.requested = map[string]time.Time{}
	}
	for k, at := range cache.requested {
		if now.Sub(at) >= marketReadRetryAfter {
			delete(cache.requested, k)
		}
	}
	cache.requested[key] = now
	cache.mu.Unlock()
	s.background.start(context.Background(), func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground), charthistory.RefreshWindow)
		defer cancel()
		_, _ = s.charts().Request(ctx, p)
	})
}

// seedMarketReadBaseline reads SPY's intraday window in full once per
// session, in the background, when the retained series holds too few prior
// sessions for a volume baseline. A routine refresh reads only the recent
// tail, so a record that lost its earlier days would otherwise stay short.
func (s *Server) seedMarketReadBaseline(date string) {
	cache := &s.marketCaches.marketRead
	cache.mu.Lock()
	if cache.seeded == date {
		cache.mu.Unlock()
		return
	}
	cache.seeded = date
	cache.mu.Unlock()
	s.background.start(context.Background(), func(ctx context.Context) {
		ctx, cancel := context.WithTimeout(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground), charthistory.RefreshWindow)
		defer cancel()
		_ = s.charts().Seed(ctx, rpc.MarketHistoryParams{Contract: marketReadSPY, Range: "1D"})
	})
}
