// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
)

// DecisionAfter is how long after a session's scheduled close its close counts
// as in: the closing auction's end with margin (18:00 Berlin on a regular Xetra
// or London day).
const DecisionAfter = 30 * time.Minute

// LastSessions returns the dates of the last completed session of a market and
// the one before it.
func LastSessions(now time.Time, market marketcal.Market) (last, previous string, ok bool) {
	session, _, found := marketcal.LastCompletedSession(now, market)
	if !found {
		return "", "", false
	}
	before, _, foundBefore := marketcal.LastCompletedSession(session.Close.Add(-time.Minute), market)
	if !foundBefore {
		return session.Date, "", false
	}
	return session.Date, before.Date, true
}

// settledSessions is LastSessions for a broker read: a session's daily bar is
// its close only once DecisionAfter has passed since the scheduled close. Until then the closing auction may still run
// and the bar carries the last continuous print, which the next read
// replaces. The store therefore neither asks for a session's bar nor keeps
// one before that, so a decision is never frozen on a close that changes
// (once the core's London line read 40 seconds after the close at
// 155.62, final 155.64, and the month held with core_target_drift).
func settledSessions(at time.Time, market marketcal.Market) (last, previous string, ok bool) {
	return LastSessions(at.Add(-DecisionAfter), market)
}

// SeriesMarket is the calendar a series' freshness is judged on:
// the one its read named (the core sleeve's own series, core_target.go, on
// its listing exchange's), else the US one every series the book reads is
// judged on.
func SeriesMarket(series *CloseSeries) marketcal.Market {
	if series != nil && series.Market != "" {
		return series.Market
	}
	return marketcal.MarketUSEquity
}

// SeriesStale reports whether a series lags more than one completed
// session, so the evening after a close is current until the refresh
// lands and the next morning is not. For the book the US calendar stands
// in for every venue (a European daily bar dates its own session, one
// holiday apart at most); the core's series is judged on its listing
// exchange's.
func SeriesStale(series *CloseSeries, now time.Time) bool {
	if series == nil || len(series.Dates) == 0 {
		return true
	}
	last, previous, ok := LastSessions(now, SeriesMarket(series))
	if !ok {
		return true
	}
	newest := series.Dates[len(series.Dates)-1]
	return newest < previous && newest != last
}

// SeriesDue reports whether the series lacks the last session whose close has settled
// (settledSessions), so a refresh is worth a broker read.
func SeriesDue(series *CloseSeries, now time.Time) bool {
	if series == nil || len(series.Dates) == 0 {
		return true
	}
	last, _, ok := settledSessions(now, SeriesMarket(series))
	return ok && series.Dates[len(series.Dates)-1] < last
}
