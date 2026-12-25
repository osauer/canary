// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Remaining is what an order still has to fill.
func Remaining(view rpc.OrderView) float64 {
	if view.Remaining > 0 {
		return view.Remaining
	}
	if view.Quantity > 0 && view.Filled < view.Quantity {
		return view.Quantity - view.Filled
	}
	return view.Quantity
}

// CanCloseHolding reports whether an order with that much left would close or
// reduce a holding of current and not go past it.
func CanCloseHolding(view rpc.OrderView, current, remaining float64) bool {
	if remaining <= 0 {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(view.Action)) {
	case rpc.OrderActionSell:
		return current > 0 && current+1e-9 >= remaining
	case rpc.OrderActionBuy:
		return current < 0 && math.Abs(current)+1e-9 >= remaining
	default:
		return false
	}
}

// CombinationUnitsHeld is how many units of a combination close the held
// legs support: for each leg, the position on its side of the close (long
// for a leg the order sells, short for one it buys back) over its ratio,
// and the smallest of those. known is false for an order that is no
// combination, or whose legs are not all named by contract ID: such a row
// is judged as before.
func CombinationUnitsHeld(pos *rpc.PositionsResult, view rpc.OrderView) (units float64, known bool) {
	if pos == nil || !orderViewIsCombination(view) || view.Combination == nil || len(view.Combination.Legs) == 0 {
		return 0, false
	}
	units = math.Inf(1)
	for _, leg := range view.Combination.Legs {
		ratio := float64(AbsOrderRatio(leg.Ratio))
		if leg.ConID <= 0 || ratio <= 0 {
			return 0, false
		}
		held := 0.0
		for _, rows := range [][]rpc.PositionView{pos.Options, pos.Stocks} {
			for _, row := range rows {
				if row.ConID == leg.ConID {
					held += row.Quantity
				}
			}
		}
		switch strings.ToUpper(strings.TrimSpace(leg.Action)) {
		case rpc.OrderActionSell:
		case rpc.OrderActionBuy:
			held = -held
		default:
			return 0, false
		}
		units = math.Min(units, math.Floor(math.Max(held, 0)/ratio+1e-9))
	}
	return units, true
}

// HeldQuantity is what the book holds of an order's contract.
func HeldQuantity(pos *rpc.PositionsResult, view rpc.OrderView) float64 {
	if pos == nil {
		return 0
	}
	if strings.EqualFold(view.SecType, "OPT") || strings.EqualFold(view.SecType, "OPTION") {
		for _, row := range pos.Options {
			if HoldingMatches(row, view) {
				return row.Quantity
			}
		}
		return 0
	}
	var qty float64
	for _, row := range pos.Stocks {
		if HoldingMatches(row, view) {
			qty += row.Quantity
		}
	}
	return qty
}

// HoldingMatches reports whether a held row and an order name one contract.
func HoldingMatches(row rpc.PositionView, view rpc.OrderView) bool {
	if view.ConID != 0 && row.ConID != 0 {
		return view.ConID == row.ConID
	}
	if !strings.EqualFold(row.Symbol, view.Symbol) {
		return false
	}
	if strings.EqualFold(view.SecType, "OPT") || strings.EqualFold(view.SecType, "OPTION") {
		if !strings.EqualFold(row.SecType, "OPT") && !strings.EqualFold(row.SecType, "OPTION") {
			return false
		}
		return strings.EqualFold(row.Expiry, view.Expiry) &&
			strings.EqualFold(row.Right, view.Right) &&
			math.Abs(row.Strike-view.Strike) < 1e-9
	}
	return EquivalentStockType(row.SecType, view.SecType)
}

// EquivalentStockType reports whether two security types mean the same, a
// stock and an ETF being one.
func EquivalentStockType(a, b string) bool {
	norm := func(s string) string {
		s = strings.ToUpper(strings.TrimSpace(s))
		// Position rows carry the wire label "STOCK"; order views carry
		// "STK". Both must normalize together or conid-less orders (manual
		// CLI previews, especially non-US) match no position and get falsely
		// classified as uncovered (seen live in a paper rehearsal).
		if s == "ETF" || s == "STOCK" {
			return "STK"
		}
		return s
	}
	return norm(a) == norm(b)
}
