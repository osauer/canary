// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bookdelta

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Only shares of the line's own underlying lean on its short options. A bond
// of the issuer, a row without a contract ID, a flat one and another name's
// options count for nothing, and a line the book does not hold holds back
// nothing.
func TestOnlyTheUnderlyingsOwnSharesCoverItsShortOptions(t *testing.T) {
	t.Parallel()
	shares := rpc.PositionView{ConID: 1, Symbol: " syn ", SecType: "STK", Quantity: 500}
	call := rpc.PositionView{ConID: 9, Symbol: "SYN", SecType: rpc.SecTypeOption, Quantity: -2, Multiplier: 100, Expiry: "20270115", Strike: 30, Right: "c"}
	other := call
	other.ConID, other.Symbol, other.Quantity = 10, "SYNB", -3
	flat := call
	flat.ConID, flat.Quantity = 11, 0
	bond := rpc.PositionView{ConID: 2, Symbol: "SYN", SecType: "BOND", Quantity: 100}
	unnamed := rpc.PositionView{Symbol: "SYN", SecType: "STK", Quantity: 100}
	book := &rpc.PositionsResult{Stocks: []rpc.PositionView{shares, bond, unnamed}, Options: []rpc.PositionView{call, other, flat}}
	for name, tc := range map[string]struct {
		book *rpc.PositionsResult
		row  rpc.PositionView
		want float64
	}{
		"the shares":             {book, shares, 200},
		"the issuer's bond":      {book, bond, 0},
		"a row without an ID":    {book, unnamed, 0},
		"no positions":           {nil, shares, 0},
		"a line not in the book": {&rpc.PositionsResult{Options: []rpc.PositionView{call}}, shares, 0},
	} {
		if got := SharesCoveringShortOptions(tc.book, tc.row); got != tc.want {
			t.Errorf("%s: %g shares held back, want %g", name, got, tc.want)
		}
	}
}

// Sold calls of one name can differ in their multiplier (an adjusted series
// beside a standard one). The shares they lean on are the sum of each line's
// own share-equivalent, whatever order the book lists them in: a count once
// converted back at the largest multiplier held back every share of this
// line.
func TestSharesCoveringSoldCallsOfMixedMultipliers(t *testing.T) {
	t.Parallel()
	call := func(conID, multiplier int) rpc.PositionView {
		return rpc.PositionView{Symbol: "SYN", SecType: rpc.SecTypeOption, ConID: conID, Quantity: -1, Multiplier: multiplier, Expiry: "20270115", Strike: 30, Right: "C"}
	}
	row := rpc.PositionView{ConID: 1, Symbol: "SYN", SecType: "STK", Quantity: 500, Mark: 25}
	for name, options := range map[string][]rpc.PositionView{
		"standard listed last": {call(3, 10), call(2, 100)},
		"adjusted listed last": {call(2, 100), call(3, 10)},
	} {
		t.Run(name, func(t *testing.T) {
			pos := &rpc.PositionsResult{Stocks: []rpc.PositionView{row}, Options: options}
			if got := SharesCoveringShortOptions(pos, row); got != 110 {
				t.Fatalf("covering shares = %g, want 110 (100 + 10)", got)
			}
		})
	}
}

// One symbol can be held on two stock lines (a dual listing). Each line
// used to count the other's shares as the cover and hold back only the
// rest, so 100 and 100 shares under one sold call both got a full-size
// stop, and both triggering left the call naked. Each line holds back the
// full number of shares the short options need, up to its own size. That
// holds back more than the calls need across the lines; it can never leave
// one uncovered.
func TestEachStockLineOfASymbolHoldsBackTheFullCover(t *testing.T) {
	t.Parallel()
	call := func(qty float64) rpc.PositionView {
		return rpc.PositionView{Symbol: "SYN", SecType: rpc.SecTypeOption, ConID: 9, Quantity: qty, Multiplier: 100, Expiry: "20270115", Strike: 30, Right: "C"}
	}
	for _, tc := range []struct {
		name         string
		a, b         float64
		calls        float64
		heldA, heldB float64
	}{
		{"one call over 100 and 100", 100, 100, -1, 100, 100},
		{"four calls over 300 and 200", 300, 200, -4, 300, 200},
		{"one call over 300 and 200", 300, 200, -1, 100, 100},
		{"a short line beside a long one covers no call", 300, -200, -1, 100, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lineA := rpc.PositionView{ConID: 1, Symbol: "SYN", SecType: "STK", Currency: "USD", Quantity: tc.a, Mark: 25}
			lineB := rpc.PositionView{ConID: 2, Symbol: "SYN", SecType: "STK", Currency: "CAD", Quantity: tc.b, Mark: 34}
			pos := &rpc.PositionsResult{Stocks: []rpc.PositionView{lineA, lineB}, Options: []rpc.PositionView{call(tc.calls)}}
			gotA, gotB := SharesCoveringShortOptions(pos, lineA), SharesCoveringShortOptions(pos, lineB)
			if gotA != tc.heldA || gotB != tc.heldB {
				t.Fatalf("held back %g and %g, want %g and %g", gotA, gotB, tc.heldA, tc.heldB)
			}
		})
	}
}
