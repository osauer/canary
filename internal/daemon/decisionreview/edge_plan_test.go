// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
)

func TestEdgeBarRefreshPlanRequiresContractSpecificFullSeed(t *testing.T) {
	now := time.Date(2026, time.August, 27, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-time.Hour)
	proved := now.Add(-24 * time.Hour)
	cases := map[string]struct {
		globalFullDue bool
		series        edgeSeries
		wantLookback  int
		wantFetch     bool
	}{
		"new contract despite recent global refresh": {
			series: edgeSeries{FetchedAt: recent}, wantLookback: FullLookbackDays, wantFetch: true,
		},
		"recent contract proof skips duplicate refresh": {
			series: edgeSeries{FetchedAt: recent, FullRevalidatedAt: proved}, wantFetch: false,
		},
		"stale daily refresh keeps proven contract bounded": {
			series: edgeSeries{FetchedAt: now.Add(-dailyRefreshAfter), FullRevalidatedAt: proved}, wantLookback: DailyLookbackDays, wantFetch: true,
		},
		"expired contract proof forces full refresh": {
			series: edgeSeries{FetchedAt: recent, FullRevalidatedAt: now.Add(-FullRevalidateAfter)}, wantLookback: FullLookbackDays, wantFetch: true,
		},
		"global refresh forces full refresh": {
			globalFullDue: true, series: edgeSeries{FetchedAt: recent, FullRevalidatedAt: proved}, wantLookback: FullLookbackDays, wantFetch: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			lookback, fetch := refreshPlan(now, tc.globalFullDue, tc.series)
			if lookback != tc.wantLookback || fetch != tc.wantFetch {
				t.Fatalf("plan=(lookback=%d fetch=%v) want (%d %v)", lookback, fetch, tc.wantLookback, tc.wantFetch)
			}
		})
	}
}

// An option whose closes could not be read is asked again after an hour, not
// on every rebuild: a rebuild runs on each statement fetch and each broker
// reconnect, and a failing contract would otherwise be asked for a year of
// bars each time. A stock is never held back this way.
func TestEdgeOptionFetchWaitsAfterAFailure(t *testing.T) {
	now := time.Date(2026, 3, 2, 15, 0, 0, 0, time.UTC)
	option := Contract{ConID: 2, Option: true}
	for name, tc := range map[string]struct {
		spec   Contract
		series edgeSeries
		want   bool
	}{
		"never asked":               {option, edgeSeries{}, true},
		"failed ten minutes ago":    {option, edgeSeries{FailedAt: now.Add(-10 * time.Minute), FailedRead: optionReadVersion}, false},
		"an older read just failed": {option, edgeSeries{FailedAt: now.Add(-10 * time.Minute), FailedRead: optionReadVersion - 1}, true},
		"failed two hours ago":      {option, edgeSeries{FailedAt: now.Add(-2 * time.Hour), FailedRead: optionReadVersion}, true},
		"a stock that just failed":  {Contract{ConID: 1}, edgeSeries{FailedAt: now.Add(-time.Minute)}, true},
	} {
		if got := fetchDueAfterFailure(now, tc.spec, tc.series); got != tc.want {
			t.Fatalf("%s: due=%v, want %v", name, got, tc.want)
		}
	}
}

// When the first three option reads of a rebuild all fail and none has
// answered, the read itself is taken to be failing and the rest of the list
// is not sent after it. One answer keeps the list going: a thin contract
// with no trade is an ordinary failure.
func TestEdgeOptionReadsStopWhenTheFirstThreeAllFail(t *testing.T) {
	for _, tc := range []struct {
		failed, answered int
		want             bool
	}{{0, 0, false}, {2, 0, false}, {3, 0, true}, {20, 0, true}, {3, 1, false}, {20, 1, false}} {
		if got := optionReadLooksBroken(tc.failed, tc.answered); got != tc.want {
			t.Fatalf("failed=%d answered=%d: broken=%v, want %v", tc.failed, tc.answered, got, tc.want)
		}
	}
}

// A live option's series is read again after every US close, not only once
// it is 18 hours old: the broker deletes the series at expiry, so a session's
// close has to be read the evening it forms. The worker wakes for it twenty
// minutes after the New York close.
func TestEdgeOptionSeriesIsDueAfterEachUSClose(t *testing.T) {
	ny := marketcal.NewYork()
	morning := time.Date(2026, 11, 19, 8, 27, 0, 0, time.UTC).Add(-time.Hour) // read at 02:27 New York
	series := edgeSeries{Option: true, FetchedAt: morning}
	for name, tc := range map[string]struct {
		now  time.Time
		want bool
	}{
		"the same afternoon, before the close": {time.Date(2026, 11, 19, 15, 0, 0, 0, ny), false},
		"just after the close":                 {time.Date(2026, 11, 19, 16, 10, 0, 0, ny), false},
		"twenty minutes after the close":       {time.Date(2026, 11, 19, 16, 20, 0, 0, ny), true},
		"that night":                           {time.Date(2026, 11, 19, 23, 0, 0, 0, ny), true},
	} {
		if got := optionCloseDue(tc.now, series); got != tc.want {
			t.Fatalf("%s: due=%v, want %v", name, got, tc.want)
		}
	}
	if optionCloseDue(time.Date(2026, 11, 19, 23, 0, 0, 0, ny), edgeSeries{Option: true, FetchedAt: time.Date(2026, 11, 19, 16, 30, 0, 0, ny)}) {
		t.Fatal("a series read after the close is due again the same night")
	}
	if optionCloseDue(time.Date(2026, 11, 19, 23, 0, 0, 0, ny), edgeSeries{Option: true}) {
		t.Fatal("a series never read is the refresh plan's to ask for, not this rule's")
	}
	if next := NextOptionCloseRead(time.Date(2026, 11, 19, 15, 0, 0, 0, ny)); !next.Equal(time.Date(2026, 11, 19, 16, 20, 0, 0, ny)) {
		t.Fatalf("next read at %s, want 16:20 New York the same day", next.In(ny))
	}
	if next := NextOptionCloseRead(time.Date(2026, 11, 19, 17, 0, 0, 0, ny)); !next.Equal(time.Date(2026, 11, 20, 16, 20, 0, 0, ny)) {
		t.Fatalf("next read at %s, want 16:20 New York the next day", next.In(ny))
	}
}

// An option series read with an older request shape is read in full once
// more; after that a refresh is one request of 30 sessions, due after each
// US close.
func TestEdgeOptionRefreshPlan(t *testing.T) {
	ny := marketcal.NewYork()
	evening := time.Date(2026, 11, 19, 23, 0, 0, 0, ny)
	morning := time.Date(2026, 11, 19, 3, 0, 0, 0, ny)
	for name, tc := range map[string]struct {
		lookback     int
		fetch        bool
		series       edgeSeries
		wantLookback int
		wantFetch    bool
	}{
		"read with an older shape":       {0, false, edgeSeries{FetchedAt: evening.Add(-time.Hour), Read: optionReadVersion - 1}, FullLookbackDays, true},
		"current, read after the close":  {0, false, edgeSeries{FetchedAt: evening.Add(-time.Hour), Read: optionReadVersion}, 0, false},
		"current, read before the close": {0, false, edgeSeries{FetchedAt: morning, Read: optionReadVersion}, optionRefreshSessions, true},
		"the stock plan's daily refresh": {DailyLookbackDays, true, edgeSeries{FetchedAt: morning, Read: optionReadVersion}, optionRefreshSessions, true},
		"the stock plan's full seed":     {FullLookbackDays, true, edgeSeries{}, FullLookbackDays, true},
	} {
		lookback, fetch := optionRefreshPlan(evening, tc.lookback, tc.fetch, tc.series)
		if fetch != tc.wantFetch || (fetch && lookback != tc.wantLookback) {
			t.Fatalf("%s: lookback %d fetch %v, want %d %v", name, lookback, fetch, tc.wantLookback, tc.wantFetch)
		}
	}
}
