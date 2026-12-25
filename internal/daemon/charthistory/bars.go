// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package charthistory

import (
	"context"
	"errors"
	"fmt"
	"math"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Window is a range as the broker is asked for it: calendar days back and the
// bar's length.
func Window(r string, now time.Time) (int, string, error) {
	switch r {
	case "1D":
		return 1, "5 mins", nil
	case "5D":
		return 7, "30 mins", nil
	case "1M":
		return 31, "1 day", nil
	case "6M":
		return 186, "1 day", nil
	case "YTD":
		return now.YearDay(), "1 day", nil
	case "1Y":
		return 366, "1 day", nil
	case "5Y":
		return 1830, "1 day", nil
	default:
		return 0, "", &rpc.BadRequest{Message: "supported ranges: 1D, 5D, 1M, 6M, YTD, 1Y, 5Y"}
	}
}

// ReadBars asks the broker for the bars of a request, for the retained record:
// a 1D read also keeps the earlier days the broker sent while finding its
// session. The record holds twenty venue dates, and an intraday baseline
// needs the prior sessions; without them it rested only on the days a series
// happened to survive in the chart cache. Selection still serves the session
// alone.
func ReadBars(ctx context.Context, route Route, p rpc.MarketHistoryParams, tailDays int, now time.Time, fetch func(context.Context, broker.Instrument, int, string, time.Duration) (broker.BarSeries, error)) (*rpc.MarketHistoryResult, error) {
	return readBars(ctx, route, p, tailDays, now, fetch, true)
}

func readBars(ctx context.Context, route Route, p rpc.MarketHistoryParams, tailDays int, now time.Time, fetch func(context.Context, broker.Instrument, int, string, time.Duration) (broker.BarSeries, error), keepPadded bool) (*rpc.MarketHistoryResult, error) {
	days, interval, err := Window(p.Range, now)
	if err != nil {
		return nil, err
	}
	if p.Range == "1D" {
		// SMART has no venue calendar until the broker resolves the contract.
		// Six days cover the supported holiday/weekend closures without a
		// second resolution request (at most 1,728 five-minute time slots).
		// Selection below uses the resolved venue, not this padded lookback.
		days = 6
	}
	if tailDays > 0 {
		days = min(days, tailDays)
	} else if tailDays < 0 {
		days = min(1830, -tailDays)
	}
	if quotes.NamesOption(p.Contract) {
		return nil, &rpc.BadRequest{Message: "price history currently supports underlyings; option history is not supplied"}
	}
	contract, echo, _, err := route(p.Contract)
	if err != nil {
		return nil, err
	}
	switch contract.SecType {
	case "STK", "IND", "CASH", "FUT":
	default:
		return nil, &rpc.BadRequest{Message: "unsupported history security type"}
	}
	series, err := fetch(ctx, brokerIBKR.Instrument(contract), days, interval, 25*time.Second)
	bars := series.Bars
	echo.ConID, _ = series.Instrument.IDInt()
	echo.Exchange = series.Instrument.Venue
	echo.PrimaryExch = series.Instrument.Primary
	echo.LocalSymbol = series.Instrument.LocalSymbol
	echo.TradingClass = series.Instrument.TradingClass

	if err != nil {
		return nil, err
	}
	if len(bars) == 0 {
		return nil, errors.New("history unavailable: no observed bars")
	}
	result := &rpc.MarketHistoryResult{Contract: echo, Range: p.Range, Interval: interval, Source: providerOf(series.Instrument) + " historical bars · " + series.WhatToShow, AsOf: now, CoverageStatus: "available"}
	result.TimestampKind = "instant"
	if interval == "1 day" {
		result.TimestampKind = "session_date"
	}
	result.PriceBasis = series.WhatToShow
	result.RegularHoursOnly = interval == "1 day"
	p.Contract = echo
	result.RequestedStart = requestStart(p, now)
	if tailDays < 0 {
		result.RequestedStart = now.AddDate(0, 0, -days)
	}
	if tailDays > 0 && now.AddDate(0, 0, -days).After(result.RequestedStart) {
		result.RequestedStart = now.AddDate(0, 0, -days)
	}
	if p.Range == "1D" && len(bars) > 0 && bars[len(bars)-1].Time.Before(result.RequestedStart) {
		// The broker answered but holds no bar of the day being selected.
		// No venue calendar names the last session of a closed venue; the
		// newest bar does. A US day starts at the open (04:00 for a stock's
		// premarket) before its first bar prints, and IBKR's delayed feed
		// trails the market by up to twenty minutes, so an unentitled index
		// has no bar of the new session for that long. Serve the day ending
		// at the newest bar, as selectRange does for recorded
		// history, instead of refusing bars just supplied: a refused read
		// keeps the record's fetch clock and backs its refresh off, so the
		// series was served refresh due past its first delayed bar.
		// Selection still labels the result the previous window.
		result.RequestedStart = requestStart(p, bars[len(bars)-1].Time)
	}
	if interval == "1 day" {
		start := result.RequestedStart
		result.RequestedStart = time.Date(start.Year(), start.Month(), start.Day(), 0, 0, 0, 0, time.UTC)
	}
	if len(bars) > ibkrlib.ChartMaxBars {
		return nil, errors.New("history exceeds bounded series size")
	}
	for _, b := range bars {
		cutoff := result.RequestedStart
		if interval == "1 day" {
			cutoff = time.Date(cutoff.Year(), cutoff.Month(), cutoff.Day(), 0, 0, 0, 0, time.UTC)
		}
		// A bad clock refuses the response; a bad price refuses it only inside
		// the window. IBKR answers a sparse OTC read with older sessions, and
		// one zero close from 2024 refused a year of valid MOTS bars.
		invalidTime := b.Time.IsZero() || b.Time.After(now.Add(time.Minute))
		if !invalidTime && b.Time.Before(cutoff) {
			// See ReadBars; a bad price there is dropped.
			if !keepPadded || p.Range != "1D" || math.IsNaN(b.Close) || math.IsInf(b.Close, 0) || b.Close <= 0 {
				continue
			}
		}
		if invalidTime || math.IsNaN(b.Close) || math.IsInf(b.Close, 0) || b.Close <= 0 {
			at := b.Time.UTC().Format(time.RFC3339)
			if interval == "1 day" {
				at = b.Time.UTC().Format(time.DateOnly)
			}
			return nil, fmt.Errorf("invalid historical observation %s: open %g high %g low %g close %g volume %d", at, b.Open, b.High, b.Low, b.Close, b.Volume)
		}
		point := rpc.MarketHistoryPoint{At: b.Time, Value: b.Close}
		if ValidRange(b.Open, b.High, b.Low, b.Close) {
			point.Open, point.High, point.Low = new(b.Open), new(b.High), new(b.Low)
		}
		if b.Volume >= 0 && series.WhatToShow == "TRADES" {
			v := int64(b.Volume)
			point.Volume = &v
		}
		if len(result.Points) > 0 && !point.At.After(result.Points[len(result.Points)-1].At) {
			return nil, errors.New("unordered historical observations")
		}
		result.Points = append(result.Points, point)
	}
	if len(result.Points) == 0 {
		return nil, errors.New("no observations within requested range")
	}
	result.Start = result.Points[0].At
	result.End = result.Points[len(result.Points)-1].At
	return result, nil
}

func windowStart(r string, now time.Time) time.Time {
	switch r {
	case "1D":
		return now.AddDate(0, 0, -1)
	case "5D":
		return now.AddDate(0, 0, -7)
	case "1M":
		return monthsBefore(now, 1)
	case "6M":
		return monthsBefore(now, 6)
	case "YTD":
		return time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
	case "1Y":
		return monthsBefore(now, 12)
	case "5Y":
		return monthsBefore(now, 60)
	}
	return now
}

// Clamp to the destination month end instead of normalizing an impossible date
// into the following month and silently shortening the requested history.
func monthsBefore(now time.Time, months int) time.Time {
	first := time.Date(now.Year(), now.Month(), 1, now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location()).AddDate(0, -months, 0)
	lastDay := first.AddDate(0, 1, -1).Day()
	return time.Date(first.Year(), first.Month(), min(now.Day(), lastDay), now.Hour(), now.Minute(), now.Second(), now.Nanosecond(), now.Location())
}

// providerOf names the broker that answered, in the reader's word.
func providerOf(in broker.Instrument) string {
	if in.Broker.Normalized() == broker.KindOpenD {
		return "OpenD"
	}
	return "IBKR"
}
