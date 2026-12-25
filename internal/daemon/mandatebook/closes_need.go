// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"

	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// SeriesNeed is one series the book needs: its key, the contract the broker is asked
// for and, for the core's series, the calendar of its listing exchange.
type SeriesNeed struct {
	Key       string
	Contract  rpc.ContractParams
	Market    marketcal.Market
	Ambiguous bool
}

// SeriesLogicalKey is the symbol part of a series key.
//
// A logical symbol is a display/risk-factor key, never a history identity.
// Retain old documents for validated migration, while new requests, attempts
// and documents use an identity-specific key. Missing identity fails closed.
func SeriesLogicalKey(key string) string {
	key, _, _ = strings.Cut(key, "@")
	return key
}

// BindNeed normalises need's contract and keys the need by its identity.
func BindNeed(need SeriesNeed) SeriesNeed {
	c := need.Contract
	c.Symbol, c.Currency = wording.Code(c.Symbol), wording.Code(c.Currency)
	c.SecType = strings.ToUpper(strings.TrimSpace(c.SecType))
	if c.SecType == "ETF" {
		c.SecType = "STK"
	}
	c.Exchange = strings.ToUpper(strings.TrimSpace(c.Exchange))
	c.PrimaryExch = strings.ToUpper(strings.TrimSpace(c.PrimaryExch))
	need.Contract = c
	market := need.Market
	if market == "" {
		market = marketcal.MarketUSEquity
	}
	raw, _ := json.Marshal(struct {
		ConID                                            int `json:"con_id"`
		Symbol, SecType, Currency, Exchange, PrimaryExch string
		Market                                           marketcal.Market
	}{c.ConID, c.Symbol, c.SecType, c.Currency, c.Exchange, c.PrimaryExch, market})
	sum := sha256.Sum256(raw)
	need.Key = SeriesLogicalKey(need.Key) + "@" + hex.EncodeToString(sum[:])
	return need
}

// ContractMatches reports whether the contract an answer names is the one
// wanted. An identity want leaves open is not proven and does not match.
func ContractMatches(actual, want rpc.ContractParams) bool {
	secType := func(v string) string {
		v = strings.ToUpper(strings.TrimSpace(v))
		if v == "ETF" {
			return "STK"
		}
		return v
	}
	if wording.Code(want.Symbol) == "" || wording.Code(want.Currency) == "" || secType(want.SecType) == "" ||
		wording.Code(actual.Symbol) != wording.Code(want.Symbol) || wording.Code(actual.Currency) != wording.Code(want.Currency) || secType(actual.SecType) != secType(want.SecType) {
		return false
	}
	if want.ConID > 0 && actual.ConID != want.ConID {
		return false
	}
	if venue := strings.TrimSpace(want.PrimaryExch); venue != "" {
		actualVenue := actual.PrimaryExch
		if actualVenue == "" && !strings.EqualFold(actual.Exchange, "SMART") {
			actualVenue = actual.Exchange
		}
		if !strings.EqualFold(strings.TrimSpace(actualVenue), venue) {
			return false
		}
	}
	return true
}

// ContractsConflict reports two contracts that cannot be one line.
func ContractsConflict(a, b rpc.ContractParams) bool {
	if !strings.EqualFold(a.Symbol, b.Symbol) || !strings.EqualFold(a.Currency, b.Currency) || !strings.EqualFold(a.SecType, b.SecType) {
		return true
	}
	if a.ConID > 0 && b.ConID > 0 && a.ConID != b.ConID {
		return true
	}
	return a.PrimaryExch != "" && b.PrimaryExch != "" && !strings.EqualFold(a.PrimaryExch, b.PrimaryExch)
}

// seriesMatches reports whether series is need's, on need's calendar.
func seriesMatches(series *CloseSeries, need SeriesNeed) bool {
	if series == nil || need.Ambiguous || !ContractMatches(series.Contract, need.Contract) {
		return false
	}
	// Generic book needs do not declare a listing calendar. A matching
	// retained contract can carry its own; strategy needs pin theirs explicitly.
	return need.Market == "" || SeriesMarket(series) == need.Market
}

// IndexSeriesNeed is the index proxy's series, which every book reads.
func IndexSeriesNeed() SeriesNeed {
	return SeriesNeed{Key: "u:" + mandate.IndexSymbol, Contract: rpc.ContractParams{Symbol: mandate.IndexSymbol, SecType: "STK", Currency: "USD", Exchange: "SMART", PrimaryExch: "ARCA"}}
}
