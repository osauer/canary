// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"slices"
	"testing"

	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A cut's place in the batch is its relief on the verdict: a later pass
// that re-reads the leg's loss as what is left of it does not move it (a
// call cut in the gap phase was once re-read as its remainder and ranked
// behind every other row).
func TestMandateReductionRankIsTheVerdictRelief(t *testing.T) {
	t.Parallel()
	cheap := &Cut{ID: "con:1", Loss: 9500, Value: 4600}
	dear := &Cut{ID: "con:2", Loss: 7200, Value: 7150}
	for _, c := range []*Cut{cheap, dear} {
		c.relief = Relief(c.Loss, c.Value)
	}
	cheap.Loss = 1000 // a later pass's remainder
	cuts := []*Cut{dear, cheap}
	slices.SortStableFunc(cuts, cheaperFirst)
	if cuts[0] != cheap {
		t.Fatalf("the re-read remainder moved the cheaper cut behind: %s first", cuts[0].ID)
	}
}

// The batch sells the nearest expiry first, whatever its relief: a November
// call worth about its cost goes before a January call deep out of the
// money, and options before shares; within one expiry the cheaper relief
// goes first.
func TestMandateReductionSellsTheNearestExpiryFirst(t *testing.T) {
	t.Parallel()
	cut := func(id, kind, expiry string, loss, value float64) *Cut {
		c := &Cut{ID: id, Leg: mandate.Leg{Kind: kind}, Row: rpc.PositionView{Expiry: expiry}, Loss: loss, Value: value}
		c.relief = Relief(loss, value)
		return c
	}
	novDear := cut("con:1", mandate.KindOption, "20261120", 7200, 7150)
	novCheap := cut("con:2", mandate.KindOption, "20261120", 9500, 4600)
	janCheap := cut("con:3", mandate.KindOption, "20270115", 9400, 420)
	feb := cut("con:4", mandate.KindOption, "2027-02-19", 18000, 14000)
	shares := cut("con:5", mandate.KindStock, "", 1500, 12000)
	cuts := []*Cut{shares, feb, janCheap, novDear, novCheap}
	slices.SortStableFunc(cuts, cheaperFirst)
	var got []string
	for _, c := range cuts {
		got = append(got, c.ID)
	}
	if want := []string{"con:2", "con:1", "con:3", "con:4", "con:5"}; !slices.Equal(got, want) {
		t.Fatalf("order %v, want %v", got, want)
	}
}
