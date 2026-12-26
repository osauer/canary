// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// An order on a held bond carries the name the broker's own row carries, so
// the position check finds the line instead of refusing a conflicting symbol.
// Only the CUSIP or ISIN Canary filled in gives way, and only to the held row
// of the same contract, type and currency.
func TestAnOrderOnAHeldBondNamesItAsTheBrokerDoes(t *testing.T) {
	const cusip, isin = "912797ZZ3", "US912797ZZ37"
	terms := rpc.OrderBondTerms{CUSIP: cusip, ISIN: isin}
	held := func(change func(*ibkrlib.RawPosition)) []*ibkrlib.RawPosition {
		p := &ibkrlib.RawPosition{Position: 10, Contract: ibkrlib.Contract{ConID: 880001, Symbol: "SYNTHB", SecType: "BILL", Currency: "USD"}}
		if change != nil {
			change(p)
		}
		return []*ibkrlib.RawPosition{nil, p}
	}
	for name, tc := range map[string]struct {
		symbol    string
		positions []*ibkrlib.RawPosition
		want      string
		refused   bool
	}{
		"held, by CUSIP":           {symbol: cusip, positions: held(nil), want: "SYNTHB"},
		"held, by ISIN":            {symbol: isin, positions: held(nil), want: "SYNTHB"},
		"not held":                 {symbol: cusip, want: cusip},
		"flat row":                 {symbol: cusip, positions: held(func(p *ibkrlib.RawPosition) { p.Position = 0 }), want: cusip},
		"another contract":         {symbol: cusip, positions: held(func(p *ibkrlib.RawPosition) { p.Contract.ConID++ }), want: cusip},
		"held without a name":      {symbol: cusip, positions: held(func(p *ibkrlib.RawPosition) { p.Contract.Symbol = "" }), want: cusip},
		"another currency":         {symbol: cusip, positions: held(func(p *ibkrlib.RawPosition) { p.Contract.Currency = "EUR" }), want: cusip, refused: true},
		"another security type":    {symbol: cusip, positions: held(func(p *ibkrlib.RawPosition) { p.Contract.SecType = "STK" }), want: cusip, refused: true},
		"a symbol that is no code": {symbol: "OTHER", positions: held(nil), want: "OTHER", refused: true},
	} {
		c := rpc.ContractParams{ConID: 880001, Symbol: tc.symbol, SecType: "BILL", Currency: "USD"}
		if c.Symbol = heldBondSymbol(tc.positions, c, terms); c.Symbol != tc.want {
			t.Errorf("%s: symbol %q, want %q", name, c.Symbol, tc.want)
		}
		if _, err := exactRiskPositionQuantity(tc.positions, c); (err != nil) != tc.refused {
			t.Errorf("%s: position check: %v, want refused %t", name, err, tc.refused)
		}
	}
}
