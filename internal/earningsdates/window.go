// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earningsdates

import (
	"strings"
	"time"
)

// Values measured by the backtest on the S&P 500 and Nasdaq-100, 2019 to
// 2026: the narrowest guard that held 99% of releases. The window uses them
// to warn. A window that could clear a rule would read them from the
// policy file instead.
const (
	// Guard is how many sessions the window reaches each side of the
	// estimate.
	Guard = 10
	// ScoredQuarters is how many past estimates a company needs, and how
	// many of the latest must have landed inside the guard, before its
	// window counts as measured.
	ScoredQuarters = 8
)

// IsSession reports whether a date is a trading session. The backtest
// counts weekdays; the daemon will pass its exchange calendar.
type IsSession func(time.Time) bool

// Weekdays treats every weekday as a session.
func Weekdays(day time.Time) bool {
	weekday := day.Weekday()
	return weekday != time.Saturday && weekday != time.Sunday
}

// AddSessions moves n sessions from day, forward for a positive n and back
// for a negative one.
func AddSessions(day time.Time, n int, session IsSession) time.Time {
	step := 1
	if n < 0 {
		step, n = -1, -n
	}
	for n > 0 {
		day = day.AddDate(0, 0, step)
		if session(day) {
			n--
		}
	}
	return day
}

// SessionsBetween counts the sessions from a to b: positive when b is
// later, negative when it is earlier, zero on the same day.
func SessionsBetween(a, b time.Time, session IsSession) int {
	sign := 1
	if b.Before(a) {
		a, b, sign = b, a, -1
	}
	count := 0
	for day := a; day.Before(b); {
		day = day.AddDate(0, 0, 1)
		if session(day) {
			count++
		}
	}
	return sign * count
}

// NextSession returns day when it is a session, else the next one.
func NextSession(day time.Time, session IsSession) time.Time {
	for !session(day) {
		day = day.AddDate(0, 0, 1)
	}
	return day
}

// sameQuarterTolerance is how far a past period end may sit from exactly a
// year before the target and still count as the same fiscal quarter.
const sameQuarterTolerance = 20 * 24 * time.Hour

// LastYear returns the release whose period ended closest to a year before
// periodEnd, within twenty days.
func LastYear(history []Release, periodEnd time.Time) (Release, bool) {
	target := periodEnd.AddDate(0, 0, -365)
	var best Release
	found := false
	for _, release := range history {
		gap := release.PeriodEnd.Sub(target).Abs()
		if gap > sameQuarterTolerance {
			continue
		}
		if !found || gap < best.PeriodEnd.Sub(target).Abs() {
			best, found = release, true
		}
	}
	return best, found
}

// Estimate is last year's release for the same fiscal quarter plus 364
// days, which keeps the weekday.
func Estimate(lastYear Release) time.Time {
	return lastYear.Date.AddDate(0, 0, 364)
}

// NextPeriodEnd predicts a period end a year after a past one: the last day
// of the same month when the past one was a month end, else 364 days later
// for a 52- or 53-week year.
func NextPeriodEnd(periodEnd time.Time) time.Time {
	if periodEnd.AddDate(0, 0, 1).Day() == 1 {
		return time.Date(periodEnd.Year()+1, periodEnd.Month()+1, 0, 0, 0, 0, 0, time.UTC)
	}
	return periodEnd.AddDate(0, 0, 364)
}

// DeadlineDays is the statutory time to file a periodic report after the
// period end: a 10-K takes 60, 75 or 90 days for a large accelerated, an
// accelerated or any other filer, a 10-Q 40 or 45.
func DeadlineDays(reportForm, category string) int {
	large := strings.Contains(category, "Large accelerated")
	accelerated := strings.Contains(category, "ccelerated") && !strings.Contains(category, "Non-accelerated")
	if reportForm == Form10K || reportForm == Form10KT {
		switch {
		case large:
			return 60
		case accelerated:
			return 75
		}
		return 90
	}
	if accelerated {
		return 40
	}
	return 45
}

// Window is where the next release of a fiscal quarter is expected.
type Window struct {
	Estimate time.Time
	// Opens is Guard sessions before the estimate.
	Opens time.Time
	// Ends is the later of Guard sessions after the estimate and the
	// report deadline. The window stays open past it until the report.
	Ends time.Time
	// Deadline is the statutory deadline for the period's report.
	Deadline time.Time
}

// NewWindow builds the window for the quarter a year after lastYear's,
// with the deadline counted from the predicted period end.
func NewWindow(lastYear Release, category string, session IsSession) Window {
	estimate := Estimate(lastYear)
	deadline := NextSession(NextPeriodEnd(lastYear.PeriodEnd).AddDate(0, 0, DeadlineDays(lastYear.ReportForm, category)), session)
	ends := AddSessions(estimate, Guard, session)
	if deadline.After(ends) {
		ends = deadline
	}
	return Window{
		Estimate: estimate,
		Opens:    AddSessions(estimate, -Guard, session),
		Ends:     ends,
		Deadline: deadline,
	}
}

// Score is one past release judged against the window built from the
// release a year before it.
type Score struct {
	Release Release
	Window  Window
	// Miss is the release date minus the estimate, in sessions.
	Miss int
}

// Scores judges every release that has one for the same fiscal quarter a
// year before it, in the order of releases.
func Scores(releases []Release, category string, session IsSession) []Score {
	var out []Score
	for i, release := range releases {
		lastYear, ok := LastYear(releases[:i], release.PeriodEnd)
		if !ok {
			continue
		}
		window := NewWindow(lastYear, category, session)
		out = append(out, Score{Release: release, Window: window, Miss: SessionsBetween(window.Estimate, release.Date, session)})
	}
	return out
}

// Measured reports whether a company's recent estimates qualify its window
// as measured: at least ScoredQuarters past misses, the latest
// ScoredQuarters of them all within Guard sessions. misses are ordered
// oldest first, in sessions, actual release minus estimate.
func Measured(misses []int) bool {
	if len(misses) < ScoredQuarters {
		return false
	}
	for _, miss := range misses[len(misses)-ScoredQuarters:] {
		if miss < -Guard || miss > Guard {
			return false
		}
	}
	return true
}
