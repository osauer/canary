// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefview

import (
	"math"
	"strings"

	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
)

// SessionMarket is the exchange calendar the brief reads its session
// from: the venue holding the largest share of the book's stock and option
// value among the calendars Canary embeds.
func SessionMarket(pos *rpc.PositionsResult) marketcal.Market {
	return briefSessionMarket(pos)
}

// ListingMarket maps a contract's primary exchange, exchange, and currency
// to its exchange calendar.
func ListingMarket(primaryExch, exchange, currency string) marketcal.Market {
	return listingMarket(primaryExch, exchange, currency)
}

// VenueMarket maps an IBKR venue code to a Canary market calendar.
func VenueMarket(venue string) (marketcal.Market, bool) {
	switch strings.ToUpper(strings.TrimSpace(venue)) {
	case "NYSE", "NASDAQ", "ISLAND", "ARCA", "AMEX", "BATS", "IEX", "EDGEA", "EDGX":
		return marketcal.MarketUSEquity, true
	case "IBIS", "IBIS2", "XETRA":
		return marketcal.MarketDEXetra, true
	case "LSE", "LSEETF":
		return marketcal.MarketUKLSE, true
	case "TSEJ":
		return marketcal.MarketJPTSE, true
	case "SEHK":
		return marketcal.MarketHKHKEX, true
	case "SGX":
		return marketcal.MarketSGSGX, true
	case "ASX", "CHIXAU":
		return marketcal.MarketAUASX, true
	case "SEHKNTL", "SEHKSZSE", "SEHKSTAR", "CHINEXT":
		return marketcal.MarketCNAShares, true
	default:
		return "", false
	}
}

func venueMarket(venue string) (marketcal.Market, bool) {
	return VenueMarket(venue)
}

func briefSessionMarket(pos *rpc.PositionsResult) marketcal.Market {
	if pos == nil {
		return marketcal.MarketUSEquity
	}
	weights := map[marketcal.Market]float64{}
	for _, rows := range [][]rpc.PositionView{pos.Stocks, pos.Options} {
		for _, p := range rows {
			if !rpc.PositionQuotesAsStock(p) && !strings.EqualFold(p.SecType, rpc.SecTypeOption) && !strings.EqualFold(p.SecType, "OPT") {
				continue
			}
			weights[listingMarket(p.PrimaryExch, p.Exchange, p.Currency)] += positionWeight(p)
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

// listingMarket is venueMarket with the contract currency as the fallback
// for a row IBKR reports without a listing venue, as option rows often are.
// Tokyo is TSEJ in IBKR's naming; TSE is Toronto and stays on the US default
// like every venue without a calendar.
func listingMarket(primaryExch, exchange, currency string) marketcal.Market {
	for _, venue := range []string{primaryExch, exchange} {
		if market, ok := venueMarket(venue); ok {
			return market
		}
	}
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case "HKD":
		return marketcal.MarketHKHKEX
	case "SGD":
		return marketcal.MarketSGSGX
	case "JPY":
		return marketcal.MarketJPTSE
	case "AUD":
		return marketcal.MarketAUASX
	case "CNH", "CNY":
		return marketcal.MarketCNAShares
	}
	return marketcal.MarketUSEquity
}
