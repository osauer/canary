// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// What an order does to a position, on both sides of flat, and what follows
// from it: whether it goes short, whether it only reduces, whether an option
// is sold to open, and the open or close the order names.
func TestWhatAnOrderDoesToAPosition(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		before, after         float64
		want                  string
		short, reduces, sells bool
		openClose             string
	}{
		{0, 5, rpc.OrderPositionEffectOpen, false, false, false, "O"},
		{5, 8, rpc.OrderPositionEffectIncrease, false, false, false, "O"},
		{5, 2, rpc.OrderPositionEffectReduce, false, true, false, "C"},
		{5, 0, rpc.OrderPositionEffectClose, false, true, false, "C"},
		{5, -1, rpc.OrderPositionEffectFlip, true, false, true, "O"},
		{0, -5, rpc.OrderPositionEffectOpenShort, true, false, true, "O"},
		{-5, -8, rpc.OrderPositionEffectIncrease, false, false, false, "O"},
		{-5, -2, rpc.OrderPositionEffectReduce, false, true, false, "C"},
		{-5, 0, rpc.OrderPositionEffectClose, false, true, false, "C"},
		{-5, 1, rpc.OrderPositionEffectFlip, true, false, true, "O"},
		{5, 5, rpc.OrderPositionEffectIncrease, false, false, false, "O"},
		{0, 0, rpc.OrderPositionEffectIncrease, false, false, false, "O"},
	} {
		effect := ClassifyPositionEffect(tc.before, tc.after)
		if effect != tc.want {
			t.Errorf("%g to %g is %q, want %q", tc.before, tc.after, effect, tc.want)
		}
		if got := StockShortOrFlip(effect); got != tc.short {
			t.Errorf("%g to %g goes short: %t, want %t", tc.before, tc.after, got, tc.short)
		}
		if got := IsRiskReducing(effect); got != tc.reduces {
			t.Errorf("%g to %g reduces: %t, want %t", tc.before, tc.after, got, tc.reduces)
		}
		if got := OptionSellToOpen(rpc.OrderActionSell, effect); got != tc.sells {
			t.Errorf("%g to %g sells to open: %t, want %t", tc.before, tc.after, got, tc.sells)
		}
		if OptionSellToOpen(rpc.OrderActionBuy, effect) {
			t.Errorf("%g to %g: a buy reads as a sale to open", tc.before, tc.after)
		}
		if got := OrderOpenCloseForEffect(effect); got != tc.openClose {
			t.Errorf("%g to %g is marked %q, want %q", tc.before, tc.after, got, tc.openClose)
		}
	}
}

func TestClassifyPositionEffectBlocksShortFlip(t *testing.T) {
	t.Parallel()
	cases := []struct {
		before float64
		after  float64
		want   string
		block  bool
	}{
		{0, 10, rpc.OrderPositionEffectOpen, false},
		{10, 3, rpc.OrderPositionEffectReduce, false},
		{10, 0, rpc.OrderPositionEffectClose, false},
		{10, -2, rpc.OrderPositionEffectFlip, true},
		{0, -1, rpc.OrderPositionEffectOpenShort, true},
	}
	for _, tc := range cases {
		got := ClassifyPositionEffect(tc.before, tc.after)
		if got != tc.want {
			t.Fatalf("classifyPositionEffect(%v,%v) = %q, want %q", tc.before, tc.after, got, tc.want)
		}
		if StockShortOrFlip(got) != tc.block {
			t.Fatalf("stockShortOrFlip(%q) = %v, want %v", got, StockShortOrFlip(got), tc.block)
		}
	}
}
