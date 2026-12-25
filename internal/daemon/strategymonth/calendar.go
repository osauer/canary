// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package strategymonth

import (
	"time"

	"github.com/osauer/canary/v5/internal/core"
	"github.com/osauer/canary/v5/internal/marketcal"
)

// window lists the sessions a decision's row is served for: the first
// core.WindowSessions sessions on the line's calendar after the decision
// day that the US also trades (review S8). On the London line an early
// close ends before the US open and is skipped like a US holiday; on Xetra
// an early close stays a session. Ends early past the calendars' coverage.
func window(decision string, market marketcal.Market, now time.Time) []string {
	day, err := time.Parse(time.DateOnly, decision)
	if err != nil {
		return nil
	}
	cal := marketcal.NewWithClock(func() time.Time { return now })
	var out []string
	for range 45 {
		day = day.AddDate(0, 0, 1)
		d := day.Format(time.DateOnly)
		line, err := cal.Query(marketcal.Query{Market: market, Date: d, Days: 1})
		if err != nil || line.Session.State == marketcal.StateUnknown {
			return out
		}
		us, err := cal.Query(marketcal.Query{Market: marketcal.MarketUSEquity, Date: d, Days: 1})
		if err != nil || us.Session.State == marketcal.StateUnknown {
			return out
		}
		lineOpen := line.Session.State == marketcal.StateRegular || line.Session.State == marketcal.StateEarlyClose && market != marketcal.MarketUKLSE
		usOpen := us.Session.State == marketcal.StateRegular || us.Session.State == marketcal.StateEarlyClose
		if lineOpen && usOpen {
			out = append(out, d)
			if len(out) == core.WindowSessions {
				return out
			}
		}
	}
	return out
}

// sessionClose is the scheduled close of a session on the line's
// calendar; false when the calendar does not cover it.
func sessionClose(date string, market marketcal.Market, now time.Time) (time.Time, bool) {
	cal := marketcal.NewWithClock(func() time.Time { return now })
	res, err := cal.Query(marketcal.Query{Market: market, Date: date, Days: 1})
	if err != nil || res.Session.Close.IsZero() {
		return time.Time{}, false
	}
	return res.Session.Close, true
}

// windowSession is the window session the row is for at now: the first
// whose close is still ahead. ok is false once the window has ended.
func windowSession(window []string, market marketcal.Market, now time.Time) (session string, ok bool) {
	for _, d := range window {
		if closeAt, known := sessionClose(d, market, now); known && now.Before(closeAt) {
			return d, true
		}
	}
	return "", false
}

// openSession is the session a sale to zero continues in past the
// window: today's session on the line's calendar while it has not closed,
// else the next one the US also trades.
func openSession(market marketcal.Market, now time.Time) string {
	cal := marketcal.NewWithClock(func() time.Time { return now })
	probe, err := cal.Query(marketcal.Query{Market: market, At: now, Days: 1})
	if err != nil {
		return ""
	}
	loc, err := time.LoadLocation(probe.Session.Timezone)
	if err != nil {
		return ""
	}
	day := now.In(loc).AddDate(0, 0, -1)
	for range 45 {
		day = day.AddDate(0, 0, 1)
		d := day.Format(time.DateOnly)
		line, err := cal.Query(marketcal.Query{Market: market, Date: d, Days: 1})
		if err != nil || line.Session.State == marketcal.StateUnknown {
			return ""
		}
		if line.Session.State != marketcal.StateRegular && line.Session.State != marketcal.StateEarlyClose || !now.Before(line.Session.Close) {
			continue
		}
		us, err := cal.Query(marketcal.Query{Market: marketcal.MarketUSEquity, Date: d, Days: 1})
		if err != nil || us.Session.State == marketcal.StateUnknown {
			return ""
		}
		if us.Session.State == marketcal.StateRegular || us.Session.State == marketcal.StateEarlyClose {
			return d
		}
	}
	return ""
}

// NextSession is the first session after a date on the core's exchange
// calendar, or empty past its coverage.
func NextSession(date string, market marketcal.Market, now time.Time) string {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return ""
	}
	cal := marketcal.NewWithClock(func() time.Time { return now })
	for range 14 {
		day = day.AddDate(0, 0, 1)
		res, err := cal.Query(marketcal.Query{Market: market, Date: day.Format(time.DateOnly), Days: 1})
		if err != nil {
			return ""
		}
		if res.Session.State == marketcal.StateRegular || res.Session.State == marketcal.StateEarlyClose {
			return day.Format(time.DateOnly)
		}
	}
	return ""
}

// LastSession is a market's last session on or before a
// date, "" when the calendar does not cover the days before it.
func LastSession(date string, market marketcal.Market, now time.Time) string {
	day, err := time.Parse(time.DateOnly, date)
	if err != nil {
		return ""
	}
	cal := marketcal.NewWithClock(func() time.Time { return now })
	for range 10 {
		res, err := cal.Query(marketcal.Query{Market: market, Date: day.Format(time.DateOnly), Days: 1})
		if err != nil || res.Session.State == marketcal.StateUnknown {
			return ""
		}
		if res.Session.State == marketcal.StateRegular || res.Session.State == marketcal.StateEarlyClose {
			return res.Session.Date
		}
		day = day.AddDate(0, 0, -1)
	}
	return ""
}

// DecisionAfter is how long after a decision day's scheduled close
// its close counts as in: the closing auction's end with margin (18:00
// Berlin on a regular Xetra or London day).
const DecisionAfter = 30 * time.Minute

// DecisionDays returns the latest decided month-end (the last session
// of a month on the core's exchange calendar whose close is in: an earlier
// day, or the same day from DecisionAfter past its scheduled close) and
// the next one. Empty with a reason when the calendar does not cover them.
func DecisionDays(now time.Time, market marketcal.Market) (latest, next string, why string) {
	cal := marketcal.NewWithClock(func() time.Time { return now })
	probe, err := cal.Query(marketcal.Query{Market: market, At: now, Days: 1})
	if err != nil {
		return "", "", "no exchange calendar for " + string(market)
	}
	loc, err := time.LoadLocation(probe.Session.Timezone)
	if err != nil {
		return "", "", "the " + probe.Session.Timezone + " time zone is not available"
	}
	label := nonEmptyString(marketcal.Label(market), string(market))
	local := now.In(loc)
	type monthEndSession struct {
		date  string
		close time.Time
	}
	monthEnd := func(year int, month time.Month) (monthEndSession, bool) {
		first := time.Date(year, month, 1, 12, 0, 0, 0, loc)
		for day := first.AddDate(0, 1, -1); !day.Before(first); day = day.AddDate(0, 0, -1) {
			res, err := cal.Query(marketcal.Query{Market: market, Date: day.Format(time.DateOnly), Days: 1})
			if err != nil || res.Session.State == marketcal.StateUnknown {
				return monthEndSession{}, false
			}
			if res.Session.State == marketcal.StateRegular || res.Session.State == marketcal.StateEarlyClose {
				return monthEndSession{date: res.Session.Date, close: res.Session.Close}, true
			}
		}
		return monthEndSession{}, false
	}
	this, ok := monthEnd(local.Year(), local.Month())
	if !ok {
		return "", "", "the " + label + " calendar does not cover " + local.Format("January 2006")
	}
	if !now.Before(this.close.Add(DecisionAfter)) {
		nextMonth := time.Date(local.Year(), local.Month()+1, 1, 12, 0, 0, 0, loc)
		after, _ := monthEnd(nextMonth.Year(), nextMonth.Month())
		return this.date, after.date, ""
	}
	prevMonth := time.Date(local.Year(), local.Month()-1, 1, 12, 0, 0, 0, loc)
	before, ok := monthEnd(prevMonth.Year(), prevMonth.Month())
	if !ok {
		return "", this.date, "the " + label + " calendar does not cover " + prevMonth.Format("January 2006")
	}
	return before.date, this.date, ""
}

// Sessions is the session list Measure reads: the core exchange's
// official sessions where the embedded calendar covers them, the series'
// own dates before its coverage starts. It also names any bar dated on a
// day the exchange was closed.
func Sessions(dates []string, to string, now time.Time, market marketcal.Market) (sessions []string, offCalendar []string) {
	if len(dates) == 0 {
		return nil, nil
	}
	cal := marketcal.NewWithClock(func() time.Time { return now })
	have := make(map[string]bool, len(dates))
	for _, d := range dates {
		have[d] = true
	}
	start, err := time.Parse(time.DateOnly, dates[0])
	if err != nil {
		return nil, nil
	}
	end, err := time.Parse(time.DateOnly, to)
	if err != nil {
		return nil, nil
	}
	for day := start; !day.After(end); day = day.AddDate(0, 0, 1) {
		d := day.Format(time.DateOnly)
		res, err := cal.Query(marketcal.Query{Market: market, Date: d, Days: 1})
		state := marketcal.StateUnknown
		if err == nil {
			state = res.Session.State
		}
		switch state {
		case marketcal.StateRegular, marketcal.StateEarlyClose:
			sessions = append(sessions, d)
		case marketcal.StateUnknown:
			if have[d] {
				sessions = append(sessions, d)
			}
		default:
			if have[d] {
				offCalendar = append(offCalendar, d)
			}
		}
	}
	return sessions, offCalendar
}
