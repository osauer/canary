// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketread

import (
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Assemble measures the acquired inputs and draws the tags. It
// reads no clock and no broker, so a test can give it any market.
func Assemble(now time.Time, sessions []marketcal.Session, src Sources) (*rpc.MarketReadResult, error) {
	session, prior, state, ok := Sessions(sessions, now)
	if !ok {
		return nil, fmt.Errorf("US equity session calendar unavailable for %s", now.UTC().Format(time.DateOnly))
	}
	out := &rpc.MarketReadResult{AsOf: now, Thresholds: readThresholds(), Tags: []rpc.MarketReadTag{},
		Session: rpc.MarketReadSession{Date: session.Date, State: state, Open: session.Open.UTC(), Close: session.Close.UTC()}}
	var priors []marketcal.Session
	for _, candidate := range sessions {
		if candidate.Date < session.Date {
			priors = append(priors, candidate)
		}
	}
	in := readTagInputs{State: state}

	// Index.
	index := &rpc.MarketReadIndex{Symbol: "SPX", Bars: []rpc.MarketReadBar{}}
	if bar := DailyBar(src.SPXDaily, "SPX", prior.Date); bar != nil && bar.High != nil && bar.Low != nil {
		index.Prior = &rpc.MarketReadPrior{Date: prior.Date, High: *bar.High, Low: *bar.Low, Close: bar.Value}
	} else {
		index.PriorUnavailable = "SPX daily bar of " + prior.Date + " unavailable"
	}
	indexStale := false
	if fetched, stale, reason := intradaySeries(src.SPXIntraday, "SPX", state, now); reason != "" {
		index.BarsUnavailable = reason
	} else {
		// Late bars still draw the line; they draw no tags.
		index.Bars, index.BarsAsOf, index.BarsStale, indexStale = readBars(src.SPXIntraday.Points, session, fetched), fetched, stale, stale
		if stale {
			index.BarsStaleReason = staleReason
		}
	}
	index.Last, index.LastAt, index.LastSource, index.LastUnavailable = quoteLast(src.SPXQuote, state, session, prior)
	if index.Last == nil && len(index.Bars) > 0 {
		last := index.Bars[len(index.Bars)-1]
		index.Last, index.LastAt, index.LastSource, index.LastUnavailable = new(last.Close), last.At.Add(readBar), "bar", ""
	}
	switch {
	case state == rpc.MarketReadPre:
		// Before the open the index has no position of today, whatever its last
		// price; the position the futures imply is in indicated.
		index.PositionUnavailable = "the session has not opened"
	case index.Prior == nil:
		index.PositionUnavailable = "prior session range unavailable"
	case index.Last == nil:
		index.PositionUnavailable = "current price unavailable"
	case *index.Last > index.Prior.High:
		index.Position = "above_prior_high"
	case *index.Last < index.Prior.Low:
		index.Position = "below_prior_low"
	default:
		index.Position = "inside"
	}
	if fetched, stale, reason := intradaySeries(src.SPYIntraday, "SPY", state, now); reason != "" {
		index.VolumeUnavailable = reason
	} else {
		index.Volume = readVolume(src.SPYIntraday.Points, session, priors, fetched)
		index.Volume.BarsAsOf, index.Volume.BarsStale = fetched, stale
		if stale {
			index.Volume.BarsStaleReason = staleReason
		} else {
			in.Volume = index.Volume
		}
	}
	out.Index = index
	in.Prior, in.IndexBars, in.IndexStale = index.Prior, index.Bars, indexStale
	if first := FirstBar(src.SPXIntraday, "SPX", session); first != nil && len(index.Bars) > 0 && index.Bars[0].At.Equal(session.Open) {
		in.SessionOpen = new(first.Open)
	}

	// VIX.
	vix := &rpc.MarketReadVIX{Line: readVIXLine, Bars: []rpc.MarketReadVIXBar{}}
	vix.Last, vix.LastAt, vix.LastSource, vix.LastUnavailable = quoteLast(src.VIXQuote, state, session, prior)
	if src.VIXQuote != nil && charthistory.IsFinitePrice(src.VIXQuote.Close) {
		vix.PriorClose = new(src.VIXQuote.Close)
	} else {
		vix.PriorCloseUnavailable = "VIX previous close not quoted"
	}
	if fetched, stale, reason := intradaySeries(src.VIXIntraday, "VIX", state, now); reason != "" {
		vix.BarsUnavailable = reason
	} else {
		for _, b := range readBars(src.VIXIntraday.Points, session, fetched) {
			vix.Bars = append(vix.Bars, rpc.MarketReadVIXBar{At: b.At, Close: b.Close})
		}
		vix.BarsAsOf, vix.BarsStale, in.VIXStale = fetched, stale, stale
		if stale {
			vix.BarsStaleReason = staleReason
		}
	}
	if vix.Last == nil && len(vix.Bars) > 0 {
		last := vix.Bars[len(vix.Bars)-1]
		vix.Last, vix.LastAt, vix.LastSource, vix.LastUnavailable = new(last.Close), last.At.Add(readBar), "bar", ""
	}
	if vix.Last != nil {
		vix.Position = "below_line"
		if *vix.Last > readVIXLine {
			vix.Position = "above_line"
		}
		if vix.PriorClose != nil {
			vix.ChangePct = charthistory.FiniteOrNil(100 * (*vix.Last / *vix.PriorClose - 1))
		}
	}
	out.VIX = vix
	in.VIXBars, in.VIXPriorClose = vix.Bars, vix.PriorClose

	// Leaders.
	leaders := &rpc.MarketReadLeaders{Method: markettape.LeaderMethod + ", one share line per company", Rows: []rpc.MarketReadLeader{}}
	for _, l := range src.Leaders {
		leaders.Rows = append(leaders.Rows, leaderRow(l, state, session, prior))
	}
	leaders.GappedUp, leaders.HoldingGapUp = readLeaderCounts(leaders.Rows)
	leaders.GappedDown, leaders.HoldingGapDown, _ = readLeaderDownCounts(leaders.Rows)
	_, leaders.BelowPriorLow = readLeaderBelowPriorLow(leaders.Rows)
	out.Leaders = leaders
	in.Leaders = leaders.Rows
	out.Held = heldBlock(now, state, session, prior, src, leaders.Rows)

	out.Tags, out.TagEvents = readTags(in)
	out.Indications = []rpc.MarketReadIndication{}
	switch state {
	case rpc.MarketReadPre:
		out.Indicated = indicate(now, index.Prior, src, leaders.Rows)
		out.Indications = readIndications(out.Indicated, index.Prior)
		out.RelativeUnavailable = "before the open the Nasdaq is read in indicated"
	case rpc.MarketReadOpen:
		out.Relative = relate(index, src, state, session, prior)
		if tag := readRelativeTag(out.Relative); tag != nil {
			out.Tags = append(out.Tags, *tag)
		}
	default:
		out.RelativeUnavailable = "the session has closed; the Nasdaq beside the S&P 500 is read while it is open"
	}
	return out, nil
}

// leaderRow reads one company against its opening gap: its prior
// close and low, its open, its last and its state.
func leaderRow(l LeaderSource, state string, session, prior marketcal.Session) rpc.MarketReadLeader {
	row := rpc.MarketReadLeader{Symbol: l.Symbol}
	if bar := DailyBar(l.Daily, l.Symbol, prior.Date); bar != nil {
		row.PriorClose, row.PriorCloseSource = new(bar.Value), "daily_bar"
		if bar.Low != nil {
			row.PriorLow = new(*bar.Low)
		}
	} else if state != rpc.MarketReadClosed && l.Quote != nil && charthistory.IsFinitePrice(l.Quote.Close) {
		// Before and during the session the quote's previous close is the
		// prior session's close. After the close it can already name
		// today's, so it stands in only until then. The prior low has no
		// such stand-in.
		row.PriorClose, row.PriorCloseSource = new(l.Quote.Close), "quote_previous_close"
	}
	var lastSource string
	row.Last, row.LastAt, lastSource, _ = quoteLast(l.Quote, state, session, prior)
	if state == rpc.MarketReadPre {
		indicatedGap(&row, lastSource)
	}
	closing := DailyBar(l.Daily, l.Symbol, session.Date)
	if state == rpc.MarketReadClosed {
		// A closed session is read at its close, never at a later print.
		row.Last, row.LastAt = nil, time.Time{}
		if closing != nil {
			row.Last, row.LastAt = new(closing.Value), session.Close.UTC()
		}
	}
	if state == rpc.MarketReadClosed && closing != nil && closing.Open != nil && charthistory.IsFinitePrice(*closing.Open) {
		row.Open, row.OpenSource = new(*closing.Open), "daily_bar"
	} else if state != rpc.MarketReadPre {
		// Before the open the opening tick still names the last session.
		if l.Quote != nil && charthistory.IsFinitePrice(l.Quote.Open) {
			row.Open, row.OpenSource = new(l.Quote.Open), "session_open"
		} else if first := FirstBar(l.Intraday, l.Symbol, session); first != nil {
			row.Open, row.OpenSource = new(first.Open), "first_bar"
		} else {
			row.StateUnavailable = "session open not quoted and no intraday bar retained"
		}
	}
	switch {
	case state == rpc.MarketReadPre:
		row.StateUnavailable = "the session has not opened"
	case state == rpc.MarketReadClosed && closing == nil:
		row.StateUnavailable = "the session's close is not yet in the daily bars"
	default:
		readLeaderState(&row)
	}
	switch {
	case row.PriorClose == nil:
		row.ChangeUnavailable = "prior close unavailable"
	case row.Last == nil && state == rpc.MarketReadClosed:
		row.ChangeUnavailable = "the session's close is not yet in the daily bars"
	case row.Last == nil:
		row.ChangeUnavailable = "current price unavailable"
	case state == rpc.MarketReadPre && lastSource == "prior_close":
		row.ChangeUnavailable = "no pre-market trade today: the price is the prior session's"
	default:
		row.ChangePct = charthistory.FiniteOrNil(100 * (*row.Last / *row.PriorClose - 1))
		if row.ChangePct == nil {
			row.ChangeUnavailable = "change could not be measured"
		}
	}
	return row
}

// indicatedGap sets a leader's pre-market price against its prior
// close, or says why there is none. A price of the prior session (its close,
// or its last print timed before the session's day) indicates nothing about
// today.
func indicatedGap(row *rpc.MarketReadLeader, lastSource string) {
	switch {
	case row.PriorClose == nil:
		row.IndicatedGapUnavailable = "prior close unavailable"
	case row.Last == nil:
		row.IndicatedGapUnavailable = "no pre-market price"
	case lastSource == "prior_close":
		row.IndicatedGapUnavailable = "no pre-market trade today: the price is the prior session's"
	default:
		row.IndicatedGapPct = charthistory.FiniteOrNil(100 * (*row.Last / *row.PriorClose - 1))
		if row.IndicatedGapPct == nil {
			row.IndicatedGapUnavailable = "indicated gap could not be measured"
		}
	}
}

// frontFuture is one front future's last price against its prior close,
// or why it has none.
func frontFuture(f *FutureSource, root string) (*rpc.MarketReadIndicatedFuture, string) {
	if f == nil {
		return nil, root + " front future not quoted"
	}
	last := f.Quote.Last
	if !charthistory.IsFinitePrice(last) {
		last = f.Quote.Mark
	}
	if !charthistory.IsFinitePrice(last) {
		return nil, root + " front future quote has no price"
	}
	if !charthistory.IsFinitePrice(f.Quote.Close) {
		return nil, root + " front future previous close not quoted"
	}
	change := charthistory.FiniteOrNil(100 * (last/f.Quote.Close - 1))
	if change == nil {
		return nil, root + " front future change could not be measured"
	}
	source := root + " front future"
	if f.Contract != "" {
		source += " " + f.Contract
	}
	at := f.Quote.TradeAt
	if at.IsZero() {
		at = f.Quote.ObservedAt
	}
	return &rpc.MarketReadIndicatedFuture{Source: source, Last: last, LastAt: at, PriorClose: f.Quote.Close, ChangePct: *change}, ""
}

// indicate measures what the pre-market prices indicate for the
// open: the S&P 500 future's change applied to the index's prior close, the
// Nasdaq future beside it, and the leaders by their indicated gaps.
func indicate(now time.Time, prior *rpc.MarketReadPrior, src Sources, rows []rpc.MarketReadLeader) *rpc.MarketReadIndicated {
	ind := &rpc.MarketReadIndicated{AsOf: now}
	if es, reason := frontFuture(src.ES, "ES"); reason != "" {
		ind.IndexUnavailable = reason
	} else {
		x := &rpc.MarketReadIndicatedIndex{Source: es.Source, Last: es.Last, LastAt: es.LastAt, PriorClose: es.PriorClose, ChangePct: es.ChangePct}
		if prior == nil {
			x.ImpliedUnavailable = "SPX prior session range unavailable"
		} else {
			level := prior.Close * (1 + es.ChangePct/100)
			x.ImpliedLevel = &level
			switch {
			case level > prior.High:
				x.ImpliedPosition = "above_prior_high"
			case level < prior.Low:
				x.ImpliedPosition = "below_prior_low"
			default:
				x.ImpliedPosition = "inside"
			}
		}
		ind.Index = x
	}
	ind.Nasdaq, ind.NasdaqUnavailable = frontFuture(src.NQ, "NQ")
	l := &rpc.MarketReadIndicatedLeaders{}
	for _, row := range rows {
		if row.IndicatedGapPct == nil || row.Last == nil {
			continue
		}
		l.Quoted++
		switch gap := *row.IndicatedGapPct; {
		case gap >= readGapMinPct:
			l.Up++
		case gap <= -readGapMinPct:
			l.Down++
		default:
			l.Flat++
		}
		if row.PriorLow != nil {
			switch last, low := *row.Last, *row.PriorLow; {
			case last < low:
				l.BelowPriorLow++
			case last <= low*(1+readNearLowPct/100):
				l.NearPriorLow++
			}
		}
	}
	if l.Quoted == 0 {
		ind.LeadersUnavailable = "no leader has a pre-market price"
	} else {
		ind.Leaders = l
	}
	return ind
}

// nasdaqLine is the Nasdaq 100's day change from the index's look,
// or from QQQ's when the index did not quote, or why neither serves.
func nasdaqLine(ndx, qqq *broker.BriefQuote, state string, session, prior marketcal.Session) (*rpc.MarketReadRelativeLine, string) {
	for _, c := range []struct {
		q              *broker.BriefQuote
		symbol, source string
	}{{ndx, "NDX", "NDX index"}, {qqq, "QQQ", "QQQ ETF, the index did not quote"}} {
		last, at, _, reason := quoteLast(c.q, state, session, prior)
		if reason != "" || !charthistory.IsFinitePrice(c.q.Close) {
			continue
		}
		change := charthistory.FiniteOrNil(100 * (*last/c.q.Close - 1))
		if change == nil {
			continue
		}
		return &rpc.MarketReadRelativeLine{Symbol: c.symbol, Source: c.source, Last: *last, LastAt: at, PriorClose: c.q.Close, ChangePct: *change}, ""
	}
	return nil, "neither the Nasdaq 100 index nor QQQ quoted a price and a previous close"
}

// relate sets the Nasdaq 100 beside the S&P 500 by their day
// changes, each from its own prior close.
func relate(index *rpc.MarketReadIndex, src Sources, state string, session, prior marketcal.Session) *rpc.MarketReadRelative {
	rel := &rpc.MarketReadRelative{}
	rel.Nasdaq, rel.NasdaqUnavailable = nasdaqLine(src.NDXQuote, src.QQQQuote, state, session, prior)
	var priorClose *float64
	switch {
	case index.Prior != nil:
		priorClose = new(index.Prior.Close)
	case src.SPXQuote != nil && charthistory.IsFinitePrice(src.SPXQuote.Close):
		priorClose = new(src.SPXQuote.Close)
	}
	switch {
	case index.Last == nil:
		rel.SP500ChangeUnavailable = "SPX current price unavailable"
	case priorClose == nil:
		rel.SP500ChangeUnavailable = "SPX prior close unavailable"
	default:
		rel.SP500ChangePct = charthistory.FiniteOrNil(100 * (*index.Last / *priorClose - 1))
		if rel.SP500ChangePct == nil {
			rel.SP500ChangeUnavailable = "SPX change could not be measured"
		}
	}
	if rel.Nasdaq != nil && rel.SP500ChangePct != nil {
		rel.SpreadPct = new(rel.Nasdaq.ChangePct - *rel.SP500ChangePct)
	} else {
		rel.SpreadUnavailable = "both day changes are needed"
	}
	return rel
}
