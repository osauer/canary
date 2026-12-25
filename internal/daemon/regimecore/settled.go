// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// settledHistoryOf is sym's daily bars with any bar of a session not yet
// settled left out (SettledBars, the regime gate's rule).
func settledHistoryOf(ctx context.Context, deps *Reader, sym string, days int) ([]ibkrlib.HistoricalBar, error) {
	if deps.settledHistory != nil {
		return deps.settledHistory(ctx, sym, days)
	}
	bars, err := deps.history(ctx, sym, days)
	now := deps.now()
	return settledBarsAt(bars, now, now), err
}

const (
	// settleAfterClose is how long after a session's scheduled close its
	// daily bar is taken as final.
	settleAfterClose = 20 * time.Minute
)

// FetchSettled reads the regime engine's cached bars for sym, fetching
// afresh when the cached copy predates the latest session's settle, and
// reports when the bars were fetched, so SettledBars can drop a partial bar.
func FetchSettled(ctx context.Context, cache *HistoryCache, reads broker.Reads, sym string, days int, now time.Time) ([]ibkrlib.HistoricalBar, time.Time, error) {
	fetch := dailyBars(reads)
	if cache == nil {
		bars, err := fetch(ctx, sym, days)
		return bars, now, err
	}
	settled := SettledAt(spx.CompletedSessionKey(now), now)
	if e, ok := cache.Get(sym, days); ok && e.FetchedAt.Before(settled) && reads != nil {
		if bars, err := fetch(ctx, sym, days); err == nil && len(bars) >= historyMinBars(days) {
			cache.Put(sym, days, bars, now)
			return bars, now, nil
		}
	}
	bars, err := cache.Fetch(ctx, sym, days, fetch)
	if err != nil {
		return nil, time.Time{}, err
	}
	if e, ok := cache.Get(sym, days); ok {
		return bars, e.FetchedAt, nil
	}
	return bars, now, nil
}

// SettledAt is when the session's daily bar is final: its
// scheduled close plus settleAfterClose. Zero when the calendar does not
// know the session, so no copy is taken as too early.
func SettledAt(session string, now time.Time) time.Time {
	cal := marketcal.NewWithClock(func() time.Time { return now })
	res, err := cal.Query(marketcal.Query{Market: marketcal.MarketUSEquity, Date: session, Days: 1})
	if err != nil || res.Session.Close.IsZero() {
		return time.Time{}
	}
	return res.Session.Close.Add(settleAfterClose)
}

// SettledBars is the bars on or before latest; a copy fetched before latest
// settled loses its bar for that session, which was partial. It is the one
// settled-bar rule: the gate and the regime's HYG/SPY row both read it.
func SettledBars(bars []ibkrlib.HistoricalBar, fetched time.Time, latest string, settled time.Time) []ibkrlib.HistoricalBar {
	var out []ibkrlib.HistoricalBar
	for _, b := range bars {
		d := HistoryBarSessionDate(b)
		if d == "" || d > latest || (d == latest && fetched.Before(settled)) {
			continue
		}
		out = append(out, b)
	}
	return out
}

// settledBarsAt is SettledBars at now: the latest completed session and its
// settle time come from the calendar.
func settledBarsAt(bars []ibkrlib.HistoricalBar, fetched, now time.Time) []ibkrlib.HistoricalBar {
	latest := spx.CompletedSessionKey(now)
	return SettledBars(bars, fetched, latest, SettledAt(latest, now))
}
