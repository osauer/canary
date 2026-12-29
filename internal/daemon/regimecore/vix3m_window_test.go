// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
)

// VIX3M is published from a minute after the options open, whatever the clock
// on the wall says at that open. A simulated session opens at the hour of the
// run, in the machine's zone; tied to 09:31 on that clock, the same session
// published in the afternoon and was silent in the morning.
func TestVIX3MWindowFollowsTheSessionNotTheHour(t *testing.T) {
	t.Cleanup(marketcal.ClearSimulatedSessions)
	for _, zone := range []string{"America/New_York", "Europe/Berlin", "Asia/Tokyo"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Fatal(err)
		}
		for hour := range 24 {
			now := time.Date(2026, 12, 29, hour, 0, 0, 0, loc)
			open := now.Add(-time.Hour)
			marketcal.SimulateSession(marketcal.MarketUSOptions, marketcal.Window{Open: open, Close: open.Add(7 * time.Hour)})
			for _, at := range []struct {
				name  string
				after time.Duration
				want  bool
			}{
				{"at the open", 0, false},
				{"a minute after the open", time.Minute, true},
				{"an hour after the open", time.Hour, true},
				{"the last second of the tail", 7*time.Hour + vix3mDisseminationTail - time.Second, true},
				{"after the tail", 7*time.Hour + vix3mDisseminationTail, false},
			} {
				if got := VIX3MDisseminating(marketcal.NYTime(open.Add(at.after))); got != at.want {
					t.Errorf("%s, session opened %s, %s: published %v, want %v", zone, open.Format("15:04"), at.name, got, at.want)
				}
			}
		}
	}
}

// On every official session the window begins at 09:31 in New York.
func TestVIX3MWindowOfEveryOfficialSession(t *testing.T) {
	ny := marketcal.NewYork()
	sessions := 0
	for day := time.Date(2026, 1, 1, 12, 0, 0, 0, ny); day.Year() < 2029; day = day.AddDate(0, 0, 1) {
		session, err := marketcal.NewWithClock(func() time.Time { return day }).SessionAt(marketcal.MarketUSOptions, day)
		if err != nil || session.State == marketcal.StateUnknown {
			t.Fatalf("%s: %v %v", day.Format(time.DateOnly), session.State, err)
		}
		if session.Open.IsZero() {
			continue
		}
		sessions++
		start, _ := vix3mWindow(session)
		if want := time.Date(day.Year(), day.Month(), day.Day(), 9, 31, 0, 0, ny); !start.Equal(want) {
			t.Errorf("%s: the window begins at %s, want %s", day.Format(time.DateOnly), start.In(ny), want)
		}
	}
	if sessions < 700 {
		t.Errorf("checked %d sessions, want three years of them", sessions)
	}
}
