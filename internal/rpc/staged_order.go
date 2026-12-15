// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"strconv"
	"strings"
)

// IsOption reports whether the staged order is for one option contract.
func (o StagedOrder) IsOption() bool { return strings.EqualFold(strings.TrimSpace(o.SecType), "OPT") }

// ContractLabel names the staged contract as a person finds it in TWS: the
// symbol for a stock, "AAA 2030-01-18 100 C" for an option, with its trading
// class when that differs from the underlying (SPXW beside SPX).
func (o StagedOrder) ContractLabel() string {
	if !o.IsOption() {
		return o.Symbol
	}
	return OptionContractLabel(o.Symbol, o.Expiry, o.Strike, o.Right, o.TradingClass)
}

// OptionContractLabel is ContractLabel for an option's fields: the
// underlying, the expiry (YYYYMMDD, shown YYYY-MM-DD), the strike and the
// right.
func OptionContractLabel(symbol, expiry string, strike float64, right, tradingClass string) string {
	if len(expiry) == 8 {
		expiry = expiry[:4] + "-" + expiry[4:6] + "-" + expiry[6:]
	}
	label := strings.Join([]string{symbol, expiry, strconv.FormatFloat(strike, 'f', -1, 64), strings.ToUpper(strings.TrimSpace(right))}, " ")
	if tc := strings.TrimSpace(tradingClass); tc != "" && !strings.EqualFold(tc, symbol) {
		label += " (" + tc + ")"
	}
	return label
}
