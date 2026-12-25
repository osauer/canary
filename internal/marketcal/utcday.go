// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import (
	"math"
	"time"
)

// UTCDay is an instant's calendar day in UTC, at midnight; zero for the zero
// time. Maturities and statement dates are kept as such days.
func UTCDay(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
}

// DaysUntil counts calendar days from today, a UTCDay, to a date.
func DaysUntil(today, maturity time.Time) int {
	return int(math.Ceil(UTCDay(maturity).Sub(today).Hours() / 24))
}
