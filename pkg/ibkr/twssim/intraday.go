// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"math"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
)

// intradaySizes are the bar sizes history serves inside a session, by their
// name in IBKR's API (Types.BarSize): the two the daemon's charts ask for.
// Every other size is answered with daily bars.
var intradaySizes = map[string]time.Duration{"5 mins": 5 * time.Minute, "30 mins": 30 * time.Minute}

// intradayBars is the path history serves at a bar size inside the last
// sessions trading sessions before end, or before now when end is later or
// zero. A bar is dated by its start, a multiple of size. The one holding now
// is under way.
//
// A completed bar's prices follow from its own start and the instrument's
// price, by the wave of the daily bars, so a later request repeats it. The
// last bar before now closes on the price, as the quote does. The simulator
// keeps no tape: a change of price moves the completed bars with it.
func intradayBars(in Instrument, now, end time.Time, sessions int, size time.Duration) []dailyBar {
	current := end.IsZero() || !end.Before(now)
	if current {
		end = now
	}
	var bars []dailyBar
	for _, windows := range lastSessions(in, end, sessions) {
		for _, w := range windows {
			for at := w.Open.Truncate(size); at.Before(w.Close) && at.Before(end); at = at.Add(size) {
				if len(bars) > 0 && !at.After(bars[len(bars)-1].date) {
					continue // two windows meet inside one bar
				}
				n := float64(at.Unix() / int64(size/time.Second))
				bars = append(bars, barAround(at.UTC(), roundTo(in.Price*(1+0.004*math.Sin(n/5)), in.MinTick), n, in.MinTick))
			}
		}
	}
	if current && len(bars) > 0 {
		last := &bars[len(bars)-1]
		n := float64(last.date.Unix() / int64(size/time.Second))
		*last = barAround(last.date, roundTo(in.Price, in.MinTick), n, in.MinTick)
	}
	return bars
}

// lastSessions are the hours of the last count sessions of the instrument's
// market that opened before end, oldest first. A market the daemon's calendar
// knows keeps that calendar's hours: the simulated session where one is
// installed (SimulateSession), the official one on the days before it. Any
// other market (currencies, futures, bonds) trades round the clock on
// weekdays, in UTC.
func lastSessions(in Instrument, end time.Time, count int) [][]marketcal.Window {
	// Two calendar days for each session and ten more hold any run of
	// weekends and holidays.
	from := end.UTC().Truncate(24*time.Hour).AddDate(0, 0, -2*count-10)
	market, known := calendarMarkets[marketOf(in)]
	var out [][]marketcal.Window
	for at := from; at.Before(end); {
		if !known {
			next := at.AddDate(0, 0, 1)
			if wd := at.Weekday(); wd != time.Saturday && wd != time.Sunday {
				out = append(out, []marketcal.Window{{Open: at, Close: next}})
			}
			at = next
			continue
		}
		s, tomorrow, ok := sessionOn(market, at, end)
		if !ok {
			break
		}
		if s.Close.After(at) && s.Open.Before(end) {
			out = append(out, s.Windows)
			at = s.Close // a second simulated session may follow the same day
			continue
		}
		at = tomorrow
	}
	return out[max(0, len(out)-count):]
}

// sessionOn is a market's session at an instant and the next midnight in its
// zone. A simulated session answers for days before its own too, and a market
// simulated closed for every day; on those the official session is taken,
// because a market that is shut now still traded before.
func sessionOn(market marketcal.Market, at, end time.Time) (marketcal.Session, time.Time, bool) {
	cal := marketcal.New()
	s, err := cal.SessionAt(market, at)
	if err != nil {
		return s, at, false
	}
	loc, err := time.LoadLocation(s.Timezone)
	if err != nil {
		return s, at, false
	}
	local := at.In(loc)
	if s.Source == simulatedSource {
		first := s.Open
		if first.IsZero() {
			first = end
		}
		if day := local.Format(time.DateOnly); day < first.In(loc).Format(time.DateOnly) {
			// The calendar's list of the days after its first is official.
			days, err := cal.Query(marketcal.Query{Market: market, At: local.AddDate(0, 0, -1), Days: 2})
			if i := slices.IndexFunc(days.Sessions, func(o marketcal.Session) bool { return o.Date == day }); err == nil && i > 0 {
				s = days.Sessions[i]
			}
		}
	}
	return s, time.Date(local.Year(), local.Month(), local.Day()+1, 0, 0, 0, 0, loc), true
}

// simulatedSource is the source the daemon's calendar gives a simulated
// session.
const simulatedSource = "twssim"
