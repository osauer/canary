// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
)

// The order scenarios buy the 60-day call `add market` offers, whose delta
// must lie in the daemon's default 60-day call band (0.25 to 0.40,
// policyfiles.DefaultAddHorizons). The simulated expiries move with the weekday,
// so the chain must hold such a call on every day of the week.
func TestSimulatedChainOffersASixtyDayCallOnEveryWeekday(t *testing.T) {
	start := time.Date(2026, 12, 14, 15, 0, 0, 0, time.UTC)
	for day := range 14 {
		now := start.AddDate(0, 0, day)
		expiry := OptionExpiries(now)[3]
		found := false
		for _, strike := range []float64{40, 45, 50, 55, 60} {
			delta := optionModelAt(&Instrument{Expiry: expiry, Strike: strike, Right: "C"}, 50, now).delta
			if delta >= 0.25 && delta <= 0.40 {
				found = true
			}
		}
		if !found {
			t.Errorf("%s (%s): no call on the 50 underlying with a delta in the 60-day band at expiry %s", now.Format("2006-01-02"), now.Weekday(), expiry)
		}
	}
}

// The guide's index protection (IndexProtectedBook) passes Rulebook rule 12
// on every hour of two weeks: the put's short delta as a percent of the gross
// long lies inside the default calm band. The put's expiry moves with the
// weekday, so its delta does; on the first Friday the 540 put the recipe
// held before read 35.6 percent and every simulated Add was held.
func TestIndexProtectionInsideTheCalmBandOnEveryHour(t *testing.T) {
	band := risk.DefaultRulebookPolicy().RegimeCalm
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	for hour := range 14 * 24 {
		now := start.Add(time.Duration(hour) * time.Hour)
		b := IndexProtectedBook(now)
		put, under, long := b.instr[910603], b.instr[900601], b.instr[900001]
		if put == nil || put.Right != "P" || put.Expiry != OptionExpiries(now)[3] {
			t.Fatalf("%s: con id 910603 is %+v", now, put)
		}
		held, _ := b.Position(put.ConID)
		shares, _ := b.Position(long.ConID)
		short := -optionModelAt(put, under.Price, now).delta * held.Quantity * 100 * under.Price
		ratio := 100 * short / (shares.Quantity * long.Price)
		if ratio < band.HedgeBandMinPct || ratio > band.HedgeBandMaxPct {
			t.Errorf("%s (%s): protection %.1f%% of gross long, outside %v-%v (put %s)", now.Format(time.DateTime), now.Weekday(), ratio, band.HedgeBandMinPct, band.HedgeBandMaxPct, put.Expiry)
		}
		// The staging scenario buys 3,600 of stock on this book and expects a
		// review without warnings, so the diluted protection stays inside too.
		if diluted := 100 * short / (shares.Quantity*long.Price + 3600); diluted < band.HedgeBandMinPct {
			t.Errorf("%s (%s): protection %.1f%% of gross long after a 3,600 buy, under %v", now.Format(time.DateTime), now.Weekday(), diluted, band.HedgeBandMinPct)
		}
	}
}
