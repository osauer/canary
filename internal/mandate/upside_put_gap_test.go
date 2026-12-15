// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandate

import (
	"math"
	"slices"
	"testing"
)

func TestUpsideLoserIncludesLongPut(t *testing.T) {
	longPut := []Leg{{Underlying: "AAPL", Kind: KindOption, Right: "P", Quantity: 5}}
	if !upsideLoser(longPut, "AAPL") {
		t.Fatal("upsideLoser(long put) = false, want true")
	}
	longCall := []Leg{{Underlying: "AAPL", Kind: KindOption, Right: "C", Quantity: 5}}
	if upsideLoser(longCall, "AAPL") {
		t.Fatal("upsideLoser(long call) = true, want false")
	}
	shortPut := []Leg{{Underlying: "AAPL", Kind: KindOption, Right: "P", Quantity: -5}}
	if upsideLoser(shortPut, "AAPL") {
		t.Fatal("upsideLoser(short put) = true, want false")
	}
}

// upGapPut is a long put big enough that losing its value in the up-gap is
// over the gap cap.
func upGapPut(underlying, currency string, protection bool) Leg {
	iv := 0.3
	return Leg{ID: "put:" + underlying, Symbol: underlying + " 110 P", Underlying: underlying, Kind: KindOption, Quantity: 100, Multiplier: 100, Currency: currency, Spot: 100,
		Right: "P", Strike: 110, TimeToExpiryYears: 0.25, IV: &iv, LossPerUnitBase: 1200, Protection: protection}
}

// upGapCases are a single name and the broad index, whose lines take the
// index gap together (IndexGapReport).
var upGapCases = []struct {
	name, currency string
	broad          bool
	// The fall's gap loss and the index fall and rise stresses of the put
	// alone, as the code gave them before protection left the up-gap.
	down, indexFall, indexRise float64
}{
	{"SYNA", "EUR", false, -225228.226599, -83367.216965, 60338.980741},
	{IndexSymbol, "USD", true, -202705.403939, -73126.831512, 53314.768036},
}

func upGapUnderlying(t *testing.T, v Verdict, name string, broad bool) UnderlyingReport {
	t.Helper()
	if v.Status == StatusUnknown || v.Stresses == nil {
		t.Fatalf("unknown: %v", v.Reasons)
	}
	for _, u := range v.Underlyings {
		if u.Underlying == name {
			if u.BroadIndex != broad || (v.Stresses.IndexGap != nil) != broad {
				t.Fatalf("fixture: %s broad index %v, index gap %+v, want broad %v", name, u.BroadIndex, v.Stresses.IndexGap, broad)
			}
			return u
		}
	}
	t.Fatalf("no underlying %s in %+v", name, v.Underlyings)
	return UnderlyingReport{}
}

// A directional long put loses its value when its name gaps up, and that loss
// is judged against the gap cap.
func TestDirectionalLongPutBreachesTheUpGap(t *testing.T) {
	for _, tc := range upGapCases {
		t.Run(tc.name, func(t *testing.T) {
			v := Evaluate(testInput(t, []Leg{upGapPut(tc.name, tc.currency, false)}))
			u := upGapUnderlying(t, v, tc.name, tc.broad)
			if u.GapUpLossBase == nil || *u.GapUpLossBase <= u.GapCapBase || !u.GapBreach || !slices.Contains(v.Stresses.GapBreaches, tc.name) {
				t.Fatalf("up-gap %v cap %g breach %v breaches %v, want the put's loss over the cap", u.GapUpLossBase, u.GapCapBase, u.GapBreach, v.Stresses.GapBreaches)
			}
			if g := v.Stresses.IndexGap; tc.broad && (g.UpLossBase == nil || !g.Breach) {
				t.Fatalf("index gap %+v, want the put's up loss over the cap", g)
			}
		})
	}
}

// A protection put is left out of the up-gap, as it is out of the loss
// measure: the reduction never sells it, so a breach on it has no cure. The
// fall and both index stresses credit it exactly as they credit any long put.
func TestProtectionPutAloneDoesNotBreachTheUpGap(t *testing.T) {
	for _, tc := range upGapCases {
		t.Run(tc.name, func(t *testing.T) {
			directional := Evaluate(testInput(t, []Leg{upGapPut(tc.name, tc.currency, false)}))
			v := Evaluate(testInput(t, []Leg{upGapPut(tc.name, tc.currency, true)}))
			u, d := upGapUnderlying(t, v, tc.name, tc.broad), upGapUnderlying(t, directional, tc.name, tc.broad)
			if u.GapUpLossBase != nil || u.GapBreach || len(v.Stresses.GapBreaches) != 0 || v.Status == StatusReduce {
				t.Errorf("up-gap %v breach %v breaches %v status %s, want no up-gap loss and no breach on protection", u.GapUpLossBase, u.GapBreach, v.Stresses.GapBreaches, v.Status)
			}
			if g := v.Stresses.IndexGap; g != nil && (g.UpLossBase != nil || g.Breach || g.LossBase != g.DownLossBase) {
				t.Errorf("index gap %+v, want no up loss on protection", g)
			}
			if u.GapDownLossBase != d.GapDownLossBase || v.Stresses.IndexLossBase != directional.Stresses.IndexLossBase || v.Stresses.IndexRiseLossBase != directional.Stresses.IndexRiseLossBase {
				t.Errorf("down %g (directional %g) index fall %g (%g) rise %g (%g): protection is credited unlike any other long put",
					u.GapDownLossBase, d.GapDownLossBase, v.Stresses.IndexLossBase, directional.Stresses.IndexLossBase, v.Stresses.IndexRiseLossBase, directional.Stresses.IndexRiseLossBase)
			}
			if u.GapDownLossBase >= 0 || math.Abs(u.GapDownLossBase-tc.down) > 1e-3 || math.Abs(v.Stresses.IndexLossBase-tc.indexFall) > 1e-3 || math.Abs(v.Stresses.IndexRiseLossBase-tc.indexRise) > 1e-3 {
				t.Errorf("down %.6f index fall %.6f rise %.6f, want %.6f %.6f %.6f", u.GapDownLossBase, v.Stresses.IndexLossBase, v.Stresses.IndexRiseLossBase, tc.down, tc.indexFall, tc.indexRise)
			}
		})
	}
}

// Beside a short call, the up-gap books the call's loss alone: the protection
// put's lost value is not added to it.
func TestProtectionPutAddsNothingToAShortCallsUpGap(t *testing.T) {
	for _, tc := range upGapCases {
		t.Run(tc.name, func(t *testing.T) {
			iv := 0.3
			call := Leg{ID: "call", Symbol: tc.name + " 100 C", Underlying: tc.name, Kind: KindOption, Quantity: -1, Multiplier: 100, Currency: tc.currency, Spot: 100,
				Right: "C", Strike: 100, TimeToExpiryYears: 0.25, IV: &iv}
			alone := upGapUnderlying(t, Evaluate(testInput(t, []Leg{call})), tc.name, tc.broad)
			v := Evaluate(testInput(t, []Leg{call, upGapPut(tc.name, tc.currency, true)}))
			u := upGapUnderlying(t, v, tc.name, tc.broad)
			if alone.GapUpLossBase == nil || *alone.GapUpLossBase <= 0 || u.GapUpLossBase == nil || math.Abs(*u.GapUpLossBase-*alone.GapUpLossBase) > 1e-9 || u.GapBreach {
				t.Fatalf("up-gap %v beside protection, %v alone, breach %v: want the short call's loss alone", u.GapUpLossBase, alone.GapUpLossBase, u.GapBreach)
			}
		})
	}
}

// An order for a hedge put adds a leg with no Protection mark (the daemon
// marks held lines only). Its underlying is on the hedge list, so the up-gap
// leaves it out as it will once the put is held; from 2026-12-09 the preview
// read it as an upside loser and could breach on protection being bought.
func TestOrderedHedgePutDoesNotBreachTheUpGap(t *testing.T) {
	for _, tc := range upGapCases {
		t.Run(tc.name, func(t *testing.T) {
			in := testInput(t, []Leg{upGapPut(tc.name, tc.currency, false)})
			in.ProtectionUnderlyings = []string{tc.name}
			v := Evaluate(in)
			u := upGapUnderlying(t, v, tc.name, tc.broad)
			// The loss measure still counts the unmarked put, so the status is
			// not asserted here; the up-gap is.
			if u.GapUpLossBase != nil || u.GapBreach || len(v.Stresses.GapBreaches) != 0 {
				t.Fatalf("up-gap %v breach %v breaches %v, want no up-gap loss on an ordered hedge put", u.GapUpLossBase, u.GapBreach, v.Stresses.GapBreaches)
			}
			if g := v.Stresses.IndexGap; g != nil && (g.UpLossBase != nil || g.Breach) {
				t.Fatalf("index gap %+v, want no up loss on an ordered hedge put", g)
			}
			held := Evaluate(testInput(t, []Leg{upGapPut(tc.name, tc.currency, true)}))
			if h := upGapUnderlying(t, held, tc.name, tc.broad); u.GapDownLossBase != h.GapDownLossBase || v.Stresses.IndexLossBase != held.Stresses.IndexLossBase {
				t.Fatalf("down %g index fall %g, want the held put's %g and %g", u.GapDownLossBase, v.Stresses.IndexLossBase, h.GapDownLossBase, held.Stresses.IndexLossBase)
			}
			// A put on a name off the list is still directional.
			in.ProtectionUnderlyings = []string{"OTHER"}
			if d := upGapUnderlying(t, Evaluate(in), tc.name, tc.broad); d.GapUpLossBase == nil || !d.GapBreach {
				t.Fatalf("up-gap %v breach %v, want a breach for a put off the hedge list", d.GapUpLossBase, d.GapBreach)
			}
		})
	}
}
