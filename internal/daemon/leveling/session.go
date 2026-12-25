// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package leveling

import (
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
)

// SessionMarket names IDEALPRO's FX session in readiness; it is no
// exchange calendar.
const SessionMarket marketcal.Market = "idealpro"

// SessionAt reads IBKR's IDEALPRO FX session at an instant: open from
// Sunday 17:15 to Friday 17:00 New York time, closed daily from 17:00 to
// 17:15 (idealproTrading). Holidays are not modelled; the preview's
// live-quote requirement refuses instead.
func SessionAt(at time.Time) (marketcal.Session, bool) {
	loc, err := time.LoadLocation("America/New_York")
	if err != nil || at.IsZero() {
		return marketcal.Session{}, false
	}
	out := marketcal.Session{Market: SessionMarket, Label: "IDEALPRO FX", Timezone: "America/New_York", Source: "assumed"}
	local := at.In(loc)
	for i := -1; i <= 7; i++ {
		day := time.Date(local.Year(), local.Month(), local.Day()+i, 0, 0, 0, 0, loc)
		if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
			continue
		}
		// Each weekday's window opens at 17:15 the evening before.
		closeAt := time.Date(day.Year(), day.Month(), day.Day(), 17, 0, 0, 0, loc)
		openAt := time.Date(day.Year(), day.Month(), day.Day()-1, 17, 15, 0, 0, loc)
		switch {
		case at.Before(openAt):
			open, closeUTC := openAt.UTC(), closeAt.UTC()
			out.State, out.Reason, out.NextOpen, out.NextClose = marketcal.StateClosed, "outside IDEALPRO's hours", &open, &closeUTC
			return out, true
		case at.Before(closeAt):
			out.State, out.IsOpen, out.Open, out.Close = marketcal.StateRegular, true, openAt.UTC(), closeAt.UTC()
			out.Windows = []marketcal.Window{{Open: openAt.UTC(), Close: closeAt.UTC()}}
			return out, true
		}
	}
	return marketcal.Session{}, false
}
