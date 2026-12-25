// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefview

import (
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// SessionMarket is the exchange calendar the brief reads its session
// from: the venue holding the largest share of the book's stock and option
// value among the calendars Canary embeds.
func SessionMarket(pos *rpc.PositionsResult) marketcal.Market {
	if pos == nil {
		return marketcal.MarketUSEquity
	}
	weights := map[marketcal.Market]float64{}
	for _, rows := range [][]rpc.PositionView{pos.Stocks, pos.Options} {
		for _, p := range rows {
			if !rpc.PositionQuotesAsStock(p) && !strings.EqualFold(p.SecType, rpc.SecTypeOption) && !strings.EqualFold(p.SecType, "OPT") {
				continue
			}
			weights[marketcal.ListingMarket(p.PrimaryExch, p.Exchange, p.Currency)] += positionWeight(p)
		}
	}
	best, bestWeight := marketcal.MarketUSEquity, weights[marketcal.MarketUSEquity]
	for _, market := range marketcal.AllMarkets() {
		if weight := weights[market]; weight > bestWeight {
			best, bestWeight = market, weight
		}
	}
	return best
}

// positionWeight is the row's absolute value in base currency; the contract
// currency value stands in while the base conversion is unavailable, and a
// row without any value still counts once.
func positionWeight(p rpc.PositionView) float64 {
	if p.MarketValueBase != nil && *p.MarketValueBase != 0 {
		return math.Abs(*p.MarketValueBase)
	}
	if p.MarketValue != 0 {
		return math.Abs(p.MarketValue)
	}
	return 1
}
