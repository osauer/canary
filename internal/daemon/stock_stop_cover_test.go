// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

// Owner decision 2026-12-06 20:48 CET: a stock stop is sized on the shares
// that cover no short option. Sold on a trigger, covering shares would
// leave the option uncovered; a line covered whole gets no stop, and the
// row says so.
func TestAStockStopLeavesOutSharesThatCoverAShortOption(t *testing.T) {
	t.Parallel()
	opt := func(conID int, right, expiry string, qty float64) rpc.PositionView {
		return rpc.PositionView{Symbol: "SYN", SecType: rpc.SecTypeOption, ConID: conID, Quantity: qty, Multiplier: 100, Expiry: expiry, Strike: 30, Right: right}
	}
	for _, tc := range []struct {
		name     string
		shares   float64
		options  []rpc.PositionView
		covering float64
		quantity int
		effect   string
		blocked  bool
	}{
		{"no option on the name: the whole line", 500, nil, 0, 500, rpc.OrderPositionEffectClose, false},
		{"three sold calls: 300 shares stay out", 500, []rpc.PositionView{opt(2, "C", "20270115", -3)}, 300, 200, rpc.OrderPositionEffectReduce, false},
		{"five sold calls: every share covers one", 500, []rpc.PositionView{opt(2, "C", "20270115", -5)}, 500, 500, rpc.OrderPositionEffectClose, true},
		{"more calls sold than shares cover", 500, []rpc.PositionView{opt(2, "C", "20270115", -8)}, 500, 500, rpc.OrderPositionEffectClose, true},
		{"a long call that expires no earlier covers the sold calls instead", 500,
			[]rpc.PositionView{opt(2, "C", "20270115", -3), opt(3, "C", "20270115", 3)}, 0, 500, rpc.OrderPositionEffectClose, false},
		{"a long call that expires earlier covers nothing", 500,
			[]rpc.PositionView{opt(2, "C", "20270115", -3), opt(3, "C", "20261218", 3)}, 300, 200, rpc.OrderPositionEffectReduce, false},
		{"sold puts lean on no long shares", 500, []rpc.PositionView{opt(4, "P", "20270115", -3)}, 0, 500, rpc.OrderPositionEffectClose, false},
		{"short shares under sold puts", -500, []rpc.PositionView{opt(4, "P", "20270115", -2)}, 200, 300, rpc.OrderPositionEffectReduce, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row := rpc.PositionView{ConID: 1, Symbol: "SYN", SecType: "STK", Quantity: tc.shares, Mark: 25, Bid: new(24.9), Ask: new(25.1)}
			pos := &rpc.PositionsResult{Stocks: []rpc.PositionView{row}, Options: tc.options}
			covering := sharesCoveringShortOptions(pos, row)
			if covering != tc.covering {
				t.Fatalf("covering shares = %g, want %g", covering, tc.covering)
			}
			p, ok := trailingStopStockProposal(defaultProtectionPolicy(), rpc.ProtectionPolicyStatus{}, row, rpc.TradeProposalSourceFingerprints{}, time.Now().UTC(), true, 0.01, covering)
			if !ok {
				t.Fatal("no row: a covered line must still show why it has no stop")
			}
			blocked := false
			for _, b := range p.Blockers {
				blocked = blocked || b.Code == stockStopCoverCode
			}
			if p.Quantity != tc.quantity || p.PositionEffect != tc.effect || blocked != tc.blocked {
				t.Fatalf("stop for %d (%s), blocked %v (%+v); want %d (%s), blocked %v", p.Quantity, p.PositionEffect, blocked, p.Blockers, tc.quantity, tc.effect, tc.blocked)
			}
			said := strings.Join(p.Details, " ")
			for _, b := range p.Blockers {
				said += " " + b.Message
			}
			if tc.covering > 0 && !strings.Contains(said, "uncovered") {
				t.Fatalf("the row does not say why shares are left out: %q", said)
			}
		})
	}
}

// Sold calls of one name can differ in their multiplier (an adjusted series
// beside a standard one). The shares they lean on are the sum of each line's
// own share-equivalent, whatever order the book lists them in: from
// 2026-12-09 the count was converted back at the largest multiplier, which
// held back every share of this line.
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
			if got := sharesCoveringShortOptions(pos, row); got != 110 {
				t.Fatalf("covering shares = %g, want 110 (100 + 10)", got)
			}
		})
	}
}

// One symbol can be held on two stock lines (a dual listing). Each line
// used to count the other's shares as the cover and hold back only the
// rest, so 100 and 100 shares under one sold call both got a full-size
// stop, and both triggering left the call naked. Owner decision 2026-12-13
// 15:43 CET: each line holds back the full number of shares the short
// options need, up to its own size. That holds back more than the calls
// need across the lines; it can never leave one uncovered.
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
			gotA, gotB := sharesCoveringShortOptions(pos, lineA), sharesCoveringShortOptions(pos, lineB)
			if gotA != tc.heldA || gotB != tc.heldB {
				t.Fatalf("held back %g and %g, want %g and %g", gotA, gotB, tc.heldA, tc.heldB)
			}
		})
	}
}
