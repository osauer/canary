// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexstore"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestActiveFlexRetentionRemainsInsideBrokerLaneAndPreservesReturnedRange(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	raw := reportingFlexFixture("20260801", "20260824")
	srv := &Server{cfg: &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "123", TokenPath: "/unused"}}}
	retainInsideLane := false
	srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
		return slices.Clone(raw), nil
	}
	srv.testSeams.flexRetainRawFn = func(data []byte) (flexFetchOutcome, error) {
		requireFlexLaneHeld(t, srv, "active retention ran outside the request lane")
		retainInsideLane = true
		return retainFlexStatement(data)
	}
	outcome, err := srv.fetchFlexDateRangeWithPollAttempts(t.Context(), time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC), 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if !retainInsideLane {
		t.Fatal("active retain seam was not called")
	}
	if got := outcome.CoverageFrom.Format("2006-01-02"); got != "2026-08-01" {
		t.Fatalf("CoverageFrom = %s", got)
	}
	if got := outcome.CoverageTo.Format("2006-01-02"); got != "2026-08-24" {
		t.Fatalf("CoverageTo = %s", got)
	}
}

func TestReportingCandidateAndActiveFetchSerialize(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	tokenPath := writeReportingTestToken(t)
	raw := reportingFlexFixture("20260801", "20260824")
	srv := &Server{
		cfg: &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "222", TokenPath: "/unused"}},
		now: func() time.Time { return time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC) },
		edge: edgeRuntime{
			edgeWake: make(chan struct{}, 1),
		},
	}
	candidateEntered := make(chan struct{})
	releaseCandidate := make(chan struct{})
	activeEntered := make(chan struct{})
	srv.testSeams.flexRawDateRangeLockedFn = func(_ context.Context, _, _ time.Time, _ int, queryID, _ string) ([]byte, error) {
		switch queryID {
		case "111":
			close(candidateEntered)
			<-releaseCandidate
		case "222":
			close(activeEntered)
		}
		return slices.Clone(raw), nil
	}

	params, _ := json.Marshal(rpc.ReportingValidateParams{QueryID: "111", TokenPath: tokenPath})
	candidateDone := make(chan error, 1)
	go func() {
		_, err := srv.handleReportingValidate(t.Context(), &rpc.Request{Params: params})
		candidateDone <- err
	}()
	<-candidateEntered
	activeDone := make(chan error, 1)
	go func() {
		_, err := srv.fetchFlexDateRangeWithPollAttempts(t.Context(), time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC), 1, false)
		activeDone <- err
	}()
	select {
	case <-activeEntered:
		t.Fatal("active fetch entered while candidate owned flexBrokerMu")
	case <-time.After(50 * time.Millisecond):
	}
	close(releaseCandidate)
	if err := <-candidateDone; err != nil {
		t.Fatal(err)
	}
	select {
	case <-activeEntered:
	case <-time.After(time.Second):
		t.Fatal("active fetch did not enter after candidate released flexBrokerMu")
	}
	if err := <-activeDone; err != nil {
		t.Fatal(err)
	}
}

func TestReportingCandidateEndsAtLatestCompletedFlexDate(t *testing.T) {
	tokenPath := writeReportingTestToken(t)
	now := time.Date(2026, 8, 25, 5, 50, 0, 0, time.UTC) // 01:50 in New York.
	srv := &Server{now: func() time.Time { return now }}
	var gotFrom, gotTo time.Time
	srv.testSeams.flexRawDateRangeLockedFn = func(_ context.Context, from, to time.Time, _ int, _, _ string) ([]byte, error) {
		gotFrom, gotTo = from, to
		return reportingFlexFixture("20260721", "20260824"), nil
	}
	params, _ := json.Marshal(rpc.ReportingValidateParams{QueryID: "111", TokenPath: tokenPath})
	if _, err := srv.handleReportingValidate(t.Context(), &rpc.Request{Params: params}); err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC); !gotTo.Equal(want) {
		t.Fatalf("candidate to = %s, want %s", gotTo, want)
	}
	if want := time.Date(2026, 7, 21, 0, 0, 0, 0, time.UTC); !gotFrom.Equal(want) {
		t.Fatalf("candidate from = %s, want %s", gotFrom, want)
	}
}

func TestLatestCompletedFlexDateUsesNewYorkCalendar(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		now  time.Time
		want time.Time
	}{
		{
			name: "after eastern midnight",
			now:  time.Date(2026, 8, 25, 5, 50, 0, 0, time.UTC),
			want: time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC),
		},
		{
			name: "before eastern midnight",
			now:  time.Date(2026, 8, 26, 2, 0, 0, 0, time.UTC),
			want: time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC),
		},
		{
			name: "winter offset",
			now:  time.Date(2026, 1, 6, 5, 30, 0, 0, time.UTC),
			want: time.Date(2026, 1, 5, 0, 0, 0, 0, time.UTC),
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			if got := latestCompletedFlexDate(test.now); !got.Equal(test.want) {
				t.Fatalf("latest completed date = %s, want %s", got, test.want)
			}
		})
	}
}

func TestReportingCandidateValidationLeavesNoDurableOrProjectionSideEffects(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	tokenPath := writeReportingTestToken(t)
	raw := reportingFlexFixture("20260801", "20260824")
	projectionCalls := 0
	srv := &Server{
		cfg: &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "222", TokenPath: "/active"}},
		now: func() time.Time { return time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC) },
		testSeams: serverTestSeams{
			flexProjectionFn: func(context.Context) error {
				projectionCalls++
				return nil
			},
		},
		edge: edgeRuntime{
			edgeWake: make(chan struct{}, 1),
		},
	}
	core := openTestCoreStore(t, filepath.Join(privateTestDir(t), "daemon.db"))
	t.Cleanup(func() { _ = core.Close() })
	restartFlexCheckWith(t, srv, core, flexFetchStateV2{
		QueryFingerprint: flexstore.QueryFingerprint("222"), Stage: rpc.ReconReportStateRetryScheduled,
		LastReason: rpc.ReconReportReasonResponseInvalid, LastBrokerCode: "1025", LastRetryable: true,
	})
	beforeState, beforeStatus := readFlexCheckState(t, core), srv.flexFetchStatusAt(srv.now())
	if beforeStatus.BrokerCode != "1025" {
		t.Fatalf("setup: the check does not carry the stored state: %+v", beforeStatus)
	}
	srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
		return slices.Clone(raw), nil
	}
	params, _ := json.Marshal(rpc.ReportingValidateParams{QueryID: "111", TokenPath: tokenPath})
	result, err := srv.handleReportingValidate(t.Context(), &rpc.Request{Params: params})
	if err != nil {
		t.Fatal(err)
	}
	if !result.ReadyForRotation || result.Outcome != rpc.ReportingValidationReady || len(result.UnprovedSections) != 0 || len(result.MissingRequirements) != 0 {
		t.Fatalf("candidate result = %+v", result)
	}
	if after := readFlexCheckState(t, core); !reflect.DeepEqual(after, beforeState) {
		t.Fatalf("fetch state changed: before %+v after %+v", beforeState, after)
	}
	if after := srv.flexFetchStatusAt(srv.now()); !reflect.DeepEqual(after, beforeStatus) {
		t.Fatalf("fetch status changed: before %+v after %+v", beforeStatus, after)
	}
	if projectionCalls != 0 {
		t.Fatalf("projection calls = %d", projectionCalls)
	}
	select {
	case <-srv.edge.edgeWake:
		t.Fatal("candidate validation scheduled an Edge rebuild")
	default:
	}
	dir, err := flexstore.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err == nil && len(entries) > 0 {
		t.Fatalf("candidate validation retained %d files", len(entries))
	} else if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}

func TestReportingCandidateNamesAbsentSectionsWithoutCallingThemEmpty(t *testing.T) {
	tokenPath := writeReportingTestToken(t)
	srv := &Server{now: func() time.Time { return time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC) }}
	srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
		return []byte(`<FlexQueryResponse><FlexStatements><FlexStatement accountId="REDACTED" fromDate="20260801" toDate="20260823" whenGenerated="20260824;120000"><EquitySummaryInBase><EquitySummaryByReportDateInBase reportDate="20260823" total="100"/></EquitySummaryInBase></FlexStatement></FlexStatements></FlexQueryResponse>`), nil
	}
	params, _ := json.Marshal(rpc.ReportingValidateParams{QueryID: "111", TokenPath: tokenPath})
	result, err := srv.handleReportingValidate(t.Context(), &rpc.Request{Params: params})
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != rpc.ReportingValidationUnproved || !result.ReadyForRotation || result.Reason != rpc.ReportingReasonAbsentSectionsUnproved || !strings.Contains(result.Action, "Select All") {
		t.Fatalf("absent candidate diagnosis = %+v", result)
	}
	for _, requirement := range result.Requirements {
		if requirement.Key == "trades" && requirement.Status != flexstmt.QueryRequirementAbsent {
			t.Fatalf("Trades evidence = %+v", requirement)
		}
	}
}

func TestLatestReportingStatementsDoesNotLetOldSchemaMaskSavedQueryEdit(t *testing.T) {
	to := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)
	fields := append([]string(nil), flexstmt.CanonicalQueryManifest()[0].RequiredFields...)
	statements := []flexstmt.Statement{
		{FromDate: to.AddDate(0, 0, -34), ToDate: to, WhenGenerated: to.Add(time.Hour), Coverage: []flexstmt.SectionCoverage{{Key: "trades", Present: true, RowCount: 1, ObservedFields: fields}}},
		{FromDate: to.AddDate(0, 0, -34), ToDate: to, WhenGenerated: to.Add(2 * time.Hour), Coverage: []flexstmt.SectionCoverage{{Key: "equity", Present: true, RowCount: 1, ObservedFields: []string{"reportDate", "total"}}}},
	}
	latest := latestReportingStatements(statements)
	if len(latest) != 1 || !latest[0].WhenGenerated.Equal(to.Add(2*time.Hour)) {
		t.Fatalf("latest report selection = %+v", latest)
	}
	if got := flexstmt.QueryRequirementEvidence(latest)[0].Status; got != flexstmt.QueryRequirementAbsent {
		t.Fatalf("latest Trades status = %q", got)
	}
}

func TestLatestReportingStatementsPrefersDailyWindowOverLaterBackfillChunk(t *testing.T) {
	to := time.Date(2026, 8, 24, 0, 0, 0, 0, time.UTC)
	daily := flexstmt.Statement{
		FromDate: to.AddDate(0, 0, -34), ToDate: to, WhenGenerated: to.Add(time.Hour),
		Coverage: []flexstmt.SectionCoverage{{Key: "trades", Present: true, RowCount: 1}},
	}
	backfill := flexstmt.Statement{
		FromDate: to.AddDate(0, 0, -90), ToDate: to, WhenGenerated: to.Add(2 * time.Hour),
		Coverage: []flexstmt.SectionCoverage{{Key: "option_events", Present: true, RowCount: 1}},
	}
	latest := latestReportingStatements([]flexstmt.Statement{daily, backfill})
	if len(latest) != 1 || !latest[0].WhenGenerated.Equal(daily.WhenGenerated) {
		t.Fatalf("latest report selection = %+v", latest)
	}
}

func TestReportingStatusPublishesOnlyTypedBrokerAndManifestDiagnostics(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	tokenPath := writeReportingTestToken(t)
	dir, err := flexstore.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtureName := "flex-" + flexstore.QueryFingerprint("123") + "-fixture.xml"
	if err := os.WriteFile(filepath.Join(dir, fixtureName), reportingFlexFixture("20260801", "20260824"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC)
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := &Server{cfg: &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "123", TokenPath: tokenPath}}, coreStore: store, now: func() time.Time { return now }}
	if err := srv.refreshStatementProjection(t.Context()); err != nil {
		t.Fatal(err)
	}
	restartFlexCheckWith(t, srv, store, flexFetchStateV2{
		QueryFingerprint: flexstore.QueryFingerprint("123"), Stage: rpc.ReconReportStateRetryScheduled,
		LastAttempt: now.Add(-time.Minute), TargetDate: dateOnlyUTC(now),
		LastReason: rpc.ReconReportReasonResponseInvalid, LastBrokerCode: "1025", LastRetryable: true,
		NextAttempt: now.Add(flexRetryAfterFail),
	})
	result, err := srv.handleReportingStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.State != rpc.ReportingStateActionRequired || result.Reason != rpc.ReportingReasonBrokerResponseUndocumented || result.Broker.BrokerCode != "1025" {
		t.Fatalf("reporting state = %+v", result)
	}
	if slices.Contains(result.UnprovedSections, "transfers") || len(result.MissingRequirements) != 0 || result.Evidence.SchemaFingerprint == "" {
		t.Fatalf("reporting evidence = %+v", result)
	}
	// A current report containing explicitly empty activity sections must not
	// wait for activity to occur before reporting healthy coverage.
	current := *result
	current.Broker.State, current.Broker.BrokerCode = rpc.ReconReportStateCurrent, ""
	current.Reason, current.Action = "", ""
	setReportingOverallStatus(&current, false)
	if current.State != rpc.ReportingStateCurrent || len(current.UnprovedSections) != 0 {
		t.Fatalf("zero activity stalled current reporting: %+v", current)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{fixtureName, tokenPath, "123\""} {
		if strings.Contains(string(encoded), forbidden) {
			t.Fatalf("reporting result exposed forbidden value %q", forbidden)
		}
	}
}

func TestReportingRetryDoesNotPromiseUnprovedSectionsWillArrive(t *testing.T) {
	result := &rpc.ReportingStatusResult{
		Local:            rpc.ReportingLocalStatus{Enabled: true, QueryConfigured: true, TokenFilePresent: true, TokenFilePrivate: true},
		Broker:           rpc.ReportingBrokerStatus{State: rpc.ReconReportStateRetryScheduled, Reason: rpc.ReconReportReasonReportNotReady},
		Evidence:         rpc.ReportingEvidenceStatus{State: rpc.ReportingEvidenceObserved},
		Requirements:     []rpc.ReportingSectionRequirement{{Key: "trades", Status: flexstmt.QueryRequirementEmpty}},
		UnprovedSections: []string{"trades"},
	}
	setReportingOverallStatus(result, false)
	if result.State != rpc.ReportingStateBackfilling || strings.Contains(result.Action, "Empty sections remain unproved") {
		t.Fatalf("reporting retry contract=%+v", result)
	}
}

func TestReportingEmptySectionDoesNotBypassLaterFieldValidation(t *testing.T) {
	var coverage []flexstmt.SectionCoverage
	for _, section := range flexstmt.CanonicalQueryManifest() {
		coverage = append(coverage, flexstmt.SectionCoverage{Key: section.Key, Present: true})
	}
	check := func() *rpc.ReportingValidationResult {
		result := newReportingValidationResult()
		populateReportingValidationEvidence(result, []flexstmt.Statement{{Coverage: coverage}})
		return result
	}
	if result := check(); result.Outcome != rpc.ReportingValidationReady || len(result.UnprovedSections) != 0 {
		t.Fatalf("empty activity requires intervention: %+v", result)
	}
	for i := range coverage {
		if coverage[i].Key == "transfers" {
			coverage[i].RowCount = 1
			coverage[i].ObservedFields = []string{"date"}
		}
	}
	if result := check(); result.Outcome != rpc.ReportingValidationActionRequired || result.ReadyForRotation || len(result.MissingRequirements) == 0 {
		t.Fatalf("populated transfer escaped field validation: %+v", result)
	}
}

func TestReportingCandidateRejectsConsolidatedOrWrongAccountWithoutExposingIdentity(t *testing.T) {
	tokenPath := writeReportingTestToken(t)
	tests := []struct {
		name     string
		raw      []byte
		gateway  string
		port     *int
		wantCode string
	}{
		{
			name: "consolidated",
			raw: []byte(`<?xml version="1.0"?><FlexQueryResponse><FlexStatements count="2">` +
				`<FlexStatement accountId="ACCOUNT_A" fromDate="20260801" toDate="20260824" whenGenerated="20260824;120000"><Transfers/></FlexStatement>` +
				`<FlexStatement accountId="ACCOUNT_B" fromDate="20260801" toDate="20260824" whenGenerated="20260824;120000"><Transfers/></FlexStatement>` +
				`</FlexStatements></FlexQueryResponse>`),
			wantCode: rpc.ReportingReasonAccountScopeInvalid,
		},
		{
			name:     "wrong selected account",
			raw:      reportingFlexFixture("20260801", "20260824"),
			gateway:  "ANOTHER_ACCOUNT",
			wantCode: rpc.ReportingReasonAccountScopeMismatch,
		},
		{
			name: "paper candidate against live gateway port while offline",
			raw: []byte(`<?xml version="1.0"?><FlexQueryResponse><FlexStatements count="1">` +
				`<FlexStatement accountId="DU1234567" fromDate="20260801" toDate="20260824" whenGenerated="20260824;120000"><Transfers/></FlexStatement>` +
				`</FlexStatements></FlexQueryResponse>`),
			port:     new(7496),
			wantCode: rpc.ReportingReasonAccountScopeMismatch,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := &Server{
				cfg: &config.Resolved{Gateway: config.Gateway{Account: tc.gateway, Port: tc.port}},
				now: func() time.Time { return time.Date(2026, 8, 24, 12, 0, 0, 0, time.UTC) },
			}
			srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
				return slices.Clone(tc.raw), nil
			}
			params, _ := json.Marshal(rpc.ReportingValidateParams{QueryID: "111", TokenPath: tokenPath})
			result, err := srv.handleReportingValidate(t.Context(), &rpc.Request{Params: params})
			if err != nil {
				t.Fatal(err)
			}
			if result.Outcome != rpc.ReportingValidationActionRequired || result.Reason != tc.wantCode || result.ReadyForRotation {
				t.Fatalf("result = %+v", result)
			}
			encoded, err := json.Marshal(result)
			if err != nil {
				t.Fatal(err)
			}
			for _, identity := range []string{"ACCOUNT_A", "ACCOUNT_B", "ANOTHER_ACCOUNT", "REDACTED"} {
				if strings.Contains(string(encoded), identity) {
					t.Fatalf("result exposed account identity %q", identity)
				}
			}
		})
	}
}

func writeReportingTestToken(t *testing.T) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("test-secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func reportingFlexFixture(from, to string) []byte {
	return []byte(`<?xml version="1.0" encoding="UTF-8"?>
<FlexQueryResponse><FlexStatements count="1"><FlexStatement accountId="REDACTED" fromDate="` + from + `" toDate="` + to + `" whenGenerated="20260824;120000">
<Trades></Trades>
<SecuritiesInfo></SecuritiesInfo>
<OpenPositions></OpenPositions>
<OptionEAE></OptionEAE>
<CorporateActions></CorporateActions>
<Transfers></Transfers>
<CashTransactions></CashTransactions>
<EquitySummaryInBase><EquitySummaryByReportDateInBase reportDate="20260824" total="100"/></EquitySummaryInBase>
</FlexStatement></FlexStatements></FlexQueryResponse>`)
}

// IBKR's Flex service answers code 1025 on Saturdays, New York date: from
// 00:10 to about 02:10 on 17 Oct, 7 Nov and 14 Nov 2026, past 03:30 on
// 21 Nov (daemon log, across the DST change). On a Saturday it is scheduled
// maintenance Canary retries by itself, not an action for the owner, and
// data health counts it as an expected delay. The same code at 12:00 on a
// Monday stays action required
// (TestReportingStatusPublishesOnlyTypedBrokerAndManifestDiagnostics).
func TestReportingStatusReadsSaturdayFlex1025AsMaintenance(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)
	tokenPath := writeReportingTestToken(t)
	dir, err := flexstore.Dir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	fixtureName := "flex-" + flexstore.QueryFingerprint("123") + "-fixture.xml"
	if err := os.WriteFile(filepath.Join(dir, fixtureName), reportingFlexFixture("20261101", "20261119"), 0o600); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 11, 21, 8, 32, 0, 0, time.UTC) // 03:32 New York, Saturday: past the earlier Saturdays' window
	store, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := &Server{cfg: &config.Resolved{Flex: config.Flex{Enabled: true, QueryID: "123", TokenPath: tokenPath}}, coreStore: store, now: func() time.Time { return now }}
	if err := srv.refreshStatementProjection(t.Context()); err != nil {
		t.Fatal(err)
	}
	restartFlexCheckWith(t, srv, store, flexFetchStateV2{
		QueryFingerprint: flexstore.QueryFingerprint("123"), Stage: rpc.ReconReportStateRetryScheduled,
		LastAttempt: now.Add(-time.Minute), TargetDate: dateOnlyUTC(now),
		LastReason: rpc.ReconReportReasonResponseInvalid, LastBrokerCode: "1025", LastRetryable: true,
		NextAttempt: now.Add(flexRetryAfterFail),
	})
	result, err := srv.handleReportingStatus(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if result.State == rpc.ReportingStateActionRequired || result.Reason != rpc.ReportingReasonBrokerMaintenance {
		t.Fatalf("Saturday 1025 reads %s (%s), want IBKR maintenance", result.State, result.Reason)
	}
	row := reportingDataHealth(func(context.Context) (*rpc.ReportingStatusResult, error) { return result, nil }, now)
	if row == nil || !dataHealthExpectedDelay(*row) {
		t.Fatalf("Saturday 1025 is a source concern in data health: %+v", row)
	}
}

func TestReportingCandidateValidationPinpointsFormatAndBrokerErrors(t *testing.T) {
	tokenPath := writeReportingTestToken(t)
	now := time.Date(2026, 11, 21, 8, 32, 0, 0, time.UTC) // Saturday NY
	srv := &Server{now: func() time.Time { return now }}

	t.Run("csv response names XML format fix", func(t *testing.T) {
		srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
			return []byte(`"BOF","20260801","20260824"`), nil
		}
		params, _ := json.Marshal(rpc.ReportingValidateParams{QueryID: "111", TokenPath: tokenPath})
		res, err := srv.handleReportingValidate(t.Context(), &rpc.Request{Params: params})
		if err != nil {
			t.Fatal(err)
		}
		if res.Outcome != rpc.ReportingValidationActionRequired || !strings.Contains(res.Action, "XML") {
			t.Fatalf("csv validation result = %+v", res)
		}
	})

	t.Run("service inactive names Flex Web Service toggle and 1 Year expiry", func(t *testing.T) {
		srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
			return nil, flexEnvelopeFailure("1011")
		}
		params, _ := json.Marshal(rpc.ReportingValidateParams{QueryID: "111", TokenPath: tokenPath})
		res, err := srv.handleReportingValidate(t.Context(), &rpc.Request{Params: params})
		if err != nil {
			t.Fatal(err)
		}
		if res.BrokerCode != "1011" || !strings.Contains(res.Action, "1 Year") {
			t.Fatalf("1011 validation result = %+v", res)
		}
	})

	t.Run("saturday 1025 names maintenance", func(t *testing.T) {
		srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
			return nil, flexEnvelopeFailure("1025")
		}
		params, _ := json.Marshal(rpc.ReportingValidateParams{QueryID: "111", TokenPath: tokenPath})
		res, err := srv.handleReportingValidate(t.Context(), &rpc.Request{Params: params})
		if err != nil {
			t.Fatal(err)
		}
		if res.BrokerCode != "1025" || !strings.Contains(res.Action, "Saturday maintenance") {
			t.Fatalf("Saturday 1025 validation result = %+v", res)
		}
	})

	t.Run("optional sections surface without blocking rotation", func(t *testing.T) {
		srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
			return reportingFlexFixture("20260801", "20260824"), nil
		}
		params, _ := json.Marshal(rpc.ReportingValidateParams{QueryID: "111", TokenPath: tokenPath})
		res, err := srv.handleReportingValidate(t.Context(), &rpc.Request{Params: params})
		if err != nil {
			t.Fatal(err)
		}
		if !res.ReadyForRotation || res.Outcome != rpc.ReportingValidationReady || len(res.OptionalSections) != len(flexstmt.OptionalQueryManifest()) {
			t.Fatalf("optional validation result = %+v", res)
		}
	})
}

// reportingV2ResultKeys are the top-level keys a reader built at v3.52.2 or
// earlier accepts in a reporting result. Such a reader refuses any other key,
// so a caller that asks for nothing new must get nothing new. Do not add to
// this list: a new key is sent only to a caller that asks for it.
var reportingV2ResultKeys = []string{
	"schema_version", "state", "outcome", "reason", "manifest_version", "local", "broker", "evidence",
	"broker_code", "schema_fingerprint", "ready_for_rotation", "requirements",
	"missing_requirements", "unproved_sections", "action",
}

func TestReportingResultsStayReadableByV2Clients(t *testing.T) {
	tokenPath := writeReportingTestToken(t)
	now := time.Date(2026, 11, 21, 8, 32, 0, 0, time.UTC)
	srv := &Server{now: func() time.Time { return now }}
	srv.testSeams.flexRawDateRangeLockedFn = func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
		return reportingFlexFixture("20260801", "20260824"), nil
	}
	keysOf := func(t *testing.T, v any) map[string]json.RawMessage {
		t.Helper()
		encoded, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		var keys map[string]json.RawMessage
		if err := json.Unmarshal(encoded, &keys); err != nil {
			t.Fatal(err)
		}
		return keys
	}

	// An older client sends the params it knows.
	old, _ := json.Marshal(map[string]string{"query_id": "111", "token_path": tokenPath})
	res, err := srv.serveReportingValidate(t.Context(), &rpc.Request{Params: old})
	if err != nil {
		t.Fatal(err)
	}
	for key := range keysOf(t, res) {
		if !slices.Contains(reportingV2ResultKeys, key) {
			t.Errorf("a v2 client is sent %q in reporting.validate and refuses the whole result", key)
		}
	}

	asked, _ := json.Marshal(rpc.ReportingValidateParams{QueryID: "111", TokenPath: tokenPath, OptionalSections: true})
	res, err = srv.serveReportingValidate(t.Context(), &rpc.Request{Params: asked})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.OptionalSections) != len(flexstmt.OptionalQueryManifest()) {
		t.Fatalf("a caller that asked got %d optional sections", len(res.OptionalSections))
	}

	// reporting.status: a v2 client sends no params at all.
	status, err := srv.serveReportingStatus(t.Context(), &rpc.Request{})
	if err != nil {
		t.Fatal(err)
	}
	for key := range keysOf(t, status) {
		if !slices.Contains(reportingV2ResultKeys, key) {
			t.Errorf("a v2 client is sent %q in reporting.status and refuses the whole result", key)
		}
	}
}
