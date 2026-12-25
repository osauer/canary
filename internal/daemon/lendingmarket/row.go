// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package lendingmarket works out one stock's row of market context for the
// lending and short-interest screens, its price, volume, liquidity and
// year-to-date return, from daily history and a quote the caller has read.
package lendingmarket

import (
	"math"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Lifetime is how long a row is served as read.
const Lifetime = 5 * time.Minute

// CompletedSession is the date of the last US session whose close has settled,
// fifteen minutes after it; empty when the calendar has none.
func CompletedSession(now time.Time) string {
	sessions, _ := markettape.ArchiveCalendar(now.AddDate(0, 0, -10), 12)
	last := ""
	for _, session := range sessions {
		if !session.Close.Add(15 * time.Minute).After(now) {
			last = session.Date
		}
	}
	return last
}

// RetainCompletedPrice keeps the proven close of lastDay when a fresh read lacks
// it, or lacks fields the same close already had.
func RetainCompletedPrice(old, fresh rpc.LendingMarketRow, lastDay string) rpc.LendingMarketRow {
	if old.Price == nil || old.PriceKind != "close" || old.PriceAt.Format(time.DateOnly) != lastDay || old.Contract != fresh.Contract {
		return fresh
	}
	if fresh.Price == nil {
		return old
	}
	if fresh.PriceKind != "close" || fresh.PriceAt.Format(time.DateOnly) != lastDay {
		return fresh
	}
	// Keep independently dated fields from the proven price phase when a thin
	// yearly response lacks them. A changed close can invalidate relative metrics.
	if fresh.Volume == nil && old.VolumeDate == lastDay {
		fresh.Volume = old.Volume
		fresh.VolumeDate = old.VolumeDate
	}
	if *old.Price == *fresh.Price {
		if fresh.DayChangePct == nil {
			fresh.DayChangePct = old.DayChangePct
		}
		if fresh.AvgDollarVolume20D == nil && old.LiquidityAsOf == lastDay {
			fresh.AvgDollarVolume20D = old.AvgDollarVolume20D
			fresh.LiquidityAsOf = old.LiquidityAsOf
		}
		if fresh.YTDChangePct == nil && old.YTDAsOf == lastDay {
			fresh.YTDChangePct = old.YTDChangePct
			fresh.YTDAsOf = old.YTDAsOf
			fresh.YTDBaseDate = old.YTDBaseDate
		}
	}
	if fresh.Price != nil && fresh.DayChangePct != nil && fresh.Volume != nil && fresh.AvgDollarVolume20D != nil && fresh.YTDChangePct != nil {
		fresh.Status = "available"
		fresh.Detail = "Completed-session price and market context available; YTD excludes dividends."
	}
	return fresh
}

// Project reads completed-session figures from daily history and lays q over
// them; what the history cannot prove stays empty.
func Project(c rpc.ContractParams, h *rpc.MarketHistoryResult, q *rpc.Quote, now time.Time) rpc.LendingMarketRow {
	out := rpc.LendingMarketRow{Symbol: c.Symbol, Contract: c, Status: "unavailable", CheckedAt: now, ValidUntil: now.Add(Lifetime), Detail: "Price or daily history unavailable."}
	positive := func(v float64) bool { return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }
	sessions, _ := markettape.ArchiveCalendar(now.AddDate(0, 0, -370), 372)
	dates := []string{}
	for _, s := range sessions {
		if !s.Close.Add(15 * time.Minute).After(now) {
			dates = append(dates, s.Date)
		}
	}
	points := map[string]rpc.MarketHistoryPoint{}
	if h != nil && h.Contract.SecType == "STK" && h.Contract.ConID == c.ConID && h.Contract.Symbol == c.Symbol && h.Contract.Currency == c.Currency && h.Interval == "1 day" && h.TimestampKind == "session_date" && h.PriceBasis == "TRADES" && !h.AsOf.IsZero() && !h.AsOf.After(now) {
		for _, p := range h.Points {
			if positive(p.Value) {
				points[p.At.Format(time.DateOnly)] = p
			}
		}
	}
	if len(dates) > 1 {
		lastDay, priorDay := dates[len(dates)-1], dates[len(dates)-2]
		if last, ok := points[lastDay]; ok {
			out.Price = new(last.Value)
			out.PriceAt = last.At
			out.PriceKind = "close"
			if prior, ok := points[priorDay]; ok {
				out.DayChangePct = new((last.Value/prior.Value - 1) * 100)
			}
			if last.Volume != nil && *last.Volume >= 0 {
				out.Volume = last.Volume
				out.VolumeDate = lastDay
			}
			if len(dates) >= 20 {
				sum := 0.0
				complete := true
				for _, date := range dates[len(dates)-20:] {
					p, ok := points[date]
					if !ok || p.Volume == nil || *p.Volume < 0 {
						complete = false
						break
					}
					sum += p.Value * float64(*p.Volume)
				}
				if complete && !math.IsInf(sum, 0) {
					out.AvgDollarVolume20D = new(sum / 20)
					out.LiquidityAsOf = lastDay
				}
			}
			yearStart := time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
			// At the calendar's coverage boundary only an actual 31 December
			// bar can prove year-end without guessing an earlier holiday session.
			baseDay := time.Date(now.Year()-1, 12, 31, 0, 0, 0, 0, time.UTC).Format(time.DateOnly)
			for _, date := range slices.Backward(dates) {
				if date < yearStart {
					baseDay = date
					break
				}
			}
			if base, ok := points[baseDay]; ok && lastDay >= yearStart {
				out.YTDChangePct = new((last.Value/base.Value - 1) * 100)
				out.YTDBaseDate = baseDay
				out.YTDAsOf = lastDay
			}
		}
	}
	return OverlayQuote(out, c, q, now)
}

// OverlayQuote replaces the completed close with a recent trade, or supplies a
// dated regular close where there is none.
func OverlayQuote(out rpc.LendingMarketRow, c rpc.ContractParams, q *rpc.Quote, now time.Time) rpc.LendingMarketRow {
	positive := func(v float64) bool { return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }
	// A regular-close snapshot carries its own official session date. It may
	// supply the price while yearly history is unavailable; an undated prev_close
	// or old last trade never receives today's date.
	if q != nil && q.Contract.Symbol == c.Symbol && q.Contract.ConID == c.ConID && q.Contract.SecType == "STK" && q.Contract.Currency == "USD" && !q.Stale && q.RegularClose != nil && positive(*q.RegularClose) && !q.RegularCloseAt.IsZero() && !q.RegularCloseAt.After(now) && q.RegularCloseAt.UTC().Format(time.DateOnly) == CompletedSession(now) && out.Price == nil {
		out.Price = q.RegularClose
		out.PriceKind = "close"
		out.PriceAt = q.RegularCloseAt
		if q.RegularChangePct != nil && !math.IsNaN(*q.RegularChangePct) && !math.IsInf(*q.RegularChangePct, 0) {
			out.DayChangePct = q.RegularChangePct
		}
	}
	// Only an actual recent trade replaces the last completed close. Frozen or
	// bid/ask indications retain the daily fallback and its matching daily volume.
	if q != nil && q.Contract.SecType == "STK" && q.Contract.ConID == c.ConID && q.Contract.Symbol == c.Symbol && q.Contract.Currency == c.Currency && q.Last != nil && positive(*q.Last) && !q.Stale && !q.TradeAt.IsZero() && !q.TradeAt.After(now) && now.Sub(q.TradeAt) <= 20*time.Minute {
		out.Price = q.Last
		out.PriceAt = q.TradeAt
		out.PriceKind = "intraday"
		if q.DataType == rpc.MarketDataDelayed || q.DataType == rpc.MarketDataDelayedFrozen {
			out.PriceKind = "delayed"
		}
		out.DayChangePct = nil
		if q.PrevClose != nil && positive(*q.PrevClose) {
			out.DayChangePct = new((*q.Last / *q.PrevClose - 1) * 100)
		}
		if q.Volume != nil && *q.Volume >= 0 {
			out.Volume = q.Volume
			loc := marketcal.NewYork()
			out.VolumeDate = q.TradeAt.In(loc).Format(time.DateOnly)
		}
	}
	if out.Price != nil {
		out.Status = "partial"
		out.Detail = "YTD is a completed-close price return, excluding dividends; volume is session shares. Liquidity needs all 20 completed sessions."
		if out.DayChangePct != nil && out.Volume != nil && out.YTDChangePct != nil && out.AvgDollarVolume20D != nil {
			out.Status = "available"
		}
	}
	return out
}
