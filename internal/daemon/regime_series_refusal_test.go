// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// refusedSeriesCache is a cache holding a series whose 12-hour fresh window
// has lapsed, on a clock the test moves.
func refusedSeriesCache(t *testing.T, core *corestore.Store, clock *time.Time) *regimecore.SeriesCache {
	t.Helper()
	cache := newStoredSeriesCache(t, core, nil)
	cache.SetNowForTest(func() time.Time { return *clock })
	return cache
}

func newStoredSeriesCache(t *testing.T, core *corestore.Store, warnf func(format string, args ...any)) *regimecore.SeriesCache {
	t.Helper()
	cache := regimecore.NewSeriesCache(warnf)
	if err := cache.UseCoreStore(core); err != nil {
		t.Fatal(err)
	}
	return cache
}

// A publisher that refuses is asked again on the shared refusal backoff, not
// on every regime read. When FRED refused the two credit series it was asked
// about 30 times an hour for both.
func TestRegimeSeriesCacheBacksOffARefusingPublisher(t *testing.T) {
	clock := time.Date(2026, 12, 19, 6, 45, 0, 0, time.UTC)
	core := openMarketTestCoreStore(t)
	cache := refusedSeriesCache(t, core, &clock)
	cache.Put(fredSeriesHYOAS, []regimecore.SeriesPoint{{Date: clock.Add(-48 * time.Hour), Value: 3.71}}, clock.Add(-13*time.Hour))

	asked := 0
	refuse := func(context.Context, string) ([]regimecore.SeriesPoint, error) {
		asked++
		return nil, regimecore.NewPublicSourceStatusError("https://fred.example/graph", "403 Forbidden")
	}
	read := func() {
		t.Helper()
		points, err := cache.Fetch(context.Background(), fredSeriesHYOAS, refuse)
		if err != nil || len(points) != 1 || points[0].Value != 3.71 {
			t.Fatalf("read during a refusal = %v, %v; want the retained series", points, err)
		}
	}

	// Twenty regime reads four minutes apart ask at 0, 15, 45 minutes: the
	// wait doubles from a quarter of an hour.
	for range 20 {
		read()
		clock = clock.Add(4 * time.Minute)
	}
	if asked != 3 {
		t.Fatalf("publisher asked %d times in 80 minutes of refusal, want 3", asked)
	}

	// The wait stops growing at four hours.
	asked = 0
	for range 24 * 15 {
		read()
		clock = clock.Add(4 * time.Minute)
	}
	if asked < 5 || asked > 7 {
		t.Fatalf("publisher asked %d times in a further day of refusal, want about six", asked)
	}

	// A restart keeps the backoff: the next attempt is stored with the series.
	asked = 0
	restarted := refusedSeriesCache(t, core, &clock)
	if _, waiting := restarted.BackingOffForTest(fredSeriesHYOAS, clock); !waiting {
		t.Fatal("a restarted daemon forgot the open refusal")
	}
	if _, err := restarted.Fetch(context.Background(), fredSeriesHYOAS, refuse); err != nil || asked != 0 {
		t.Fatalf("restarted daemon asked %d times inside the backoff (err %v), want 0", asked, err)
	}

	// The first answer ends it and returns the series to its own cadence.
	clock = clock.Add(earnings.SourceRefusalRetryMax)
	fresh := []regimecore.SeriesPoint{{Date: clock.Add(-24 * time.Hour), Value: 3.80}}
	got, err := restarted.Fetch(context.Background(), fredSeriesHYOAS, func(context.Context, string) ([]regimecore.SeriesPoint, error) { return fresh, nil })
	if err != nil || len(got) != 1 || got[0].Value != 3.80 {
		t.Fatalf("recovered read = %v, %v", got, err)
	}
	if _, waiting := restarted.BackingOffForTest(fredSeriesHYOAS, clock); waiting {
		t.Fatal("refusal still open after an answer")
	}
	if _, _, hasRefusal := restarted.EntryRefusalForTest(fredSeriesHYOAS); !restarted.HasEntryForTest(fredSeriesHYOAS) || hasRefusal {
		t.Fatalf("stored refusal not cleared by the answer")
	}
}

// With nothing retained, a read inside the backoff fails without a request.
func TestRegimeSeriesCacheBackoffWithoutRetainedSeries(t *testing.T) {
	clock := time.Date(2026, 12, 19, 6, 45, 0, 0, time.UTC)
	cache := refusedSeriesCache(t, openMarketTestCoreStore(t), &clock)
	asked := 0
	refuse := func(context.Context, string) ([]regimecore.SeriesPoint, error) {
		asked++
		return nil, context.DeadlineExceeded
	}
	for range 3 {
		if _, err := cache.Fetch(context.Background(), fredSeriesIGOAS, refuse); err == nil {
			t.Fatal("read with no retained series and a refusing publisher succeeded")
		}
		clock = clock.Add(time.Minute)
	}
	if asked != 1 {
		t.Fatalf("publisher asked %d times in three minutes, want 1", asked)
	}
}

// A read the caller gave up on is not a refusal: a daemon stopping mid-fetch
// must not delay the next start's read or mark the publisher.
func TestRegimeSeriesCacheIgnoresACancelledRead(t *testing.T) {
	clock := time.Date(2026, 12, 19, 6, 45, 0, 0, time.UTC)
	cache := refusedSeriesCache(t, openMarketTestCoreStore(t), &clock)
	cache.Put(fredSeriesHYOAS, []regimecore.SeriesPoint{{Date: clock.Add(-48 * time.Hour), Value: 3.71}}, clock.Add(-13*time.Hour))
	ctx, cancel := context.WithCancel(t.Context())
	points, err := cache.Fetch(ctx, fredSeriesHYOAS, func(ctx context.Context, _ string) ([]regimecore.SeriesPoint, error) {
		cancel()
		return nil, ctx.Err()
	})
	if err != nil || len(points) != 1 {
		t.Fatalf("cancelled read = %v, %v; want the retained series", points, err)
	}
	if _, waiting := cache.BackingOffForTest(fredSeriesHYOAS, clock); waiting {
		t.Fatal("a cancelled read opened a refusal")
	}
	if _, _, hasRefusal := cache.EntryRefusalForTest(fredSeriesHYOAS); hasRefusal {
		t.Fatalf("a cancelled read stored a refusal")
	}
}

// The credit row names an open refusal: inside the refresh cadence the values
// are current and the row only says the refresh failed; past it the row is a
// source concern with the typed failure and what the user can do.
func TestRegimeSeriesRefusalShowsOnDataHealthRow(t *testing.T) {
	lastAnswer := time.Date(2026, 12, 18, 17, 45, 0, 0, time.UTC)
	clock := lastAnswer.Add(13 * time.Hour)
	cache := refusedSeriesCache(t, openMarketTestCoreStore(t), &clock)
	for _, id := range []string{fredSeriesHYOAS, fredSeriesIGOAS} {
		cache.Put(id, []regimecore.SeriesPoint{{Date: time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), Value: 3.71}}, lastAnswer)
	}
	currentRow := func() rpc.DataSourceHealth {
		row := rpc.UnknownDataSource("regime:credit", "Credit spreads", "FRED", "analytics_input", "Regime assessment")
		row.State, row.Receiving, row.Action = "current", "2d old", "Managed by the existing analytics producer"
		return row
	}

	row := currentRow()
	cache.ApplyRefusal(&row, clock, fredSeriesHYOAS, fredSeriesIGOAS)
	if row.State != "current" || row.Receiving != "2d old" || row.Detail != "" || row.Failure != nil {
		t.Fatalf("row without a refusal changed: %+v", row)
	}

	refuse := func(context.Context, string) ([]regimecore.SeriesPoint, error) {
		return nil, regimecore.NewPublicSourceStatusError("https://fred.example/graph", "403 Forbidden")
	}
	if _, err := cache.Fetch(context.Background(), fredSeriesIGOAS, refuse); err != nil {
		t.Fatalf("refused read with a retained series: %v", err)
	}

	row = currentRow()
	cache.ApplyRefusal(&row, clock, fredSeriesHYOAS, fredSeriesIGOAS)
	if row.State != "current" || row.Receiving != "2d old · latest refresh failed" || len(row.ProblemIDs) != 0 {
		t.Fatalf("refusal inside the cadence: state %q receiving %q problems %v", row.State, row.Receiving, row.ProblemIDs)
	}
	if !strings.Contains(row.Detail, "No answer from FRED since 2026-12-18T17:45:00Z") || !row.NextAttempt.Equal(clock.Add(earnings.SourceRefusalRetry)) {
		t.Fatalf("refusal facts missing: detail %q next attempt %s", row.Detail, row.NextAttempt)
	}

	clock = lastAnswer.Add(regimecore.SeriesRefreshCadence + time.Hour)
	row = currentRow()
	cache.ApplyRefusal(&row, clock, fredSeriesHYOAS, fredSeriesIGOAS)
	if row.State != "limited" || row.Receiving != "2d old · refresh failing" || len(row.ProblemIDs) != 1 || row.ProblemIDs[0] != "regime:credit" {
		t.Fatalf("refusal past the cadence: state %q receiving %q problems %v", row.State, row.Receiving, row.ProblemIDs)
	}
	if row.Failure == nil || !rpc.ValidSourceFailure(row.Failure) || row.Failure.Code != rpc.SourceFailureProtocolRejected || !row.Failure.Retryable {
		t.Fatalf("typed failure = %+v", row.Failure)
	}
	if row.Action == "" || row.Action == "Managed by the existing analytics producer" {
		t.Fatalf("refused row does not say what happens next: %q", row.Action)
	}

	// A row that is already unavailable keeps its state and gains the facts.
	row = currentRow()
	row.State, row.Receiving = "unavailable", "Unavailable"
	cache.ApplyRefusal(&row, clock, fredSeriesHYOAS, fredSeriesIGOAS)
	if row.State != "unavailable" || row.Receiving != "Unavailable" || row.Failure == nil {
		t.Fatalf("unavailable row: %+v", row)
	}
}

func TestRegimeSeriesSourceFailureCodes(t *testing.T) {
	at := time.Date(2026, 12, 19, 6, 45, 0, 0, time.UTC)
	for _, tc := range []struct {
		name      string
		err       error
		code      string
		retryable bool
	}{
		{"deadline", context.DeadlineExceeded, rpc.SourceFailureTimeout, true},
		{"status", regimecore.NewPublicSourceStatusError("x", "403 Forbidden"), rpc.SourceFailureProtocolRejected, true},
		{"joined month status", errors.Join(errors.New("month 202611: other"), regimecore.NewPublicSourceStatusError("x", "502 Bad Gateway")), rpc.SourceFailureProtocolRejected, true},
		{"unparsable answer", errors.New("CSV missing date or BAMLH0A0HYM2 column"), rpc.SourceFailureInvalidPayload, false},
	} {
		f := regimecore.SeriesSourceFailure(tc.err, at)
		if f.Code != tc.code || f.Retryable != tc.retryable || !rpc.ValidSourceFailure(&f) {
			t.Errorf("%s: failure = %+v", tc.name, f)
		}
	}
}

// End to end through the daemon's own pieces: FRED refuses, the credit row is
// built from the retained series exactly as from an answered read, and the
// data-health report counts the refusal as its one source concern once a day
// has passed without an answer.
func TestRefusedCreditSeriesReachesTheDataHealthReport(t *testing.T) {
	now := time.Now().UTC()
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, -2)
	var hy, ig []regimecore.SeriesPoint
	for i := 30; i >= 0; i-- {
		hy = append(hy, regimecore.SeriesPoint{Date: day.AddDate(0, 0, -i), Value: 3.71})
		ig = append(ig, regimecore.SeriesPoint{Date: day.AddDate(0, 0, -i), Value: 0.99})
	}
	answered := map[string][]regimecore.SeriesPoint{fredSeriesHYOAS: hy, fredSeriesIGOAS: ig}
	credit := func(cache *regimecore.SeriesCache, source func(context.Context, string) ([]regimecore.SeriesPoint, error)) rpc.RegimeCreditSpreads {
		return fetchRegimeCreditSpreads(t.Context(), &regimeDeps{officialSeries: func(ctx context.Context, id string) ([]regimecore.SeriesPoint, error) {
			return cache.Fetch(ctx, id, source)
		}})
	}

	want := credit(newStoredSeriesCache(t, openMarketTestCoreStore(t), nil), func(_ context.Context, id string) ([]regimecore.SeriesPoint, error) { return answered[id], nil })

	cache := newStoredSeriesCache(t, openMarketTestCoreStore(t), nil)
	for id, points := range answered {
		cache.Put(id, points, now.Add(-30*time.Hour))
	}
	got := credit(cache, func(context.Context, string) ([]regimecore.SeriesPoint, error) {
		return nil, regimecore.NewPublicSourceStatusError("https://fred.example/graph", "403 Forbidden")
	})
	if got.Status != rpc.RegimeStatusOK || got.HYOAS == nil || *got.HYOAS != *want.HYOAS || *got.HY20DChange != *want.HY20DChange || got.AsOfDate != want.AsOfDate {
		t.Fatalf("credit row from the retained series = %+v, want the answered read's %+v", got, want)
	}

	r := &rpc.RegimeSnapshotResult{AsOf: now, CreditSpreads: got}
	r.VIXTermStructure.Status, r.VolOfVol.Status, r.HYGSPYDivergence.Status, r.FundingStress.Status = "unavailable", "unavailable", "unavailable", "unavailable"
	r.USDJPY.Status, r.Breadth.Status, r.GammaZero.Status = "unavailable", "unavailable", "unavailable"
	regimecore.AnnotateMetadata(r, (&Server{}).populateStreaksWithStore(r, nil))
	r.Fingerprint = rpc.BuildRegimeFingerprint(r)
	raw, _ := json.Marshal(r)
	s := &Server{regime: regimeRuntime{regimeSeries: cache, regimeSnapshots: regimecore.NewSnapshotCacheForTest(regimecore.SnapshotCacheTestConfig{Raw: raw, Fingerprint: r.Fingerprint, Revision: 1, LastSuccessAt: now, FreshFor: time.Hour, Now: func() time.Time { return now }})}}
	var row rpc.DataSourceHealth
	for _, candidate := range s.regimeDataHealth(now) {
		if candidate.ID == "regime:credit" {
			row = candidate
		}
	}
	if row.State != "limited" || !strings.HasSuffix(row.Receiving, " · refresh failing") || row.Failure == nil || !strings.Contains(row.Detail, "No answer from FRED since") {
		t.Fatalf("credit row under a day-old refusal = %+v", row)
	}
	// The values' age stays on the row beside the refusal.
	if age := strings.TrimSuffix(row.Receiving, " · refresh failing"); age == "" || age == "Prior values" {
		t.Fatalf("refusal replaced the row's age label: %q", row.Receiving)
	}
	report, err := finalizeDataHealth([]rpc.DataSourceHealth{row}, "current", now, rpc.DataHealthParams{})
	if err != nil {
		t.Fatal(err)
	}
	if report.Summary.Problems != 1 || len(report.Concerns) != 1 || report.Concerns[0].SourceID != "regime:credit" {
		t.Fatalf("report does not count the refusal: %+v concerns %+v", report.Summary, report.Concerns)
	}
	t.Logf("headline: %s", report.Summary.Label)
	t.Logf("concern:  %s [%s]", report.Concerns[0].Label, report.Concerns[0].State)
	t.Logf("row:      %s: %s [%s]", row.Name, row.Receiving, row.State)
	t.Logf("          %s", row.Detail)
	t.Logf("          Next: %s", row.Action)
}

// A row fed by two series shows the more severe of their open refusals. The
// one asked longest ago used to speak for the row, so a series past the
// refresh cadence (or never answered) hid behind a sibling refused for less
// time but answered recently, and the row read current.
func TestRegimeSeriesRefusalRowShowsTheMoreSevereSibling(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	points := []regimecore.SeriesPoint{{Date: time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), Value: 3.71}}
	forbidden := regimecore.NewPublicSourceStatusError("https://fred.example/graph", "403 Forbidden")
	unparsable := errors.New("CSV missing date or BAMLH0A0HYM2 column")
	currentRow := func() rpc.DataSourceHealth {
		row := rpc.UnknownDataSource("regime:credit", "Credit spreads", "FRED", "analytics_input", "Regime assessment")
		row.State, row.Receiving, row.Action = "current", "2d old", "Managed by the existing analytics producer"
		return row
	}
	stale := now.Add(-regimecore.SeriesRefreshCadence - 6*time.Hour)
	for _, tc := range []struct {
		name      string
		setup     func(c *regimecore.SeriesCache)
		detail    string
		retryable bool
	}{
		{"past the cadence behind an older refusal", func(c *regimecore.SeriesCache) {
			c.Put(fredSeriesIGOAS, points, now.Add(-2*time.Hour))
			c.NoteFailure(fredSeriesIGOAS, forbidden, now.Add(-time.Hour))
			c.Put(fredSeriesHYOAS, points, stale)
			c.NoteFailure(fredSeriesHYOAS, forbidden, now.Add(-30*time.Minute))
		}, "No answer from FRED since " + stale.Format(time.RFC3339), true},
		{"never answered behind an older refusal", func(c *regimecore.SeriesCache) {
			c.Put(fredSeriesIGOAS, points, now.Add(-2*time.Hour))
			c.NoteFailure(fredSeriesIGOAS, forbidden, now.Add(-time.Hour))
			c.NoteFailure(fredSeriesHYOAS, forbidden, now.Add(-30*time.Minute))
		}, "No answer from FRED yet", true},
		{"a rejection that needs a change behind an older retryable one", func(c *regimecore.SeriesCache) {
			c.Put(fredSeriesIGOAS, points, stale)
			c.NoteFailure(fredSeriesIGOAS, forbidden, now.Add(-time.Hour))
			c.Put(fredSeriesHYOAS, points, stale)
			c.NoteFailure(fredSeriesHYOAS, unparsable, now.Add(-30*time.Minute))
		}, "No answer from FRED since " + stale.Format(time.RFC3339), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := now
			cache := refusedSeriesCache(t, openMarketTestCoreStore(t), &clock)
			tc.setup(cache)
			row := currentRow()
			cache.ApplyRefusal(&row, now, fredSeriesHYOAS, fredSeriesIGOAS)
			if row.State != "limited" || row.Failure == nil || row.Failure.Retryable != tc.retryable || !strings.HasPrefix(row.Detail, tc.detail) {
				t.Fatalf("row = state %q failure %+v detail %q; want limited, retryable %v, detail %q", row.State, row.Failure, row.Detail, tc.retryable, tc.detail)
			}
		})
	}
}

// Every row fed through the official-series cache names its publisher's
// refusal. Cboe's VIX3M close is read through the same cache as the VVIX
// series, yet a refusal of it never reached the volatility term-structure row.
func TestRegimeDataHealthNamesEveryCachedSeriesRefusal(t *testing.T) {
	now := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	clock := now
	cache := refusedSeriesCache(t, openMarketTestCoreStore(t), &clock)
	forbidden := regimecore.NewPublicSourceStatusError("https://cboe.example/file", "403 Forbidden")
	rows := map[string]string{"regime:vix_term": "CBOE_VIX3M", "regime:vvix": "CBOE_VVIX", "regime:credit": fredSeriesHYOAS, "regime:funding": regimecore.FREDSeriesCP3M}
	for _, id := range rows {
		cache.NoteFailure(id, forbidden, now.Add(-time.Hour))
	}
	s := &Server{regime: regimeRuntime{regimeSeries: cache}}
	seen := 0
	for _, row := range s.regimeDataHealth(now) {
		series, ok := rows[row.ID]
		if !ok {
			continue
		}
		seen++
		want := "No answer from " + regimecore.SeriesPublisher(series) + " yet"
		if row.Failure == nil || !strings.HasPrefix(row.Detail, want) {
			t.Errorf("%s under a refusal of %s: failure %+v detail %q; want detail %q", row.ID, series, row.Failure, row.Detail, want)
		}
	}
	if seen != len(rows) {
		t.Fatalf("saw %d of %d regime rows", seen, len(rows))
	}

	// In session the term-structure row is served from the gateway's ticks,
	// not Cboe's close, so a refusal of the close leaves it alone.
	inSession := time.Date(2026, 12, 18, 15, 0, 0, 0, time.UTC)
	if !regimecore.VIX3MDisseminating(marketcal.NYTime(inSession)) {
		t.Fatalf("%s is not inside the VIX3M dissemination window", inSession)
	}
	for _, row := range s.regimeDataHealth(inSession) {
		if row.ID == "regime:vix_term" && (row.Failure != nil || row.Detail != "" || !row.NextAttempt.IsZero()) {
			t.Fatalf("in-session term-structure row carries the Cboe refusal: %+v", row)
		}
	}
}
