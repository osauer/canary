// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisioncloses

import (
	"sort"
	"strconv"
	"time"

	"github.com/osauer/canary/v5/internal/scorecard"
)

const (
	// lookbackCalendarDays precedes the earliest decision so the
	// 252-session estimation window is covered.
	lookbackCalendarDays = 400
	// maturityCalendarDays follows a decision until its 21st session.
	maturityCalendarDays = 32
	maxLookbackDays      = 3 * 365
	// ScorecardPassInterval is the time between two passes.
	ScorecardPassInterval = 2 * time.Hour
	// retryBase is the wait after a failed read: one pass, then
	// doubling per consecutive failure up to maxRetryAfter.
	retryBase     = ScorecardPassInterval
	maxRetryAfter = 24 * time.Hour
)

// historyNeed is one history fetch the ledger still needs: the
// market proxy, a sector fund (both by symbol) or a name by contract.
type historyNeed struct {
	market   bool
	sector   bool
	conid    int64
	symbol   string
	currency string
	lookback int
	earliest time.Time
}

// historyNeeds lists the names whose cached history does not yet
// cover their decisions: the market proxy first, then one series per
// sector fund the ledger's names belong to (at most one per sector, read
// once per session like the market), then the names by earliest decision.
// A name read today is not read again today; a name whose read failed is
// asked again at its retry time.
func historyNeeds(ledger []scorecard.Decision, sectorFunds map[int64]string, cache ScorecardCloses, now time.Time) []historyNeed {
	type span struct {
		symbol, currency string
		earliest, latest time.Time
	}
	spans := map[int64]*span{}
	var earliestAll, latestAll time.Time
	for _, d := range ledger {
		if d.UnderlyingConID == 0 {
			continue
		}
		day := d.ExecutedAt.UTC()
		item := spans[d.UnderlyingConID]
		if item == nil {
			item = &span{symbol: d.Underlying, currency: d.Currency, earliest: day, latest: day}
			spans[d.UnderlyingConID] = item
		}
		if day.Before(item.earliest) {
			item.earliest = day
		}
		if day.After(item.latest) {
			item.latest = day
		}
		if earliestAll.IsZero() || day.Before(earliestAll) {
			earliestAll = day
		}
		if day.After(latestAll) {
			latestAll = day
		}
	}
	var out []historyNeed
	if !earliestAll.IsZero() && seriesStale(cache.Market, earliestAll, latestAll, now) {
		out = append(out, historyNeed{market: true, symbol: "SPY", currency: "USD", lookback: lookbackFor(earliestAll, now), earliest: earliestAll})
	}
	// A sector fund is needed from the earliest decision of any name in its
	// sector to the latest; funds are read in symbol order.
	type sectorSpan struct{ earliest, latest time.Time }
	sectors := map[string]*sectorSpan{}
	for conid, fund := range sectorFunds {
		item := spans[conid]
		if item == nil {
			continue
		}
		span := sectors[fund]
		if span == nil {
			span = &sectorSpan{earliest: item.earliest, latest: item.latest}
			sectors[fund] = span
		}
		if item.earliest.Before(span.earliest) {
			span.earliest = item.earliest
		}
		if item.latest.After(span.latest) {
			span.latest = item.latest
		}
	}
	funds := make([]string, 0, len(sectors))
	for fund := range sectors {
		funds = append(funds, fund)
	}
	sort.Strings(funds)
	for _, fund := range funds {
		span := sectors[fund]
		if seriesStale(cache.Sectors[fund], span.earliest, span.latest, now) {
			out = append(out, historyNeed{sector: true, symbol: fund, currency: "USD", lookback: lookbackFor(span.earliest, now), earliest: span.earliest})
		}
	}
	ids := make([]int64, 0, len(spans))
	for conid := range spans {
		ids = append(ids, conid)
	}
	sort.Slice(ids, func(i, j int) bool {
		a, b := spans[ids[i]], spans[ids[j]]
		if !a.earliest.Equal(b.earliest) {
			return a.earliest.Before(b.earliest)
		}
		return ids[i] < ids[j]
	})
	for _, conid := range ids {
		item := spans[conid]
		series := cache.Names[strconv.FormatInt(conid, 10)]
		if !seriesStale(series, item.earliest, item.latest, now) {
			continue
		}
		out = append(out, historyNeed{conid: conid, symbol: item.symbol, currency: item.currency, lookback: lookbackFor(item.earliest, now), earliest: item.earliest})
	}
	return out
}

// seriesStale reports whether a series must be fetched: its last
// read failed and its retry time has come, or it is empty, was fetched with
// a shorter lookback than the earliest decision now needs, or ends before
// the latest decision could have matured and was not read since. One
// successful fetch per name per session.
func seriesStale(series scorecardSeries, earliest, latest, now time.Time) bool {
	if series.Failure != "" {
		// A failure the shipped cache stamped as fetched today carries no
		// retry time; it waits one pass from the stamp.
		retryAt := series.RetryAt
		if retryAt.IsZero() {
			retryAt = series.FetchedAt.Add(retryBase)
		}
		return !now.Before(retryAt)
	}
	if !series.FetchedAt.IsZero() && sameUTCDay(series.FetchedAt, now) {
		return false
	}
	if len(series.Bars) == 0 {
		return true
	}
	if lookbackFor(earliest, now) > series.Lookback+30 {
		return true
	}
	last := series.Bars[len(series.Bars)-1].Day
	maturity := latest.AddDate(0, 0, maturityCalendarDays)
	settled := now
	if maturity.Before(now) {
		settled = maturity
	}
	return last.Before(maturity) && series.FetchedAt.Before(settled.Add(-18*time.Hour))
}

func lookbackFor(earliest, now time.Time) int {
	days := int(now.Sub(earliest.AddDate(0, 0, -lookbackCalendarDays)).Hours()/24) + 1
	return max(lookbackCalendarDays, min(maxLookbackDays, days))
}

// retryAfter is the wait after the n-th consecutive failed read:
// one pass, doubling, at most a day.
func retryAfter(failures int) time.Duration {
	wait := retryBase
	for i := 1; i < failures && wait < maxRetryAfter; i++ {
		wait *= 2
	}
	return min(wait, maxRetryAfter)
}

func sameUTCDay(a, b time.Time) bool {
	return a.UTC().Format(time.DateOnly) == b.UTC().Format(time.DateOnly)
}
