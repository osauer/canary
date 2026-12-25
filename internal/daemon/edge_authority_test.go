// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestEdgeFlexRangesCoverOneInclusiveYearWithoutOverlap(t *testing.T) {
	anchor := time.Date(2026, time.August, 24, 18, 45, 0, 0, time.FixedZone("test", 2*60*60))
	ranges := edgeFlexRanges(anchor)
	if len(ranges) != 4 {
		t.Fatalf("range count=%d want 4", len(ranges))
	}
	wantSizes := []int{92, 91, 91, 91}
	total := 0
	for i, item := range ranges {
		days := int(item.To.Sub(item.From).Hours()/24) + 1
		if days != wantSizes[i] {
			t.Fatalf("range %d days=%d want %d", i, days, wantSizes[i])
		}
		total += days
		if i > 0 && !ranges[i-1].To.AddDate(0, 0, 1).Equal(item.From) {
			t.Fatalf("range %d is not contiguous", i)
		}
	}
	if total != 365 || !ranges[0].From.Equal(time.Date(2025, time.August, 25, 0, 0, 0, 0, time.UTC)) || !ranges[3].To.Equal(time.Date(2026, time.August, 24, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("unexpected yearly coverage: %+v", ranges)
	}
}

func TestEdgeFlexSchemaChangeRestartsOnlyCompletedAcquisition(t *testing.T) {
	completed := edgeFlexAcquisition{SchemaFingerprint: "flex_schema_old", LastFullRevalidation: time.Now()}
	if !edgeFlexSchemaChanged(completed, "flex_schema_new") {
		t.Fatal("completed acquisition ignored a new observed schema")
	}
	inProgress := completed
	inProgress.AnchorDate = time.Now()
	if edgeFlexSchemaChanged(inProgress, "flex_schema_new") {
		t.Fatal("in-progress acquisition would restart on its own chunk evidence")
	}
	if edgeFlexSchemaChanged(completed, "") || edgeFlexSchemaChanged(completed, completed.SchemaFingerprint) {
		t.Fatal("empty or unchanged schema triggered a restart")
	}
}

func TestEdgeBarRefreshPlanRequiresContractSpecificFullSeed(t *testing.T) {
	now := time.Date(2026, time.August, 27, 12, 0, 0, 0, time.UTC)
	recent := now.Add(-time.Hour)
	proved := now.Add(-24 * time.Hour)
	cases := map[string]struct {
		globalFullDue bool
		series        edgeBarSeries
		wantLookback  int
		wantFetch     bool
	}{
		"new contract despite recent global refresh": {
			series: edgeBarSeries{FetchedAt: recent}, wantLookback: edgeFullLookbackDays, wantFetch: true,
		},
		"recent contract proof skips duplicate refresh": {
			series: edgeBarSeries{FetchedAt: recent, FullRevalidatedAt: proved}, wantFetch: false,
		},
		"stale daily refresh keeps proven contract bounded": {
			series: edgeBarSeries{FetchedAt: now.Add(-edgeDailyRefreshAfter), FullRevalidatedAt: proved}, wantLookback: edgeDailyLookbackDays, wantFetch: true,
		},
		"expired contract proof forces full refresh": {
			series: edgeBarSeries{FetchedAt: recent, FullRevalidatedAt: now.Add(-edgeFullRevalidateAfter)}, wantLookback: edgeFullLookbackDays, wantFetch: true,
		},
		"global refresh forces full refresh": {
			globalFullDue: true, series: edgeBarSeries{FetchedAt: recent, FullRevalidatedAt: proved}, wantLookback: edgeFullLookbackDays, wantFetch: true,
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			lookback, fetch := edgeBarRefreshPlan(now, tc.globalFullDue, tc.series)
			if lookback != tc.wantLookback || fetch != tc.wantFetch {
				t.Fatalf("plan=(lookback=%d fetch=%v) want (%d %v)", lookback, fetch, tc.wantLookback, tc.wantFetch)
			}
		})
	}
}

func TestFetchEdgeMarketBarsUsesTheFixedSymbolAndNormalizesDailyEvidence(t *testing.T) {
	t.Parallel()
	srv := &Server{}
	srv.testSeams.edgeFetchMarketBarsFn = func(_ context.Context, symbol string, lookback int) ([]ibkrlib.HistoricalBar, error) {
		if symbol != "VIX" || lookback != edgeFullLookbackDays {
			t.Fatalf("fetch=%s/%d", symbol, lookback)
		}
		return []ibkrlib.HistoricalBar{{Date: "2026-08-24", Close: 14.5}, {Date: "bad", Close: 20}, {Date: "2026-08-25", Close: 0}}, nil
	}
	bars, err := srv.fetchEdgeMarketBars(t.Context(), "VIX", edgeFullLookbackDays)
	if err != nil {
		t.Fatal(err)
	}
	if len(bars) != 1 || bars[0].ConID != 0 || bars[0].Day.Format("2006-01-02") != "2026-08-24" || bars[0].Close != 14.5 {
		t.Fatalf("market bars=%+v", bars)
	}
}

func TestEdgeBarCacheMigratesV1WithoutInventingContractProof(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, time.August, 27, 12, 0, 0, 0, time.UTC)
	legacy := edgeBarCache{
		Version: 1, LastFullRevalidation: now.Add(-time.Hour),
		Contracts: map[string]edgeBarSeries{"1": {ConID: 1, FetchedAt: now.Add(-time.Hour)}},
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	srv := &Server{coreStore: store}
	if err := srv.replaceEdgeStateDocument(t.Context(), edgeBarCacheStateKind, raw); err != nil {
		t.Fatal(err)
	}

	cache, err := srv.loadEdgeBarCache(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	series := cache.Contracts["1"]
	if cache.Version != edgeBarCacheVersion || !series.FullRevalidatedAt.IsZero() || cache.MarketContext == nil {
		t.Fatalf("migrated cache invented contract proof: %+v", cache)
	}
	lookback, fetch := edgeBarRefreshPlan(now, false, series)
	if !fetch || lookback != edgeFullLookbackDays {
		t.Fatalf("migrated series plan=(lookback=%d fetch=%v)", lookback, fetch)
	}
}

func TestEdgePublicationRegeneratesOldSchemaButRejectsFutureSchema(t *testing.T) {
	t.Parallel()
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := &Server{coreStore: store}
	write := func(version int) {
		raw, marshalErr := json.Marshal(edgePublication{Version: version})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		if replaceErr := srv.replaceEdgeStateDocument(t.Context(), edgePublicationStateKind, raw); replaceErr != nil {
			t.Fatal(replaceErr)
		}
	}
	write(edgePublicationVersion - 1)
	if _, ok, loadErr := srv.loadEdgePublication(t.Context()); loadErr != nil || ok {
		t.Fatalf("old publication load ok=%v err=%v", ok, loadErr)
	}
	write(edgePublicationVersion + 1)
	if _, _, loadErr := srv.loadEdgePublication(t.Context()); loadErr == nil {
		t.Fatal("future publication schema was accepted")
	}
}

func TestEdgeFlexAcquisitionResumesDurablyOnePacedChunkAtATime(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	var fetched []edgeFlexRange
	projectionCalls := 0
	var scheduled []time.Duration
	newServer := func() *Server {
		srv := &Server{coreStore: store, now: func() time.Time { return now }}
		srv.testSeams.edgeFlexFetchRangeFn = func(_ context.Context, from, to time.Time) (flexfetch.Outcome, error) {
			fetched = append(fetched, edgeFlexRange{From: from, To: to})
			return flexfetch.Outcome{Path: "/private/raw/account-statement.xml", CoverageFrom: from, CoverageTo: to, WhenGenerated: now}, nil
		}
		srv.testSeams.flexProjectionFn = func(context.Context) error { projectionCalls++; return nil }
		srv.testSeams.edgeScheduleRebuildFn = func(delay time.Duration) { scheduled = append(scheduled, delay) }
		return srv
	}

	srv := newServer()
	for i := range 2 {
		progress, err := srv.advanceEdgeFlexAcquisition(t.Context(), "scope_test")
		if err != nil {
			t.Fatal(err)
		}
		if !progress.Pending {
			t.Fatalf("chunk %d unexpectedly completed acquisition", i)
		}
		now = now.Add(edgeFlexPace)
	}
	// A fresh Server proves progress lives in SQLite, not worker memory.
	srv = newServer()
	for i := 2; i < 4; i++ {
		progress, err := srv.advanceEdgeFlexAcquisition(t.Context(), "scope_test")
		if err != nil {
			t.Fatal(err)
		}
		if (i < 3) != progress.Pending {
			t.Fatalf("chunk %d pending=%v", i, progress.Pending)
		}
		if i == 3 && !progress.LastFullRevalidation.Equal(now) {
			t.Fatalf("last full revalidation=%s want %s", progress.LastFullRevalidation, now)
		}
		now = now.Add(edgeFlexPace)
	}

	want := edgeFlexRanges(flexfetch.LatestCompletedDate(time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)))
	if len(fetched) != len(want) || projectionCalls != 4 {
		t.Fatalf("fetched=%d projection calls=%d", len(fetched), projectionCalls)
	}
	for i := range want {
		if fetched[i] != want[i] {
			t.Fatalf("range %d=%+v want %+v", i, fetched[i], want[i])
		}
	}
	if len(scheduled) != 3 {
		t.Fatalf("scheduled rebuilds=%v want three paced continuations", scheduled)
	}
	doc, ok, err := store.GetStateDocument(t.Context(), stateio.DaemonStateScope, edgeFlexAcquisitionStateKind)
	if err != nil || !ok {
		t.Fatalf("load acquisition document: ok=%v err=%v", ok, err)
	}
	if string(doc.JSON) == "" || strings.Contains(string(doc.JSON), "/private/raw") {
		t.Fatalf("acquisition state exposed a retained evidence path: %s", doc.JSON)
	}
}

// IBKR serves a cached generation for a historical range it already built. A
// chunk re-requested after a newer daily report is still evidence of its own
// range, as in historical FX backfill (seen live: chunk 0 generated 00:27:51
// was refused against the 00:33:43 daily report, every 30 minutes).
func TestEdgeFlexChunkAcceptsCachedGenerationOfItsOwnRange(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, time.August, 25, 12, 0, 0, 0, time.UTC)
	srv := &Server{
		cfg:       &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "synthetic-query", TokenPath: "/unused"}},
		coreStore: store,
		now:       func() time.Time { return now },
	}
	report := func(from, to time.Time, generated string) []byte {
		raw := string(reportingFlexFixture(from.Format("20060102"), to.Format("20060102")))
		raw = strings.ReplaceAll(raw, `reportDate="20260824"`, `reportDate="`+to.Format("20060102")+`"`)
		return []byte(strings.ReplaceAll(raw, "20260824;120000", generated))
	}
	anchor := flexfetch.LatestCompletedDate(now)
	daily := report(anchor.AddDate(0, 0, -(edgeDailyLookbackDays-1)), anchor, "20260825;003343")
	if _, err := retainFlexStatementSelected(t.Context(), daily, srv.flexEvidenceSelection()); err != nil {
		t.Fatal(err)
	}
	first := edgeFlexRanges(anchor)[0]
	srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
		return report(first.From, first.To, "20260825;002751"), nil
	}
	srv.testSeams.flexProjectionFn = func(context.Context) error { return nil }
	srv.testSeams.edgeScheduleRebuildFn = func(time.Duration) {}

	if _, err := srv.advanceEdgeFlexAcquisition(t.Context(), "scope_test"); err != nil {
		t.Fatal(err)
	}
	state, err := srv.loadEdgeFlexAcquisition(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if state.NextChunk != 1 || state.LastReason != "" {
		t.Fatalf("cached chunk generation refused: next=%d reason=%q", state.NextChunk, state.LastReason)
	}
}

func TestEdgeFlexAcquisitionDoesNotAdvanceWithoutReturnedRangeProof(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	projectionCalls := 0
	srv := &Server{coreStore: store, now: func() time.Time { return now }}
	srv.testSeams.edgeFlexFetchRangeFn = func(_ context.Context, from, to time.Time) (flexfetch.Outcome, error) {
		return flexfetch.Outcome{CoverageFrom: from.AddDate(0, 0, 1), CoverageTo: to, WhenGenerated: now}, nil
	}
	srv.testSeams.flexProjectionFn = func(context.Context) error { projectionCalls++; return nil }
	srv.testSeams.edgeScheduleRebuildFn = func(time.Duration) {}

	progress, err := srv.advanceEdgeFlexAcquisition(t.Context(), "scope_test")
	if err != nil {
		t.Fatal(err)
	}
	if !progress.Pending || progress.State != rpc.EdgeStateBackfilling || progress.Reason != rpc.ReconReportReasonReportNotReady {
		t.Fatalf("short-range progress=%+v", progress)
	}
	if projectionCalls != 0 {
		t.Fatalf("short-range response refreshed projection %d times", projectionCalls)
	}
	state, err := srv.loadEdgeFlexAcquisition(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if state.NextChunk != 0 || state.LastFullRevalidation != (time.Time{}) || state.NextAttempt.IsZero() {
		t.Fatalf("short-range response advanced acquisition: %+v", state)
	}
}

func TestEdgeFlexAcquisitionRestartsWhenCanonicalQueryChanges(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	queryID := "private-query-one"
	var fetched []edgeFlexRange
	srv := &Server{
		cfg:       &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: queryID}},
		coreStore: store,
		now:       func() time.Time { return now },
	}
	srv.testSeams.edgeFlexFetchRangeFn = func(_ context.Context, from, to time.Time) (flexfetch.Outcome, error) {
		fetched = append(fetched, edgeFlexRange{From: from, To: to})
		return flexfetch.Outcome{CoverageFrom: from, CoverageTo: to, WhenGenerated: now}, nil
	}
	srv.testSeams.flexProjectionFn = func(context.Context) error { return nil }
	srv.testSeams.edgeScheduleRebuildFn = func(time.Duration) {}

	for range edgeFlexChunkCount {
		if _, err := srv.advanceEdgeFlexAcquisition(t.Context(), "scope_test"); err != nil {
			t.Fatal(err)
		}
		now = now.Add(edgeFlexPace)
	}
	if len(fetched) != edgeFlexChunkCount {
		t.Fatalf("initial fetch count=%d want %d", len(fetched), edgeFlexChunkCount)
	}

	srv.cfg.Flex.QueryID = "private-query-two"
	progress, err := srv.advanceEdgeFlexAcquisition(t.Context(), "scope_test")
	if err != nil {
		t.Fatal(err)
	}
	if !progress.Pending || len(fetched) != edgeFlexChunkCount+1 {
		t.Fatalf("query replacement did not restart backfill: progress=%+v fetched=%d", progress, len(fetched))
	}
	wantFirst := edgeFlexRanges(flexfetch.LatestCompletedDate(now))[0]
	if fetched[len(fetched)-1] != wantFirst {
		t.Fatalf("replacement first range=%+v want %+v", fetched[len(fetched)-1], wantFirst)
	}
	doc, ok, err := store.GetStateDocument(t.Context(), stateio.DaemonStateScope, edgeFlexAcquisitionStateKind)
	if err != nil || !ok {
		t.Fatalf("load acquisition document: ok=%v err=%v", ok, err)
	}
	stateJSON := string(doc.JSON)
	if strings.Contains(stateJSON, "private-query-one") || strings.Contains(stateJSON, "private-query-two") {
		t.Fatalf("acquisition state exposed a Flex query id: %s", stateJSON)
	}
	if !strings.Contains(stateJSON, "query_") {
		t.Fatalf("acquisition state omitted opaque query binding: %s", stateJSON)
	}
}

func TestEdgeFlexAcquisitionMigratesV1AndRestartsWhenSameQuerySchemaChanged(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	srv := &Server{
		cfg:       &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "private-query"}},
		coreStore: store,
		now:       func() time.Time { return now },
	}
	queryFingerprint := flexstore.QueryFingerprint(srv.cfg.Flex.QueryID)
	digest := sha256.Sum256([]byte("same-query-current-schema"))
	file := corestore.StatementFileRecord{FileKey: "current.xml", SHA256: digest, Status: "parsed"}
	payload, err := json.Marshal(flexstore.Metadata{
		Version: flexstore.ProjectionVersion, QueryFingerprint: queryFingerprint,
		FromDate: now.AddDate(0, 0, -34), ToDate: now.AddDate(0, 0, -1), ManifestVersion: flexstmt.ManifestVersion,
		Coverage: []flexstmt.SectionCoverage{{Key: "equity", Present: true, RowCount: 1, ObservedFields: []string{"reportDate", "total"}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	record := corestore.StatementRecord{
		Kind: corestore.StatementRecordMetadata, RecordKey: "statement:current", AccountKey: "UEDGE1",
		EffectiveAt: now.AddDate(0, 0, -1), StatementFileKey: file.FileKey, StatementFileSHA256: digest,
		GeneratedAt: now.Add(-time.Hour), RawJSON: payload,
	}
	if err := store.ReplaceStatementProjection(t.Context(), srv.activeStatementProjectionScope(), []corestore.StatementFileRecord{file}, nil, []corestore.StatementRecord{record}, nil); err != nil {
		t.Fatal(err)
	}
	currentSchema, err := srv.latestReportingSchemaFingerprint(t.Context())
	if err != nil || currentSchema == "" {
		t.Fatalf("current schema=%q err=%v", currentSchema, err)
	}
	legacy := edgeFlexAcquisition{
		Version: 1, ScopeFingerprint: "scope_test", QueryFingerprint: queryFingerprint,
		LastFullRevalidation: now.Add(-time.Hour),
	}
	raw, err := json.Marshal(legacy)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.replaceEdgeStateDocument(t.Context(), edgeFlexAcquisitionStateKind, raw); err != nil {
		t.Fatal(err)
	}
	fetches := 0
	srv.testSeams.edgeFlexFetchRangeFn = func(_ context.Context, from, to time.Time) (flexfetch.Outcome, error) {
		fetches++
		return flexfetch.Outcome{CoverageFrom: from, CoverageTo: to, WhenGenerated: now}, nil
	}
	srv.testSeams.flexProjectionFn = func(context.Context) error { return nil }
	srv.testSeams.edgeScheduleRebuildFn = func(time.Duration) {}

	progress, err := srv.advanceEdgeFlexAcquisition(t.Context(), "scope_test")
	if err != nil {
		t.Fatal(err)
	}
	if !progress.Pending || fetches != 1 {
		t.Fatalf("same-ID schema change did not restart: progress=%+v fetches=%d", progress, fetches)
	}
	state, err := srv.loadEdgeFlexAcquisition(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if state.Version != edgeFlexAcquisitionVersion || state.SchemaFingerprint != currentSchema || state.NextChunk != 1 || state.AnchorDate.IsZero() {
		t.Fatalf("migrated acquisition state=%+v", state)
	}
}

func TestEdgeFlexAcquisitionAdoptsRecentCompleteReceiptWhenSchemaBasisChanges(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })

	now := time.Date(2026, time.August, 27, 12, 0, 0, 0, time.UTC)
	srv := &Server{
		cfg:       &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "private-query"}},
		coreStore: store,
		now:       func() time.Time { return now },
	}
	queryFingerprint := flexstore.QueryFingerprint(srv.cfg.Flex.QueryID)
	anchor := flexfetch.LatestCompletedDate(now)
	ranges := edgeFlexRanges(anchor)
	files := make([]corestore.StatementFileRecord, 0, len(ranges)+1)
	records := make([]corestore.StatementRecord, 0, len(ranges)+1)
	dailyGenerated := now.Add(-10 * time.Minute)
	dailyDigest := sha256.Sum256([]byte("daily-schema-evidence"))
	dailyRaw, err := json.Marshal(flexstore.Metadata{
		Version: flexstore.ProjectionVersion, QueryFingerprint: queryFingerprint,
		FromDate: anchor.AddDate(0, 0, -(edgeDailyLookbackDays - 1)), ToDate: anchor,
		ManifestVersion: flexstmt.ManifestVersion,
	})
	if err != nil {
		t.Fatal(err)
	}
	files = append(files, corestore.StatementFileRecord{FileKey: "daily.xml", SHA256: dailyDigest, Status: "parsed"})
	records = append(records, corestore.StatementRecord{
		Kind: corestore.StatementRecordMetadata, RecordKey: "statement:daily", AccountKey: "UEDGE1",
		EffectiveAt: anchor, StatementFileKey: "daily.xml", StatementFileSHA256: dailyDigest,
		GeneratedAt: dailyGenerated, RawJSON: dailyRaw,
	})
	var newest time.Time
	for i, item := range ranges {
		generated := now.Add(time.Duration(i-len(ranges)) * time.Minute)
		newest = generated
		digest := sha256.Sum256([]byte(fmt.Sprintf("receipt-%d", i)))
		fileKey := fmt.Sprintf("receipt-%d.xml", i)
		files = append(files, corestore.StatementFileRecord{FileKey: fileKey, SHA256: digest, Status: "parsed"})
		raw, marshalErr := json.Marshal(flexstore.Metadata{
			Version: flexstore.ProjectionVersion, QueryFingerprint: queryFingerprint,
			FromDate: item.From, ToDate: item.To, ManifestVersion: flexstmt.ManifestVersion,
		})
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		records = append(records, corestore.StatementRecord{
			Kind: corestore.StatementRecordMetadata, RecordKey: fmt.Sprintf("statement:%d", i), AccountKey: "UEDGE1",
			EffectiveAt: item.To, StatementFileKey: fileKey, StatementFileSHA256: digest,
			GeneratedAt: generated, RawJSON: raw,
		})
	}
	if err := store.ReplaceStatementProjection(t.Context(), srv.activeStatementProjectionScope(), files, nil, records, nil); err != nil {
		t.Fatal(err)
	}
	receiptAt, proved, err := srv.recentCompletedEdgeFlexReceipt(t.Context(), queryFingerprint, dailyGenerated, now)
	if err != nil || !proved || !receiptAt.Equal(newest) {
		t.Fatalf("recent receipt=(%s %v) err=%v", receiptAt, proved, err)
	}
	if _, proved, err := srv.recentCompletedEdgeFlexReceipt(t.Context(), queryFingerprint, now, now); err != nil || proved {
		t.Fatalf("pre-schema receipt proved=%v err=%v", proved, err)
	}
	interrupted := edgeFlexAcquisition{
		Version: edgeFlexAcquisitionVersion, ScopeFingerprint: "scope_test", QueryFingerprint: queryFingerprint,
		SchemaFingerprint: "flex_schema_old_selection", AnchorDate: anchor,
		NextAttempt: now.Add(edgeFlexRetryAfter), LastReason: rpc.ReconReportReasonReportNotReady,
	}
	raw, err := json.Marshal(interrupted)
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.replaceEdgeStateDocument(t.Context(), edgeFlexAcquisitionStateKind, raw); err != nil {
		t.Fatal(err)
	}
	fetches := 0
	srv.testSeams.edgeFlexFetchRangeFn = func(context.Context, time.Time, time.Time) (flexfetch.Outcome, error) {
		fetches++
		return flexfetch.Outcome{}, nil
	}

	progress, err := srv.advanceEdgeFlexAcquisition(t.Context(), "scope_test")
	if err != nil {
		t.Fatal(err)
	}
	if progress.Pending || fetches != 0 || !progress.LastFullRevalidation.Equal(newest) {
		t.Fatalf("receipt migration progress=%+v fetches=%d", progress, fetches)
	}
	state, err := srv.loadEdgeFlexAcquisition(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if state.SchemaBasis != edgeFlexSchemaBasis || state.SchemaFingerprint == "" || !state.AnchorDate.IsZero() || state.LastReason != "" || !state.LastFullRevalidation.Equal(newest) {
		t.Fatalf("receipt-migrated state=%+v", state)
	}
}

func TestEdgeSnapshotReadMakesNoFlexOrMarketDataRequest(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	port := 4001
	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	srv := &Server{
		cfg:       &config.Resolved{Gateway: config.Gateway{Account: "UEDGE1", Port: &port}, Flex: config.Flex{Enabled: true, QueryID: "private-query"}},
		coreStore: store,
		now:       func() time.Time { return now },
	}
	var flexCalls, marketCalls int
	srv.testSeams.edgeFlexFetchRangeFn = func(context.Context, time.Time, time.Time) (flexfetch.Outcome, error) {
		flexCalls++
		return flexfetch.Outcome{}, nil
	}
	srv.testSeams.edgeFetchBarsFn = func(context.Context, ibkrlib.Contract, int) ([]ibkrlib.HistoricalBar, error) {
		marketCalls++
		return nil, nil
	}
	result90, err := edgecore.Analyze(edgecore.Input{AsOf: now, WindowDays: 90, BaseCurrency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	result365, err := edgecore.Analyze(edgecore.Input{AsOf: now, WindowDays: 365, BaseCurrency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	scope := srv.currentBrokerStateScope()
	if err := srv.saveEdgePublication(t.Context(), edgePublication{
		ScopeFingerprint: edgeScopeFingerprint(scope), State: rpc.EdgeStateCurrent,
		Windows: map[string]edgecore.Result{"90d": result90, "365d": result365}, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	got, err := srv.handleEdgeSnapshot(t.Context(), &rpc.Request{Params: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != rpc.EdgeStateCurrent || got.Window != "365d" || got.HorizonSessions != 20 || !got.NotExecution || got.Fingerprint == "" {
		t.Fatalf("unexpected Edge result: %+v", got)
	}
	if flexCalls != 0 || marketCalls != 0 {
		t.Fatalf("read triggered broker work: Flex=%d HMDS=%d", flexCalls, marketCalls)
	}
}

func TestEdgeSnapshotMarksChangedProjectionDegradedWithoutBrokerRequest(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	port := 4001
	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	srv := &Server{
		cfg:       &config.Resolved{Gateway: config.Gateway{Account: "UEDGE1", Port: &port}, Flex: config.Flex{Enabled: true, QueryID: "private-query"}},
		coreStore: store,
		now:       func() time.Time { return now },
	}
	scope := srv.currentBrokerStateScope()
	scopeFingerprint := edgeScopeFingerprint(scope)
	oldEvidence, err := srv.edgeProjectionFingerprint(t.Context(), scope, scopeFingerprint)
	if err != nil {
		t.Fatal(err)
	}
	result90, err := edgecore.Analyze(edgecore.Input{AsOf: now, WindowDays: 90, BaseCurrency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	result365, err := edgecore.Analyze(edgecore.Input{AsOf: now, WindowDays: 365, BaseCurrency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	if err := srv.saveEdgePublication(t.Context(), edgePublication{
		ScopeFingerprint: scopeFingerprint, EvidenceFingerprint: oldEvidence,
		State: rpc.EdgeStateCurrent, Windows: map[string]edgecore.Result{"90d": result90, "365d": result365}, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	file := corestore.StatementFileRecord{FileKey: "retained.xml", SHA256: sha256.Sum256([]byte("retained")), Status: "valid"}
	record := corestore.StatementRecord{
		Kind: corestore.StatementRecordTrade, RecordKey: "rec_opaque", AccountKey: "UEDGE1",
		EffectiveAt: now, StatementFileKey: file.FileKey, StatementFileSHA256: file.SHA256,
		GeneratedAt: now, RawJSON: []byte(`{"price":100}`),
	}
	projectionScope := srv.activeStatementProjectionScope()
	if err := store.ReplaceStatementProjection(t.Context(), projectionScope, []corestore.StatementFileRecord{file}, nil, []corestore.StatementRecord{record}, nil); err != nil {
		t.Fatal(err)
	}
	var flexCalls, marketCalls int
	srv.testSeams.edgeFlexFetchRangeFn = func(context.Context, time.Time, time.Time) (flexfetch.Outcome, error) {
		flexCalls++
		return flexfetch.Outcome{}, nil
	}
	srv.testSeams.edgeFetchBarsFn = func(context.Context, ibkrlib.Contract, int) ([]ibkrlib.HistoricalBar, error) {
		marketCalls++
		return nil, nil
	}

	got, err := srv.handleEdgeSnapshot(t.Context(), &rpc.Request{Params: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != rpc.EdgeStateDegraded || got.Reason != "evidence_changed" || got.Fingerprint == "" {
		t.Fatalf("changed-evidence result=%+v", got)
	}
	if flexCalls != 0 || marketCalls != 0 {
		t.Fatalf("degraded read triggered broker work: Flex=%d HMDS=%d", flexCalls, marketCalls)
	}
}

func TestEdgeSnapshotRejectsUnboundedParametersBeforeReadingAuthority(t *testing.T) {
	srv := &Server{}
	for name, raw := range map[string]string{
		"window":            `{"window":"all"}`,
		"horizon":           `{"horizon_sessions":10}`,
		"limit low":         `{"limit":-1}`,
		"limit high":        `{"limit":21}`,
		"change":            `{"change_id":"broker-order-123"}`,
		"option":            `{"option_id":"broker-order-123"}`,
		"ambiguous details": `{"change_id":"change_safe","option_id":"option_safe"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := srv.handleEdgeSnapshot(t.Context(), &rpc.Request{Params: json.RawMessage(raw)}); err == nil {
				t.Fatal("invalid Edge parameter was accepted")
			}
		})
	}
}

func TestEdgeSnapshotReturnsOptionEvidenceOnlyOnDemand(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	port := 4001
	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	srv := &Server{
		cfg:       &config.Resolved{Gateway: config.Gateway{Account: "UEDGE1", Port: &port}, Flex: config.Flex{Enabled: true, QueryID: "private-query"}},
		coreStore: store,
		now:       func() time.Time { return now },
	}
	result, err := edgecore.Analyze(edgecore.Input{AsOf: now, WindowDays: 365, BaseCurrency: "USD"})
	if err != nil {
		t.Fatal(err)
	}
	pnl, strike, quantity, price, costs := 125.0, 100.0, 2.0, 3.5, 2.0
	result.Options = edgecore.OptionReview{
		Coverage: edgecore.OptionCoverage{ExecutionEpisodes: 1, ClosingEpisodes: 1},
		Realized: edgecore.OptionRealizedReview{
			KnownPNLBase: &pnl, PositiveCount: 1, CompleteCount: 1,
			Episodes: []edgecore.OptionEpisode{{
				ID: "option_detail", Grouping: edgecore.OptionGroupingExactOrder, Lifecycle: edgecore.OptionLifecycleClosing, Underlying: "SYN",
				ActivityFrom: now.Add(-time.Minute), ActivityTo: now, RealizedPNLBase: &pnl, PNLStatus: edgecore.OptionPNLComplete,
				Legs: []edgecore.OptionEpisodeLeg{{
					ID: "option-leg_detail", Symbol: "SYN CALL", Underlying: "SYN", Expiry: "2026-09-18", Strike: &strike, PutCall: "call",
					Side: "sell", OpenClose: "closing", Quantity: &quantity, ExecutionPrice: &price, Currency: "USD", RealizedPNLBase: &pnl, DirectCostsBase: &costs,
				}},
			}},
		},
		Open: edgecore.OptionOpenReview{Positions: []edgecore.OptionOpenPosition{}},
	}
	if err := srv.saveEdgePublication(t.Context(), edgePublication{
		ScopeFingerprint: edgeScopeFingerprint(srv.currentBrokerStateScope()), State: rpc.EdgeStateCurrent,
		Windows: map[string]edgecore.Result{"365d": result}, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}

	compact, err := srv.handleEdgeSnapshot(t.Context(), &rpc.Request{Params: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if compact.Option != nil || len(compact.Options.Realized.Episodes) != 1 {
		t.Fatalf("compact option result leaked detail or lost its row: %+v", compact)
	}
	detailed, err := srv.handleEdgeSnapshot(t.Context(), &rpc.Request{Params: json.RawMessage(`{"option_id":"option_detail"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if detailed.Option == nil || detailed.Option.Kind != "realized_episode" || detailed.Option.Episode == nil || len(detailed.Option.Episode.Legs) != 1 {
		t.Fatalf("option detail=%+v", detailed.Option)
	}
	leg := detailed.Option.Episode.Legs[0]
	if leg.Quantity == nil || *leg.Quantity != 2 || leg.ExecutionPrice == nil || *leg.ExecutionPrice != 3.5 || leg.DirectCostsBase == nil || *leg.DirectCostsBase != 2 {
		t.Fatalf("option evidence detail=%+v", leg)
	}
}

func TestEdgeSnapshotRejectsPublicationFromAnotherAccountScope(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	port := 4001
	srv := &Server{cfg: &config.Resolved{Gateway: config.Gateway{Account: "UEDGE1", Port: &port}, Flex: config.Flex{Enabled: true, QueryID: "private-query"}}, coreStore: store}
	if err := srv.saveEdgePublication(t.Context(), edgePublication{ScopeFingerprint: edgeScopeFingerprint(srv.currentBrokerStateScope()), State: rpc.EdgeStateCurrent}); err != nil {
		t.Fatal(err)
	}
	srv.cfg.Gateway.Account = "UEDGE2"
	got, err := srv.handleEdgeSnapshot(t.Context(), &rpc.Request{Params: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != rpc.EdgeStateUnavailable || got.Reason != "account_scope_changed" || got.Fingerprint != "" || got.Account != nil {
		t.Fatalf("cross-scope publication escaped: %+v", got)
	}
}

func TestEdgeSnapshotKeepsFlexSetupVisibleAfterUnscopedPublication(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	port := 4001
	srv := &Server{cfg: &config.Resolved{Gateway: config.Gateway{Account: "UEDGE1", Port: &port}}, coreStore: store}
	if err := srv.saveEdgePublication(t.Context(), edgePublication{State: rpc.EdgeStateActionRequired, Reason: "flex_configuration_required"}); err != nil {
		t.Fatal(err)
	}
	got, err := srv.handleEdgeSnapshot(t.Context(), &rpc.Request{Params: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if got.State != rpc.EdgeStateActionRequired || got.Setup == nil || len(got.Setup.Steps) != 3 {
		t.Fatalf("Flex setup disappeared: %+v", got)
	}
}

func TestEdgeSnapshotCarriesExactMissingQueryRequirements(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	port := 4001
	srv := &Server{cfg: &config.Resolved{Gateway: config.Gateway{Account: "UEDGE1", Port: &port}, Flex: config.Flex{Enabled: true, QueryID: "private-query"}}, coreStore: store}
	missing := []string{"trades.ibOrderID", "open_positions.markPrice"}
	if err := srv.saveEdgePublication(t.Context(), edgePublication{ScopeFingerprint: edgeScopeFingerprint(srv.currentBrokerStateScope()), State: rpc.EdgeStateActionRequired, Reason: "flex_query_incomplete", MissingRequirements: missing}); err != nil {
		t.Fatal(err)
	}
	got, err := srv.handleEdgeSnapshot(t.Context(), &rpc.Request{Params: json.RawMessage(`{}`)})
	if err != nil {
		t.Fatal(err)
	}
	if got.Setup == nil || !slices.Equal(got.Setup.MissingRequirements, missing) {
		t.Fatalf("missing requirements were lost: %+v", got.Setup)
	}
}

func TestEdgeStatementsForScopeExcludesSiblingAccounts(t *testing.T) {
	statements := []flexstmt.Statement{{AccountID: "UEDGE1"}, {AccountID: "uedge2"}, {AccountID: " UEDGE1 "}}
	got := edgeStatementsForScope(statements, stateio.BrokerScope{Account: "uedge1", Mode: rpc.AccountModeLive})
	if len(got) != 2 {
		t.Fatalf("scoped statements=%+v", got)
	}
}

func TestEdgePublicationSeparatesUnprovedTradesFromProvenZeroTrades(t *testing.T) {
	t.Parallel()
	windows := map[string]edgecore.Result{"365d": {Coverage: edgecore.Coverage{PresentSections: []string{"equity"}}}}
	if state, reason := edgePublicationStatus(windows, 0); state != rpc.EdgeStateInsufficient || reason != "trade_history_unproved" {
		t.Fatalf("unproved trade history=%s/%s", state, reason)
	}
	windows["365d"] = edgecore.Result{Coverage: edgecore.Coverage{PresentSections: []string{"trades"}}}
	if state, reason := edgePublicationStatus(windows, 0); state != rpc.EdgeStateCurrent || reason != "no_trade_changes" {
		t.Fatalf("proven empty trade history=%s/%s", state, reason)
	}
}

func TestEdgeSubsystemHealthProjectsSnapshotStateWithoutBrokerWork(t *testing.T) {
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := &Server{cfg: &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "private-query"}}, coreStore: store}
	if got := srv.edgeSubsystemHealth(); got.Name != "edge" || got.Status != "computing" {
		t.Fatalf("cold Edge health = %+v", got)
	}
	if err := srv.saveEdgePublication(t.Context(), edgePublication{State: rpc.EdgeStateCurrent}); err != nil {
		t.Fatal(err)
	}
	if got := srv.edgeSubsystemHealth(); got.Status != "ready" {
		t.Fatalf("current Edge health = %+v", got)
	}
	srv.edge.edgeBusy.Store(true)
	if got := srv.edgeSubsystemHealth(); got.Status != "computing" {
		t.Fatalf("refreshing Edge health = %+v", got)
	}
}
