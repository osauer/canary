// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"

	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/scorecard"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const (
	// maxFetchesPerPass bounds the IBKR history requests one pass
	// books on the background lane (60 per 10 minutes shared with every
	// other history reader); the rest wait for the next pass.
	maxFetchesPerPass = 20
	// fetchTimeout bounds one read behind the background pacing
	// queue. The historical bucket admits one request per 10 s, shared with
	// Edge's fan-out and the market and mandate history readers, so a read
	// can wait minutes before it is sent; the market history refresh waits
	// the same window (marketHistoryRefreshWindow).
	fetchTimeout = 4 * time.Minute
)

// ScorecardReads is what filling the cache needs from the daemon.
type ScorecardReads struct {
	// Contract reads a contract's daily closes, Symbol a fund's or an index's.
	Contract func(ctx context.Context, contract Contract, lookback int) ([]edgecore.DailyBar, error)
	Symbol   func(ctx context.Context, symbol string, lookback int) ([]edgecore.DailyBar, error)
	// Save keeps the cache; it is called after every read.
	Save  func(ctx context.Context, cache ScorecardCloses) error
	Warnf func(format string, args ...any)
}

// Fill reads the history the ledger still needs into the cache, within one
// pass's budget, and returns how many reads are left for the next pass.
func (c *ScorecardCloses) Fill(ctx context.Context, ledger []scorecard.Decision, sectorFunds map[int64]string, now time.Time, reads ScorecardReads) (int, error) {
	return fetchNeeds(ctx, c, historyNeeds(ledger, sectorFunds, *c, now), now, reads)
}

// fetchNeeds reads the needs in order, at most
// maxFetchesPerPass, and keeps each answer in the cache as it
// arrives. A gateway that is away ends the pass without a mark against any
// name: the needs it did not reach are pending for the next pass. It returns
// how many needs were not read.
func fetchNeeds(ctx context.Context, cache *ScorecardCloses, needs []historyNeed, now time.Time, reads ScorecardReads) (int, error) {
	fetched := 0
	for _, need := range needs {
		if fetched >= maxFetchesPerPass || ctx.Err() != nil {
			break
		}
		key := strconv.FormatInt(need.conid, 10)
		prev := cache.Market
		switch {
		case need.sector:
			prev = cache.Sectors[need.symbol]
		case !need.market:
			prev = cache.Names[key]
		}
		series, err := fetchSeries(ctx, prev, need, now, reads)
		if errors.Is(err, ibkrlib.ErrIBKRUnavailable) || ctx.Err() != nil {
			break
		}
		fetched++
		if err != nil && failureWarnDue(prev, now) {
			reads.Warnf("decision scorecard: history read for %s (conid %d) failed: %v; %s, next try %s", need.symbol, need.conid, err, keptWords(prev), series.RetryAt.UTC().Format(time.RFC3339))
		}
		switch {
		case need.market:
			cache.Market = series
		case need.sector:
			if cache.Sectors == nil {
				cache.Sectors = map[string]scorecardSeries{}
			}
			cache.Sectors[need.symbol] = series
		default:
			cache.Names[key] = series
		}
		if err := reads.Save(ctx, *cache); err != nil {
			return 0, err
		}
	}
	return len(needs) - fetched, nil
}

// fetchSeries reads one series' daily closes on the background
// lane: the market proxy and the sector funds by symbol, a name by its exact
// contract first, then the symbol route for an index underlying.
// A success replaces the bars and stamps the session; a failure keeps the
// last success's bars and records the broker's answer with the time the
// name is asked again. The error is returned for the caller's own decision.
func fetchSeries(ctx context.Context, prev scorecardSeries, need historyNeed, now time.Time, reads ScorecardReads) (scorecardSeries, error) {
	readCtx, cancel := context.WithTimeout(ibkrlib.WithRequestPriority(ctx, ibkrlib.PriorityBackground), fetchTimeout)
	defer cancel()
	series := prev
	series.ConID, series.Symbol, series.Currency = need.conid, need.symbol, need.currency
	var bars []edgecore.DailyBar
	var err error
	if need.market || need.sector {
		bars, err = reads.Symbol(readCtx, need.symbol, need.lookback)
	} else {
		bars, err = reads.Contract(readCtx, Contract{ConID: need.conid, Symbol: need.symbol, Currency: need.currency}, need.lookback)
		if err != nil && need.symbol != "" && readCtx.Err() == nil && !errors.Is(err, ibkrlib.ErrIBKRUnavailable) {
			bars, err = reads.Symbol(readCtx, need.symbol, need.lookback)
		}
	}
	if err != nil {
		series.Failures = prev.Failures + 1
		series.Failure, series.FailedAt = err.Error(), now
		series.RetryAt = now.Add(retryAfter(series.Failures))
		return series, err
	}
	series.Bars, series.FetchedAt, series.Lookback = normalizeBars(bars, need.conid), now, need.lookback
	series.Failure, series.FailedAt, series.Failures, series.RetryAt = "", time.Time{}, 0, time.Time{}
	return series, nil
}

// failureWarnDue reports whether a failed read is its name's first
// of the day: the log warns once per name per day, the result lists every
// failure.
func failureWarnDue(prev scorecardSeries, now time.Time) bool {
	return prev.FailedAt.IsZero() || !sameUTCDay(prev.FailedAt, now)
}

func keptWords(series scorecardSeries) string {
	if len(series.Bars) == 0 {
		return "no history behind its scores"
	}
	return fmt.Sprintf("the %d closes of the last successful read stay", len(series.Bars))
}
