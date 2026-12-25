// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestCashSweepPaymentCalendarsAreNotStockCalendars(t *testing.T) {
	parse := func(v string) time.Time {
		d, err := time.Parse(time.DateOnly, v)
		if err != nil {
			t.Fatal(err)
		}
		return d.Add(12 * time.Hour)
	}
	for _, tc := range []struct {
		ccy, trade, want string
		lag              int
	}{
		{"USD", "2026-10-09", "2026-10-13", 1}, // Columbus Day
		{"USD", "2026-11-10", "2026-11-12", 1}, // Veterans Day
		{"USD", "2026-07-02", "2026-07-03", 1}, // Fedwire open, equities closed
		{"EUR", "2026-04-02", "2026-04-07", 1}, // Good Friday + Easter Monday
		{"EUR", "2026-04-30", "2026-05-05", 2}, // Lag is route evidence, not T+1
	} {
		got, reason := SettlementDate(tc.ccy, "SMART", new(tc.lag), "2028-12-31", parse(tc.trade))
		if reason != "" || got.Format(time.DateOnly) != tc.want {
			t.Fatalf("%s %s: %v %s", tc.ccy, tc.trade, got, reason)
		}
	}
	for _, tc := range []struct {
		ccy, trade string
		lag        *int
		valid      string
	}{
		{"USD", "2026-10-01", nil, "2028-12-31"},
		{"USD", "2026-10-01", new(1), "2026-09-30"},
		{"USD", "2028-12-29", new(1), "2029-12-31"},
		{"GBP", "2026-10-01", new(1), "2028-12-31"},
	} {
		if _, reason := SettlementDate(tc.ccy, "SMART", tc.lag, tc.valid, parse(tc.trade)); reason == "" {
			t.Fatalf("unsupported evidence guessed: %+v", tc)
		}
	}
}

func TestCashSweepDefaultRouteFollowsTheMarketCycle(t *testing.T) {
	day := func(v string) time.Time {
		d, err := time.Parse(time.DateOnly, v)
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	for _, tc := range []struct {
		ccy, day string
		days     int
	}{
		{"USD", "2026-10-02", 1},
		{"USD", "2028-06-30", 1},
		{"EUR", "2026-10-02", 2},
		{"EUR", "2027-10-08", 2}, // last Friday under CSDR T+2
		{"EUR", "2027-10-11", 1}, // Regulation (EU) 2025/2075
	} {
		exchange, days, ok := defaultRoute(tc.ccy, day(tc.day))
		if !ok || exchange != "SMART" || days != tc.days {
			t.Fatalf("%s %s: %q T+%d %v, want SMART T+%d", tc.ccy, tc.day, exchange, days, ok, tc.days)
		}
	}
	for _, ccy := range []string{"GBP", "CAD", "CHF", ""} {
		if _, _, ok := defaultRoute(ccy, day("2026-10-02")); ok {
			t.Fatalf("%q gained a route without a payment calendar", ccy)
		}
	}
}

func TestCashSweepRouteForPrefersThePolicyAndNeedsNoDate(t *testing.T) {
	at := time.Date(2026, 10, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name         string
		ccy          string
		cfg          policyfiles.SweepCurrency
		at           time.Time
		wantExchange string
		wantDays     int
		wantSource   string
		wantReason   string
	}{
		{"fresh install or upgraded file", "USD", policyfiles.SweepCurrency{}, at, "SMART", 1, rpc.CashSweepSettlementSourceDefault, ""},
		{"EUR default", "EUR", policyfiles.SweepCurrency{}, at, "SMART", 2, rpc.CashSweepSettlementSourceDefault, ""},
		{"EUR trade day is Berlin's", "EUR", policyfiles.SweepCurrency{}, time.Date(2027, 10, 10, 23, 30, 0, 0, time.UTC), "SMART", 1, rpc.CashSweepSettlementSourceDefault, ""},
		{"full override", "USD", policyfiles.SweepCurrency{SettlementExchange: "SMART", SettlementDays: new(3)}, at, "SMART", 3, rpc.CashSweepSettlementSourcePolicy, ""},
		{"lag override keeps the default exchange", "USD", policyfiles.SweepCurrency{SettlementDays: new(2)}, at, "SMART", 2, rpc.CashSweepSettlementSourcePolicy, ""},
		{"exchange override keeps the default lag", "EUR", policyfiles.SweepCurrency{SettlementExchange: "IBIS"}, at, "IBIS", 2, rpc.CashSweepSettlementSourceDefault, ""},
		{"an owner end date still ends the route", "USD", policyfiles.SweepCurrency{SettlementValidThrough: "2026-10-01"}, at, "SMART", 1, rpc.CashSweepSettlementSourceDefault, "settlement_valid_through has passed"},
		{"an owner end date in the future", "USD", policyfiles.SweepCurrency{SettlementValidThrough: "2026-10-02"}, at, "SMART", 1, rpc.CashSweepSettlementSourceDefault, ""},
		{"no calendar, no route", "GBP", policyfiles.SweepCurrency{}, at, "", 0, rpc.CashSweepSettlementSourcePolicy, "no verified payment calendar"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := RouteFor(tc.ccy, tc.cfg, tc.at)
			if r.Exchange != tc.wantExchange || r.Source != tc.wantSource || (tc.wantDays == 0) != (r.Days == nil) || r.Days != nil && *r.Days != tc.wantDays ||
				r.ValidThrough != string(tc.cfg.SettlementValidThrough) {
				t.Fatalf("route = %+v (days %v), want %s T+%d %s", r, r.Days, tc.wantExchange, tc.wantDays, tc.wantSource)
			}
			_, reason := SettlementDate(tc.ccy, r.Exchange, r.Days, r.ValidThrough, tc.at)
			if tc.wantReason == "" && reason != "" || tc.wantReason != "" && !strings.Contains(reason, tc.wantReason) && !strings.Contains(reason, "lag or exchange") {
				t.Fatalf("settlement date reason %q, want %q", reason, tc.wantReason)
			}
		})
	}
	if r := RouteFor("USD", policyfiles.SweepCurrency{SettlementDays: new(1)}, time.Time{}); r.Exchange != "" || r.Days == nil {
		t.Fatalf("an unknown clock invented a default exchange: %+v", r)
	}
}
