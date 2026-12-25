// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quoterow

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/quotecache"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// FillTicks projects the connector's current tick cache onto the
// Quote wire shape. Pointer fields preserve the nil-vs-zero contract: absent
// ticks stay nil, genuine positive gateway values are surfaced.
func FillTicks(q *rpc.Quote, d *ibkrlib.MarketData) {
	if q == nil || d == nil {
		return
	}
	q.Bid = ibkrpoll.Positive(d.Bid)
	q.Ask = ibkrpoll.Positive(d.Ask)
	q.Last = ibkrpoll.Positive(d.Last)
	q.Mark = ibkrpoll.Positive(d.MarkPrice)
	q.PrevClose = ibkrpoll.Positive(d.Close)
	q.DayOpen = ibkrpoll.Positive(d.Open)
	q.DayHigh = ibkrpoll.Positive(d.High)
	q.DayLow = ibkrpoll.Positive(d.Low)
	q.Week52High = ibkrpoll.Positive(d.Week52High)
	q.Week52Low = ibkrpoll.Positive(d.Week52Low)
	q.BidSize = ibkrpoll.Positive(d.BidSize)
	q.AskSize = ibkrpoll.Positive(d.AskSize)
	q.Volume = ibkrpoll.Positive(d.Volume)
	q.AvgVolume = ibkrpoll.Positive(d.AvgVolume)
	if d.IV > 0 {
		v := d.IV
		q.IV = &v
		q.IVStatus = "model"
	}
	q.TradeAt = d.LastTradeTime
	for _, at := range []time.Time{d.BidAt, d.AskAt, d.LastAt, d.MarkAt, d.CloseAt} {
		if at.After(q.ReceivedAt) {
			q.ReceivedAt = at
		}
	}
	if !d.LastTradeTime.IsZero() {
		q.PriceAt = d.LastTradeTime
		q.QuotePriceAt = d.LastTradeTime
	}
}

// LabelCurrency puts a stock quote under the currency its prices are
// in. A bare symbol defaults to USD, but the read follows a held listing to
// its own exchange and currency (ibkr routeListingForRead), so a Hong Kong
// holding quoted as "1299" prices in HKD. The subscription knows; the label
// follows it. The order path keeps its exact contract and does not call this.
func LabelCurrency(q *rpc.Quote, d *ibkrlib.MarketData) {
	if q == nil || d == nil {
		return
	}
	if ccy := strings.ToUpper(strings.TrimSpace(d.Currency)); ccy != "" {
		q.Contract.Currency = ccy
	}
}

// KeyOf is the cache key of the listing a quote names.
func KeyOf(q *rpc.Quote) quotecache.ContractKey {
	if q == nil {
		return quotecache.ContractKey{}
	}
	symbol := strings.ToUpper(strings.TrimSpace(q.Contract.Symbol))
	if symbol == "" {
		symbol = strings.ToUpper(strings.TrimSpace(q.Symbol))
	}
	return quotecache.ContractKey{
		Symbol:   symbol,
		Market:   strings.ToLower(strings.TrimSpace(q.Contract.Market)),
		Exchange: strings.ToUpper(strings.TrimSpace(q.Contract.Exchange)),
		Primary:  strings.ToUpper(strings.TrimSpace(q.Contract.PrimaryExch)),
		Currency: strings.ToUpper(strings.TrimSpace(q.Contract.Currency)),
	}
}

// FillLiquidity copies a listing's measured volume onto its quote.
func FillLiquidity(q *rpc.Quote, e quotecache.Liquidity) {
	if q == nil {
		return
	}
	q.LiquidityStatus = e.Status
	q.LiquiditySource = e.Source
	q.LiquiditySampleDays = e.SampleDays
	q.LiquidityAsOf = e.AsOf
	q.AvgVolume20D = ibkrpoll.Positive(e.AvgVolume)
	q.AvgDollarVolume20D = ibkrpoll.Positive(e.AvgDollarVolume)
}

// DataTypeName is the wire name of the gateway's market-data type, given which
// prices arrived: a quote that rests on a close alone is frozen.
func DataTypeName(notice int, hasCurrentPrice, hasFallbackPrice bool) string {
	dt := ibkrpoll.DataTypeName(notice)
	if hasCurrentPrice {
		if dt != "" {
			return dt
		}
		return rpc.MarketDataUnknown
	}
	if hasFallbackPrice {
		switch dt {
		case rpc.MarketDataDelayed, rpc.MarketDataDelayedFrozen:
			return dt
		default:
			return rpc.MarketDataFrozen
		}
	}
	return dt
}
