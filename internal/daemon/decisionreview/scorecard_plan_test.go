// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"testing"
	"time"

	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/scorecard"
)

func TestScorecardHistoryNeedsPlanMarketFirstOncePerSession(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 14, 9, 0, 0, 0, time.UTC)
	ledger := []scorecard.Decision{
		{ID: "a", UnderlyingConID: 2, Underlying: "SYNB", Currency: "USD", ExecutedAt: time.Date(2026, 9, 1, 15, 0, 0, 0, time.UTC)},
		{ID: "b", UnderlyingConID: 1, Underlying: "SYNA", Currency: "USD", ExecutedAt: time.Date(2025, 9, 1, 15, 0, 0, 0, time.UTC)},
		{ID: "c", UnderlyingConID: 1, Underlying: "SYNA", Currency: "USD", ExecutedAt: time.Date(2026, 10, 1, 15, 0, 0, 0, time.UTC)},
		{ID: "d", UnderlyingConID: 0, Underlying: "", ExecutedAt: now},
	}
	// Both names are Information Technology: one sector fund serves them,
	// read after the market and before the names, from the earliest entry.
	sectorFunds := map[int64]string{1: "XLK", 2: "XLK"}
	needs := historyNeeds(ledger, sectorFunds, ScorecardCloses{Names: map[string]scorecardSeries{}}, now)
	if len(needs) != 4 || !needs[0].market || !needs[1].sector || needs[1].symbol != "XLK" || needs[1].lookback != needs[0].lookback || needs[2].conid != 1 || needs[3].conid != 2 {
		t.Fatalf("needs = %+v", needs)
	}
	// Without a sector map only the market and the names are read.
	needs = historyNeeds(ledger, nil, ScorecardCloses{Names: map[string]scorecardSeries{}}, now)
	if len(needs) != 3 || !needs[0].market || needs[1].conid != 1 || needs[2].conid != 2 {
		t.Fatalf("needs = %+v", needs)
	}
	// The market and the oldest name need 400 days before the 2025 entry;
	// the September name needs 400 days before its own entry (443 today).
	if needs[0].lookback < 400+365 || needs[1].lookback != needs[0].lookback || needs[2].lookback != 443 || needs[0].lookback > maxLookbackDays {
		t.Fatalf("lookbacks = %d %d %d", needs[0].lookback, needs[1].lookback, needs[2].lookback)
	}
	// A name read today is not read again today; a name whose read failed
	// waits for its retry time; a covered name is not fetched at all.
	covered := make([]edgecore.DailyBar, 0, 500)
	for i := range 500 {
		covered = append(covered, edgecore.DailyBar{ConID: 2, Day: now.AddDate(0, 0, -500+i), Close: 100})
	}
	cache := ScorecardCloses{Names: map[string]scorecardSeries{
		"1": {ConID: 1, Failure: "historical data timeout for SYNA after 45s", FailedAt: now.Add(-time.Hour), Failures: 1, RetryAt: now.Add(time.Hour)},
		"2": {ConID: 2, FetchedAt: now.AddDate(0, 0, -1), Lookback: 443, Bars: covered},
	}, Market: scorecardSeries{FetchedAt: now.Add(-time.Hour), Lookback: 900, Bars: covered},
		Sectors: map[string]scorecardSeries{"XLK": {Symbol: "XLK", FetchedAt: now.Add(-time.Hour), Lookback: 900, Bars: covered}}}
	if needs := historyNeeds(ledger, sectorFunds, cache, now); len(needs) != 0 {
		t.Fatalf("needs after today's fetches = %+v", needs)
	}
	// At its retry time the failed name is asked again, alone.
	if needs := historyNeeds(ledger, sectorFunds, cache, now.Add(time.Hour)); len(needs) != 1 || needs[0].conid != 1 {
		t.Fatalf("needs at the retry time = %+v", needs)
	}
	// Tomorrow the market and the sector fund advance (the October decision
	// is immature) and the failed name is still due; the matured, covered
	// name is not, and a short listing fetched with the full lookback is not
	// asked again.
	tomorrow := now.AddDate(0, 0, 1)
	needs = historyNeeds(ledger, sectorFunds, cache, tomorrow)
	if len(needs) != 3 || !needs[0].market || !needs[1].sector || needs[2].conid != 1 {
		t.Fatalf("needs tomorrow = %+v", needs)
	}
	short := scorecardSeries{ConID: 2, FetchedAt: now.AddDate(0, 0, -1), Lookback: 443, Bars: covered[400:]}
	if seriesStale(short, ledger[0].ExecutedAt, ledger[0].ExecutedAt, tomorrow) {
		t.Fatal("a short listing fetched with the full lookback was asked again")
	}
	if got := normalizeBars(append([]edgecore.DailyBar{{Day: now, Close: 0}, {Day: now, Close: 5}}, covered...), 2); len(got) != 501 || got[500].Close != 5 || got[0].ConID != 2 {
		t.Fatalf("normalized = %d bars, last %+v", len(got), got[len(got)-1])
	}
}

// A failed read is not written off for the day: the name is asked again at
// its retry time (the next pass, then doubling to at most a day), and a
// success today is the only fetch that counts as today's.
func TestScorecardFailedSeriesIsRetriedAtItsRetryTimeNotTomorrow(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 18, 1, 24, 0, 0, time.UTC)
	entry := time.Date(2026, 10, 1, 15, 0, 0, 0, time.UTC)
	// A failure the shipped cache stamped as fetched today (no retry time
	// yet) is retried one pass later, not tomorrow.
	legacy := scorecardSeries{ConID: 1, Symbol: "SYNA", FetchedAt: now, Failure: "historical data timeout for SYNA after 45s"}
	if seriesStale(legacy, entry, entry, now.Add(time.Hour)) {
		t.Fatal("a failed series was asked again before its retry time")
	}
	if !seriesStale(legacy, entry, entry, now.Add(ScorecardPassInterval)) {
		t.Fatal("a failed series was written off for the day instead of retried at its retry time")
	}
	fetched := scorecardSeries{ConID: 1, Symbol: "SYNA", FetchedAt: now, Lookback: 400, Bars: []edgecore.DailyBar{{ConID: 1, Day: now.AddDate(0, 0, -1), Close: 100}}}
	if seriesStale(fetched, entry, entry, now.Add(ScorecardPassInterval)) {
		t.Fatal("a series fetched today was asked again today")
	}
	failed := scorecardSeries{ConID: 1, Symbol: "SYNA", FetchedAt: now.AddDate(0, 0, -1), Failure: "historical data timeout for SYNA after 45s", FailedAt: now, Failures: 3, RetryAt: now.Add(8 * time.Hour)}
	if seriesStale(failed, entry, entry, now.Add(7*time.Hour)) || !seriesStale(failed, entry, entry, now.Add(8*time.Hour)) {
		t.Fatal("a failed series is asked again at its retry time, not before")
	}
	// The wait doubles per consecutive failure, from one pass to a day.
	for failures, want := range map[int]time.Duration{1: 2 * time.Hour, 2: 4 * time.Hour, 3: 8 * time.Hour, 4: 16 * time.Hour, 5: 24 * time.Hour, 9: 24 * time.Hour} {
		if got := retryAfter(failures); got != want {
			t.Fatalf("retry after %d failures = %s, want %s", failures, got, want)
		}
	}
	// The log warns once per name per day; the result lists every failure.
	if !failureWarnDue(scorecardSeries{}, now) || failureWarnDue(failed, now.Add(3*time.Hour)) || !failureWarnDue(failed, now.AddDate(0, 0, 1)) {
		t.Fatal("the failure warning is due once per name per day")
	}
}
