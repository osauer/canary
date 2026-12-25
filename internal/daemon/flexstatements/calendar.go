// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
)

// Flex statement schedule: which completed New York date the daily broker
// check targets, and when the window for that check opens.
//
// IBKR publishes a securities statement for each US session day shortly
// after New York midnight. A weekend or exchange-holiday date carries no
// statement, and asking for one is not a safe no-op: since the query was
// re-created in late August 2026, every Sunday run that requested a range
// ending on the Saturday came back with the undocumented Flex code 1025,
// while Friday- and Sunday-ended ranges kept landing. The target therefore
// advances only across session days. A non-session day presents the same
// target as the previous check, so the scheduler reports it current without
// a broker call and names the next window instead.

const (
	scheduleZone  = "Europe/Berlin"
	reportingZone = "America/New_York"
	// IBKR says securities statements are available around midnight New
	// York. 06:30 Berlin is 00:30 there, or 01:30 during the weeks when
	// only one side observes daylight saving, so the date has always closed.
	morningHour   = 6
	morningMinute = 30
	// sessionLookbackDays bounds the walk back to the latest session
	// day. The longest closure the embedded calendar models is a holiday
	// beside a weekend, so ten days is generous.
	sessionLookbackDays = 10
)

// DailyWindow names the daily broker check at now: the latest completed
// statement date and the local morning window in which its first attempt
// may run. The check is evaluated every calendar day; the target only moves
// on session days, so an unchanged target means nothing new is due.
func DailyWindow(now time.Time) (targetDate, firstAttempt time.Time) {
	return LatestCompletedDate(now), morningWindow(now.In(scheduleLocation()))
}

// LatestCompletedDate returns the most recent New York calendar date
// that has closed and carried a US equity session, as a UTC midnight date.
// IBKR documents its reporting window in Eastern time, so a Canary host must
// not derive this date from its own local calendar. A date the embedded
// calendar does not cover falls back to the plain completed date rather than
// blocking the check.
func LatestCompletedDate(now time.Time) time.Time {
	completed := completedReportingDate(now)
	for offset := range sessionLookbackDays {
		day := completed.AddDate(0, 0, -offset)
		sessionDay, vouched := statementDay(day)
		if !vouched {
			return completed
		}
		if sessionDay {
			return day
		}
	}
	return completed
}

// nextDailyWindow returns when the check after target first runs: the
// morning window on the day after the next session day. It is zero when the
// embedded calendar cannot vouch for the days that follow target.
func nextDailyWindow(target time.Time) time.Time {
	target = DateUTC(target)
	if target.IsZero() {
		return time.Time{}
	}
	for offset := range sessionLookbackDays {
		day := target.AddDate(0, 0, offset+1)
		sessionDay, vouched := statementDay(day)
		if !vouched {
			return time.Time{}
		}
		if sessionDay {
			return morningWindow(day.AddDate(0, 0, 1))
		}
	}
	return time.Time{}
}

// completedReportingDate is the New York calendar date before now, as a
// UTC midnight date, whether or not it carried a session.
func completedReportingDate(now time.Time) time.Time {
	completed := now.In(ReportingLocation()).AddDate(0, 0, -1)
	return time.Date(completed.Year(), completed.Month(), completed.Day(), 0, 0, 0, 0, time.UTC)
}

// statementDay reports whether IBKR publishes a securities statement for
// the New York calendar date, which is exactly on US equity session days
// including early closes. vouched is false when the date lies outside the
// embedded official calendar's coverage.
func statementDay(date time.Time) (sessionDay, vouched bool) {
	noon := time.Date(date.Year(), date.Month(), date.Day(), 12, 0, 0, 0, ReportingLocation())
	session, err := marketcal.New().SessionAt(marketcal.MarketUSEquity, noon)
	if err != nil {
		return false, false
	}
	switch session.State {
	case marketcal.StateRegular, marketcal.StateEarlyClose:
		return true, true
	case marketcal.StateClosed, marketcal.StateHoliday:
		return false, true
	default:
		return false, false
	}
}

// morningWindow is the Berlin morning window on day's calendar date, as
// UTC. Only day's year, month, and day fields are read.
func morningWindow(day time.Time) time.Time {
	return time.Date(day.Year(), day.Month(), day.Day(), morningHour, morningMinute, 0, 0, scheduleLocation()).UTC()
}

func scheduleLocation() *time.Location {
	if location, err := time.LoadLocation(scheduleZone); err == nil {
		return location
	}
	return time.FixedZone("CET", 60*60)
}

// saturdayMaintenance reports an instant on a Saturday, New York date,
// when IBKR's Flex service answers code 1025 for its weekend maintenance. It
// did so from 00:10 to about 02:10 New York time on 17 Oct, 7 Nov and 14 Nov
// 2026, and past 03:30 on 21 Nov, so the whole Saturday counts. It is IBKR's
// schedule, not owner policy.
func saturdayMaintenance(at time.Time) bool {
	if at.IsZero() {
		return false
	}
	return at.In(ReportingLocation()).Weekday() == time.Saturday
}

// ReportingLocation is the clock IBKR dates its reports on.
func ReportingLocation() *time.Location {
	if location, err := time.LoadLocation(reportingZone); err == nil {
		return location
	}
	return time.FixedZone("EST", -5*60*60)
}

// DateUTC is value's UTC calendar date at midnight, zero for a zero value.
func DateUTC(value time.Time) time.Time {
	if value.IsZero() {
		return time.Time{}
	}
	value = value.UTC()
	return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, time.UTC)
}
