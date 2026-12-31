// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import "testing"

// A Greek the broker sent as a sentinel is not observed: a reader can tell it
// from a Greek that is really zero.
func TestOptionGreeksObservedSaysWhichGreeksArrived(t *testing.T) {
	t.Parallel()
	c, _, _ := newTickFixture(t)
	key := "SYNX_261120C100"
	if _, _, ok := c.OptionGreeksObserved(key); ok {
		t.Fatal("greeks observed before any model tick")
	}
	c.handleOptionComputation(optionComputation(8, 13, "0.35", "0.52", "2.6", "0", "1.7976931348623157e308", "0", "NaN", "101.5"))
	g, seen, ok := c.OptionGreeksObserved(key)
	if !ok || seen != (GreekComponents{Delta: true, Vega: true}) || g.Delta != 0.52 || g.Vega != 0 {
		t.Fatalf("after a partial model tick: ok=%t seen=%+v greeks=%+v", ok, seen, g)
	}
	c.handleOptionComputation(optionComputation(8, 13, "0.35", "0.5", "2.6", "0", "0.03", "0.12", "-0.05", "101.5"))
	if g, seen, _ = c.OptionGreeksObserved(key); seen != (GreekComponents{Delta: true, Gamma: true, Theta: true, Vega: true}) || g.Gamma != 0.03 || g.Theta != -0.05 {
		t.Fatalf("after a full model tick: seen=%+v greeks=%+v", seen, g)
	}
}
