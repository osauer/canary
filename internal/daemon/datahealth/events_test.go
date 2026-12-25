// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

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
		if got := haltsWatched(newYorkMinute(t, at)); got != want {
			t.Errorf("%s: watched %v, want %v", at, got, want)
		}
	}
}

// Trading halts only matter while US equities trade. When Nasdaq's halts
// feed stopped answering on a Saturday, `canary status` read ATTENTION for a
// feed nothing could use until Monday. While no US exchange trades (a
// weekend or holiday, or outside 04:00 to 20:00 New York time) a stale or
// failing halts feed is not due; during trading hours it is still a concern.
func TestTradingHaltsFeedIsNotDueWhileUSMarketsAreClosed(t *testing.T) {
	ny := marketcal.NewYork()
	for _, tc := range []struct {
		name string
		at   time.Time
		want string
	}{
		{"Saturday", time.Date(2026, 11, 21, 6, 17, 0, 0, ny), "not_due"},
		{"Monday 03:00 New York", time.Date(2026, 11, 23, 3, 0, 0, 0, ny), "not_due"},
		{"Monday 10:00 New York", time.Date(2026, 11, 23, 10, 0, 0, 0, ny), "limited"},
		{"Monday 19:30 New York, after hours", time.Date(2026, 11, 23, 19, 30, 0, 0, ny), "limited"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Ledger{}
			clock := func() time.Time { return tc.at.UTC() }
			health := rpc.SourceHealth{Source: "trading_halts", Status: rpc.SourceStatusStale, AsOf: tc.at.Add(-10 * time.Minute), AgeSeconds: 600, MaxAgeSeconds: 60, Confidence: "medium-low",
				FingerprintStability: rpc.FingerprintStabilitySemanticBuckets, Notes: []string{"using stale cached Nasdaq trade-halt RSS feed: timeout"}}
			s.RecordEvents(rpc.MarketEventsResult{AsOf: tc.at, SourceHealth: []rpc.SourceHealth{health}}, nil, broker.SessionBinding{}, clock)
			row, ok := s.Observed("events:trading_halts", tc.at)
			if !ok || row.State != tc.want {
				t.Fatalf("halts row %+v (ok=%v), want state %s", row, ok, tc.want)
			}
			if tc.want == "not_due" && len(row.ProblemIDs) != 0 {
				t.Fatalf("a closed-market halts outage still counts as a concern: %+v", row)
			}
		})
	}
}
