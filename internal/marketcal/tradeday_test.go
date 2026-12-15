// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import (
	"testing"
	"time"
)

func nyAt(t *testing.T, v string) time.Time {
	t.Helper()
	loc, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	at, err := time.ParseInLocation("2006-01-02 15:04", v, loc)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestUSEquityPhaseAt(t *testing.T) {
	cal := New()
	cases := []struct {
		at        string
		phase     Phase
		tradeDate string
	}{
		// The first night: Sunday 2026-12-06 21:00, trade date Monday.
		{"2026-12-06 20:59", PhaseClosed, ""},
		{"2026-12-06 21:00", PhaseOvernight, "2026-12-07"},
		{"2026-12-07 03:59", PhaseOvernight, "2026-12-07"},
		{"2026-12-07 04:00", PhasePreMarket, "2026-12-07"},
		{"2026-12-07 09:30", PhaseRegular, "2026-12-07"},
		{"2026-12-07 16:00", PhasePostMarket, "2026-12-07"},
		{"2026-12-07 19:59", PhasePostMarket, "2026-12-07"},
		// The pause, then Tuesday's night.
		{"2026-12-07 20:00", PhaseClosed, ""},
		{"2026-12-07 20:59", PhaseClosed, ""},
		{"2026-12-07 21:30", PhaseOvernight, "2026-12-08"},
		// The week ends Friday 20:00.
		{"2026-12-11 19:59", PhasePostMarket, "2026-12-11"},
		{"2026-12-11 21:30", PhaseClosed, ""},
		{"2026-12-12 12:00", PhaseClosed, ""},
		{"2026-12-13 18:30", PhaseClosed, ""},
		// Arca's rows. Thursday 2026-12-24 closes early; after-hours end at
		// 17:00; no night before Christmas; trading resumes Sunday 21:00.
		{"2026-12-24 12:59", PhaseRegular, "2026-12-24"},
		{"2026-12-24 16:59", PhasePostMarket, "2026-12-24"},
		{"2026-12-24 17:00", PhaseClosed, ""},
		{"2026-12-24 21:30", PhaseClosed, ""},
		{"2026-12-25 21:30", PhaseClosed, ""},
		{"2026-12-27 21:00", PhaseOvernight, "2026-12-28"},
		// Friday 2027-01-01 is a holiday: resumes Sunday 01-03 21:00.
		{"2026-12-31 21:30", PhaseClosed, ""},
		{"2027-01-03 21:00", PhaseOvernight, "2027-01-04"},
		// Monday 2027-01-18 is a holiday: no Sunday session, resumes Monday
		// 21:00.
		{"2027-01-17 21:30", PhaseClosed, ""},
		{"2027-01-18 10:00", PhaseClosed, ""},
		{"2027-01-18 21:00", PhaseOvernight, "2027-01-19"},
		// Before the night session existed: no night, the old day.
		{"2026-11-18 22:00", PhaseClosed, ""},
		{"2026-11-19 01:00", PhaseClosed, ""},
		{"2026-11-19 05:00", PhasePreMarket, "2026-11-19"},
		{"2026-11-19 18:00", PhasePostMarket, "2026-11-19"},
		{"2026-12-04 21:30", PhaseClosed, ""},
	}
	for _, tc := range cases {
		phase, day, known := cal.USEquityPhaseAt(nyAt(t, tc.at))
		if !known || phase != tc.phase || day.Date != tc.tradeDate {
			t.Errorf("%s: phase %q trade date %q known %v, want %q %q", tc.at, phase, day.Date, known, tc.phase, tc.tradeDate)
		}
	}
	if _, _, known := cal.USEquityPhaseAt(nyAt(t, "2031-03-03 10:00")); known {
		t.Error("an instant outside calendar coverage must be unknown, not closed")
	}
}

// Every instant before the first night keeps the calendar date, so nothing
// stored is re-dated; from then on the date rolls at 20:00 New York.
func TestUSEquityTradeDate(t *testing.T) {
	cases := []struct{ at, want string }{
		{"2026-11-18 22:00", "2026-11-18"},
		{"2026-12-04 23:59", "2026-12-04"},
		{"2026-12-06 19:59", "2026-12-06"},
		{"2026-12-06 20:00", "2026-12-07"},
		{"2026-12-07 19:59", "2026-12-07"},
		{"2026-12-07 20:30", "2026-12-08"},
		{"2026-12-11 20:30", "2026-12-12"},
		{"2026-12-13 18:30", "2026-12-13"},
		{"2026-12-24 18:00", "2026-12-24"},
		{"2026-12-24 20:30", "2026-12-25"},
	}
	for _, tc := range cases {
		if got := USEquityTradeDate(nyAt(t, tc.at)).Format(time.DateOnly); got != tc.want {
			t.Errorf("%s: trade date %s, want %s", tc.at, got, tc.want)
		}
	}
}

func TestUSEquityExtendedEnd(t *testing.T) {
	cal := New()
	cases := []struct{ at, want string }{
		{"2026-12-07 05:00", "2026-12-07 20:00"},
		{"2026-12-07 18:00", "2026-12-07 20:00"},
		{"2026-12-07 20:30", "2026-12-08 20:00"},
		{"2026-12-07 22:00", "2026-12-08 20:00"},
		{"2026-12-12 12:00", "2026-12-14 20:00"},
		// An early-close day still counts to 20:00: the answer errs late.
		{"2026-12-24 18:00", "2026-12-24 20:00"},
		{"2026-12-24 20:30", "2026-12-28 20:00"},
	}
	for _, tc := range cases {
		got, ok := cal.USEquityExtendedEnd(nyAt(t, tc.at))
		if !ok || !got.Equal(nyAt(t, tc.want)) {
			t.Errorf("%s: end %v ok %v, want %s", tc.at, got, ok, tc.want)
		}
	}
}

func TestUSEquityPhaseFollowsSimulatedSession(t *testing.T) {
	t.Cleanup(ClearSimulatedSessions)
	now := nyAt(t, "2026-12-12 12:00") // a Saturday
	SimulateSession(MarketUSEquity, Window{Open: now.Add(-time.Hour), Close: now.Add(time.Hour)})
	cal := New()
	if phase, _, _ := cal.USEquityPhaseAt(now); phase != PhaseRegular {
		t.Fatalf("inside a simulated session: phase %q, want regular", phase)
	}
	if phase, _, _ := cal.USEquityPhaseAt(now.Add(2 * time.Hour)); phase != PhaseClosed {
		t.Fatalf("after a simulated session: phase %q, want closed", phase)
	}
	SimulateSessionPhase(string(PhaseOvernight))
	if phase, _, _ := cal.USEquityPhaseAt(now); phase != PhaseOvernight {
		t.Fatalf("simulated night: phase %q, want overnight", phase)
	}
}
