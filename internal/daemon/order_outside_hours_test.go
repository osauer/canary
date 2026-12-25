// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func nyInstant(t *testing.T, v string) time.Time {
	t.Helper()
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	at, err := time.ParseInLocation("2006-01-02 15:04", v, ny)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

// A DAY order marked to work outside regular hours is still working until
// 20:00 New York. Read as expired an hour after the 16:00 close, it showed as
// closed and could not be cancelled while the broker still held it.
func TestInferDayOrderExpiryKeepsAnOutsideHoursOrderUntilTheEveningEnds(t *testing.T) {
	placed := nyInstant(t, "2026-12-07 08:00")
	view := func(outside bool) rpc.OrderView {
		return rpc.OrderView{Open: true, CancelEligible: true, ModifyEligible: true, TIF: rpc.OrderTIFDay, SecType: "STK", Symbol: "SYNTH",
			Exchange: "SMART", Currency: "USD", OutsideRTH: outside, UpdatedAt: placed}
	}
	cases := []struct {
		name    string
		outside bool
		now     string
		open    bool
	}{
		{"marked, 18:00 the same day", true, "2026-12-07 18:00", true},
		{"marked, 20:30 the same day", true, "2026-12-07 20:30", true},
		{"marked, an hour past 20:00", true, "2026-12-07 21:01", false},
		{"plain, 16:30", false, "2026-12-07 16:30", true},
		{"plain, 17:01 as before", false, "2026-12-07 17:01", false},
	}
	for _, tc := range cases {
		views := []rpc.OrderView{view(tc.outside)}
		orderbook.InferDayOrderExpiry(views, nyInstant(t, tc.now))
		if views[0].Open != tc.open || views[0].CancelEligible != tc.open {
			t.Errorf("%s: open %v cancel-eligible %v, want %v", tc.name, views[0].Open, views[0].CancelEligible, tc.open)
		}
	}
	// A marked order placed in the evening pause belongs to the next day.
	late := view(true)
	late.UpdatedAt = nyInstant(t, "2026-12-07 20:30")
	views := []rpc.OrderView{late}
	orderbook.InferDayOrderExpiry(views, nyInstant(t, "2026-12-08 19:00"))
	if !views[0].Open {
		t.Error("a marked order placed after 20:00 was read as expired during the next day's after-hours")
	}
}

// An order sent seconds before the close can reach the broker after it and
// work the next session. While the broker reports it working after the close,
// the calendar alone does not read it as expired.
func TestADayOrderReportedAfterTheCloseIsNotReadAsExpired(t *testing.T) {
	view := func(at string) []rpc.OrderView {
		return []rpc.OrderView{{Open: true, CancelEligible: true, TIF: rpc.OrderTIFDay, SecType: "STK", Symbol: "SYNTH", Exchange: "SMART", Currency: "USD",
			OrderRef: "day1", UpdatedAt: nyInstant(t, at)}}
	}
	late := view("2026-12-07 16:30")
	orderbook.InferDayOrderExpiry(late, nyInstant(t, "2026-12-08 10:00"))
	if !late[0].Open || !late[0].CancelEligible {
		t.Errorf("an order the broker reported after the close was read as expired: %+v", late[0])
	}
	orderbook.InferDayOrderExpiry(late, nyInstant(t, "2026-12-08 17:01"))
	if late[0].Open {
		t.Error("it outlived the next session too")
	}
	early := view("2026-12-07 15:00")
	orderbook.InferDayOrderExpiry(early, nyInstant(t, "2026-12-07 17:01"))
	if early[0].Open {
		t.Error("an order last heard of before the close was not read as expired")
	}
}

func TestOutsideHoursRefusal(t *testing.T) {
	stock := rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	at := func(phase marketcal.Phase, known bool) *Server {
		return &Server{testSeams: serverTestSeams{orderStockPhaseAt: func(time.Time) (marketcal.Phase, bool) { return phase, known }}}
	}
	now := time.Unix(1, 0)
	for _, phase := range []marketcal.Phase{marketcal.PhasePreMarket, marketcal.PhaseRegular, marketcal.PhasePostMarket} {
		if err := at(phase, true).outsideHoursRefusal(stock, rpc.OrderTypeLMT, true, now); err != nil {
			t.Errorf("%s: a marked limit is refused: %v", phase, err)
		}
	}
	for _, phase := range []marketcal.Phase{marketcal.PhaseOvernight, marketcal.PhaseClosed} {
		err := at(phase, true).outsideHoursRefusal(stock, rpc.OrderTypeLMT, true, now)
		if err == nil || !outsideHoursRefused(err) {
			t.Errorf("%s: a marked limit is not refused with %s: %v", phase, previewOutsideHoursCode, err)
		}
		// The wording must not read as the closed-session refusals clients
		// match by text.
		if err != nil && (strings.Contains(err.Error(), "requires an open market session") || strings.Contains(err.Error(), "regular session is closed")) {
			t.Errorf("%s: refusal reads as a closed-session refusal: %v", phase, err)
		}
		if err := at(phase, true).outsideHoursRefusal(stock, rpc.OrderTypeLMT, false, now); err != nil {
			t.Errorf("%s: an unmarked order is refused: %v", phase, err)
		}
	}
	if err := at("", false).outsideHoursRefusal(stock, rpc.OrderTypeLMT, true, now); err == nil {
		t.Error("outside calendar coverage a marked order must be refused, not waved through")
	}
	for _, orderType := range []string{rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT} {
		if err := at(marketcal.PhaseRegular, true).outsideHoursRefusal(stock, orderType, true, now); err == nil {
			t.Errorf("%s: the mark is accepted on a trailing stop", orderType)
		}
	}
	// Another market keeps the mark as it was.
	xetra := rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Exchange: "IBIS", Currency: "EUR"}
	if err := at(marketcal.PhaseOvernight, true).outsideHoursRefusal(xetra, rpc.OrderTypeLMT, true, now); err != nil {
		t.Errorf("a non-US stock is judged by the US night: %v", err)
	}
}

// The real calendar behind the rule: Sunday afternoon and the first night
// refuse, Monday's after-hours allows.
func TestOutsideHoursRefusalByTheCalendar(t *testing.T) {
	stock := rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	s := &Server{
		testSeams: serverTestSeams{
			orderStockPhaseAt: func(at time.Time) (marketcal.Phase, bool) {
				phase, _, known := marketcal.New().USEquityPhaseAt(at)
				return phase, known
			},
		},
	}
	for at, refused := range map[string]bool{
		"2026-12-06 15:00": true, "2026-12-06 21:30": true, "2026-12-07 02:00": true, "2026-12-07 05:00": false,
		"2026-12-07 12:00": false, "2026-12-07 19:59": false, "2026-12-07 20:00": true, "2026-12-25 12:00": true,
	} {
		if err := s.outsideHoursRefusal(stock, rpc.OrderTypeLMT, true, nyInstant(t, at)); (err != nil) != refused {
			t.Errorf("%s: refused %v, want %v (%v)", at, err != nil, refused, err)
		}
	}
}

func outsideHoursRefused(err error) bool {
	refusal, ok := errors.AsType[*previewRefusal](err)
	if !ok {
		return false
	}
	for _, b := range refusal.blockers {
		if b.Code == previewOutsideHoursCode {
			return true
		}
	}
	return false
}

// Halts matter whenever stocks can trade: at night, and in the minutes
// before a night session, when corporate-action halts are declared. Before,
// only 04:00 to 20:00 was watched.
func TestTradingHaltsWatchedFollowsTheTradeDay(t *testing.T) {
	for at, want := range map[string]bool{
		"2026-12-07 22:00": true,  // night
		"2026-12-06 21:30": true,  // Sunday night
		"2026-12-07 20:56": true,  // corporate-action halts for the night
		"2026-12-07 20:30": false, // the pause
		"2026-12-07 10:00": true,
		"2026-12-07 05:00": true,
		"2026-12-12 12:00": false, // Saturday
		"2026-12-24 21:30": false, // no night before a holiday
		"2026-11-18 22:00": false, // before the night session existed
	} {
		if got := usTradingHaltsWatched(nyInstant(t, at)); got != want {
			t.Errorf("%s: watched %v, want %v", at, got, want)
		}
	}
}

// A fill after 20:00 New York carries the next trade date since the night
// session began; every earlier decision keeps the sessions it had.
func TestEdgeDecisionSessionsFollowTheTradeDate(t *testing.T) {
	cases := []struct{ at, prior, own string }{
		{"2026-12-07 12:00", "2026-12-04", "2026-12-07"},
		{"2026-12-07 21:30", "2026-12-07", "2026-12-08"},
		{"2026-12-06 21:30", "2026-12-04", "2026-12-07"},
		{"2026-12-11 20:30", "2026-12-11", ""},
		{"2026-12-24 20:30", "2026-12-24", ""},
		// Before the night session: the calendar date, as always.
		{"2026-11-18 21:30", "2026-11-17", "2026-11-18"},
		{"2026-11-21 12:00", "2026-11-20", ""},
	}
	for _, tc := range cases {
		prior, own := edgeDecisionSessions(nyInstant(t, tc.at))
		if prior != tc.prior || own != tc.own {
			t.Errorf("%s: prior %q own %q, want %q %q", tc.at, prior, own, tc.prior, tc.own)
		}
	}
}

// A stock the request names by contract id alone, or a trail spelled in
// lower case, does not slip past the rule.
func TestOutsideHoursRefusalDoesNotFailOpen(t *testing.T) {
	night := &Server{testSeams: serverTestSeams{orderStockPhaseAt: func(time.Time) (marketcal.Phase, bool) { return marketcal.PhaseOvernight, true }}}
	if err := night.outsideHoursRefusal(rpc.ContractParams{ConID: 756733}, "", true, time.Unix(1, 0)); err == nil {
		t.Error("a marked order on a contract named by id alone passed at night")
	}
	day := &Server{testSeams: serverTestSeams{orderStockPhaseAt: func(time.Time) (marketcal.Phase, bool) { return marketcal.PhaseRegular, true }}}
	if err := day.outsideHoursRefusal(rpc.ContractParams{Symbol: "SYNTH", SecType: "STK", Currency: "USD"}, "trail limit", true, time.Unix(1, 0)); err == nil {
		t.Error("a lower-case trail carried the mark")
	}
}
