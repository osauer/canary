// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"context"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Spot is the underlying price a chain is laid out around, and its source.
type Spot struct {
	Price    float64
	DataType string
	FeedType string
	Source   string
	AsOf     time.Time
}

// spotFromTicks resolves a brief look to a spot: last, mid, bid, ask, mark, then
// the previous close.
func spotFromTicks(t quotes.Ticks, asOf time.Time) Spot {
	dataType := t.DataType
	if dataType == "" {
		dataType = rpc.MarketDataLive
	}
	switch {
	case t.Last > 0:
		return Spot{Price: t.Last, DataType: dataType, Source: "last", AsOf: asOf}
	case t.Bid > 0 && t.Ask > 0:
		return Spot{Price: (t.Bid + t.Ask) / 2, DataType: dataType, Source: "mid", AsOf: asOf}
	case t.Bid > 0:
		return Spot{Price: t.Bid, DataType: dataType, Source: "bid", AsOf: asOf}
	case t.Ask > 0:
		return Spot{Price: t.Ask, DataType: dataType, Source: "ask", AsOf: asOf}
	case t.Mark > 0:
		return Spot{Price: t.Mark, DataType: dataType, Source: "mark", AsOf: asOf}
	case t.Close > 0:
		return Spot{Price: t.Close, DataType: rpc.MarketDataPrevClose, FeedType: dataType, Source: "prev_close", AsOf: asOf}
	default:
		return Spot{}
	}
}

// spotFromQuote takes the price a quote selected, with its label.
func spotFromQuote(q *rpc.Quote) Spot {
	if q == nil || q.Price == nil || *q.Price <= 0 {
		return Spot{}
	}
	dataType := q.DataType
	if dataType == "" {
		dataType = rpc.MarketDataLive
	}
	source := q.PriceSource
	if source == "" {
		source = "quote"
	}
	spot := Spot{
		Price:    *q.Price,
		DataType: dataType,
		FeedType: q.FeedType,
		Source:   source,
		AsOf:     q.PriceAt,
	}
	if source == "prev_close" || source == "historical_close" || dataType == rpc.MarketDataPrevClose {
		spot.DataType = rpc.MarketDataPrevClose
		if spot.FeedType == "" && dataType != rpc.MarketDataPrevClose {
			spot.FeedType = dataType
		}
	}
	if spot.AsOf.IsZero() {
		spot.AsOf = q.AsOf
	}
	return spot
}

// historicalSpot is the last daily close, read only while the market is closed.
func historicalSpot(ctx context.Context, c *ibkrlib.Connector, symbol string, timeout time.Duration, now time.Time) (float64, string) {
	if c == nil || !marketClosedAt(marketcal.MarketUSEquity, now) {
		return 0, ""
	}
	if timeout <= 0 || timeout > 5*time.Second {
		timeout = 5 * time.Second
	}
	fallbackCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	bars, err := c.FetchHistoricalDailyBars(fallbackCtx, symbol, 10, 0)
	if err != nil {
		return 0, ""
	}
	return lastClose(bars)
}

func marketClosedAt(market marketcal.Market, at time.Time) bool {
	session, err := marketcal.New().SessionAt(market, at)
	if err != nil || session.State == marketcal.StateUnknown {
		return false
	}
	return !session.IsOpen
}

func lastClose(bars []ibkrlib.HistoricalBar) (float64, string) {
	for _, bar := range slices.Backward(bars) {
		if bar.Close > 0 {
			return bar.Close, rpc.MarketDataFrozen
		}
	}
	return 0, ""
}

// spotWarning says when the chain is laid out around a price that is not live.
func spotWarning(symbol string, spot Spot) []rpc.DataWarning {
	if spot.Price <= 0 {
		return nil
	}
	switch spot.Source {
	case "prev_close", "historical_close":
		return []rpc.DataWarning{{
			Code:     "selected_chain_spot_prev_close",
			Scope:    symbol,
			Severity: "data_quality",
			Message:  "ATM strike selection used the underlying's prior regular-session close.",
			Impact:   "The strike grid is suitable for off-hours inspection, but the ATM anchor is stale.",
			Action:   "Retry during the regular session for a live underlying spot.",
		}}
	default:
		return nil
	}
}
