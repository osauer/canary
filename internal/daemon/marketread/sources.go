// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketread

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/charthistory"
	"github.com/osauer/canary/v5/internal/daemon/markettape"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Leaders is the market tape's leader basket with one
// share line per company.
func Leaders() []rpc.ContractParams {
	var out []rpc.ContractParams
	for _, c := range markettape.ResearchContracts() {
		if c.SecType != "STK" || c.Symbol == "SPY" || spx.CompanyRepresentative(c.Symbol) != c.Symbol {
			continue
		}
		out = append(out, c)
	}
	return out
}

// Sources is what one read acquired. Each is nil when it could not
// be read.
type Sources struct {
	SPXDaily    *rpc.MarketHistoryResult
	SPXIntraday *rpc.MarketHistoryResult
	// SPYIntraday is the whole retained intraday series, prior sessions
	// included, for the volume baseline.
	SPYIntraday *rpc.MarketHistoryResult
	VIXIntraday *rpc.MarketHistoryResult
	SPXQuote    *broker.BriefQuote
	VIXQuote    *broker.BriefQuote
	Leaders     []LeaderSource
	// ES and NQ are the front index futures, looked at before the open only.
	ES, NQ *FutureSource
	// NDX and QQQ are looked at while the session is open; QQQ stands in
	// when the index does not quote.
	NDXQuote, QQQQuote *broker.BriefQuote
	// Held is one source per held underlying; HeldUnavailable says why there
	// are none and HeldTruncated that the cap cut the list.
	Held            []HeldSource
	HeldUnavailable string
	HeldTruncated   bool
}

// FutureSource is one look at a front future: the dated contract
// it resolved to and its line.
type FutureSource struct {
	Contract string
	Quote    broker.BriefQuote
}

type LeaderSource struct {
	Symbol string
	Quote  *broker.BriefQuote
	Daily  *rpc.MarketHistoryResult
	// Intraday is the company's intraday series when the chart cache already
	// holds it; it is never requested for the read.
	Intraday *rpc.MarketHistoryResult
}

// fetchedAt is when the bars of a history result were read from the
// broker.
func fetchedAt(r *rpc.MarketHistoryResult) time.Time {
	if r.Cache != nil && !r.Cache.FetchedAt.IsZero() {
		return r.Cache.FetchedAt
	}
	return r.AsOf
}

// Intraday checks that r is the intraday series of symbol and
// fresh enough for the session state, and says why not.
func Intraday(r *rpc.MarketHistoryResult, symbol, state string, now time.Time) (time.Time, string) {
	fetched, stale, reason := intradaySeries(r, symbol, state, now)
	if reason == "" && stale {
		reason = staleReason
	}
	return fetched, reason
}

// staleReason says why bars are stale; when they were read is in
// bars_as_of.
var staleReason = fmt.Sprintf("bars not refreshed in the last %d minutes", readStaleAfterMinutes)

// intradaySeries checks that r is the intraday series of symbol,
// saying why not, and reports when it was read and whether that is longer
// ago than the session state allows.
func intradaySeries(r *rpc.MarketHistoryResult, symbol, state string, now time.Time) (fetched time.Time, stale bool, unavailable string) {
	if r == nil || r.Contract.Symbol != symbol || r.Interval != "5 mins" {
		return time.Time{}, false, symbol + " intraday bars unavailable"
	}
	fetched = fetchedAt(r)
	return fetched, state == rpc.MarketReadOpen && now.Sub(fetched) > readStaleAfterMinutes*time.Minute, ""
}

// DailyBar is the regular-session daily bar of date, or nil.
func DailyBar(r *rpc.MarketHistoryResult, symbol, date string) *rpc.MarketHistoryPoint {
	if r == nil || r.Contract.Symbol != symbol || r.Interval != "1 day" || !r.RegularHoursOnly {
		return nil
	}
	for i := range r.Points {
		if r.Points[i].At.UTC().Format(time.DateOnly) == date {
			return &r.Points[i]
		}
	}
	return nil
}

// quoteLast is a quote's price, the last trade or else the broker's
// mark, with its time and what it is, or why there is none. A broker trade
// time is carried as it is. Before the session opens a price equal to the
// previous close is that close and carries the prior session's close time:
// a line opened now delivers the old print with a fresh receipt time. A trade
// timed before the session's New York day is the prior session's last print,
// not a price of today, whatever it differs from the official close by; it
// keeps its real time.
func quoteLast(q *broker.BriefQuote, state string, session, prior marketcal.Session) (*float64, time.Time, string, string) {
	if q == nil {
		return nil, time.Time{}, "", "quote unavailable"
	}
	price := q.Last
	if !charthistory.IsFinitePrice(price) {
		price = q.Mark
	}
	switch {
	case !charthistory.IsFinitePrice(price):
		return nil, time.Time{}, "", "quote has no current price"
	case state == rpc.MarketReadPre && q.Close > 0 && price == q.Close:
		return new(price), prior.Close.UTC(), "prior_close", ""
	case state == rpc.MarketReadPre && !q.TradeAt.IsZero() && q.TradeAt.Before(dayStart(session)):
		return new(price), q.TradeAt, "prior_close", ""
	case !q.TradeAt.IsZero():
		return new(price), q.TradeAt, "trade", ""
	}
	return new(price), q.ObservedAt, "quote", ""
}

// dayStart is midnight in New York of the session's day.
func dayStart(session marketcal.Session) time.Time {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		return session.Open
	}
	open := session.Open.In(loc)
	return time.Date(open.Year(), open.Month(), open.Day(), 0, 0, 0, 0, loc)
}

// FirstBar is the bar that opened the session in a retained
// intraday series, or nil.
func FirstBar(r *rpc.MarketHistoryResult, symbol string, session marketcal.Session) *rpc.MarketReadBar {
	if r == nil || r.Contract.Symbol != symbol || r.Interval != "5 mins" {
		return nil
	}
	for _, p := range r.Points {
		if p.At.Equal(session.Open) && p.Open != nil && charthistory.IsFinitePrice(*p.Open) {
			return &rpc.MarketReadBar{At: p.At, Open: *p.Open, Close: p.Value}
		}
	}
	return nil
}

// HeldSource is what one read acquired for a held underlying.
// A held leader acquires nothing of its own: its row is the leader row's.
type HeldSource struct {
	LeaderSource
	Leader bool
	// Unquoted says why the name is not looked at, when it is not.
	Unquoted string
	// DayHigh and DayLow are the quote's day high and low; zero when not
	// quoted.
	DayHigh, DayLow float64
}

// HeldLine is the freshest line the daemon holds for c's share or
// index line, or nil. A line of another kind (an option on the same
// underlying), another currency or another contract id is not c's.
func HeldLine(keys []string, lines map[string]*broker.Quote, c rpc.ContractParams) *broker.Quote {
	var best *broker.Quote
	for _, key := range keys {
		q := lines[key]
		if q == nil || !lineIs(key, c) || !(charthistory.IsFinitePrice(q.Last) || charthistory.IsFinitePrice(q.MarkPrice)) || !charthistory.IsFinitePrice(q.Close) {
			continue
		}
		if best == nil || q.Timestamp.After(best.Timestamp) {
			best = q
		}
	}
	return best
}

// lineIs reports whether a quote-cache key names c's line. A bare
// symbol is the default US route; a routed key spells symbol, kind,
// exchange, primary exchange, currency, local symbol and trading class, then
// the contract id when it has one.
func lineIs(key string, c rpc.ContractParams) bool {
	if key == c.Symbol {
		return c.SecType == "STK" && c.Currency == "USD"
	}
	parts := strings.Split(key, "|")
	if len(parts) < 7 || parts[0] != c.Symbol || parts[1] != c.SecType || parts[4] != "" && parts[4] != c.Currency {
		return false
	}
	for _, p := range parts[7:] {
		if id, ok := strings.CutPrefix(p, "CONID:"); ok && c.ConID > 0 && id != strconv.Itoa(c.ConID) {
			return false
		}
	}
	return true
}

// LineQuote reads a held line as a brief look would.
func LineQuote(q *broker.Quote) broker.BriefQuote {
	out := broker.BriefQuote{Bid: q.Bid, Ask: q.Ask, Last: q.Last, Mark: q.MarkPrice, Close: q.Close, Open: q.Open, FeedType: q.FeedType, ObservedAt: q.LastPriceTick, TradeAt: q.LastTradeTime}
	if out.ObservedAt.IsZero() {
		out.ObservedAt = q.Timestamp
	}
	return out
}
