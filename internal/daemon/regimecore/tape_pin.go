// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
)

// ----------------------------------------------------------------------------
// Closed-date day-change pinning.
//
// On official non-trading dates (weekends, holidays) the gateway keeps
// serving SPY/VIX snapshots, but the two inputs behind the dashboard's
// day-change fields, the last print and the tick-9 previous-close anchor,
// can each reset independently while the market is closed (nightly gateway
// restart, resubscribes, frozen-mode snapshot differences). The rendered
// pair is then a mixture no market ever printed: one index can read +0.00%
// because its anchor rolled forward while the other still shows the last
// session's move. On closed dates the change fields therefore pin to the
// official daily closes of the last two completed sessions, and the
// *_change_basis contract fields say which sessions the number spans. When
// those closes can't be resolved the fields stay nil. Trading dates
// (including pre/post hours) are untouched: extended-hours prints are live
// information and the tape row exists to catch them.
//
// The closed-date key is rpc.TapeSessionFor, the same official-calendar
// authority the Stress read's session-aware severity demotion uses, so value
// pinning and severity demotion always agree on what a closed date is.

// tapePinLookbackDays is the calendar-day window for the
// closed-date pin's daily-bar fetch. Two completed sessions need ~4
// calendar days; 15 rides out holiday clusters, and the window gets its
// own HistoryCache entry, so closed-date reads cost at most one
// HMDS call per symbol per cache freshness window.
const tapePinLookbackDays = 15

// PrevSessionDates returns the last n completed US-equity trading
// session dates strictly before now's market-local date, newest first,
// as YYYY-MM-DD strings. Same day-by-day walkback as
// previousClose in quoterow; 21 calendar days of slack
// covers holiday clusters. Nil when the calendar can't resolve n
// sessions — callers treat that as pin-unavailable.
func PrevSessionDates(now time.Time, n int) []string {
	cal := marketcal.New()
	sess, err := cal.SessionAt(marketcal.MarketUSEquity, now)
	if err != nil {
		return nil
	}
	loc, err := time.LoadLocation(sess.Timezone)
	if err != nil {
		return nil
	}
	local := now.In(loc)
	var out []string
	for i := 1; i <= 21 && len(out) < n; i++ {
		day := local.AddDate(0, 0, -i).Format("2006-01-02")
		res, err := cal.Query(marketcal.Query{Market: marketcal.MarketUSEquity, Date: day, Days: 1})
		if err != nil {
			continue
		}
		if s := res.Session.State; s == marketcal.StateRegular || s == marketcal.StateEarlyClose {
			out = append(out, day)
		}
	}
	if len(out) < n {
		return nil
	}
	return out
}

// tapePin carries the official closes behind a pinned day change.
type tapePin struct {
	last, prev         float64
	lastDate, prevDate string
	basis              string
}

// closedDateTapePin resolves sym's official daily closes for the
// last two completed sessions, matching bars by exact session date so a
// stale series (or an early partial next-session bar) yields an honest
// miss instead of a wrong-session change. reason is the calendar's
// closed-date label ("weekend", a holiday name) for the basis string.
func closedDateTapePin(ctx context.Context, deps *Reader, sym string, now time.Time, reason string) (tapePin, bool) {
	if deps == nil || deps.history == nil {
		return tapePin{}, false
	}
	dates := PrevSessionDates(now, 2)
	if dates == nil {
		warnDeps(deps, "regime: %s closed-date day change: calendar could not resolve the last two sessions", sym)
		return tapePin{}, false
	}
	hctx, hcancel := context.WithTimeout(ctx, 20*time.Second)
	bars, err := deps.history(hctx, sym, tapePinLookbackDays)
	hcancel()
	if err != nil {
		warnDeps(deps, "regime: %s closed-date day change: history fetch failed: %v", sym, err)
		return tapePin{}, false
	}
	pin := tapePin{lastDate: dates[0], prevDate: dates[1]}
	for _, bar := range bars {
		switch HistoryBarSessionDate(bar) {
		case pin.lastDate:
			pin.last = bar.Close
		case pin.prevDate:
			pin.prev = bar.Close
		}
	}
	if pin.last <= 0 || pin.prev <= 0 {
		warnDeps(deps, "regime: %s closed-date day change: official closes %s/%s not in %d-bar history; withholding day change", sym, pin.prevDate, pin.lastDate, len(bars))
		return tapePin{}, false
	}
	if reason == "" {
		reason = "market closed"
	}
	pin.basis = fmt.Sprintf("official closes %s → %s (%s)", pin.prevDate, pin.lastDate, reason)
	return pin, true
}
