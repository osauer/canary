// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"testing"
	"time"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The options calendar closes at 16:15 New York, the late close of SPY-style
// classes; single-stock options close at 16:00. Each class's own broker hours
// decide its close, never later than the calendar.
func TestAddClassOptionsCalendarUsesTheClassClose(t *testing.T) {
	ny, _ := time.LoadLocation("America/New_York")
	at := func(date, clock string) time.Time {
		v, err := time.ParseInLocation("2006-01-02 15:04", date+" "+clock, ny)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	const (
		stock   = "20261022:0830-20261022:1500;20261023:0830-20261023:1500"
		late    = "20261022:0830-20261022:1515;20261023:0830-20261023:1515"
		halfDay = "20261127:0830-20261127:1215"
	)
	for _, tc := range []struct {
		name, hours, tz, date, now, mode, close string
	}{
		{"stock class before its close", stock, "US/Central", "2026-10-22", "15:59", "live", "16:00"},
		{"stock class after its close", stock, "US/Central", "2026-10-22", "16:05", "planning", "16:00"},
		{"late class after the stock close", late, "US/Central", "2026-10-22", "16:05", "live", "16:15"},
		{"late class at the calendar close", late, "US/Central", "2026-10-22", "16:15", "planning", "16:15"},
		{"broker later than the calendar", "20261022:0830-20261022:1600", "US/Central", "2026-10-22", "16:10", "live", "16:15"},
		{"broker earlier than the stock close", "20261022:0830-20261022:1400", "US/Central", "2026-10-22", "15:30", "planning", "15:00"},
		{"hours missing", "", "US/Central", "2026-10-22", "16:05", "planning", "16:00"},
		{"zone missing", late, "", "2026-10-22", "16:05", "planning", "16:00"},
		{"hours unreadable", "20261022:0830+1515", "US/Central", "2026-10-22", "16:05", "planning", "16:00"},
		{"no broker window today", "20261023:0830-20261023:1515", "US/Central", "2026-10-22", "15:00", "live", "16:00"},
		{"half day stays at the calendar close", halfDay, "US/Central", "2026-11-27", "12:55", "live", "13:00"},
		{"half day after the calendar close", halfDay, "US/Central", "2026-11-27", "13:05", "planning", ""},
		{"weekend", late, "US/Central", "2026-10-24", "12:00", "planning", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := at(tc.date, tc.now)
			windows, ok := ibkrlib.ResolvedOrderContract{TimeZoneID: tc.tz, LiquidHours: tc.hours}.SessionWindows()
			got := ClassSessionAt(SessionAt(now), windows, ok, now)
			if got.Mode != tc.mode {
				t.Fatalf("mode %s, want %s (session %+v)", got.Mode, tc.mode, got.Current)
			}
			if tc.close != "" {
				want := at(tc.date, tc.close)
				if !got.Current.Close.Equal(want) || len(got.Current.Windows) == 0 || !got.Current.Windows[len(got.Current.Windows)-1].Close.Equal(want) {
					t.Fatalf("session close %s windows %+v, want %s", got.Current.Close.In(ny), got.Current.Windows, want)
				}
			}
			if got.Mode == "planning" && tc.date == "2026-10-22" {
				if got.Last == nil || got.Last.Date != "2026-10-22" || !got.Last.Close.Equal(at(tc.date, tc.close)) {
					t.Fatalf("the closed class session is not today's completed session: %+v", got.Last)
				}
				if got.Current.IsOpen || got.Current.NextOpen == nil || !got.Current.NextOpen.Equal(at("2026-10-23", "09:30")) {
					t.Fatalf("closed class does not reopen at the next session: %+v", got.Current)
				}
			}
		})
	}
}

func TestAddOptionsCalendarSchedulesClosedPeriodsAndFailsSafeOutsideCoverage(t *testing.T) {
	for _, tc := range []struct {
		at, mode, nextOpen, lastDate string
	}{
		{"2026-03-07T12:00:00-05:00", "planning", "2026-03-09T13:30:00Z", "2026-03-06"},
		{"2026-03-09T09:00:00-04:00", "planning", "2026-03-09T13:30:00Z", "2026-03-06"},
		{"2026-03-09T09:30:00-04:00", "live", "", "2026-03-06"},
		{"2026-11-27T13:15:00-05:00", "planning", "2026-11-30T14:30:00Z", "2026-11-27"},
		{"2026-09-07T12:00:00-04:00", "planning", "2026-09-08T13:30:00Z", "2026-09-04"},
		{"2029-01-02T12:00:00-05:00", "unavailable", "", ""},
	} {
		t.Run(tc.at, func(t *testing.T) {
			at, _ := time.Parse(time.RFC3339, tc.at)
			got := SessionAt(at)
			next, last := "", ""
			if got.Current.NextOpen != nil {
				next = got.Current.NextOpen.UTC().Format(time.RFC3339)
			}
			if got.Last != nil {
				last = got.Last.Date
			}
			if got.Mode != tc.mode || next != tc.nextOpen || last != tc.lastDate || got.Current.Market != "us_options" || got.Current.SourceURL == "" {
				t.Fatalf("lost calendar authority: mode=%s next=%s last=%s session=%+v", got.Mode, next, last, got.Current)
			}
			if tc.mode == "unavailable" && (got.Current.IsOpen || !got.Current.Open.IsZero() || got.Last != nil) {
				t.Fatal("invented a schedule outside coverage")
			}
		})
	}
}
