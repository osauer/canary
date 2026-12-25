// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bookdelta

import (
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// UnderlyingCover collects the stock and option lines of one underlying as
// the cover rule counts them.
func UnderlyingCover(pos *rpc.PositionsResult, underlying string) Coverage {
	cover := Coverage{Shares: map[int]float64{}}
	if pos == nil {
		return cover
	}
	for _, row := range pos.Stocks {
		if wording.Code(row.Symbol) != underlying || row.Quantity == 0 || row.ConID <= 0 || ibkrlib.IsBillOrBond(row.SecType) || !rpc.PositionQuotesAsStock(row) {
			continue
		}
		cover.Shares[row.ConID] += row.Quantity
	}
	for _, row := range pos.Options {
		if wording.Code(row.Symbol) != underlying || row.Quantity == 0 {
			continue
		}
		cover.Options = append(cover.Options, CoverLeg{ConID: row.ConID, Right: strings.ToUpper(strings.TrimSpace(row.Right)), Expiry: row.Expiry, Quantity: row.Quantity, Multiplier: float64(OptionMultiplier(row))})
	}
	return cover
}

// SharesCoveringShortOptions is how many of a stock line's shares the cover
// rule counts against short options of its underlying: long shares under
// sold calls no long call covers, short shares under sold puts. Zero when
// the book holds none.
//
// A symbol held on several stock lines (a dual listing): each line holds back
// the full number the options need, up to its own size. Were each line to
// take the others as the cover and hold back only the rest, 100 and 100
// shares under one sold call would hold back nothing on either line. Across
// the lines this holds back more than the options need; no pair of stops can
// leave one uncovered.
func SharesCoveringShortOptions(pos *rpc.PositionsResult, row rpc.PositionView) float64 {
	cover := UnderlyingCover(pos, wording.Code(row.Symbol))
	if cover.Shares[row.ConID] == 0 {
		return 0
	}
	// Without any shares, what stays uncovered is what the shares cover.
	var flat []Change
	for conID, quantity := range cover.Shares {
		flat = append(flat, Change{ConID: conID, Before: quantity, After: 0})
	}
	// In shares, not contracts: short legs of one right can differ in their
	// multiplier, and a contract count converted back at one of them (the
	// largest) overstated the shares needed.
	callShares, putShares, _, _ := cover.UncoveredShareCounts(flat)
	need := 0.0
	if row.Quantity > 0 {
		need = callShares
	} else if row.Quantity < 0 {
		need = putShares
	}
	return min(math.Abs(row.Quantity), need)
}
