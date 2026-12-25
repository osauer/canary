// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"strings"

	"github.com/osauer/canary/v5/internal/broker"
)

// instrumentKinds are the regime inputs that are not listed shares or
// funds: the volatility indices and the yen pair.
var instrumentKinds = map[string]string{
	"VIX":     "IND",
	"VIX3M":   "IND",
	"VVIX":    "IND",
	"USD.JPY": "CASH",
}

// InputInstrument names a regime input by symbol and kind, so a broker can
// refuse a kind it does not supply rather than read another security under
// the same letters. A refused input is named in the publication.
func InputInstrument(symbol string) broker.Instrument {
	sym := strings.ToUpper(strings.TrimSpace(symbol))
	kind := instrumentKinds[sym]
	if kind == "" {
		kind = "STK"
	}
	return broker.Instrument{Symbol: sym, SecType: kind}
}
