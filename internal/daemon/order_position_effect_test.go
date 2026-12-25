// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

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
		effect := classifyPositionEffect(tc.before, tc.after)
		if effect != tc.want {
			t.Errorf("%g to %g is %q, want %q", tc.before, tc.after, effect, tc.want)
		}
		if got := stockShortOrFlip(effect); got != tc.short {
			t.Errorf("%g to %g goes short: %t, want %t", tc.before, tc.after, got, tc.short)
		}
		if got := isRiskReducing(effect); got != tc.reduces {
			t.Errorf("%g to %g reduces: %t, want %t", tc.before, tc.after, got, tc.reduces)
		}
		if got := optionSellToOpen(rpc.OrderActionSell, effect); got != tc.sells {
			t.Errorf("%g to %g sells to open: %t, want %t", tc.before, tc.after, got, tc.sells)
		}
		if optionSellToOpen(rpc.OrderActionBuy, effect) {
			t.Errorf("%g to %g: a buy reads as a sale to open", tc.before, tc.after)
		}
		if got := orderOpenCloseForEffect(effect); got != tc.openClose {
			t.Errorf("%g to %g is marked %q, want %q", tc.before, tc.after, got, tc.openClose)
		}
	}
}
