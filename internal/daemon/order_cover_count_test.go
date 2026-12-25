// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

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
		if got := sharesCoveringShortOptions(tc.book, tc.row); got != tc.want {
			t.Errorf("%s: %g shares held back, want %g", name, got, tc.want)
		}
	}
}
