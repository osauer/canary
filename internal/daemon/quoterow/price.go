// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quoterow

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func isStockLike(q *rpc.Quote) bool {
	if q == nil {
		return false
	}
	secType := strings.ToUpper(strings.TrimSpace(q.Contract.SecType))
	return secType == "" || secType == "STK" || secType == "ETF"
}

// CurrentPrice is the price a quote selects and where it came from.
func CurrentPrice(q *rpc.Quote) (*float64, string) {
	if q == nil {
		return nil, ""
	}
	if q.Price != nil && q.PriceSource != "" {
		return q.Price, q.PriceSource
	}
	if q.QuotePrice != nil {
		return q.QuotePrice, q.QuotePriceSource
	}
	if q.RegularClose != nil {
		return q.RegularClose, "historical_close"
	}
	if q.PrevClose != nil {
		return q.PrevClose, "prev_close"
	}
	return nil, ""
}

func currentQuotePrice(q *rpc.Quote) (*float64, string) {
	if q == nil {
		return nil, ""
	}
	if q.Last != nil {
		return q.Last, "last"
	}
	if q.Mark != nil {
		return q.Mark, "mark"
	}
	if q.Bid != nil && q.Ask != nil {
		v := (*q.Bid + *q.Ask) / 2
		return &v, "mid"
	}
	if q.Bid != nil {
		return q.Bid, "bid"
	}
	if q.Ask != nil {
		return q.Ask, "ask"
	}
	return nil, ""
}

func spreadPercent(q *rpc.Quote) *float64 {
	if q == nil || q.Bid == nil || q.Ask == nil || *q.Bid <= 0 || *q.Ask <= 0 || *q.Ask < *q.Bid {
		return nil
	}
	mid := (*q.Bid + *q.Ask) / 2
	if mid <= 0 {
		return nil
	}
	v := (*q.Ask - *q.Bid) / mid * 100
	return &v
}

func priceTime(q *rpc.Quote, market marketcal.Market) time.Time {
	if q == nil || q.Price == nil {
		return time.Time{}
	}
	return priceTimeForSource(q, q.PriceSource, q.Price, market)
}

func priceTimeForSource(q *rpc.Quote, source string, price *float64, market marketcal.Market) time.Time {
	if q == nil || price == nil {
		return time.Time{}
	}
	if HasDelayedFeed(q) {
		switch source {
		case "last":
			return q.TradeAt
		case "historical_close":
			return q.RegularCloseAt
		case "prev_close":
			return previousClose(market, q.AsOf)
		default:
			return time.Time{}
		}
	}

	switch source {
	case "last":
		if tickTimeUsable(q, price, q.PriceAt, market) {
			return q.PriceAt
		}
	case "mark":
		if tickTimeUsable(q, price, q.PriceAt, market) {
			return q.PriceAt
		}
	case "mid", "bid", "ask":
		if !q.AsOf.IsZero() {
			return q.AsOf
		}
	case "prev_close":
		if t := previousClose(market, q.AsOf); !t.IsZero() {
			return t
		}
	case "historical_close":
		if !q.RegularCloseAt.IsZero() {
			return q.RegularCloseAt
		}
	}
	if !q.AsOf.IsZero() {
		return q.AsOf
	}
	return time.Now()
}

func tickTimeUsable(q *rpc.Quote, price *float64, tickAt time.Time, market marketcal.Market) bool {
	if q == nil || price == nil || tickAt.IsZero() {
		return false
	}
	if q.RegularClose != nil && !q.RegularCloseAt.IsZero() && tickAt.Equal(q.RegularCloseAt) && !floatClose(*price, *q.RegularClose) {
		return false
	}
	session := sessionFor(q, market)
	if session == nil || session.Timezone == "" {
		return true
	}
	if q.RegularClose != nil && pricedBeforeSession(&rpc.Quote{PriceAt: tickAt}, *session) && !floatClose(*price, *q.RegularClose) {
		return false
	}
	return true
}

func floatClose(a, b float64) bool {
	return math.Abs(a-b) < 0.005
}

// PriceAsOfLabel says in the market's own zone when the selected price is from.
func PriceAsOfLabel(q *rpc.Quote, market marketcal.Market) string {
	if q == nil || q.PriceAt.IsZero() {
		return ""
	}
	return AsOfLabel(q, market, q.PriceAt, q.PriceSource, q.DataType)
}

// AsOfLabel says in the market's own zone when a price is from.
func AsOfLabel(q *rpc.Quote, market marketcal.Market, at time.Time, source, dataType string) string {
	if q == nil || at.IsZero() {
		return ""
	}
	loc := marketLocation(q, market)
	t := at
	if loc != nil {
		t = t.In(loc)
	}
	label := "As of"
	if source == "prev_close" || source == "historical_close" || dataType == rpc.MarketDataPrevClose {
		label = "At close"
	} else if dataType == rpc.MarketDataDelayedFrozen {
		if marketIsOpen(q, market) {
			label = "Delayed frozen"
		}
	} else if dataType == rpc.MarketDataFrozen {
		if marketIsOpen(q, market) {
			label = "Frozen"
		}
	} else if dataType == rpc.MarketDataDelayed {
		label = "Delayed"
	}
	return fmt.Sprintf("%s: %s", label, t.Format("Jan 2 at 03:04:05 PM MST"))
}

func marketLocation(q *rpc.Quote, market marketcal.Market) *time.Location {
	if q != nil && q.SessionContext != nil && q.SessionContext.Timezone != "" {
		if loc, err := time.LoadLocation(q.SessionContext.Timezone); err == nil {
			return loc
		}
	}
	at := time.Now()
	if q != nil && !q.AsOf.IsZero() {
		at = q.AsOf
	}
	session, err := marketcal.New().SessionAt(market, at)
	if err != nil || session.Timezone == "" {
		return nil
	}
	loc, err := time.LoadLocation(session.Timezone)
	if err != nil {
		return nil
	}
	return loc
}

// changeFrom returns (change, change_pct) pointers given a current
// price and prevClose. Both stay nil unless price and prevClose are present
// and prevClose is strictly positive — no fabrication, no divide-by-zero.
// Centralised here so quote, watchlist, scan, and position callers share
// one formula.
func changeFrom(price, prevClose *float64) (*float64, *float64) {
	if price == nil || prevClose == nil || *prevClose <= 0 {
		return nil, nil
	}
	chg := *price - *prevClose
	pct := chg / *prevClose * 100
	return &chg, &pct
}
