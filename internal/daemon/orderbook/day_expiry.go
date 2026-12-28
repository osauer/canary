// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// InferDayOrderExpiry marks non-terminal stock/ETF DAY orders whose effective
// session closed well in the past as expired_inferred. It complements the
// broker open-order snapshot reconcile (order_reconcile.go): calendar
// inference closes DAY rows immediately after their session, without waiting
// for the next snapshot sweep, and works even while disconnected. The state
// is local calendar inference, never broker-confirmed: rows are closed for
// display and duplicate-suppression but stay cancel-ineligible.
//
// The session counts from the order's last evidence, not from its first
// event. The first can be a preview from before the close of an order sent
// after it, and an order the broker reports working after the close may be
// held for the next session: read as expired, it could be placed twice. An
// order that is gone although a late report came is closed by the broker's
// open-order snapshot.
func InferDayOrderExpiry(views []rpc.OrderView, now time.Time) {
	cal := marketcal.New()
	for i := range views {
		view := &views[i]
		if !view.Open {
			continue
		}
		deadline, ok := dayOrderEnd(cal, *view)
		// One hour of margin past the close absorbs late broker callbacks.
		if !ok || now.Before(deadline.Add(time.Hour)) {
			continue
		}
		view.LifecycleStatus = rpc.OrderLifecycleExpiredInferred
		view.Open = false
		view.ModifyEligible = false
		view.CancelEligible = false
		view.LastMessage = "DAY order is past its session close; expiry inferred locally (not broker-confirmed)"
	}
}

// dayOrderEnd is when the session of a stock or ETF DAY order's last evidence
// ends, and false for an order the calendar never expires.
func dayOrderEnd(cal *marketcal.Calendar, view rpc.OrderView) (time.Time, bool) {
	if !strings.EqualFold(view.TIF, rpc.OrderTIFDay) || view.UpdatedAt.IsZero() ||
		!strings.EqualFold(view.SecType, "STK") && !strings.EqualFold(view.SecType, "ETF") {
		return time.Time{}, false
	}
	return dayOrderSessionDeadline(cal, view, view.UpdatedAt)
}

// dayOrderSessionDeadline returns the close of the first session whose close
// follows placement; a US stock order allowed outside regular hours ends
// instead at the first 20:00 New York trade-day end after placement. An order
// placed off-hours works the *next* session, so placement-day inference would
// mark it dead prematurely and let the duplicate-suppression layer place a
// doubled order at the open.
func dayOrderSessionDeadline(cal *marketcal.Calendar, view rpc.OrderView, placed time.Time) (time.Time, bool) {
	market := marketcal.ListingMarket(view.PrimaryExch, view.Exchange, view.Currency)
	// A US stock order marked to work outside regular hours is the broker's
	// until the trade day ends at 20:00 New York, not until the 16:00 close.
	if view.OutsideRTH && market == marketcal.MarketUSEquity {
		return cal.USEquityExtendedEnd(placed)
	}
	ses, err := cal.SessionAt(market, placed)
	if err != nil {
		return time.Time{}, false
	}
	if !ses.Close.IsZero() && placed.Before(ses.Close) {
		return ses.Close, true
	}
	if ses.NextClose != nil {
		return *ses.NextClose, true
	}
	return time.Time{}, false
}
