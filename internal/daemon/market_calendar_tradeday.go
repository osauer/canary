// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/broker"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
)

// handleMarketCalendarRead serves the calendar read: handleMarketCalendar's
// regular sessions, and for US stocks the trade day around them (night,
// pre-market and after-hours windows, the phase and trade date of the read's
// instant). Only this read carries the trade day; the session other payloads
// embed (a quote's, the brief's) is unchanged, because clients schedule from
// its regular open and close.
func (s *Server) handleMarketCalendarRead(ctx context.Context, req *rpc.Request) (*rpc.MarketCalendarResult, error) {
	out, err := s.handleMarketCalendar(req)
	if err != nil {
		return nil, err
	}
	var p rpc.MarketCalendarParams
	if err := decodeFor(api.MarketCalendar, req.Params, &p); err != nil {
		return nil, err
	}
	symbol := strings.ToUpper(strings.TrimSpace(p.Symbol))
	if out.Market != string(marketcal.MarketUSEquity) {
		if symbol != "" {
			return nil, errBadRequest("calendar: symbol reads a US stock's broker hours; use it with market us")
		}
		return out, nil
	}
	at := p.At
	if at.IsZero() && strings.TrimSpace(p.Date) == "" {
		at = out.AsOf
	}
	attachUSEquityTradeDay(marketcal.New(), out, at)
	if symbol != "" {
		out.BrokerHours = s.stockBrokerHours(ctx, symbol, time.Now())
	}
	return out, nil
}

// attachUSEquityTradeDay sets, on a US equity calendar result, the extended
// windows of every session date and, for a read at an instant, the phase and
// trade date of that instant. A simulated session has no extended windows;
// its phase is the simulator's.
func attachUSEquityTradeDay(cal *marketcal.Calendar, out *rpc.MarketCalendarResult, at time.Time) {
	extend := func(session *rpc.MarketSession) {
		if session.Source == "twssim" || (session.State != string(marketcal.StateRegular) && session.State != string(marketcal.StateEarlyClose)) {
			return
		}
		date, err := time.Parse(time.DateOnly, session.Date)
		if err != nil {
			return
		}
		day, ok := cal.USEquityTradeDay(date)
		if !ok {
			return
		}
		window := func(w marketcal.Window) *rpc.MarketWindow {
			if w.Open.IsZero() || !w.Open.Before(w.Close) {
				return nil
			}
			return &rpc.MarketWindow{Open: w.Open, Close: w.Close}
		}
		session.Extended = &rpc.MarketExtendedHours{Overnight: window(day.Overnight), PreMarket: window(day.PreMarket), PostMarket: window(day.PostMarket)}
	}
	extend(&out.Session)
	for i := range out.Sessions {
		extend(&out.Sessions[i])
	}
	if at.IsZero() {
		return
	}
	phase, day, known := cal.USEquityPhaseAt(at)
	if !known {
		return
	}
	out.Session.Phase = string(phase)
	if phase != marketcal.PhaseClosed {
		out.Session.TradeDate = day.Date
	}
	if len(out.Sessions) > 0 && out.Sessions[0].Date == out.Session.Date {
		out.Sessions[0].Phase, out.Sessions[0].TradeDate = out.Session.Phase, out.Session.TradeDate
	}
}

// stockBrokerHours reads the broker's hours for one US stock through the
// broker seam: a read of the contract's description, nothing else. The
// calendar is embedded and cannot be checked against the broker without it.
func (s *Server) stockBrokerHours(ctx context.Context, symbol string, now time.Time) *rpc.MarketBrokerHours {
	out := &rpc.MarketBrokerHours{Symbol: symbol, AsOf: now}
	reads := s.brokerReads()
	if reads == nil {
		out.Unavailable = "broker not connected"
		return out
	}
	hours, ok := reads.(broker.InstrumentHoursReader)
	if !ok {
		out.Unavailable = "this broker connection does not report contract hours"
		return out
	}
	binding, ok := reads.Capture()
	if !ok {
		out.Unavailable = "broker not connected"
		return out
	}
	got, err := hours.InstrumentHours(ctx, binding, broker.Instrument{Broker: reads.Kind(), Symbol: symbol, SecType: "STK", Venue: "SMART", Currency: "USD"}, 5*time.Second)
	if err != nil {
		out.Unavailable = "the broker did not resolve this stock: " + err.Error()
		return out
	}
	if id, ok := got.Instrument.IDInt(); ok {
		out.ConID = id
	}
	out.Timezone = got.Timezone
	out.Trading, out.Liquid = brokerHoursWindows(got.Trading), brokerHoursWindows(got.Liquid)
	if len(out.Trading) == 0 && len(out.Liquid) == 0 {
		out.Unavailable = "the broker sent no readable hours for this stock"
	}
	return out
}

func brokerHoursWindows(windows []broker.HoursWindow) []rpc.MarketWindow {
	if len(windows) == 0 {
		return nil
	}
	rows := make([]rpc.MarketWindow, 0, len(windows))
	for _, w := range windows {
		rows = append(rows, rpc.MarketWindow{Open: w.Open, Close: w.Close})
	}
	return rows
}
