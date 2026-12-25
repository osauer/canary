// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import "strings"

// VenueMarket is the calendar of the exchange IBKR names by a venue code;
// false for a venue without a calendar here.
func VenueMarket(venue string) (Market, bool) {
	switch strings.ToUpper(strings.TrimSpace(venue)) {
	case "NYSE", "NASDAQ", "ISLAND", "ARCA", "AMEX", "BATS", "IEX", "EDGEA", "EDGX":
		return MarketUSEquity, true
	case "IBIS", "IBIS2", "XETRA":
		return MarketDEXetra, true
	case "LSE", "LSEETF":
		return MarketUKLSE, true
	case "TSEJ":
		return MarketJPTSE, true
	case "SEHK":
		return MarketHKHKEX, true
	case "SGX":
		return MarketSGSGX, true
	case "ASX", "CHIXAU":
		return MarketAUASX, true
	case "SEHKNTL", "SEHKSZSE", "SEHKSTAR", "CHINEXT":
		return MarketCNAShares, true
	default:
		return "", false
	}
}

// ListingMarket is VenueMarket with the contract currency as the fallback
// for a row IBKR reports without a listing venue, as option rows often are.
// Tokyo is TSEJ in IBKR's naming; TSE is Toronto and stays on the US default
// like every venue without a calendar.
func ListingMarket(primaryExch, exchange, currency string) Market {
	for _, venue := range []string{primaryExch, exchange} {
		if market, ok := VenueMarket(venue); ok {
			return market
		}
	}
	switch strings.ToUpper(strings.TrimSpace(currency)) {
	case "HKD":
		return MarketHKHKEX
	case "SGD":
		return MarketSGSGX
	case "JPY":
		return MarketJPTSE
	case "AUD":
		return MarketAUASX
	case "CNH", "CNY":
		return MarketCNAShares
	}
	return MarketUSEquity
}
