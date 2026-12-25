// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestFXEvidenceCacheRestatementAndRetraction(t *testing.T) {
	file := func(raw []byte) statementProjectionFile {
		return statementProjectionFile{name: "flex-fixture.xml", data: raw, digest: sha256.Sum256(raw)}
	}
	raw := reportingFlexFixture("20260820", "20260820")
	cache := &retainedFlexCache{}
	rows, err := cache.parse(t.Context(), []statementProjectionFile{file(raw)})
	if err != nil || len(rows) != 1 || len(cache.rows) != 1 {
		t.Fatal("initial evidence", err)
	}
	repeated, err := cache.parse(t.Context(), []statementProjectionFile{file(raw)})
	if err != nil || repeated[0].FX != rows[0].FX {
		t.Fatal("exact bytes were reparsed", err)
	}
	// An equal-length source restatement must replace the parsed book.
	restated := []byte(strings.Replace(string(raw), `total="100"`, `total="101"`, 1))
	if string(restated) == string(raw) {
		t.Fatal("fixture did not change")
	}
	updated, err := cache.parse(t.Context(), []statementProjectionFile{file(restated)})
	if err != nil || updated[0].Equity[0].TotalBase == rows[0].Equity[0].TotalBase || len(cache.rows) != 1 {
		t.Fatal("restatement reused old evidence", err)
	}
	empty, err := cache.parse(t.Context(), nil)
	if err != nil || len(empty) != 0 || len(cache.rows) != 0 {
		t.Fatal("removed evidence retained", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := cache.parse(ctx, []statementProjectionFile{file(raw)}); err != context.Canceled {
		t.Fatal("cancelled read parsed evidence", err)
	}
}

func fxTestSnapshot(day, previous string, eur, usd, rate float64) *flexstmt.FXSnapshot {
	return &flexstmt.FXSnapshot{Day: day, PreviousDay: previous, BaseCurrency: "EUR", SingleDay: true, Foreign: usd != 0, ClosingForeign: usd != 0, Book: map[string]float64{"EUR": eur, "USD": usd}, Rates: map[string]float64{"EUR": 1, "USD": rate}, NAV: eur + usd*rate, Conversion: map[string]float64{}, External: map[string]float64{}}
}

func TestFXAccountingWitnesses(t *testing.T) {
	tests := []struct {
		name                   string
		eur0, usd0, eur1, usd1 float64
		conversion, external   map[string]float64
		externalBase, want     float64
	}{
		{name: "buy foreign cash", eur0: 1000, eur1: 150, usd1: 1000, conversion: map[string]float64{"EUR": -850, "USD": 1000}, want: -50},
		{name: "sell foreign cash", usd0: 1000, eur1: 850, conversion: map[string]float64{"EUR": 850, "USD": -1000}, want: -50},
		{name: "flat intraday conversion", eur0: 1000, eur1: 950, conversion: map[string]float64{"EUR": -50}, want: -50},
		{name: "price interaction", usd0: 1000, usd1: 1100, want: -110},
		{name: "income closing convention", usd0: 1000, usd1: 1100, want: -110},
		{name: "foreign deposit at actual value", usd1: 1000, external: map[string]float64{"USD": 1000}, externalBase: 850, want: -50},
		{name: "base deposit", eur1: 1000, external: map[string]float64{"EUR": 1000}, externalBase: 1000, want: 0},
		{name: "foreign commission counted once", usd0: 1000, usd1: 990, want: -99},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			start := fxTestSnapshot("2026-09-30", "2026-09-29", tt.eur0, tt.usd0, .9)
			end := fxTestSnapshot("2026-10-01", start.Day, tt.eur1, tt.usd1, .8)
			end.Conversion = tt.conversion
			end.External = tt.external
			end.ExternalBase = tt.externalBase
			if len(tt.conversion) > 0 {
				end.Foreign = true
			}
			got := attributeFX(end, start)
			if got.Contribution == nil || math.Abs(*got.Contribution-tt.want) > 1e-8 {
				t.Fatalf("FX %v reason %s, want %g", got.Contribution, got.Reason, tt.want)
			}
			if got.ReconciliationResidual == nil || math.Abs(*got.ReconciliationResidual) > 1e-8 {
				t.Fatal("NAV bridge failed")
			}
		})
	}
}

func TestFXBoundaryFailuresNeverZero(t *testing.T) {
	start := fxTestSnapshot("2026-09-30", "2026-09-29", 100, 1000, .9)
	end := fxTestSnapshot("2026-10-01", start.Day, 100, 1000, .8)
	t.Run("missing opening", func(t *testing.T) {
		if attributeFX(end, nil).Contribution != nil {
			t.Fatal("missing opening certified")
		}
	})
	t.Run("cash discontinuity", func(t *testing.T) {
		a, b := *start, *end
		a.CashEnd = map[string]float64{"USD": 2}
		b.CashStart = map[string]float64{"USD": 3}
		if attributeFX(&b, &a).Contribution != nil {
			t.Fatal("cash gap certified")
		}
	})
	t.Run("accrual discontinuity", func(t *testing.T) {
		a, b := *start, *end
		a.InterestEnd = map[string]float64{"USD": 2}
		b.InterestStart = map[string]float64{"USD": 3}
		if attributeFX(&b, &a).Contribution != nil {
			t.Fatal("accrual gap certified")
		}
	})
	t.Run("lending collateral discontinuity", func(t *testing.T) {
		a, b := *start, *end
		a.CollateralEnd = map[string]float64{"USD": 100}
		b.CollateralStart = map[string]float64{"USD": 101}
		if attributeFX(&b, &a).Contribution != nil {
			t.Fatal("collateral gap certified")
		}
	})
	t.Run("missing rate", func(t *testing.T) {
		a := *start
		a.Rates = map[string]float64{"EUR": 1}
		if attributeFX(end, &a).Contribution != nil {
			t.Fatal("missing rate certified")
		}
	})
	t.Run("NAV mismatch", func(t *testing.T) {
		a := *start
		a.NAV++
		if attributeFX(end, &a).Contribution != nil {
			t.Fatal("NAV mismatch certified")
		}
	})
}

func TestFXPeriodsAndHistoricalExposure(t *testing.T) {
	now := time.Date(2026, 1, 6, 12, 0, 0, 0, time.UTC)
	dates := []string{"2025-12-31", "2026-01-01", "2026-01-02", "2026-01-05"}
	rows := []flexstmt.Statement{}
	equity := []flexstmt.EquityRow{}
	for i, d := range dates {
		day, _ := time.Parse(performanceDayFormat, d)
		f := fxTestSnapshot(d, "2025-12-30", 1000, 0, .9)
		if i > 0 {
			f.PreviousDay = dates[i-1]
		}
		if i == 1 {
			f.Foreign = true
		} // Intraday foreign exposure, closing book flat.
		rows = append(rows, flexstmt.Statement{FromDate: day, ToDate: day, WhenGenerated: now, FX: f})
		equity = append(equity, flexstmt.EquityRow{ReportDate: day, TotalBase: 1000})
	}
	rows = append(rows, flexstmt.Statement{FromDate: time.Date(2025, 12, 31, 0, 0, 0, 0, time.UTC), ToDate: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), WhenGenerated: now, Equity: equity})
	r := buildFX(rows, now)
	if err := rpc.ValidateFXResult(r); err != nil {
		t.Fatal(err)
	}
	if r.Periods[0].State != "no_exposure" || r.Periods[3].State != "available" || r.Periods[3].Contribution == nil {
		t.Fatalf("historical exposure lost: %+v", r.Periods)
	}
	rows[2].FX = nil
	r = buildFX(rows, now)
	if r.Periods[3].Contribution != nil || r.Periods[3].State != "partial" || len(r.Periods[3].MissingDays) != 2 {
		t.Fatalf("gap certified: %+v", r.Periods[3])
	}
}

// IBKR re-serves a report it generated earlier when it is asked again soon
// after. A copy Canary already holds is that report, not stale evidence, even
// when newer reports of other ranges arrived since: a manual refresh once got
// back the morning's daily report, was refused as older than the FX
// backfill's single-day reports fetched two minutes after it, and turned a
// current statement status into a half-hourly retry saying the report was
// not published. A different, older generation is still refused.
func TestFlexRetentionAcceptsAReservedHeldCopy(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	selection := flexEvidenceSelection{ActiveQueryFingerprint: flexQueryFingerprint("synthetic-query")}
	daily := []byte(strings.ReplaceAll(string(reportingFlexFixture("20260720", "20260824")), "20260824;120000", "20260825;023400"))
	first, err := retainFlexStatementWithGenerationPolicy(t.Context(), daily, selection, false)
	if err != nil {
		t.Fatal(err)
	}
	single := []byte(strings.ReplaceAll(string(reportingFlexFixture("20260820", "20260820")), "20260824;120000", "20260825;023600"))
	if _, err := retainFlexStatementWithGenerationPolicy(t.Context(), single, selection, true); err != nil {
		t.Fatal(err)
	}
	again, err := retainFlexStatementWithGenerationPolicy(t.Context(), daily, selection, false)
	if err != nil {
		t.Fatalf("a re-served copy of a held daily report was refused: %v", err)
	}
	if again.Path != first.Path {
		t.Fatalf("re-served copy stored again: %s, held %s", again.Path, first.Path)
	}
	older := []byte(strings.ReplaceAll(string(daily), "20260825;023400", "20260825;013400"))
	if _, err := retainFlexStatementWithGenerationPolicy(t.Context(), older, selection, false); err == nil {
		t.Fatal("an older generation not held was accepted")
	}
}

func TestFXHistoricalRetentionScopesGeneration(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	selection := flexEvidenceSelection{ActiveQueryFingerprint: flexQueryFingerprint("synthetic-query")}
	annual := reportingFlexFixture("20260101", "20260824")
	if _, err := retainFlexStatementWithGenerationPolicy(t.Context(), annual, selection, false); err != nil {
		t.Fatal(err)
	}
	cached := []byte(strings.ReplaceAll(string(reportingFlexFixture("20260820", "20260820")), "20260824;120000", "20260821;120000"))
	if _, err := retainFlexStatementWithGenerationPolicy(t.Context(), cached, selection, false); err == nil {
		t.Fatal("ordinary freshness guard bypassed")
	}
	if _, err := retainFlexStatementWithGenerationPolicy(t.Context(), cached, selection, true); err != nil {
		t.Fatal("cached historic day refused", err)
	}
	older := []byte(strings.ReplaceAll(string(cached), "20260821;120000", "20260820;120000"))
	if _, err := retainFlexStatementWithGenerationPolicy(t.Context(), older, selection, true); err == nil {
		t.Fatal("older generation of same daily scope accepted")
	}
	otherQuery := flexEvidenceSelection{ActiveQueryFingerprint: flexQueryFingerprint("other-synthetic-query")}
	if _, err := retainFlexStatementWithGenerationPolicy(t.Context(), older, otherQuery, true); err != nil {
		t.Fatal("other query's generation contaminated scope", err)
	}
}

func TestFXAcquisitionRequiresRequestedRangeAndSharedLane(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	day := time.Date(2026, 8, 20, 0, 0, 0, 0, time.UTC)
	srv := &Server{cfg: &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "synthetic-query"}}}
	srv.testSeams.flexRawDateRangeLockedFn = func(_ context.Context, from, to time.Time, _ int, query, token string) ([]byte, error) {
		if srv.flex.flexBrokerMu.TryLock() {
			srv.flex.flexBrokerMu.Unlock()
			t.Fatal("historical fetch outside shared lane")
		}
		return reportingFlexFixture("20260819", "20260819"), nil
	}
	if _, err := srv.fetchFXStatement(t.Context(), day, day); err == nil {
		t.Fatal("off-day broker report retained as requested day")
	}
}

func TestFXLeapYearSeedStaysWithinBrokerBound(t *testing.T) {
	from := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	a, b, complete := fxNextSeed(nil, from, "2024-12-31")
	if complete || a != from || int(b.Sub(a).Hours()/24)+1 > 365 || b.Weekday() == time.Saturday || b.Weekday() == time.Sunday {
		t.Fatal("invalid primary calendar window", a, b, complete)
	}
	prior := from.AddDate(0, 0, -1)
	seed := flexstmt.Statement{FromDate: from, ToDate: b, Equity: []flexstmt.EquityRow{{ReportDate: prior}, {ReportDate: b}}}
	a, b, complete = fxNextSeed([]flexstmt.Statement{seed}, from, "2024-12-31")
	if complete || a.Format(performanceDayFormat) != "2024-12-31" || b.Format(performanceDayFormat) != "2024-12-31" {
		t.Fatal("tail calendar not requested", a, b)
	}
	tail := flexstmt.Statement{FromDate: a, ToDate: b, Equity: []flexstmt.EquityRow{{ReportDate: seed.ToDate}, {ReportDate: b}}}
	_, _, complete = fxNextSeed([]flexstmt.Statement{seed, tail}, from, "2024-12-31")
	if !complete {
		t.Fatal("reconciled two-window calendar refused")
	}
}

func TestFXSharedPacingCancelsBeforeSending(t *testing.T) {
	srv := &Server{flex: flexRuntime{flexNextRequest: time.Now().Add(time.Hour)}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	before := srv.flex.flexNextRequest
	if err := srv.paceFlexRequestLocked(ctx); err != context.Canceled {
		t.Fatal("pacing ignored lifecycle cancellation", err)
	}
	if srv.flex.flexNextRequest != before {
		t.Fatal("cancelled request consumed quota")
	}
	srv.flex.flexNextRequest = time.Time{}
	start := time.Now()
	if err := srv.paceFlexRequestLocked(t.Context()); err != nil {
		t.Fatal(err)
	}
	if srv.flex.flexNextRequest.Before(start.Add(10 * time.Second)) {
		t.Fatal("shared lane permits more than six requests per minute")
	}
}

func TestFXCanonicalNAVAndCurrencyFailures(t *testing.T) {
	now := time.Date(2026, 1, 6, 12, 0, 0, 0, time.UTC)
	fixture := func() []flexstmt.Statement {
		dates := []string{"2025-12-31", "2026-01-01", "2026-01-02", "2026-01-05"}
		rows := []flexstmt.Statement{}
		equity := []flexstmt.EquityRow{}
		for i, d := range dates {
			day, _ := time.Parse(performanceDayFormat, d)
			f := fxTestSnapshot(d, "2025-12-30", 1000, 0, .9)
			if i > 0 {
				f.PreviousDay = dates[i-1]
			}
			rows = append(rows, flexstmt.Statement{FromDate: day, ToDate: day, WhenGenerated: now, FX: f})
			equity = append(equity, flexstmt.EquityRow{ReportDate: day, TotalBase: 1000})
		}
		return append(rows, flexstmt.Statement{FromDate: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ToDate: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC), WhenGenerated: now, Equity: equity})
	}
	for _, opening := range []bool{false, true} {
		rows := fixture()
		index := 3
		want := "restated_nav_requires_daily_snapshot"
		if opening {
			index = 2
			want = "restated_opening_nav_requires_daily_snapshot"
		}
		rows[4].Equity[index].TotalBase++
		r := buildFX(rows, now)
		last := r.Days[len(r.Days)-1]
		if last.Contribution != nil || last.Reason != want {
			t.Fatalf("restatement certified: %+v", last)
		}
	}
	t.Run("equal generation NAV conflict", func(t *testing.T) {
		rows := fixture()
		conflict := rows[4]
		conflict.Equity = append([]flexstmt.EquityRow{}, conflict.Equity...)
		conflict.Equity[3].TotalBase++
		r := buildFX(append(rows, conflict), now)
		if r.Days[len(r.Days)-1].Contribution != nil || r.Periods[3].Contribution != nil {
			t.Fatal("conflicting NAV certified")
		}
	})
	t.Run("base currency change", func(t *testing.T) {
		rows := fixture()
		rows[2].FX.BaseCurrency = "USD"
		r := buildFX(rows, now)
		if r.BaseCurrency != "" || r.Reason != "base_currency_changed_within_year" {
			t.Fatal("mixed currency labelled", r)
		}
		for _, p := range r.Periods {
			if p.Contribution != nil {
				t.Fatal("mixed currency total certified")
			}
		}
		if err := rpc.ValidateFXResult(r); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("short calendar cannot certify YTD", func(t *testing.T) {
		rows := fixture()
		rows[4].FromDate = time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)
		r := buildFX(rows, now)
		if r.Periods[3].Contribution != nil || r.Reason != "year_to_date_calendar_backfill_required" {
			t.Fatal("short calendar certified YTD")
		}
	})
}

// A day whose own single-day report cannot be used is not requested again by
// the automatic backfill, nor are its neighbours on its account: the broker
// sends the same content, and only a restart-scoped list ended the loop
// (nine days were requested at every daemon start). The owner's backfill
// still retries them, and a day that lacks a report or whose figure a newer
// generation can cure is still requested.
func TestFXBackfillLeavesUnusableReportsToTheOwner(t *testing.T) {
	now := time.Date(2026, 1, 9, 12, 0, 0, 0, time.UTC)
	dates := []string{"2025-12-31", "2026-01-01", "2026-01-02", "2026-01-05", "2026-01-06", "2026-01-07", "2026-01-08"}
	fixture := func() []flexstmt.Statement {
		rows := []flexstmt.Statement{}
		equity := []flexstmt.EquityRow{}
		for i, d := range dates {
			day, _ := time.Parse(performanceDayFormat, d)
			f := fxTestSnapshot(d, "2025-12-30", 1000, 0, .9)
			if i > 0 {
				f.PreviousDay = dates[i-1]
			}
			if d == "2026-01-05" || d == "2026-01-06" {
				f.Reason = "unsupported_native_nav_component"
			}
			rows = append(rows, flexstmt.Statement{FromDate: day, ToDate: day, WhenGenerated: now, FX: f})
			equity = append(equity, flexstmt.EquityRow{ReportDate: day, TotalBase: 1000})
		}
		return append(rows, flexstmt.Statement{FromDate: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ToDate: time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC), WhenGenerated: now, Equity: equity})
	}
	pick := func(rows []flexstmt.Statement, attempted map[string]bool, owner bool) []string {
		return fxBackfillDates(rows, buildFX(rows, now), attempted, owner)
	}
	rows := fixture()
	result := buildFX(rows, now)
	for _, d := range result.Days {
		if failing := d.Day >= "2026-01-05" && d.Day <= "2026-01-07"; failing != (d.Contribution == nil) {
			t.Fatalf("fixture: %s contribution=%v reason=%q", d.Day, d.Contribution, d.Reason)
		}
	}
	if got := pick(rows, map[string]bool{}, false); len(got) != 0 {
		t.Fatalf("automatic backfill requests %v again; no refetch can cure an unusable report", got)
	}
	if got := pick(fixture(), map[string]bool{}, true); !slices.Equal(got, []string{"2026-01-06", "2026-01-05"}) {
		t.Fatalf("owner backfill requests %v, want the two unusable days", got)
	}
	if got := pick(fixture(), map[string]bool{"2026-01-06": true}, true); !slices.Equal(got, []string{"2026-01-05"}) {
		t.Fatalf("owner backfill after one attempt requests %v", got)
	}

	// The opening day of an unusable day has no report yet: requested once.
	rows = fixture()
	rows = append(rows[:2], rows[3:]...) // drop the 2026-01-02 report
	if got := pick(rows, map[string]bool{}, false); !slices.Equal(got, []string{"2026-01-02"}) {
		t.Fatalf("missing report beside unusable days: requests %v, want 2026-01-02", got)
	}

	// A restated NAV on a day with a readable report is cured by a newer
	// generation: still requested, with its opening day.
	rows = fixture()
	rows[7].Equity[6].TotalBase++
	if got := pick(rows, map[string]bool{}, false); !slices.Equal(got, []string{"2026-01-08", "2026-01-07"}) {
		t.Fatalf("restated NAV: requests %v, want 2026-01-08 and its opening day", got)
	}
}

// fxWorkerHarness is a Flex-enabled daemon whose retained statements are
// projected into SQLite. The historical fetch lane is a probe: reaching it
// proves the worker accepted its evidence read, and it holds the lane until
// the worker stops so nothing after that read is logged before the test looks.
type fxWorkerHarness struct {
	s       *Server
	log     *lockedBuffer
	dir     string
	fetched chan struct{}
}

func newFXWorkerHarness(t *testing.T) *fxWorkerHarness {
	t.Helper()
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	dir, err := flexStatementsDirPath()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	h := &fxWorkerHarness{log: &lockedBuffer{}, dir: dir, fetched: make(chan struct{}, 1)}
	h.save(t, "20260824-043346", reportingFlexFixture("20260801", "20260824"))
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := time.Date(2026, 8, 25, 4, 33, 50, 0, time.UTC)
	h.s = &Server{
		cfg:       &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "123"}, Gateway: config.Gateway{Account: "DU-SYNTHETIC", Port: new(7497)}},
		coreStore: store,
		now:       func() time.Time { return now },
		logger:    NewLogger(h.log, "info"),
	}
	if err := h.s.refreshStatementProjection(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.s.testSeams.flexRawDateRangeLockedFn = func(ctx context.Context, _, _ time.Time, _ int, _, _ string) ([]byte, error) {
		select {
		case h.fetched <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return h
}

// save writes a retained report the way the daily Flex check does, without
// refreshing the SQLite projection.
func (h *fxWorkerHarness) save(t *testing.T, stamp string, raw []byte) {
	t.Helper()
	name := "flex-" + flexQueryFingerprint("123") + "-" + stamp + ".xml"
	if err := os.WriteFile(filepath.Join(h.dir, name), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

// firstTick starts the worker and returns once its first evidence read has
// settled: it either reached the fetch lane or recorded a failure.
func (h *fxWorkerHarness) firstTick(t *testing.T) (reachedFetch bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(func() {
		cancel()
		deadline := time.Now().Add(10 * time.Second)
		for {
			h.s.flex.fxMu.Lock()
			running := h.s.flex.fxWorker
			h.s.flex.fxMu.Unlock()
			if !running {
				return
			}
			if time.Now().After(deadline) {
				t.Error("FX worker did not stop")
				return
			}
			time.Sleep(5 * time.Millisecond)
		}
	})
	h.s.startFXWorker(ctx)
	deadline := time.After(10 * time.Second)
	poll := time.NewTicker(5 * time.Millisecond)
	defer poll.Stop()
	for {
		select {
		case <-h.fetched:
			return true
		case <-poll.C:
			h.s.flex.fxMu.Lock()
			reason := h.s.flex.fxReason
			h.s.flex.fxMu.Unlock()
			if reason != "" {
				return false
			}
		case <-deadline:
			t.Fatal("FX worker did not settle its first evidence read")
		}
	}
}

// The daily Flex check saves its report under flexBrokerMu, releases the lane
// and only then refreshes the SQLite projection. An FX tick in that window
// sees saved files the projection does not list yet; that is the projection
// catching up, not a backfill failure.
func TestFXBackfillWaitsOutProjectionCatchUp(t *testing.T) {
	h := newFXWorkerHarness(t)
	h.save(t, "20260825-043346", reportingFlexFixture("20260802", "20260825"))
	reached := h.firstTick(t)
	if out := h.log.String(); strings.Contains(out, "level=WARN") {
		t.Fatalf("projection catch-up warned: %q", out)
	}
	result, err := h.s.handleFX(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Backfill.Reason != "" || !reached {
		t.Fatalf("backfill reason=%q reached fetch=%v; want the tick to proceed", result.Backfill.Reason, reached)
	}
}

// A retained report the projection cannot take keeps files and SQLite apart
// after the reconcile. That still warns, with a cause that names the stage and
// never quotes broker values from the parse error.
func TestFXBackfillWarnsWhenProjectionStaysBehind(t *testing.T) {
	h := newFXWorkerHarness(t)
	const sentinel = "U1234567"
	corrupt := []byte(strings.Replace(string(reportingFlexFixture("20260802", "20260825")),
		"<Trades></Trades>", `<Trades><Trade conid="`+sentinel+`"/></Trades>`, 1))
	if _, err := flexstmt.Parse(corrupt); err == nil || !strings.Contains(err.Error(), sentinel) {
		t.Fatalf("fixture must fail to parse with the raw value quoted: %v", err)
	}
	h.save(t, "20260825-043346", corrupt)
	if h.firstTick(t) {
		t.Fatal("worker accepted evidence the projection does not hold")
	}
	out := h.log.String()
	if strings.Count(out, "level=WARN") != 1 || !strings.Contains(out, "FX backfill: backfill_projection_failed: statement projection refresh failed") {
		t.Fatalf("persistent mismatch must warn once with its cause: %q", out)
	}
	if strings.Contains(out, sentinel) {
		t.Fatalf("warning quoted a broker value: %q", out)
	}
	result, err := h.s.handleFX(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.Backfill.Reason == "" {
		t.Fatal("persistent mismatch left no backfill reason")
	}
}

// A blocked store is a real failure: the redacted projection failure keeps
// the block in its text and its chain, so it warns (or joins an open
// authority incident) instead of reading as a catch-all.
func TestFXProjectionFailureKeepsStoreBlockVisible(t *testing.T) {
	err := fxProjectionFailure(fmt.Errorf("replace statement projection: %w", corestore.ErrBlocked))
	failure, ok := errors.AsType[*flexFetchFailure](err)
	if !ok || failure.reason != rpc.ReconReportReasonProjectionFailed || !errors.Is(err, corestore.ErrBlocked) ||
		err.Error() != "statement projection refresh failed: corestore: health is blocked" {
		t.Fatalf("blocked projection failure=%v", err)
	}
	if fxProjectionFailure(nil) != nil {
		t.Fatal("successful refresh reported a failure")
	}
}

// Each request with a dead token is a failed attempt at IBKR, which then
// refuses every Flex request, a new token's included. The backfill once
// repeated an expired token every half hour.
func TestFXBackfillStopsWhereNoRetryCanHelp(t *testing.T) {
	const delay = time.Minute
	for _, tc := range []struct {
		code   string
		parked bool
		wait   time.Duration
	}{
		{"1011", true, 0}, {"1012", true, 0}, {"1013", true, 0}, {"1015", true, 0},
		{"1025", false, flexLockoutWait},
		{"1009", false, delay}, {"1018", false, delay}, {"1021", false, delay},
	} {
		if parked, wait := fxFailureWait(flexEnvelopeFailure(tc.code), delay); parked != tc.parked || wait != tc.wait {
			t.Errorf("code %s: parked %v, wait %s; want %v, %s", tc.code, parked, wait, tc.parked, tc.wait)
		}
	}
	if parked, wait := fxFailureWait(errFlexInventoryChanged, delay); parked || wait != delay {
		t.Errorf("a local read failure: parked %v, wait %s", parked, wait)
	}
}

// The worker itself asks once with an expired token, says so, and still
// answers the owner's own backfill.
func TestFXWorkerParksOnAnExpiredToken(t *testing.T) {
	h := newFXWorkerHarness(t)
	h.s.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
		h.fetched <- struct{}{}
		return nil, flexEnvelopeFailure("1012")
	}
	h.firstTick(t)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(h.log.String(), "stopped until the reporting setup is fixed") {
		if time.Now().After(deadline) {
			t.Fatalf("no parked line: %q", h.log.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
	h.s.startFXWorker(t.Context())
	select {
	case <-h.fetched:
	case <-time.After(10 * time.Second):
		t.Fatal("the owner's backfill did not wake a parked worker")
	}
}

// A day whose evidence disagrees loses its figure, never its place in the
// period: two statements of one generation that differ conflict, and a
// snapshot that opens on another day than the NAV series does not attribute.
func TestFXWithholdsADayWhoseEvidenceDisagrees(t *testing.T) {
	now := time.Date(2026, 1, 9, 23, 0, 0, 0, time.UTC)
	statement := func(day, previous string, rate float64) flexstmt.Statement {
		at, err := time.Parse(time.DateOnly, day)
		if err != nil {
			t.Fatal(err)
		}
		snapshot := fxTestSnapshot(day, previous, 0, 1000, rate)
		return flexstmt.Statement{FromDate: at, ToDate: at, WhenGenerated: at.Add(30 * time.Hour), FX: snapshot, Equity: []flexstmt.EquityRow{{ReportDate: at, TotalBase: snapshot.NAV}}}
	}
	for _, tc := range []struct {
		name string
		edit func([]flexstmt.Statement) []flexstmt.Statement
		want string
	}{
		{name: "agreeing evidence", edit: func(rows []flexstmt.Statement) []flexstmt.Statement { return rows }},
		{name: "two snapshots of one generation", want: "conflicting_daily_statements", edit: func(rows []flexstmt.Statement) []flexstmt.Statement {
			other := rows[2]
			snapshot := *other.FX
			snapshot.Book = map[string]float64{"EUR": 1, "USD": 1000}
			other.FX = &snapshot
			return append(rows, other)
		}},
		{name: "two totals of one generation", want: "conflicting_nav_evidence", edit: func(rows []flexstmt.Statement) []flexstmt.Statement {
			other := rows[2]
			other.Equity = []flexstmt.EquityRow{{ReportDate: other.FromDate, TotalBase: other.FX.NAV + 1}}
			return append(rows, other)
		}},
		{name: "opening day missing from the series", want: "nav_boundary_mismatch", edit: func(rows []flexstmt.Statement) []flexstmt.Statement {
			extra := flexstmt.Statement{WhenGenerated: rows[0].WhenGenerated, Equity: []flexstmt.EquityRow{{ReportDate: rows[2].FromDate.Add(-12 * time.Hour), TotalBase: 900}}}
			rows[2].FX.PreviousDay = rows[0].FX.Day
			return append(rows, extra)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := tc.edit([]flexstmt.Statement{statement("2026-01-06", "2026-01-05", .9), statement("2026-01-07", "2026-01-06", .9), statement("2026-01-08", "2026-01-07", .8)})
			result := buildFX(rows, now)
			last := result.Days[len(result.Days)-1]
			if last.Day != "2026-01-08" || last.Reason != tc.want || (last.Contribution == nil) != (tc.want != "") || (last.ReconciliationResidual == nil) != (tc.want != "") {
				t.Fatalf("day %+v, want reason %q", last, tc.want)
			}
			if tc.want == "" {
				if math.Abs(*last.Contribution+100) > 1e-9 {
					t.Fatalf("contribution %g, want -100", *last.Contribution)
				}
				return
			}
			if day := result.Periods[0]; day.Key != "day" || day.ExpectedDays != 1 || day.ObservedDays != 0 || day.Contribution != nil || !slices.Equal(day.MissingDays, []string{"2026-01-08"}) {
				t.Fatalf("day period %+v", day)
			}
		})
	}
}
