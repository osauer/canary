// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"
)

func day(year int, month time.Month, day int) time.Time {
	return time.Date(year, month, day, 0, 0, 0, 0, time.UTC)
}

func berlinTime(t *testing.T, year int, month time.Month, day, hour, minute int) time.Time {
	t.Helper()
	berlin, err := time.LoadLocation(flexScheduleZone)
	if err != nil {
		t.Fatal(err)
	}
	return time.Date(year, month, day, hour, minute, 0, 0, berlin)
}

func TestLatestCompletedFlexDateTargetsTheLatestSessionDay(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{name: "saturday targets friday", now: berlinTime(t, 2026, 9, 19, 7, 0), want: day(2026, 9, 18)},
		{name: "sunday still targets friday", now: berlinTime(t, 2026, 9, 20, 19, 0), want: day(2026, 9, 18)},
		{name: "monday before eastern midnight still targets friday", now: berlinTime(t, 2026, 9, 21, 5, 0), want: day(2026, 9, 18)},
		{name: "tuesday after eastern midnight targets monday", now: berlinTime(t, 2026, 9, 22, 6, 31), want: day(2026, 9, 21)},
		{name: "tuesday after labor day targets the friday before", now: berlinTime(t, 2026, 9, 8, 6, 31), want: day(2026, 9, 4)},
		{name: "early close counts as a session", now: berlinTime(t, 2026, 11, 28, 7, 0), want: day(2026, 11, 27)},
		{name: "holiday beside a weekend walks back to the early close", now: berlinTime(t, 2026, 12, 28, 7, 0), want: day(2026, 12, 24)},
		{name: "outside calendar coverage keeps the plain completed date", now: berlinTime(t, 2029, 3, 4, 12, 0), want: day(2029, 3, 3)},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := latestCompletedFlexDate(test.now); !got.Equal(test.want) {
				t.Fatalf("latest completed date = %s, want %s", got, test.want)
			}
		})
	}
}

func TestNextFlexDailyWindowFollowsTheNextSessionDay(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name   string
		target time.Time
		want   time.Time
	}{
		{name: "friday waits for tuesday morning", target: day(2026, 9, 18), want: berlinTime(t, 2026, 9, 22, 6, 30)},
		{name: "monday waits for wednesday morning, after tuesday completes", target: day(2026, 9, 21), want: berlinTime(t, 2026, 9, 23, 6, 30)},
		{name: "friday before labor day skips the holiday", target: day(2026, 9, 4), want: berlinTime(t, 2026, 9, 9, 6, 30)},
		{name: "christmas eve waits past the holiday weekend", target: day(2026, 12, 24), want: berlinTime(t, 2026, 12, 29, 6, 30)},
		{name: "outside calendar coverage names no window", target: day(2029, 3, 2)},
		{name: "zero target names no window"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			got := nextFlexDailyWindow(test.target)
			if test.want.IsZero() {
				if !got.IsZero() {
					t.Fatalf("next window = %s, want none", got)
				}
				return
			}
			if !got.Equal(test.want) {
				t.Fatalf("next window = %s, want %s", got, test.want)
			}
		})
	}
}

func TestLatestCompletedFlexDateUsesNewYorkCalendar(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{
			name: "after eastern midnight",
			now:  time.Date(2026, 8, 25, 5, 50, 0, 0, time.UTC),
			want: time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC),
		},
		{
			name: "before eastern midnight",
			now:  time.Date(2026, 8, 26, 2, 0, 0, 0, time.UTC),
			want: time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC),
		},
		{
			name: "winter offset",
			now:  time.Date(2026, 1, 6, 5, 30, 0, 0, time.UTC),
			want: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := latestCompletedFlexDate(test.now); !got.Equal(test.want) {
				t.Fatalf("latest completed date = %s, want %s", got, test.want)
			}
		})
	}
}
