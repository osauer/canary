// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import (
	"strings"
	"time"
)

// LastCompletedSession returns market's last session completed at now, with its
// open and close, and the calendar entry for now's date, which may be a closed
// day. ok is false outside calendar coverage.
func LastCompletedSession(now time.Time, market Market) (Session, Session, bool) {
	if now.IsZero() {
		now = time.Now()
	}
	cal := NewWithClock(func() time.Time { return now })
	current, err := cal.SessionAt(market, now)
	if err != nil || current.State == StateUnknown {
		return Session{}, current, false
	}
	loc, err := time.LoadLocation(current.Timezone)
	if err != nil {
		return Session{}, current, false
	}
	local := now.In(loc)
	for offset := range 10 {
		day := local.AddDate(0, 0, -offset)
		at := time.Date(day.Year(), day.Month(), day.Day(), 12, 0, 0, 0, loc)
		session, sessionErr := cal.SessionAt(market, at)
		if sessionErr != nil || session.State == StateUnknown {
			return Session{}, current, false
		}
		if (session.State == StateRegular || session.State == StateEarlyClose) &&
			!session.Close.IsZero() && !session.Close.After(now) {
			return session, current, true
		}
	}
	return Session{}, current, false
}

// SessionClose returns when market's session on date (YYYY-MM-DD) closes. It
// is zero when the calendar has no session close for that date.
func SessionClose(market Market, date string) time.Time {
	if strings.TrimSpace(date) == "" {
		return time.Time{} // an empty query date means today
	}
	res, err := New().Query(Query{Market: market, Date: date, Days: 1})
	if err != nil || res.Session.Close.IsZero() {
		return time.Time{}
	}
	return res.Session.Close
}
