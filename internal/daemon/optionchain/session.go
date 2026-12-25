// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// SessionState is the options session a pick is priced in: the current one, the
// last completed one, and the mode, live, planning or unavailable.
type SessionState struct {
	Current rpc.MarketSession
	Last    *rpc.MarketSession
	Mode    string
}

// SessionAt reads the options calendar.
func SessionAt(now time.Time) SessionState {
	completed, current, completedKnown := marketcal.LastCompletedSession(now, marketcal.MarketUSOptions)
	out := SessionState{Current: quotes.SessionRow(current), Mode: "unavailable"}
	if current.Market != marketcal.MarketUSOptions || current.State == marketcal.StateUnknown {
		return out
	}
	out.Mode = "planning"
	if current.IsOpen {
		out.Mode = "live"
	}
	if completedKnown {
		last := quotes.SessionRow(completed)
		out.Last = &last
	}
	return out
}

// ClassSession settles one Add read's options session from the first
// resolved call, so every row and the reported session share one class close.
type ClassSession struct {
	Calendar SessionState
	now      time.Time
	once     sync.Once
	settled  *SessionState
}

// NewClassSession starts from the calendar's session at now.
func NewClassSession(calendar SessionState, now time.Time) *ClassSession {
	return &ClassSession{Calendar: calendar, now: now}
}

// Of is the session of the class the read's first resolved call belongs to.
func (a *ClassSession) Of(call ibkrlib.ResolvedOrderContract) SessionState {
	a.once.Do(func() {
		windows, ok := call.SessionWindows()
		settled := ClassSessionAt(a.Calendar, windows, ok, a.now)
		a.settled = &settled
	})
	return *a.settled
}

// Result is read after every row has finished; a read without a resolved
// call reports the calendar.
func (a *ClassSession) Result() SessionState {
	if a.settled == nil {
		return a.Calendar
	}
	return *a.settled
}

// ClassSessionAt narrows the calendar's open options session to one
// option class's close. The calendar closes at the late 16:15 New York close
// of SPY-style classes, while single-stock options close with the stock
// market. The class's broker hours decide, never later than the calendar;
// without a broker window for the session, the stock market's close does.
func ClassSessionAt(calendar SessionState, windows []ibkrlib.TradingWindow, hoursOK bool, now time.Time) SessionState {
	if calendar.Mode != "live" {
		return calendar
	}
	session := calendar.Current
	closeAt, found := time.Time{}, false
	for _, w := range windows {
		if hoursOK && w.Open.Before(session.Close) && w.Close.After(session.Open) && (!found || w.Close.After(closeAt)) {
			closeAt, found = w.Close, true
		}
	}
	if !found {
		closeAt = session.Close.Add(-15 * time.Minute)
		if stock, err := marketcal.NewWithClock(func() time.Time { return now }).SessionAt(marketcal.MarketUSEquity, now); err == nil && stock.Date == session.Date && !stock.Close.IsZero() && !stock.Close.After(session.Close) {
			closeAt = stock.Close
		}
	}
	if closeAt.After(session.Close) {
		return calendar
	}
	if now.Before(closeAt) {
		calendar.Current = sessionClosingAt(session, closeAt)
		return calendar
	}
	// Read the calendar as it stands after the latest class close: the session
	// is complete and reopens at the next one; only its close is the class's.
	closed := SessionAt(session.Close)
	if closed.Mode != "planning" || closed.Current.Date != session.Date || closed.Last == nil || closed.Last.Date != session.Date {
		return SessionState{Current: calendar.Current, Mode: "unavailable"}
	}
	closed.Current = sessionClosingAt(closed.Current, closeAt)
	last := sessionClosingAt(*closed.Last, closeAt)
	closed.Last = &last
	return closed
}

func sessionClosingAt(session rpc.MarketSession, closeAt time.Time) rpc.MarketSession {
	session.Close = closeAt
	windows := make([]rpc.MarketWindow, 0, len(session.Windows))
	for _, w := range session.Windows {
		if w.Open.Before(closeAt) {
			if w.Close.After(closeAt) {
				w.Close = closeAt
			}
			windows = append(windows, w)
		}
	}
	session.Windows = windows
	return session
}
