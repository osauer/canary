// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"strconv"
	"strings"
)

// IsOption reports whether the staged order is for one option contract.
func (o StagedOrder) IsOption() bool { return strings.EqualFold(strings.TrimSpace(o.SecType), "OPT") }

// IsRoll reports whether the staged order moves a held option into a later
// expiry, as one combination. Roll is then nil only in a record an older
// build rewrote.
func (o StagedOrder) IsRoll() bool { return strings.EqualFold(strings.TrimSpace(o.SecType), "BAG") }

// Trades reports whether the staged order buys or sells the contract, on
// either leg of a roll.
func (o StagedOrder) Trades(conID int) bool {
	if conID <= 0 {
		return false
	}
	return o.ConID == conID || o.Roll != nil && (o.Roll.Sell.Contract.ConID == conID || o.Roll.Buy.Contract.ConID == conID)
}

// RollLabel names a roll's two contracts:
// "AAA roll from 2030-01-18 100 C to 2030-06-21 105 C".
func RollLabel(symbol string, r OptionRoll) string {
	leg := func(c ContractParams) string {
		label := OptionContractLabel(symbol, c.Expiry, c.Strike, c.Right, c.TradingClass)
		return strings.TrimPrefix(label, symbol+" ")
	}
	return symbol + " roll from " + leg(r.Sell.Contract) + " to " + leg(r.Buy.Contract)
}

// ContractLabel names the staged contract as a person finds it in TWS: the
// symbol for a stock, "AAA 2030-01-18 100 C" for an option, with its trading
// class when that differs from the underlying (SPXW beside SPX), and both
// contracts for a roll.
func (o StagedOrder) ContractLabel() string {
	if o.IsRoll() {
		if o.Roll == nil {
			return o.Symbol + " roll"
		}
		return RollLabel(o.Symbol, *o.Roll)
	}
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
