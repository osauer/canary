// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/setups"
)

// ErrOutsideRegularSession says that no regular session is open at the time
// asked for.
var ErrOutsideRegularSession = errors.New("outside_regular_session")

// LastSession is the latest regular session that closed by at, with its
// baseline window: the session a live read outside trading hours shows.
func LastSession(at time.Time, count int) (setups.Session, []setups.Session, error) {
	cal := marketcal.New()
	for offset := range 15 {
		session, err := cal.SessionAt(marketcal.MarketUSEquity, at.AddDate(0, 0, -offset))
		if err != nil || session.State == marketcal.StateUnknown {
			return setups.Session{}, nil, fmt.Errorf("calendar_unavailable")
		}
		if session.Open.IsZero() || session.Close.After(at) {
			continue
		}
		// The window is the one the session's last bar was decided in.
		return SessionWindows(session.Close.Add(-time.Nanosecond), count)
	}
	return setups.Session{}, nil, fmt.Errorf("calendar_unavailable")
}

// SessionWindows is the session open at at, still without bars, and the count
// earlier sessions of the same length it is compared with.
func SessionWindows(at time.Time, count int) (setups.Session, []setups.Session, error) {
	cal := marketcal.New()
	session, err := cal.SessionAt(marketcal.MarketUSEquity, at)
	if err != nil || session.State == marketcal.StateUnknown {
		return setups.Session{}, nil, fmt.Errorf("calendar_unavailable")
	}
	current := setups.Session{Date: session.Date, Open: session.Open, Close: session.Close}
	if !session.IsOpen {
		return current, nil, ErrOutsideRegularSession
	}
	var prior []setups.Session
	for offset := 1; offset <= 120 && len(prior) < count; offset++ {
		day := at.AddDate(0, 0, -offset)
		candidate, e := cal.SessionAt(marketcal.MarketUSEquity, day)
		if e != nil || candidate.State == marketcal.StateUnknown {
			return current, nil, fmt.Errorf("baseline_calendar_unavailable")
		}
		if !candidate.Open.IsZero() && candidate.Close.Sub(candidate.Open) == session.Close.Sub(session.Open) {
			prior = append(prior, setups.Session{Date: candidate.Date, Open: candidate.Open, Close: candidate.Close})
		}
	}
	if len(prior) != count {
		return current, nil, fmt.Errorf("comparable_baseline_sessions_unavailable")
	}
	sort.Slice(prior, func(i, j int) bool { return prior[i].Open.Before(prior[j].Open) })
	return current, prior, nil
}

func collectHistory(ctx context.Context, start, end time.Time, fetch func(context.Context, time.Time, time.Time) ([]broker.Bar, error)) ([]broker.Bar, error) {
	if !end.After(start) || end.Sub(start) > 120*24*time.Hour {
		return nil, fmt.Errorf("invalid_history_window")
	}
	var out []broker.Bar
	for cursor := start; cursor.Before(end); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		next := cursor.Add(ReadSpan)
		if next.After(end) {
			next = end
		}
		bars, err := fetch(ctx, cursor, next)
		if err != nil {
			return nil, err
		}
		for _, bar := range bars {
			if !bar.Time.Before(cursor) && bar.Time.Before(next) {
				out = append(out, bar)
			}
		}
		if len(out) > 2000 {
			return nil, fmt.Errorf("setup_history_exceeds_2000_bars")
		}
		cursor = next
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Time.Before(out[j].Time) })
	return out, nil
}

// AttachBars gives each session the five-minute bars that lie wholly inside it.
func AttachBars(sessions []setups.Session, bars []broker.Bar) []setups.Session {
	out := append([]setups.Session(nil), sessions...)
	for i := range out {
		out[i].Bars = nil
		for _, b := range bars {
			end := b.Time.Add(5 * time.Minute)
			if !b.Time.Before(out[i].Open) && !end.After(out[i].Close) {
				out[i].Bars = append(out[i].Bars, rpc.SetupBar{Start: b.Time, End: end, Open: b.Open, High: b.High, Low: b.Low, Close: b.Close, Volume: b.Volume, Trades: barTrades(b)})
			}
		}
	}
	return out
}

// barTrades is IBKR's trade count for a bar. The decoder reads an absent
// count as zero, so zero with volume is unknown; IBKR sends -1 for none.
func barTrades(b broker.Bar) *int64 {
	if b.BarCount < 0 || b.BarCount == 0 && b.Volume > 0 {
		return nil
	}
	return new(int64(b.BarCount))
}
