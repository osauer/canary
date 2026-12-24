// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import "time"

// USOptionsOpen reports whether the official U.S. listed-options session is
// open at now. The calendar is the authority — holidays, early closes, and
// the 16:15 close included — and only outside its embedded coverage does the
// clock-only weekday fallback apply. Policy blockers and eligibility gates
// must use this, not rpc.IsOptionRTH: that helper is holiday-blind by
// documented contract and is kept for display cadence only.
func USOptionsOpen(now time.Time) bool {
	if now.IsZero() {
		now = time.Now()
	}
	cal := NewWithClock(func() time.Time { return now })
	session, err := cal.SessionAt(MarketUSOptions, now)
	if err == nil && session.State != StateUnknown {
		return session.IsOpen
	}
	return usOptionsWeekdayHours(now)
}

// USOptionsNextOpen returns the next official U.S. listed-options session
// open after now. It reports false while the session is open
// and outside the calendar's embedded coverage: a clock-only guess would name
// holidays as due times.
func USOptionsNextOpen(now time.Time) (time.Time, bool) {
	cal := NewWithClock(func() time.Time { return now })
	session, err := cal.SessionAt(MarketUSOptions, now)
	if err != nil || session.NextOpen == nil {
		return time.Time{}, false
	}
	return *session.NextOpen, true
}

// usOptionsWeekdayHours is the clock-only fallback, 09:30 to 16:15 New York on
// weekdays; it fails open when the zone cannot be loaded.
func usOptionsWeekdayHours(now time.Time) bool {
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		return true
	}
	t := now.In(ny)
	if t.Weekday() == time.Saturday || t.Weekday() == time.Sunday {
		return false
	}
	open := time.Date(t.Year(), t.Month(), t.Day(), 9, 30, 0, 0, ny)
	closeT := time.Date(t.Year(), t.Month(), t.Day(), 16, 15, 0, 0, ny)
	return !t.Before(open) && t.Before(closeT)
}
