// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"fmt"
	"strconv"
	"time"

	"github.com/osauer/canary/v4/internal/marketcal"
)

// calendarMarkets are the daemon calendar's markets by the simulator's names.
var calendarMarkets = map[string]marketcal.Market{
	MarketUSEquity: marketcal.MarketUSEquity, MarketUSOptions: marketcal.MarketUSOptions,
	MarketDEXetra: marketcal.MarketDEXetra, MarketUKLSE: marketcal.MarketUKLSE,
	MarketHKHKEX: marketcal.MarketHKHKEX,
}

// CalendarMarkets maps each market a [Server] knows to the name of the daemon
// calendar's market of the same hours.
func CalendarMarkets() map[string]string {
	out := make(map[string]string, len(calendarMarkets))
	for name, cal := range calendarMarkets {
		out[name] = string(cal)
	}
	return out
}

// SimulateSession sets a market's synthetic hours in the simulated exchange
// and in a simulated daemon's calendar together, relative to now on the wall
// clock, as canary-sim's ctl session command and the scenarios' d.session
// do. spec is open, closed, night, pre-market, after-hours (us_equity only),
// or opens-in, opened-ago or closes-in followed by seconds. Setting only one
// side leaves the daemon and the broker disagreeing about the session.
func (s *Server) SimulateSession(market string, now time.Time, spec ...string) error {
	if len(spec) == 0 {
		return fmt.Errorf("session %s needs its hours", market)
	}
	cal, ok := calendarMarkets[market]
	if !ok {
		return fmt.Errorf("unknown market %q", market)
	}
	const day = 6*time.Hour + 30*time.Minute
	// Any session command resets the trade-day phase; the three phase
	// commands below set it again.
	if cal == marketcal.MarketUSEquity {
		marketcal.SimulateSessionPhase("")
	}
	if phase, ok := map[string]string{"night": "overnight", "pre-market": "pre_market", "after-hours": "post_market"}[spec[0]]; ok {
		if cal != marketcal.MarketUSEquity {
			return fmt.Errorf("session %s: only us_equity has a %s phase", market, spec[0])
		}
		// The regular session is shut in the calendar and at the exchange;
		// the phase says stocks trade outside it.
		marketcal.SimulateSession(cal, marketcal.Window{})
		marketcal.SimulateSessionPhase(phase)
		s.SetSession(market, false)
		return nil
	}
	switch spec[0] {
	case "open":
		marketcal.SimulateSession(cal, marketcal.Window{Open: now.Add(-time.Hour), Close: now.Add(day)})
		s.SetSession(market, true)
	case "closed":
		marketcal.SimulateSession(cal, marketcal.Window{})
		s.SetSession(market, false)
	case "opens-in", "closes-in", "opened-ago":
		if len(spec) < 2 {
			return fmt.Errorf("%s needs seconds", spec[0])
		}
		secs, err := strconv.Atoi(spec[1])
		if err != nil || secs < 0 {
			return fmt.Errorf("seconds %q", spec[1])
		}
		at := now.Add(time.Duration(secs) * time.Second)
		if spec[0] == "opened-ago" {
			opened := now.Add(-time.Duration(secs) * time.Second)
			marketcal.SimulateSession(cal, marketcal.Window{Open: opened, Close: opened.Add(day)})
			s.SetSession(market, true)
			return nil
		}
		if spec[0] == "opens-in" {
			marketcal.SimulateSession(cal, marketcal.Window{Open: at, Close: at.Add(day)})
			s.SetSession(market, false)
			time.AfterFunc(time.Until(at), func() { s.SetSession(market, true) })
			return nil
		}
		marketcal.SimulateSession(cal, marketcal.Window{Open: now.Add(-time.Hour), Close: at})
		s.SetSession(market, true)
		time.AfterFunc(time.Until(at), func() { s.SetSession(market, false) })
	default:
		return fmt.Errorf("session %q: open, closed, night, pre-market, after-hours, opens-in SECS, opened-ago SECS or closes-in SECS", spec[0])
	}
	return nil
}
