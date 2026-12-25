// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import (
	"testing"
	"time"
)

func TestADayIsCountedInUTC(t *testing.T) {
	evening := time.Date(2026, 9, 30, 21, 0, 0, 0, NewYork()) // 01:00 UTC on 1 October
	today := UTCDay(evening)
	if want := time.Date(2026, 10, 1, 0, 0, 0, 0, time.UTC); today != want {
		t.Errorf("day = %s, want %s", today, want)
	}
	if got := UTCDay(time.Time{}); !got.IsZero() || got != (time.Time{}) {
		t.Errorf("a missing time became the day %s", got)
	}
	for date, want := range map[string]int{"2026-10-01": 0, "2026-10-02": 1, "2026-09-30": -1, "2027-01-01": 92} {
		at, _ := time.Parse(time.DateOnly, date)
		if got := DaysUntil(today, at.Add(8*time.Hour)); got != want {
			t.Errorf("%s is %d days away, want %d", date, got, want)
		}
	}
}
