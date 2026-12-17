// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"testing"
	"time"
)

// The order scenarios buy the 60-day call `add market` offers, whose delta
// must lie in the daemon's default 60-day call band (0.25 to 0.40,
// defaultOpportunityAddPolicy). The simulated expiries move with the weekday,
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
