// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import "time"

// US stocks trade around each regular session in a longer trade day. From the
// evening of Sunday 2026-12-06 the exchanges added a night session, so a
// session date T owns, in New York time:
//
//	night       21:00 on the calendar day before T to 04:00
//	pre-market  04:00 to the regular open
//	regular     the calendar's own window
//	after-hours the regular close to 20:00 (17:00 on an early-close day)
//
// Between 20:00 and 21:00 nothing trades on an exchange, and the trade date
// rolls at 20:00: the consolidated tape's plan "will consider a trade date to
// start at 8:00 p.m. ET on the day before Regular Trading Hours begin" (SEC
// release 34-104670). The night before a holiday does not exist because the
// holiday is no session date; the evening of the holiday belongs to the next
// session date. That reproduces NYSE Arca's published holiday rows (extended
// hours FAQ v5.0, November 2026) from the holiday table already embedded.
//
// The model is for US stocks only. Index options roll their day at 20:15 and
// futures at 18:00; neither is described here.

// Phase names where an instant falls in the US stock trade day.
type Phase string

// Trade-day phases. PhaseClosed covers the 20:00 to 21:00 pause, weekends,
// holidays and the evening of an early close.
const (
	PhaseOvernight  Phase = "overnight"
	PhasePreMarket  Phase = "pre_market"
	PhaseRegular    Phase = "regular"
	PhasePostMarket Phase = "post_market"
	PhaseClosed     Phase = "closed"
)

// usEquityNightFrom is the first instant of the first night session, and the
// instant from which the trade date rolls at 20:00. Every instant before it
// keeps the calendar-date answers Canary gave until then, so stored history
// is never re-dated.
var usEquityNightFrom = time.Date(2026, 12, 7, 2, 0, 0, 0, time.UTC) // Sunday 2026-12-06 21:00 New York

// usEquityTradeDateRollFrom is 20:00 New York on the same evening.
var usEquityTradeDateRollFrom = usEquityNightFrom.Add(-time.Hour)

// TradeDay is one US stock session date with the windows stocks trade in
// around it. Overnight is zero for a session date before the night session
// existed.
type TradeDay struct {
	Date       string
	Overnight  Window
	PreMarket  Window
	Regular    Window
	PostMarket Window
}

// PhaseAt names the window of the trade day that holds at, or PhaseClosed.
func (d TradeDay) PhaseAt(at time.Time) Phase {
	in := func(w Window) bool {
		return !w.Open.IsZero() && !at.Before(w.Open) && at.Before(w.Close)
	}
	switch {
	case in(d.Regular):
		return PhaseRegular
	case in(d.PreMarket):
		return PhasePreMarket
	case in(d.PostMarket):
		return PhasePostMarket
	case in(d.Overnight):
		return PhaseOvernight
	}
	return PhaseClosed
}

// USEquityTradeDate is the date the US stock trade-date clock shows at an
// instant: the New York calendar date, moved to the next calendar day from
// 20:00. It does not say that date is a session; ask the calendar. Before
// the night session existed it is the New York calendar date at any hour.
//
// IBKR's own Sunday early session (18:00 to 21:00) dates its trades to
// Monday; this clock still reads Sunday until 20:00. Canary cannot send an
// order there.
func USEquityTradeDate(at time.Time) time.Time {
	loc, err := calendarLocation(specs[MarketUSEquity].timezone)
	if err != nil {
		loc = time.UTC
	}
	local := at.In(loc)
	day := localDate(local)
	if !at.Before(usEquityTradeDateRollFrom) && local.Hour() >= 20 {
		day = day.AddDate(0, 0, 1)
	}
	return day
}

// USEquityTradeDay returns the trade day of a US stock session date, and
// false when the date is no session or lies outside the calendar's coverage.
func (c *Calendar) USEquityTradeDay(date time.Time) (TradeDay, bool) {
	spec := specs[MarketUSEquity]
	loc, err := calendarLocation(spec.timezone)
	if err != nil {
		return TradeDay{}, false
	}
	day := time.Date(date.Year(), date.Month(), date.Day(), 0, 0, 0, 0, loc)
	s := c.sessionForDate(spec, loc, day, time.Time{})
	if s.State != StateRegular && s.State != StateEarlyClose {
		return TradeDay{}, false
	}
	postClose := hm{h: 20}
	if s.State == StateEarlyClose {
		postClose = hm{h: 17}
	}
	out := TradeDay{
		Date:       s.Date,
		PreMarket:  Window{Open: atLocal(day, loc, hm{h: 4}), Close: s.Open},
		Regular:    Window{Open: s.Open, Close: s.Close},
		PostMarket: Window{Open: s.Close, Close: atLocal(day, loc, postClose)},
	}
	if nightOpen := atLocal(day.AddDate(0, 0, -1), loc, hm{h: 21}); !nightOpen.Before(usEquityNightFrom) {
		out.Overnight = Window{Open: nightOpen, Close: out.PreMarket.Open}
	}
	return out, true
}

// USEquityPhaseAt says where an instant falls in the US stock trade day. The
// TradeDay is the one whose windows hold the instant and is zero when the
// phase is closed. known is false outside the calendar's coverage, where the
// phase is not PhaseClosed but unknown.
//
// A simulated session (SimulateSession) replaces the model the way it
// replaces the calendar: regular inside the simulated window, closed outside
// it, unless SimulatePhase names the phase.
func (c *Calendar) USEquityPhaseAt(at time.Time) (phase Phase, day TradeDay, known bool) {
	spec := specs[MarketUSEquity]
	if simulated, ok := simulatedSession(spec, at); ok {
		day = TradeDay{Date: simulated.Date, Regular: Window{Open: simulated.Open, Close: simulated.Close}}
		phase = day.PhaseAt(at)
		if forced, ok := simulatedPhase(); ok {
			phase = Phase(forced)
		}
		if phase == PhaseClosed {
			return PhaseClosed, TradeDay{}, true
		}
		return phase, day, true
	}
	date := USEquityTradeDate(at)
	if key := date.Format(time.DateOnly); key < spec.coverageStart || key > spec.coverageEnd {
		return "", TradeDay{}, false
	}
	day, ok := c.USEquityTradeDay(date)
	if !ok {
		return PhaseClosed, TradeDay{}, true
	}
	if phase = day.PhaseAt(at); phase == PhaseClosed {
		return PhaseClosed, TradeDay{}, true
	}
	return phase, day, true
}

// USEquityExtendedEnd is the first 20:00 New York after at that ends a US
// stock session date: the latest an order allowed to work outside the
// regular session and good for the day can still be working. An early-close
// day counts to 20:00 as well, so the answer errs late, never early. False
// outside the calendar's coverage.
func (c *Calendar) USEquityExtendedEnd(at time.Time) (time.Time, bool) {
	spec := specs[MarketUSEquity]
	loc, err := calendarLocation(spec.timezone)
	if err != nil {
		return time.Time{}, false
	}
	start := localDate(at.In(loc))
	for i := range 15 {
		day := start.AddDate(0, 0, i)
		s := c.sessionForDate(spec, loc, day, time.Time{})
		if s.State == StateUnknown {
			return time.Time{}, false
		}
		if s.State != StateRegular && s.State != StateEarlyClose {
			continue
		}
		if end := atLocal(day, loc, hm{h: 20}); at.Before(end) {
			return end, true
		}
	}
	return time.Time{}, false
}
