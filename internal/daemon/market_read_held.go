// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/daemon/marketread"
	"github.com/osauer/canary/v5/internal/rpc"
)

// marketReadHeldCap is market.snapshot's cap on held underlyings.
const marketReadHeldCap = 12

// marketReadHeldParallel bounds the held names' quote looks in a pool of
// their own, so they never wait ahead of the index, VIX and leader looks:
// twelve looks four at a time at 1.5 seconds each end inside the budget.
const marketReadHeldParallel = 4

// marketReadHolding is one held underlying and the contract its market data
// is read through, spelled as market.snapshot spells it so the chart series
// it keeps warm are the ones read here.
type marketReadHolding struct {
	Contract rpc.ContractParams
	Unquoted string
}

// marketReadHoldings lists the underlyings of the current stock and option
// positions as market.snapshot picks them, or says why there are none.
func (s *Server) marketReadHoldings(ctx context.Context) ([]marketReadHolding, bool, string) {
	var positions *rpc.PositionsResult
	var err error
	if s.testSeams.positionsForTest != nil {
		positions, err = s.testSeams.positionsForTest(ctx)
	} else {
		positions, err = s.handlePositionsList(ctx, &rpc.Request{Params: json.RawMessage(`{}`)})
	}
	if err != nil || positions == nil {
		return nil, false, "positions not readable"
	}
	if positions.Authority == nil || positions.Authority.Availability != rpc.AccountDataAvailable || positions.Authority.Freshness != rpc.AccountDataFreshnessCurrent {
		return nil, false, "current holdings unavailable"
	}
	var out []marketReadHolding
	seen := map[string]bool{}
	for _, g := range positions.ByUnderlying {
		contract, ok := rpc.UnderlyingMarketContract(g)
		if !ok || seen[contract.Symbol] {
			continue
		}
		if len(out) >= marketReadHeldCap {
			return out, true, ""
		}
		seen[contract.Symbol] = true
		h := marketReadHolding{Contract: contract}
		switch {
		case !rpc.ExpectsMarketDataGroup(g):
			h.Unquoted = "the holding takes no market data"
		case contract.Currency != "USD":
			h.Unquoted = "not a US listing; the read follows the US session"
		}
		out = append(out, h)
	}
	if len(out) == 0 {
		return nil, false, "nothing held"
	}
	return out, false, ""
}

// acquireMarketReadHeld starts the held names' acquisitions beside the
// read's others: the daily series from the chart cache (missing ones read in
// the background), today's bars only from a retained 1D series, and the
// price of a line the daemon already holds, else one brief look in the held
// pool. The positions read itself runs inside the budget: it can probe the
// broker while it prewarms quotes, so it never holds up the other inputs, and
// a read it misses says so.
func (s *Server) acquireMarketReadHeld(ctx context.Context, reads broker.Reads, leaders []rpc.ContractParams, wg *sync.WaitGroup, set func(func()), daily func(rpc.ContractParams, bool, func(*rpc.MarketHistoryResult)), src *marketread.Sources) {
	src.HeldUnavailable = "positions not read within the read's budget"
	wg.Go(func() {
		posCtx, cancel := context.WithTimeout(ctx, marketReadBudget)
		defer cancel()
		holdings, truncated, reason := s.marketReadHoldings(posCtx)
		s.startMarketReadHeld(ctx, reads, leaders, holdings, truncated, reason, wg, set, daily, src)
	})
}

func (s *Server) startMarketReadHeld(ctx context.Context, reads broker.Reads, leaders []rpc.ContractParams, holdings []marketReadHolding, truncated bool, reason string, wg *sync.WaitGroup, set func(func()), daily func(rpc.ContractParams, bool, func(*rpc.MarketHistoryResult)), src *marketread.Sources) {
	var keys []string
	var lines map[string]*broker.Quote
	if len(holdings) > 0 && reads != nil && s.marketCaches.subs != nil {
		keys, lines = s.marketCaches.subs.HeldKeys(), reads.Snapshot()
	}
	held := make([]marketread.HeldSource, len(holdings))
	for i, h := range holdings {
		c := h.Contract
		held[i].Symbol, held[i].Unquoted = c.Symbol, h.Unquoted
		if line := marketread.HeldLine(keys, lines, c); line != nil {
			held[i].DayHigh, held[i].DayLow = line.High, line.Low
			if h.Unquoted == "" {
				held[i].Quote = new(marketread.LineQuote(line))
			}
		}
		if slices.ContainsFunc(leaders, func(l rpc.ContractParams) bool { return l.Symbol == c.Symbol }) {
			held[i].Leader, held[i].Quote, held[i].Unquoted = true, nil, ""
		}
	}
	// Published whole; from here every write goes through set.
	set(func() { src.Held, src.HeldUnavailable, src.HeldTruncated = held, reason, truncated })
	sem := make(chan struct{}, marketReadHeldParallel)
	for i, h := range held {
		if h.Leader || h.Unquoted != "" {
			continue
		}
		c := holdings[i].Contract
		daily(c, false, func(r *rpc.MarketHistoryResult) { src.Held[i].Daily = r })
		wg.Go(func() {
			r, _ := s.charts().Retained(ctx, rpc.MarketHistoryParams{Contract: c, Range: "1D"})
			set(func() { src.Held[i].Intraday = r })
		})
		if h.Quote != nil || reads == nil && s.testSeams.marketReadLookForTest == nil {
			continue
		}
		wg.Go(func() {
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			q, high, low, err := s.marketReadHeldLook(ctx, c)
			if err == nil || q.Last > 0 || q.Mark > 0 {
				set(func() { src.Held[i].Quote, src.Held[i].DayHigh, src.Held[i].DayLow = &q, high, low })
			}
		})
	}
}

// marketReadHeldLook takes one brief look at a held underlying through the
// contract-exact transient quote, as market.snapshot does, its line released
// when read.
func (s *Server) marketReadHeldLook(ctx context.Context, c rpc.ContractParams) (broker.BriefQuote, float64, float64, error) {
	if s.testSeams.marketReadLookForTest != nil {
		q, _, err := s.testSeams.marketReadLookForTest(ctx, c)
		return q, 0, 0, err
	}
	raw, err := json.Marshal(rpc.QuoteSnapshotParams{Contract: c, TimeoutMs: int(marketReadQuoteTimeout / time.Millisecond)})
	if err != nil {
		return broker.BriefQuote{}, 0, 0, err
	}
	q, err := s.handleQuoteSnapshot(ctx, &rpc.Request{Params: raw})
	if err != nil || q == nil {
		return broker.BriefQuote{}, 0, 0, err
	}
	finite := func(p *float64) float64 {
		if p != nil && charthistory.IsFinitePrice(*p) {
			return *p
		}
		return 0
	}
	out := broker.BriefQuote{Last: finite(q.Last), Mark: finite(q.Mark), Close: finite(q.PrevClose), Open: finite(q.DayOpen), TradeAt: q.TradeAt, ObservedAt: q.QuotePriceAt}
	if out.Mark == 0 {
		out.Mark = finite(q.QuotePrice)
	}
	if out.ObservedAt.IsZero() {
		out.ObservedAt = q.ReceivedAt
	}
	return out, finite(q.DayHigh), finite(q.DayLow), nil
}
