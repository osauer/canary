// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package premiumbudget

import (
	"slices"
	"testing"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The tie-breaks: relief, then time value (unknown last), then loss, then
// value, then the lower contract id. An ignored line, or one that counts
// for nothing, is not ranked.
func TestBudgetRankTieBreaks(t *testing.T) {
	line := func(conID int, relief int, tv *float64, loss, value float64) measuredLine {
		l := measuredLine{row: rpc.PositionView{ConID: conID}, contracts: 1, unitBase: value, valueBase: value, lossBase: loss, timeValuePct: tv}
		for range relief {
			l.relief = append(l.relief, openRule{id: risk.RuleExtrinsicBudget, number: 4})
		}
		return l
	}
	lines := []measuredLine{
		line(5, 0, nil, 900, 100),
		line(4, 0, new(30.0), 0, 50),
		line(3, 0, new(30.0), 20, 50),
		line(2, 0, new(30.0), 20, 80),
		line(1, 0, new(30.0), 20, 80),
		line(8, 1, nil, 0, 10),
		line(7, 0, new(99.0), 999, 0),
		line(6, 3, new(99.0), 999, 100),
	}
	lines[len(lines)-1].ignored = true
	order := rankLines(lines, lineUnitValue)
	var got []int
	for _, i := range order {
		got = append(got, lines[i].row.ConID)
		if lines[i].rank != len(got) {
			t.Fatalf("rank of %d = %d", lines[i].row.ConID, lines[i].rank)
		}
	}
	if !slices.Equal(got, []int{8, 1, 2, 3, 4, 5}) {
		t.Fatalf("order = %v", got)
	}
	if lines[6].rank != 0 || lines[7].rank != 0 {
		t.Fatal("an ignored or worthless line was ranked")
	}
}
