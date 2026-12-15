// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"

	ibkrlib "github.com/osauer/canary/v3/pkg/ibkr"
)

// The broker quotes some lines in a fraction of their currency: a London
// share in pence, with the contract details' price magnifier at 100. Which
// of the broker's channels (quotes, portfolio marks, order prices, fills)
// speak in the magnified unit is not measured, so nothing here scales a
// price. Until it is, an order on such a line is refused, and so is one on a
// line whose unit the broker did not say: a limit read in the wrong unit is
// a hundred times off.

// orderPriceUnitRefusal refuses an order on a contract whose price is not
// known to be in the contract's own currency. symbol names the line for the
// reader.
func orderPriceUnitRefusal(symbol string, magnifier int) error {
	switch {
	case magnifier == 1:
		return nil
	case magnifier <= 0:
		return errBadRequest(fmt.Sprintf("The broker did not say what unit %s's price is quoted in, so Canary cannot tell a limit in %s's currency from one a hundred times off. Nothing was placed.", symbol, symbol))
	default:
		return errBadRequest(fmt.Sprintf("%s is quoted at the broker in 1/%d of its currency (pence for a London share). Canary does not place orders on such a line yet: its prices are read in the currency's own unit. Nothing was placed.", symbol, magnifier))
	}
}

// resolvedOrderPriceUnitRefusal is orderPriceUnitRefusal for a contract the
// broker just resolved.
func resolvedOrderPriceUnitRefusal(resolved ibkrlib.ResolvedOrderContract) error {
	return orderPriceUnitRefusal(resolved.Contract.Symbol, resolved.PriceMagnifier)
}

// bondOrderPriceUnitRefusal refuses a bill or bond the broker reports with a
// price scale other than 1. A line read without one (a bondContractData
// frame carries none, and a held bill's line is rebuilt from its position)
// is not refused: a bond's price is a percentage of par by its own
// convention, read from the line's class and currency.
func bondOrderPriceUnitRefusal(line ibkrlib.BondContractDetails) error {
	if line.PriceMagnifier == 0 {
		return nil
	}
	return orderPriceUnitRefusal(line.Symbol, line.PriceMagnifier)
}
