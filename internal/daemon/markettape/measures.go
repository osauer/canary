// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package markettape

import "github.com/osauer/canary/v5/internal/rpc"

// sessionLegCount is how many measured legs a complete session has.
const sessionLegCount = 8

// IsComplete reports whether every leg of a session was measured. The
// collector stops for the evening at such a one.
func IsComplete(row rpc.MarketTapeSession) bool { return sessionLegs(row) == sessionLegCount }

// sessionLegs counts the measured legs of one session: the SPX and QQQ
// closes, breadth, SPY, VIX, the leader basket's level, its company averages
// for every company and its activity for every share line. The archive keeps
// the capture with the most.
func sessionLegs(row rpc.MarketTapeSession) int {
	leaders := row.Leaders != nil
	n := 0
	for _, measured := range []bool{
		row.SPX != nil, row.QQQ != nil, row.Breadth != nil, row.SPY != nil, row.VIX != nil,
		leaders && row.Leaders.Price != nil,
		leaders && row.Leaders.Companies.Coverage50 == row.Leaders.Companies.CompanyCount,
		leaders && row.Leaders.VolumeCoverage == len(leaderWeights),
	} {
		if measured {
			n++
		}
	}
	return n
}

// comparableBreadth reports whether two market tape breadth points share comparable membership.
func comparableBreadth(a, b *rpc.MarketTapeBreadth) bool {
	if a == nil || b == nil || a.PctAbove50DMA == nil || b.PctAbove50DMA == nil || a.MemberCount != b.MemberCount || a.Coverage50 != b.Coverage50 {
		return false
	}
	return a.Participation == nil || b.Participation == nil || a.Participation.MembershipID == b.Participation.MembershipID
}
