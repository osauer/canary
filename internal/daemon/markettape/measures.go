// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package markettape

import (
	"math"

	"github.com/osauer/canary/v4/internal/rpc"
)

// LeaderBasketShareLineCount is the fixed number of leader share lines in the
// market tape basket (11 share lines across 10 companies).
const LeaderBasketShareLineCount = 11

// IsFinitePrice reports whether v is a usable price: positive and finite.
func IsFinitePrice(v float64) bool { return v > 0 && !math.IsNaN(v) && !math.IsInf(v, 0) }

func tapeFinite(v float64) *float64 {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return nil
	}
	return new(v)
}

// SessionLegs returns the count of measured legs in a market tape session row.
func SessionLegs(row rpc.MarketTapeSession) int {
	leaders := row.Leaders != nil
	n := 0
	for _, measured := range []bool{
		row.SPX != nil, row.QQQ != nil, row.Breadth != nil, row.SPY != nil, row.VIX != nil,
		leaders && row.Leaders.Price != nil,
		leaders && row.Leaders.Companies.Coverage50 == row.Leaders.Companies.CompanyCount,
		leaders && row.Leaders.VolumeCoverage == LeaderBasketShareLineCount,
	} {
		if measured {
			n++
		}
	}
	return n
}

// ComparableBreadth reports whether two market tape breadth points share comparable membership.
func ComparableBreadth(a, b *rpc.MarketTapeBreadth) bool {
	if a == nil || b == nil || a.PctAbove50DMA == nil || b.PctAbove50DMA == nil || a.MemberCount != b.MemberCount || a.Coverage50 != b.Coverage50 {
		return false
	}
	return a.Participation == nil || b.Participation == nil || a.Participation.MembershipID == b.Participation.MembershipID
}
