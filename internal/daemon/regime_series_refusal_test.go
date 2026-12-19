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

	"github.com/osauer/canary/v3/internal/rpc"
)

// refusedSeriesCache is a cache holding a series whose 12-hour fresh window
// has lapsed, on a clock the test moves.
func refusedSeriesCache(t *testing.T, dir string, clock *time.Time) *regimeSeriesCache {
	t.Helper()
	cache := newRegimeSeriesCache(dir, nil)
	cache.now = func() time.Time { return *clock }
	return cache
}

// A publisher that refuses is asked again on the shared refusal backoff, not
// on every regime read. FRED refused the two credit series from 2026-12-19
// 06:45 CET and was asked about 30 times an hour for both.
func TestRegimeSeriesCacheBacksOffARefusingPublisher(t *testing.T) {
	clock := time.Date(2026, 12, 19, 6, 45, 0, 0, time.UTC)
	dir := t.TempDir()
	cache := refusedSeriesCache(t, dir, &clock)
	cache.put(fredSeriesHYOAS, []regimeSeriesPoint{{Date: clock.Add(-48 * time.Hour), Value: 3.71}}, clock.Add(-13*time.Hour))

	asked := 0
	refuse := func(context.Context, string) ([]regimeSeriesPoint, error) {
		asked++
		return nil, &publicSourceStatusError{endpoint: "https://fred.example/graph", status: "403 Forbidden"}
	}
	read := func() {
		t.Helper()
		points, err := cache.fetch(context.Background(), fredSeriesHYOAS, refuse)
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
	restarted := refusedSeriesCache(t, dir, &clock)
	if _, waiting := restarted.backingOff(fredSeriesHYOAS, clock); !waiting {
		t.Fatal("a restarted daemon forgot the open refusal")
	}
	if _, err := restarted.fetch(context.Background(), fredSeriesHYOAS, refuse); err != nil || asked != 0 {
		t.Fatalf("restarted daemon asked %d times inside the backoff (err %v), want 0", asked, err)
	}

	// The first answer ends it and returns the series to its own cadence.
	clock = clock.Add(sourceRefusalRetryMax)
	fresh := []regimeSeriesPoint{{Date: clock.Add(-24 * time.Hour), Value: 3.80}}
	got, err := restarted.fetch(context.Background(), fredSeriesHYOAS, func(context.Context, string) ([]regimeSeriesPoint, error) { return fresh, nil })
	if err != nil || len(got) != 1 || got[0].Value != 3.80 {
		t.Fatalf("recovered read = %v, %v", got, err)
	}
	if _, waiting := restarted.backingOff(fredSeriesHYOAS, clock); waiting {
		t.Fatal("refusal still open after an answer")
	}
	if entry, ok := restarted.get(fredSeriesHYOAS); !ok || entry.Refusal != nil {
		t.Fatalf("stored refusal not cleared by the answer: %+v", entry.Refusal)
	}
}

// With nothing retained, a read inside the backoff fails without a request.
func TestRegimeSeriesCacheBackoffWithoutRetainedSeries(t *testing.T) {
	clock := time.Date(2026, 12, 19, 6, 45, 0, 0, time.UTC)
	cache := refusedSeriesCache(t, t.TempDir(), &clock)
	asked := 0
	refuse := func(context.Context, string) ([]regimeSeriesPoint, error) {
		asked++
		return nil, context.DeadlineExceeded
	}
	for range 3 {
		if _, err := cache.fetch(context.Background(), fredSeriesIGOAS, refuse); err == nil {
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
	cache := refusedSeriesCache(t, t.TempDir(), &clock)
	cache.put(fredSeriesHYOAS, []regimeSeriesPoint{{Date: clock.Add(-48 * time.Hour), Value: 3.71}}, clock.Add(-13*time.Hour))
	ctx, cancel := context.WithCancel(t.Context())
	points, err := cache.fetch(ctx, fredSeriesHYOAS, func(ctx context.Context, _ string) ([]regimeSeriesPoint, error) {
		cancel()
		return nil, ctx.Err()
	})
	if err != nil || len(points) != 1 {
		t.Fatalf("cancelled read = %v, %v; want the retained series", points, err)
	}
	if _, waiting := cache.backingOff(fredSeriesHYOAS, clock); waiting {
		t.Fatal("a cancelled read opened a refusal")
	}
	if entry, _ := cache.get(fredSeriesHYOAS); entry.Refusal != nil {
		t.Fatalf("a cancelled read stored a refusal: %+v", entry.Refusal)
	}
}

// The credit row names an open refusal: inside the refresh cadence the values
// are current and the row only says the refresh failed; past it the row is a
// source concern with the typed failure and what the user can do.
func TestRegimeSeriesRefusalShowsOnDataHealthRow(t *testing.T) {
	lastAnswer := time.Date(2026, 12, 18, 17, 45, 0, 0, time.UTC)
	clock := lastAnswer.Add(13 * time.Hour)
	cache := refusedSeriesCache(t, t.TempDir(), &clock)
	for _, id := range []string{fredSeriesHYOAS, fredSeriesIGOAS} {
		cache.put(id, []regimeSeriesPoint{{Date: time.Date(2026, 12, 17, 0, 0, 0, 0, time.UTC), Value: 3.71}}, lastAnswer)
	}
	currentRow := func() rpc.DataSourceHealth {
		row := unknownDataSource("regime:credit", "Credit spreads", "FRED", "analytics_input", "Regime assessment")
		row.State, row.Receiving, row.Action = "current", "2d old", "Managed by the existing analytics producer"
		return row
	}

	row := currentRow()
	cache.applyRefusal(&row, clock, fredSeriesHYOAS, fredSeriesIGOAS)
	if row.State != "current" || row.Receiving != "2d old" || row.Detail != "" || row.Failure != nil {
		t.Fatalf("row without a refusal changed: %+v", row)
	}

	refuse := func(context.Context, string) ([]regimeSeriesPoint, error) {
		return nil, &publicSourceStatusError{endpoint: "https://fred.example/graph", status: "403 Forbidden"}
	}
	if _, err := cache.fetch(context.Background(), fredSeriesIGOAS, refuse); err != nil {
		t.Fatalf("refused read with a retained series: %v", err)
	}

	row = currentRow()
	cache.applyRefusal(&row, clock, fredSeriesHYOAS, fredSeriesIGOAS)
	if row.State != "current" || row.Receiving != "2d old · latest refresh failed" || len(row.ProblemIDs) != 0 {
		t.Fatalf("refusal inside the cadence: state %q receiving %q problems %v", row.State, row.Receiving, row.ProblemIDs)
	}
	if !strings.Contains(row.Detail, "No answer from FRED since 2026-12-18T17:45:00Z") || !row.NextAttempt.Equal(clock.Add(sourceRefusalRetry)) {
		t.Fatalf("refusal facts missing: detail %q next attempt %s", row.Detail, row.NextAttempt)
	}

	clock = lastAnswer.Add(regimeSeriesRefreshCadence + time.Hour)
	row = currentRow()
	cache.applyRefusal(&row, clock, fredSeriesHYOAS, fredSeriesIGOAS)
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
	cache.applyRefusal(&row, clock, fredSeriesHYOAS, fredSeriesIGOAS)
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
		{"status", &publicSourceStatusError{endpoint: "x", status: "403 Forbidden"}, rpc.SourceFailureProtocolRejected, true},
		{"joined month status", errors.Join(errors.New("month 202611: other"), &publicSourceStatusError{endpoint: "x", status: "502 Bad Gateway"}), rpc.SourceFailureProtocolRejected, true},
		{"unparsable answer", errors.New("CSV missing date or BAMLH0A0HYM2 column"), rpc.SourceFailureInvalidPayload, false},
	} {
		f := regimeSeriesSourceFailure(tc.err, at)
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
	var hy, ig []regimeSeriesPoint
	for i := 30; i >= 0; i-- {
		hy = append(hy, regimeSeriesPoint{Date: day.AddDate(0, 0, -i), Value: 3.71})
		ig = append(ig, regimeSeriesPoint{Date: day.AddDate(0, 0, -i), Value: 0.99})
	}
	answered := map[string][]regimeSeriesPoint{fredSeriesHYOAS: hy, fredSeriesIGOAS: ig}
	credit := func(cache *regimeSeriesCache, source func(context.Context, string) ([]regimeSeriesPoint, error)) rpc.RegimeCreditSpreads {
		return fetchRegimeCreditSpreads(t.Context(), &regimeDeps{officialSeries: func(ctx context.Context, id string) ([]regimeSeriesPoint, error) {
			return cache.fetch(ctx, id, source)
		}})
	}

	want := credit(newRegimeSeriesCache(t.TempDir(), nil), func(_ context.Context, id string) ([]regimeSeriesPoint, error) { return answered[id], nil })

	cache := newRegimeSeriesCache(t.TempDir(), nil)
	for id, points := range answered {
		cache.put(id, points, now.Add(-30*time.Hour))
	}
	got := credit(cache, func(context.Context, string) ([]regimeSeriesPoint, error) {
		return nil, &publicSourceStatusError{endpoint: "https://fred.example/graph", status: "403 Forbidden"}
	})
	if got.Status != rpc.RegimeStatusOK || got.HYOAS == nil || *got.HYOAS != *want.HYOAS || *got.HY20DChange != *want.HY20DChange || got.AsOfDate != want.AsOfDate {
		t.Fatalf("credit row from the retained series = %+v, want the answered read's %+v", got, want)
	}

	r := &rpc.RegimeSnapshotResult{AsOf: now, CreditSpreads: got}
	r.VIXTermStructure.Status, r.VolOfVol.Status, r.HYGSPYDivergence.Status, r.FundingStress.Status = "unavailable", "unavailable", "unavailable", "unavailable"
	r.USDJPY.Status, r.Breadth.Status, r.GammaZero.Status = "unavailable", "unavailable", "unavailable"
	annotateRegimeMetadata(r, (&Server{}).populateStreaksWithStore(r, nil))
	r.Fingerprint = rpc.BuildRegimeFingerprint(r)
	raw, _ := json.Marshal(r)
	s := &Server{regimeSeries: cache, regimeSnapshots: &regimeSnapshotCache{raw: raw, fingerprint: r.Fingerprint, revision: 1, lastSuccessAt: now, freshFor: time.Hour, now: func() time.Time { return now }}}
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
