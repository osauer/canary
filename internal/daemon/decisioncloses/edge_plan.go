// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisioncloses

import (
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
)

const (
	// DailyLookbackDays is the calendar days of a daily refresh, and
	// the window of the daily Flex report.
	DailyLookbackDays = 35
	// FullLookbackDays is the calendar days of a contract's first and its monthly read.
	FullLookbackDays = 400
	// FullRevalidateAfter is how long a full read vouches for a series.
	FullRevalidateAfter = 30 * 24 * time.Hour
	dailyRefreshAfter   = 18 * time.Hour
	// optionRetryAfter paces a second ask for an option's closes after a
	// failed one. Engineering pacing, not policy: a rebuild runs on every
	// statement fetch and broker reconnect.
	optionRetryAfter = time.Hour
)

// refreshPlan keeps full-history authority at contract granularity.
// A recent global cache refresh cannot prove a contract that appeared only
// after a corrected or expanded statement query received the 400-day seed.
func refreshPlan(now time.Time, globalFullDue bool, series edgeSeries) (lookback int, fetch bool) {
	seriesFullDue := series.FullRevalidatedAt.IsZero() || now.Sub(series.FullRevalidatedAt) >= FullRevalidateAfter
	if !globalFullDue && !seriesFullDue && !series.FetchedAt.IsZero() && now.Sub(series.FetchedAt) < dailyRefreshAfter {
		return 0, false
	}
	if globalFullDue || seriesFullDue {
		return FullLookbackDays, true
	}
	return DailyLookbackDays, true
}

// The hour and minute at which a US session's last hourly bar is taken to be
// readable, in New York time: twenty minutes after the 16:00 close.
// Engineering allowance.
const optionCloseReadHour, optionCloseReadMinute = 16, 20

// lastOptionCloseRead is the latest such instant at or before now. Weekends and holidays are not
// skipped: a read on such an evening costs one request per live contract and
// returns what is already stored.
func lastOptionCloseRead(now time.Time) time.Time {
	local := now.In(marketcal.NewYork())
	at := time.Date(local.Year(), local.Month(), local.Day(), optionCloseReadHour, optionCloseReadMinute, 0, 0, local.Location())
	if at.After(local) {
		at = at.AddDate(0, 0, -1)
	}
	return at
}

// NextOptionCloseRead is the first instant after now at which a US session's
// option closes are due.
func NextOptionCloseRead(now time.Time) time.Time {
	return lastOptionCloseRead(now).AddDate(0, 0, 1)
}

// optionCloseDue reports an option series last read before the latest US
// close: that session's close is not in it yet. The 18-hour refresh alone
// let a contract's last sessions pass unread before it expired.
func optionCloseDue(now time.Time, series edgeSeries) bool {
	return !series.FetchedAt.IsZero() && series.FetchedAt.Before(lastOptionCloseRead(now))
}

// fetchDueAfterFailure holds back an option whose last ask failed less
// than optionRetryAfter ago. A stock is never held back: its failure
// reads as backfilling and is retried by the rebuild that follows.
func fetchDueAfterFailure(now time.Time, spec Contract, series edgeSeries) bool {
	return !spec.Option || series.FailedAt.IsZero() || series.FailedRead != optionReadVersion || now.Sub(series.FailedAt) >= optionRetryAfter
}

const (
	// optionReadVersion names the shape of the option read. 1 asked for
	// daily bars, which IBKR does not serve for an option; 2 asked for hourly
	// TRADES bars, which went unanswered on thin contracts; 3 asked for hourly
	// MIDPOINT bars and kept each day's last, 30 sessions back; 4 reads a full
	// look back in steps, about six months.
	optionReadVersion = 4
	// optionRefreshSessions is a routine option refresh: one request.
	optionRefreshSessions = 30
)

// optionRefreshPlan adjusts the stock refresh plan for an option series.
// One read with an older request shape is repeated in full, so a contract
// still alive gets the sessions the older read could not reach. A series
// last read before the latest US close is read again. A routine refresh
// asks for one request's worth.
func optionRefreshPlan(now time.Time, lookback int, fetch bool, series edgeSeries) (int, bool) {
	if !series.FetchedAt.IsZero() && series.Read != optionReadVersion {
		return FullLookbackDays, true
	}
	if !fetch && optionCloseDue(now, series) {
		fetch = true
	}
	if fetch && lookback != FullLookbackDays {
		lookback = optionRefreshSessions
	}
	return lookback, fetch
}

// optionBrokenAfter is how many option reads may fail in one rebuild,
// with none answered, before the rest of the list is left unasked. On its
// first live rebuild all 38 reads failed and the broker session
// was redialled three minutes in; whatever a failing read costs the session,
// three an hour bounds it. Engineering bound.
const optionBrokenAfter = 3

func optionReadLooksBroken(failed, answered int) bool {
	return answered == 0 && failed >= optionBrokenAfter
}
