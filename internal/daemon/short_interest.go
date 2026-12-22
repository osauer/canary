// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
)

// FINRA publishes twice a month; a publication is refetched after this
// interval while someone reads, and served meanwhile.
const shortInterestRefreshEvery = 6 * time.Hour

// shortInterestStaleAfter bounds how old a fetch may be and still be shown as
// available; it matches rpc.ValidateShortInterestScreenResult.
const shortInterestStaleAfter = 48 * time.Hour

type shortInterestCache struct {
	mu           sync.Mutex
	publication  shortInterestPublication
	until, retry time.Time
	failed       bool
	// fetch replaces the FINRA read in tests; nil reads FINRA.
	fetch func(context.Context, time.Time) (shortInterestPublication, error)
}

func (s *Server) shortInterestPath() string {
	if s.socketPath == "" {
		return ""
	}
	return filepath.Join(filepath.Dir(s.socketPath), "short-interest.json")
}

// One joined demand-driven public-source loop. RPC reads never fetch HTTP.
func (s *Server) startShortInterestRefresh(ctx context.Context) {
	if path := s.shortInterestPath(); path != "" && shortInterestRegularFile(path) {
		if file, err := os.Open(path); err == nil {
			var p shortInterestPublication
			err = json.NewDecoder(io.LimitReader(file, 32<<20)).Decode(&p)
			file.Close()
			now := s.now().UTC()
			if err == nil && validShortInterestPublication(p, now) {
				s.marketCaches.shortInterest.mu.Lock()
				s.marketCaches.shortInterest.publication = p
				s.marketCaches.shortInterest.retry = p.FetchedAt.Add(shortInterestRefreshEvery)
				s.marketCaches.shortInterest.mu.Unlock()
			}
		}
	}
	s.marketCaches.marketData.loopWG.Go(func() {
		ticker := time.NewTicker(5 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
			s.refreshShortInterestIfDue(ctx)
		}
	})
}

// refreshShortInterestIfDue makes one FINRA attempt while a reader is
// looking and the retained publication's refresh interval has passed.
func (s *Server) refreshShortInterestIfDue(ctx context.Context) {
	now := s.now().UTC()
	c := &s.marketCaches.shortInterest
	c.mu.Lock()
	due := now.Before(c.until) && !now.Before(c.retry)
	fetch := c.fetch
	c.mu.Unlock()
	if !due {
		return
	}
	if fetch == nil {
		fetch = fetchShortInterest
	}
	readCtx, cancel := context.WithTimeout(ctx, 45*time.Second)
	p, err := fetch(readCtx, now)
	cancel()
	c.mu.Lock()
	if err == nil && c.publication.SettlementDate > p.SettlementDate {
		err = errors.New("FINRA publication moved backwards")
	}
	c.failed = err != nil
	c.retry = now.Add(shortInterestRefreshEvery)
	if err == nil {
		c.publication = p
	} else {
		c.retry = now.Add(30 * time.Minute)
	}
	c.mu.Unlock()
	if err == nil && s.shortInterestPath() != "" {
		path := s.shortInterestPath()
		if body, e := json.Marshal(p); e == nil {
			_ = stateio.WritePrivateStateAtomic(path, body)
		}
	}
}

func validShortInterestPublication(p shortInterestPublication, now time.Time) bool {
	if p.FetchedAt.IsZero() || p.FetchedAt.After(now) || len(p.Rows) == 0 || len(p.Rows) > shortInterestMaxRows || p.Skipped < 0 {
		return false
	}
	date, e := shortInterestURLDate(p.URL, now)
	if e != nil || date != p.SettlementDate {
		return false
	}
	day, e := time.Parse(time.DateOnly, date)
	if e != nil || day.After(p.FetchedAt) {
		return false
	}
	seen := map[string]bool{}
	for _, row := range p.Rows {
		params, _ := rpc.NormalizeShortInterestScreenParams(rpc.ShortInterestScreenParams{Limit: 1})
		r := rpc.ShortInterestScreenResult{Kind: "short_interest_screen", Status: "stale", Source: "FINRA equity short interest", SourceURL: p.URL, Params: params, SettlementDate: date, FetchedAt: p.FetchedAt, CheckedAt: now, Total: 1, Matching: 1, Rows: []rpc.ShortInterestRow{row}, Coverage: rpc.ShortInterestCoverage{Complete: true}}
		if seen[row.Symbol] || rpc.ValidateShortInterestScreenResult(r, params) != nil || row.MarketContext != nil || row.FeeRate != nil {
			return false
		}
		seen[row.Symbol] = true
	}
	return true
}

// demand records one reader's demand and returns the publication held, whether
// the last attempt failed, and whether the reader should wait for the refresh
// due now.
func (c *shortInterestCache) demand(now time.Time) (pub shortInterestPublication, failed, refreshing bool) {
	c.mu.Lock()
	// A failure from an earlier demand says nothing about the attempt this
	// reader is about to trigger; within one demand it stands until retried.
	lapsed := !now.Before(c.until)
	attemptDue := !now.Before(c.retry) && (!c.failed || lapsed)
	c.until = now.Add(15 * time.Minute)
	pub, failed = c.publication, c.failed
	c.mu.Unlock()
	// A publication too old to be available waits for the refresh due for
	// this reader rather than being shown as if that refresh had failed. A
	// younger one is served while the due refresh runs in the background.
	return pub, failed, attemptDue && now.Sub(pub.FetchedAt) > shortInterestStaleAfter
}

// handleShortInterestScreen screens the latest FINRA publication and joins the
// market context and borrow fee of the names it keeps. It never waits for the
// source: a publication it does not hold yet is reported as pending.
func (s *Server) handleShortInterestScreen(ctx context.Context, req *rpc.Request) (*rpc.ShortInterestScreenResult, error) {
	var p rpc.ShortInterestScreenParams
	if err := decodeFor(api.ShortInterestScreen, req.Params, &p); err != nil {
		return nil, err
	}
	p, err := rpc.NormalizeShortInterestScreenParams(p)
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	pub, failed, refreshing := s.marketCaches.shortInterest.demand(now)
	out := &rpc.ShortInterestScreenResult{Kind: "short_interest_screen", Status: "pending", Source: "FINRA equity short interest", SourceURL: shortInterestIndexURL, Params: p, Rows: []rpc.ShortInterestRow{}, Coverage: rpc.ShortInterestCoverage{Complete: true}, Detail: "Loading the latest FINRA publication."}
	if len(pub.Rows) == 0 || refreshing {
		if failed && !refreshing {
			out.Status = "unavailable"
			out.Detail = "FINRA publication unavailable; the daemon will retry."
		}
		return out, nil
	}
	describeShortInterestPublication(out, pub, failed, now)
	candidates := shortInterestCandidates(pub.Rows, p)
	if s.marketCaches.marketEvents == nil {
		s.installMarketEventCache()
	}
	bulk, health, _ := s.marketCaches.marketEvents.loadBorrowFees(ctx)
	symbols := make([]string, len(candidates))
	for i, row := range candidates {
		symbols[i] = row.Symbol
	}
	contextRows := s.lendingMarketRowsForFamily(bulk, health, symbols, now, "short_interest", symbols[:min(p.Limit, len(symbols))])
	out.Coverage = rpc.ShortInterestCoverage{Candidates: len(candidates)}
	for i, row := range candidates {
		if i < len(contextRows) {
			m := contextRows[i]
			row.MarketContext = &m
		}
		countShortInterestCoverage(&out.Coverage, row.MarketContext, p)
		// Keep borrowing fees on their independent producer clock.
		rec, hasFee := bulk.Symbols[row.Symbol]
		if hasFee && shortInterestFeeUsable(bulk, health, rec, row.Symbol, now) {
			row.FeeRate = new(rec.FeeRate)
			row.FeeAsOf = bulk.AsOf
		}
		if !shortInterestMarketPasses(row.MarketContext, p) {
			continue
		}
		out.Rows = append(out.Rows, row)
	}
	out.Coverage.Complete = out.Coverage.Candidates == out.Coverage.Covered
	rpc.SortShortInterestRows(out.Rows, p)
	out.Matching = len(out.Rows)
	out.Truncated = out.Matching > p.Limit
	if out.Truncated {
		out.Rows = out.Rows[:p.Limit]
	}
	// Keep the actual returned rows responsive after market sorting/filtering;
	// the earlier source prefix provides discovery progress when none are priced.
	if len(out.Rows) > 0 {
		displayed := make([]string, len(out.Rows))
		for i, row := range out.Rows {
			displayed[i] = row.Symbol
		}
		focus := lendingDisplayedFocus(displayed, symbols, p.Limit)
		s.lendingMarketRowsForFamily(bulk, health, focus, now, "short_interest", focus)
	}
	return out, nil
}

// describeShortInterestPublication copies the publication's facts to the
// result and grades it available or stale.
func describeShortInterestPublication(out *rpc.ShortInterestScreenResult, pub shortInterestPublication, failed bool, now time.Time) {
	out.Status = "available"
	out.SourceURL = pub.URL
	out.SettlementDate = pub.SettlementDate
	out.FetchedAt = pub.FetchedAt
	out.CheckedAt = now
	out.Total = len(pub.Rows)
	out.SkippedRows = pub.Skipped
	settlement, _ := time.Parse(time.DateOnly, pub.SettlementDate)
	// Past the stale bound a publication is shown only after a failed
	// attempt, so stale means a failed refresh or an old FINRA report; the
	// age term only keeps the RPC contract's bound for available results.
	if failed || pub.FetchedAt.After(now) || now.Sub(pub.FetchedAt) > shortInterestStaleAfter || now.Sub(settlement) > 35*24*time.Hour {
		out.Status = "stale"
	}
	out.Detail = "FINRA twice-monthly US equities, including funds and OTC. Settlement positions, not daily short-sale volume. Float data unavailable. Days to cover is floored at 1 by FINRA; average shares covers the reporting cycle. Market filters and rankings use only covered identities; coverage may be incomplete."
	if failed {
		out.Detail += " Latest source refresh failed; retained publication shown."
	}
}

// shortInterestCandidates are the publication's rows that pass the filters it
// can answer itself, in the source ranking, so that the shared bounded
// enrichment admits the best-ranked names first.
func shortInterestCandidates(rows []rpc.ShortInterestRow, p rpc.ShortInterestScreenParams) []rpc.ShortInterestRow {
	candidates := []rpc.ShortInterestRow{}
	for _, row := range rows {
		if slices.Contains(p.Exclude, row.Symbol) || (p.ListedOnly && row.Market == "OTC") || row.AverageDailyVolume < p.MinAverageVolume || (p.MinDaysToCover > 0 && (row.DaysToCover == nil || *row.DaysToCover < p.MinDaysToCover)) {
			continue
		}
		candidates = append(candidates, row)
	}
	rpc.SortShortInterestRows(candidates, p)
	return candidates
}

// countShortInterestCoverage counts one candidate as pending, covered or
// unavailable for the market filters and rankings.
func countShortInterestCoverage(coverage *rpc.ShortInterestCoverage, m *rpc.LendingMarketRow, p rpc.ShortInterestScreenParams) {
	switch {
	case m == nil:
		coverage.Unavailable++
	case m.Status == "pending":
		coverage.Pending++
	case rpc.LendingScreenMarketCovered(m, rpc.LendingScreenParams{SortBy: p.SortBy, MinPrice: p.MinPrice, MinAvgDollarVolume20D: p.MinAvgDollarVolume20D}):
		coverage.Covered++
	default:
		coverage.Unavailable++
	}
}

// shortInterestFeeUsable reports a published USD borrow fee for the symbol
// from a source that is current by its own clock.
func shortInterestFeeUsable(bulk marketEventBorrowFeeEntry, health rpc.SourceHealth, rec marketEventBorrowFeeRecord, symbol string, now time.Time) bool {
	return borrowFeeFTPPolicyUsable(health) && !bulk.AsOf.IsZero() && !bulk.AsOf.After(bulk.FetchedAt) && !bulk.FetchedAt.After(now) && now.Sub(bulk.AsOf) <= 96*time.Hour && rec.Symbol == symbol && rec.Currency == "USD" && !rec.FeeRateUnpublished && rec.FeeRate >= 0 && !math.IsNaN(rec.FeeRate) && !math.IsInf(rec.FeeRate, 0)
}

// shortInterestMarketPasses applies the market filters; a filter whose figure
// is unavailable drops the row.
func shortInterestMarketPasses(m *rpc.LendingMarketRow, p rpc.ShortInterestScreenParams) bool {
	if p.MinPrice > 0 && (m == nil || m.Price == nil || *m.Price < p.MinPrice) {
		return false
	}
	if p.MinAvgDollarVolume20D > 0 && (m == nil || m.AvgDollarVolume20D == nil || *m.AvgDollarVolume20D < p.MinAvgDollarVolume20D) {
		return false
	}
	return true
}

func shortInterestRegularFile(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && info.Mode().IsRegular() && info.Size() <= 32<<20
}
