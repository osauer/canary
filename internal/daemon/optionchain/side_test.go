// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// Lower call delta for longer expiries.
func TestAddDeltaBandsFollowDaysToExpiry(t *testing.T) {
	for _, tc := range []struct {
		dte      int
		min, max float64
	}{{13, .5, .7}, {21, .5, .7}, {22, .35, .5}, {29, .35, .5}, {45, .35, .5}, {57, .25, .4}, {120, .25, .4}} {
		if b := callSide.BandForDTE(tc.dte); b.Min != tc.min || b.Max != tc.max {
			t.Errorf("%d days: %+v, want %v–%v", tc.dte, b, tc.min, tc.max)
		}
	}
}

func TestAddHorizonSkipsWeekAndKeepsDistinctRanges(t *testing.T) {
	now := time.Date(2026, 10, 21, 15, 0, 0, 0, time.UTC)
	rows := []rpc.SetupOptionExpiry{{Date: "20261028"}, {Date: "20261030"}, {Date: "20261120"}, {Date: "20261218"}, {Date: "20270219"}}
	for _, test := range []struct {
		target, min, max int
		want             string
	}{{14, 8, 21, "20261030"}, {30, 22, 45, "20261120"}, {60, 46, 90, "20261218"}, {120, 91, 150, "20270219"}} {
		date, _ := HorizonExpiry(rows, test.target, test.min, test.max, now)
		if date != test.want {
			t.Fatalf("%d: %s", test.target, date)
		}
	}
}

// The bands judge a put's delta without its sign, and a contract between or
// past horizons takes the nearest earlier horizon's band.
func TestAddSideBands(t *testing.T) {
	puts, calls := defaultSide("P"), defaultSide("C")
	for _, tc := range []struct {
		side    Side
		dte     int
		min, mx float64
	}{
		{calls, 3, .5, .7}, {calls, 21, .5, .7}, {calls, 22, .35, .5}, {calls, 57, .25, .4}, {calls, 200, .25, .4},
		{puts, 10, .3, .4}, {puts, 60, .25, .35}, {puts, 90, .2, .3}, {puts, 300, .2, .3},
	} {
		if b := tc.side.BandForDTE(tc.dte); b.Min != tc.min || b.Max != tc.mx {
			t.Errorf("%s %d days: band %+v, want %v–%v", tc.side.Word(), tc.dte, b, tc.min, tc.mx)
		}
	}
	c := contractIn("P", 35)
	if !puts.holds(c, -.35) || puts.holds(c, .35) || puts.holds(c, -.5) {
		t.Fatal("put delta is not judged by its size")
	}
}

// contractIn is a standard option expiring dte days from today in New
// York, as HorizonExpiry counts them.
func contractIn(right string, dte int) *rpc.ContractParams {
	loc, _ := time.LoadLocation("America/New_York")
	today := time.Now().In(loc)
	expiry := time.Date(today.Year(), today.Month(), today.Day()+dte, 0, 0, 0, 0, time.UTC).Format("20060102")
	return &rpc.ContractParams{ConID: 1, Symbol: "ABC", SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: expiry, Strike: 100, Right: right, Multiplier: 100, TradingClass: "ABC"}
}
