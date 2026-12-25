// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"slices"
	"time"

	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// LevelSessions lists the regular sessions in the calendar that have closed
// by now, within the requested bounds, each with the calendar's prior
// session. A session whose prior lies outside the calendar is left out.
func LevelSessions(p rpc.EdgeLevelsParams, now time.Time) []edgecore.LevelSession {
	cal := marketcal.New()
	probe, err := cal.Query(marketcal.Query{Market: marketcal.MarketUSEquity, At: now, Days: 1})
	if err != nil || probe.CoverageStart == "" {
		return nil
	}
	start := ParseDay(probe.CoverageStart)
	if p.From != "" && ParseDay(p.From).After(start) {
		start = ParseDay(p.From)
	}
	end := now
	if p.To != "" && ParseDay(p.To).AddDate(0, 0, 1).Before(end) {
		end = ParseDay(p.To).AddDate(0, 0, 1)
	}
	var out []edgecore.LevelSession
	prior := ""
	for day := ParseDay(probe.CoverageStart); day.Before(end); day = day.AddDate(0, 0, 400) {
		res, err := cal.Query(marketcal.Query{Market: marketcal.MarketUSEquity, Date: day.Format(time.DateOnly), Days: 400})
		if err != nil {
			break
		}
		for _, sess := range res.Sessions {
			if sess.Open.IsZero() || sess.State == marketcal.StateUnknown || sess.State == marketcal.StateHoliday || sess.State == marketcal.StateClosed {
				continue
			}
			if sess.Close.After(now) || !sess.Open.Before(end) {
				break
			}
			if prior != "" && !ParseDay(sess.Date).Before(start) {
				out = append(out, edgecore.LevelSession{Date: sess.Date, Open: sess.Open, Close: sess.Close, Short: sess.State == marketcal.StateEarlyClose, Prior: prior})
			}
			prior = sess.Date
		}
	}
	return out
}

// LevelBeforeCalendar reports a first session that lies before the calendar's
// first covered day.
func LevelBeforeCalendar(from string, now time.Time) bool {
	probe, err := marketcal.New().Query(marketcal.Query{Market: marketcal.MarketUSEquity, At: now, Days: 1})
	return err == nil && from != "" && probe.CoverageStart != "" && from < probe.CoverageStart
}

// LevelRecordedSessions lists the sessions of a period the calendar does not
// cover from what was recorded: a session is a day the index has a daily bar,
// its prior the bar before it, its hours the regular 09:30 to 16:00 in New
// York. LevelRecordedClose shortens a session the index stopped trading
// early.
func LevelRecordedSessions(index []edgecore.UnderlyingBar, from, to string, now time.Time) []edgecore.LevelSession {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return nil
	}
	index = slices.Clone(index)
	slices.SortFunc(index, func(a, b edgecore.UnderlyingBar) int { return a.Day.Compare(b.Day) })
	var out []edgecore.LevelSession
	for i, bar := range index {
		date := bar.Day.Format(time.DateOnly)
		if i == 0 || date < from || date > to {
			continue
		}
		y, m, d := bar.Day.Date()
		session := edgecore.LevelSession{Date: date, Open: time.Date(y, m, d, 9, 30, 0, 0, loc), Close: time.Date(y, m, d, 16, 0, 0, 0, loc), Prior: index[i-1].Day.Format(time.DateOnly)}
		if session.Close.After(now) {
			break
		}
		out = append(out, session)
	}
	return out
}

// LevelRecordedClose ends a recorded session where the index's last
// five-minute bar ended, when that is before the regular close: an early
// close the calendar would have named.
func LevelRecordedClose(session edgecore.LevelSession, index []edgecore.LevelBar) edgecore.LevelSession {
	if len(index) == 0 {
		return session
	}
	last := index[0].Start
	for _, b := range index {
		if b.Start.After(last) {
			last = b.Start
		}
	}
	if end := last.Add(5 * time.Minute); end.Before(session.Close) {
		session.Close, session.Short = end, true
	}
	return session
}

// RangedBars keeps the daily bars that carry a high and a low: the rule
// reads the prior session's range and the average true range, which a
// close-only bar (the mandate's retained closes) cannot give.
func RangedBars(bars []edgecore.UnderlyingBar) []edgecore.UnderlyingBar {
	var out []edgecore.UnderlyingBar
	for _, b := range bars {
		if b.High > 0 && b.Low > 0 {
			out = append(out, b)
		}
	}
	return out
}

// ParseDay reads a calendar date, zero when it is none.
func ParseDay(day string) time.Time {
	t, _ := time.Parse(time.DateOnly, day)
	return t
}
