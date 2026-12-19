// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"strings"

	"github.com/osauer/canary/v4/pkg/canaryrpc"
)

// Broker names on an InstrumentID, as HealthResult.Broker gives them.
const (
	InstrumentBrokerIBKR  = "ibkr"
	InstrumentBrokerOpenD = "opend"
)

// InstrumentID is [canaryrpc.InstrumentID].
type InstrumentID = canaryrpc.InstrumentID

// SameListedSymbol says whether two symbols name one listing under JoinKey's rule.
func SameListedSymbol(a, b string) bool { return joinSymbol(a) == joinSymbol(b) }

func joinSymbol(symbol string) string {
	symbol = strings.ToUpper(strings.TrimSpace(symbol))
	if symbol == "" || strings.Trim(symbol, "0123456789") != "" {
		return symbol
	}
	if trimmed := strings.TrimLeft(symbol, "0"); trimmed != "" {
		return trimmed
	}
	return "0"
}

// venueAliases are the listing venues IBKR names differently from OpenD and the
// exchanges themselves.
var venueAliases = map[string]string{"IBIS": "XETRA", "ISLAND": "NASDAQ", "TSEJ": "TSE"}

// venueMarkets are the route families of the listing venues Canary reads.
var venueMarkets = map[string]string{
	"NASDAQ": "us", "NYSE": "us", "AMEX": "us", "ARCA": "us", "BATS": "us", "PINK": "us",
	"XETRA": "de", "LSE": "uk", "LSEETF": "uk",
	"SEHK": "hk", "SGX": "sg", "SSE": "cn", "SZSE": "cn", "TSE": "jp",
}

// ListingVenue is the venue a row is listed on: its primary listing, else its
// exchange. A smart route names no listing, so it yields nothing rather than a
// venue no other broker would join on.
func ListingVenue(primary, exchange string) string {
	for _, venue := range []string{primary, exchange} {
		venue = strings.ToUpper(strings.TrimSpace(venue))
		if venue == "" || venue == "SMART" {
			continue
		}
		if alias, ok := venueAliases[venue]; ok {
			return alias
		}
		return venue
	}
	return ""
}

// NewInstrumentID builds the identity of a row. Without an id or a listing venue
// it is zero, and the row carries none: a row with an identity always joins.
func NewInstrumentID(broker, id, venue, currency string) InstrumentID {
	if id == "" || venue == "" {
		return InstrumentID{}
	}
	return InstrumentID{Broker: broker, ID: id, Market: venueMarkets[venue], Venue: venue, Currency: currency}
}
