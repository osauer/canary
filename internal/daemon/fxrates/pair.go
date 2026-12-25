// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxrates

import (
	"fmt"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

// majorRank is the conventional major-FX base-currency ordering
// accepted by IBKR's CASH/IDEALPRO contracts. The lower-ranked currency is
// the wire symbol and the higher-ranked currency is the wire quote currency.
// Keep this deliberately limited to the same G10-major set accepted by
// pkg/ibkr.FxPair; an unknown pair fails closed instead of guessing a route.
var majorRank = map[string]int{
	"EUR": 0,
	"GBP": 1,
	"AUD": 2,
	"NZD": 3,
	"USD": 4,
	"CAD": 5,
	"CHF": 6,
	"JPY": 7,
}

// IsMajor reports whether the major pairs name currency.
func IsMajor(currency string) bool {
	_, ok := majorRank[currency]
	return ok
}

// MajorPair is the pair IDEALPRO lists for two majors, whichever
// comes first; inverted means baseCurrency is the pair's own base.
func MajorPair(contractCurrency, baseCurrency string) (rpc.ContractParams, bool, error) {
	contractCurrency = strings.ToUpper(strings.TrimSpace(contractCurrency))
	baseCurrency = strings.ToUpper(strings.TrimSpace(baseCurrency))
	contractRank, contractOK := majorRank[contractCurrency]
	baseRank, baseOK := majorRank[baseCurrency]
	if !contractOK || !baseOK || contractCurrency == baseCurrency {
		return rpc.ContractParams{}, false, fmt.Errorf("unsupported major-currency pair")
	}
	inverted := contractRank > baseRank
	symbol, currency := contractCurrency, baseCurrency
	if inverted {
		symbol, currency = baseCurrency, contractCurrency
	}
	return rpc.ContractParams{
		Symbol: symbol, SecType: "CASH", Exchange: "IDEALPRO",
		PrimaryExch: "IDEALPRO", Currency: currency,
	}, inverted, nil
}

// readPairs are the HKD and SGD pairs a rate is read from, as IDEALPRO
// lists them (read live, each direction of HKD and SGD against the majors and
// each other; every other pair drew code 200, NZD and CHF against both, CAD
// against SGD). They price an order against its cap. They are not pairs
// Canary converts: that stays MajorPair.
var readPairs = map[string]struct{}{
	"EUR.HKD": {}, "GBP.HKD": {}, "AUD.HKD": {}, "USD.HKD": {}, "CAD.HKD": {}, "HKD.JPY": {},
	"EUR.SGD": {}, "GBP.SGD": {}, "AUD.SGD": {}, "USD.SGD": {}, "SGD.JPY": {},
	"SGD.HKD": {},
}

// ReadPair is the pair whose quote prices an order in
// contractCurrency for an account in baseCurrency: a major pair, or a listed HKD
// or SGD pair. inverted means baseCurrency is the pair's own base, as in
// MajorPair. A pair the broker does not list is refused here,
// before any request.
func ReadPair(contractCurrency, baseCurrency string) (rpc.ContractParams, bool, error) {
	if contract, inverted, err := MajorPair(contractCurrency, baseCurrency); err == nil {
		return contract, inverted, nil
	}
	contractCurrency = strings.ToUpper(strings.TrimSpace(contractCurrency))
	baseCurrency = strings.ToUpper(strings.TrimSpace(baseCurrency))
	pair := func(symbol, currency string) rpc.ContractParams {
		return rpc.ContractParams{Symbol: symbol, SecType: "CASH", Exchange: "IDEALPRO", PrimaryExch: "IDEALPRO", Currency: currency}
	}
	if _, listed := readPairs[contractCurrency+"."+baseCurrency]; listed {
		return pair(contractCurrency, baseCurrency), false, nil
	}
	if _, listed := readPairs[baseCurrency+"."+contractCurrency]; listed {
		return pair(baseCurrency, contractCurrency), true, nil
	}
	return rpc.ContractParams{}, false, fmt.Errorf("the broker lists no currency pair for %s and %s", contractCurrency, baseCurrency)
}
