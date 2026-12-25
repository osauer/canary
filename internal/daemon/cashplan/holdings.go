// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Holding is one classified cash equivalent: a vocabulary bill with
// its maturity and face value, or the declared ETF (zero maturity).
type Holding struct {
	Bond        rpc.PositionBond
	Row         rpc.PositionView
	Instrument  string
	Maturity    time.Time
	FaceValue   float64
	MarketValue float64
}

// classify sorts held positions into cash equivalents. A BOND row
// is classified by the positions' bonds section: a
// vocabulary bill of the row's currency is an equivalent with its maturity
// and face value; any other bond is not; a row that section could not
// resolve makes its currency unclassified. The declared ETF still has no
// contract id, so a holding carrying its symbol makes its currency
// unclassified: the symbol only ever blocks; it never admits.
func classify(bucket *policyfiles.CashSweep, pos *rpc.PositionsResult) (map[string][]Holding, map[string]string) {
	unclassified := map[string]string{}
	if pos == nil {
		return nil, unclassified
	}
	classified := map[int]rpc.PositionBond{}
	for _, b := range pos.Bonds {
		if b.ConID > 0 {
			classified[b.ConID] = b
		}
	}
	var holdings map[string][]Holding
	bills := map[string]int{}
	for _, row := range slices.Concat(pos.Stocks, pos.Options) {
		if row.Quantity == 0 {
			continue
		}
		ccy := normCcy(row.Currency)
		switch strings.ToUpper(strings.TrimSpace(row.SecType)) {
		case "BOND", "BILL":
			b, ok := classified[row.ConID]
			if !ok || row.ConID <= 0 || ccy == "" || b.Class == rpc.BondClassUnresolved {
				bills[ccy]++
				continue
			}
			instrument := bondline.HeldBillInstrument(b, ccy)
			if instrument == "" {
				continue // a bond, or another issuer's bill: not a cash equivalent
			}
			maturity, err := time.Parse(time.DateOnly, b.Maturity)
			if err != nil {
				// A recognized cash equivalent cannot disappear from the ladder
				// or read as zero merely because its broker date is unavailable.
				bills[ccy]++
				continue
			}
			if holdings == nil {
				holdings = map[string][]Holding{}
			}
			holdings[ccy] = append(holdings[ccy], Holding{Row: row, Bond: b, Instrument: instrument, Maturity: maturity,
				FaceValue: row.Quantity * bondline.ConventionOf(instrument).FacePerUnit, MarketValue: row.MarketValue})
		case "STK", "STOCK", "ETF":
			cfg := bucket.ForCurrency(ccy)
			if cfg.DeclaresETF() && cfg.ETFSymbol != "" && strings.EqualFold(strings.TrimSpace(row.Symbol), cfg.ETFSymbol) {
				unclassified[ccy] = fmt.Sprintf("a %s holding carries the declared ETF's symbol, and the ETF is matched by contract id, which Canary does not resolve yet", ccy)
			}
		}
	}
	for ccy, n := range bills {
		label := nonEmptyString(ccy, "an unknown currency")
		unclassified[ccy] = fmt.Sprintf("%d bond or bill %s in %s could not be classified: its contract identity or maturity is unavailable (see the positions' bonds section)", n, briefview.PluralNoun(n, "holding"), label)
	}
	return holdings, unclassified
}
