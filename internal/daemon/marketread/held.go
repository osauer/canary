// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketread

import (
	"time"

	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// heldBlock reads every held underlying. A held leader takes the
// leader row as it was built, so both blocks carry the same values.
func heldBlock(now time.Time, state string, session, prior marketcal.Session, src Sources, leaders []rpc.MarketReadLeader) *rpc.MarketReadHeld {
	held := &rpc.MarketReadHeld{Rows: []rpc.MarketReadHeldRow{}, RowsUnavailable: src.HeldUnavailable, Truncated: src.HeldTruncated}
	for _, h := range src.Held {
		var row rpc.MarketReadLeader
		built := false
		if h.Leader {
			for i, l := range src.Leaders {
				if l.Symbol == h.Symbol && i < len(leaders) {
					dayHigh, dayLow := h.DayHigh, h.DayLow
					h.LeaderSource, h.DayHigh, h.DayLow = l, dayHigh, dayLow
					row, built = leaders[i], true
					break
				}
			}
		}
		if !built {
			row = leaderRow(h.LeaderSource, state, session, prior)
		}
		held.Rows = append(held.Rows, measureHeld(h, row, now, state, session, prior))
	}
	if len(held.Rows) == 0 && held.RowsUnavailable == "" {
		held.RowsUnavailable = "nothing held"
	}
	return held
}

// measureHeld reads one held underlying from its source and its
// leader-rule row: the prior session's range, today's range so far and its
// midpoint, and the current price against the prior range.
func measureHeld(h HeldSource, base rpc.MarketReadLeader, now time.Time, state string, session, prior marketcal.Session) rpc.MarketReadHeldRow {
	row := rpc.MarketReadHeldRow{Symbol: h.Symbol, Open: base.Open, OpenSource: base.OpenSource, Last: base.Last, LastAt: base.LastAt, ChangePct: base.ChangePct, ChangeUnavailable: base.ChangeUnavailable, State: base.State, StateUnavailable: base.StateUnavailable}
	if bar := DailyBar(h.Daily, h.Symbol, prior.Date); bar != nil && bar.High != nil && bar.Low != nil {
		row.Prior = &rpc.MarketReadPrior{Date: prior.Date, High: *bar.High, Low: *bar.Low, Close: bar.Value}
	} else {
		row.PriorUnavailable = h.Symbol + " daily bar of " + prior.Date + " unavailable"
	}
	_, _, lastSource, lastReason := quoteLast(h.Quote, state, session, prior)
	switch {
	case h.Unquoted != "":
		row.LastUnavailable, row.StateUnavailable, row.ChangeUnavailable = h.Unquoted, h.Unquoted, h.Unquoted
	case state == rpc.MarketReadClosed && row.Last != nil:
		row.LastSource = "daily_bar"
	case state == rpc.MarketReadClosed:
		row.LastUnavailable = "the session's close is not yet in the daily bars"
	case row.Last != nil:
		row.LastSource = lastSource
	default:
		row.LastUnavailable = lastReason
	}
	heldDay(&row, h, now, state, session)
	heldCut(&row, h, now, state, session)
	switch {
	case state == rpc.MarketReadPre:
		row.PositionUnavailable = "the session has not opened"
		if row.Prior != nil && row.Last != nil && row.LastSource == "trade" {
			row.IndicatedPosition = rpc.MarketReadHeldPosition(*row.Last, *row.Prior)
		}
	case row.Prior == nil:
		row.PositionUnavailable = "prior session range unavailable"
	case row.Last == nil:
		row.PositionUnavailable = "current price unavailable"
	default:
		row.Position = rpc.MarketReadHeldPosition(*row.Last, *row.Prior)
	}
	return row
}

// heldDay sets today's regular-session range so far. While the
// session is open it comes from today's completed bars when the 1D series is
// retained and current, else from the quote's day high and low, and is
// widened to the current price, which can lie past the last completed bar.
// Once the session has closed it comes from the session's daily bar, else
// its bars. Before the open there is none: a quote's high and low still name
// the prior session.
func heldDay(row *rpc.MarketReadHeldRow, h HeldSource, now time.Time, state string, session marketcal.Session) {
	if state == rpc.MarketReadPre {
		row.DayUnavailable = "the session has not opened"
		return
	}
	var high, low float64
	bars := func() bool {
		if _, reason := Intraday(h.Intraday, h.Symbol, state, now); reason != "" {
			return false
		}
		got := readBars(h.Intraday.Points, session, fetchedAt(h.Intraday))
		if len(got) == 0 {
			return false
		}
		high, low = got[0].High, got[0].Low
		for _, b := range got[1:] {
			high, low = max(high, b.High), min(low, b.Low)
		}
		return true
	}
	switch {
	case state == rpc.MarketReadClosed:
		if bar := DailyBar(h.Daily, h.Symbol, session.Date); bar != nil && bar.High != nil && bar.Low != nil {
			high, low, row.DaySource = *bar.High, *bar.Low, "daily_bar"
		} else if bars() {
			row.DaySource = "bars"
		} else {
			row.DayUnavailable = "the session's range is not yet in the daily bars"
			return
		}
	case bars():
		row.DaySource = "bars"
	case h.Unquoted == "" && charthistory.IsFinitePrice(h.DayHigh) && charthistory.IsFinitePrice(h.DayLow) && h.DayHigh >= h.DayLow:
		high, low, row.DaySource = h.DayHigh, h.DayLow, "quote"
	default:
		row.DayUnavailable = "no regular bars of today retained and the quote has no day high and low"
		return
	}
	if state == rpc.MarketReadOpen && row.Last != nil {
		high, low = max(high, *row.Last), min(low, *row.Last)
	}
	row.DayHigh, row.DayLow, row.DayMid = new(high), new(low), new(rpc.MarketReadDayMid(high, low))
}

// heldCut sets the cut level and its trigger from today's
// completed bars, when the 1D series is retained and current. Nothing else
// can count closes: without those bars the row says why it has no count.
func heldCut(row *rpc.MarketReadHeldRow, h HeldSource, now time.Time, state string, session marketcal.Session) {
	switch {
	case state == rpc.MarketReadPre:
		row.CutUnavailable = "the session has not opened"
		return
	case h.Unquoted != "":
		row.CutUnavailable = h.Unquoted
		return
	}
	if _, reason := Intraday(h.Intraday, h.Symbol, state, now); reason != "" {
		row.CutUnavailable = reason
		return
	}
	bars := readBars(h.Intraday.Points, session, fetchedAt(h.Intraday))
	row.Cut, row.CutUnavailable = rpc.MarketReadCutOf(bars, session.Open, rpc.MarketReadLookMinutes, readBarMinutes, readHoldBars)
}
