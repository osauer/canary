// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestDataHealthKeepsNativeCadenceAndPublicationFailureSeparate(t *testing.T) {
	now := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC) // Saturday
	r := &rpc.RegimeSnapshotResult{AsOf: now}
	r.VIXTermStructure.Status, r.VolOfVol.Status = "unavailable", "unavailable"
	r.HYGSPYDivergence.Status, r.CreditSpreads.Status, r.FundingStress.Status = "unavailable", "unavailable", "unavailable"
	r.GammaZero.Status, r.Breadth.Status, r.USDJPY.Status = "unavailable", "unavailable", "stale"
	r.USDJPY.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue}
	r.Fingerprint = rpc.BuildRegimeFingerprint(r)
	raw, _ := json.Marshal(r)
	snapshots := regimecore.NewSnapshotCacheForTest(regimecore.SnapshotCacheTestConfig{Raw: raw, Revision: 1, LastSuccessAt: now, FreshFor: time.Minute, Now: func() time.Time { return now }, FailureCode: rpc.RegimeAuthorityFailureRefreshFailed})
	find := func(id string) rpc.DataSourceHealth {
		t.Helper()
		for _, row := range RegimeRows(snapshots, nil, now) {
			if row.ID == id {
				return row
			}
		}
		t.Fatalf("missing source %s", id)
		return rpc.DataSourceHealth{}
	}
	if row := find("regime:fx"); row.State != "not_due" {
		t.Fatalf("closed FX schedule became a failure: %+v", row)
	}
	if row := find("regime_publication"); row.State != "limited" || row.Detail != "refresh_failed" {
		t.Fatalf("schedule hid failed publication: %+v", row)
	}
	now = time.Date(2026, 9, 13, 22, 0, 0, 0, time.UTC) // Sunday after IDEALPRO opens
	if row := find("regime:fx"); row.State != "limited" {
		t.Fatalf("old closed-market verdict survived market open: %+v", row)
	}
}

func TestDataHealthVerdictPreservesOperationalConcerns(t *testing.T) {
	healthy := rpc.HealthResult{Connected: true, DataHealth: &rpc.DataHealthResult{Summary: rpc.DataHealthSummary{State: "current"}}}
	if got := Verdict(&healthy); got.State != "READY" {
		t.Fatal(got)
	}
	for _, mutate := range []func(*rpc.HealthResult){
		func(h *rpc.HealthResult) { h.GatewayTLS = true },
		func(h *rpc.HealthResult) { h.Trading = rpc.TradingStatus{Mode: "paper", Blocked: true} },
		func(h *rpc.HealthResult) { h.Members = rpc.MembersHealth{Source: "synthetic", RefreshState: "failed"} },
		func(h *rpc.HealthResult) { h.Subsystems = []rpc.SubsystemHealth{{Name: "synthetic", Status: "error"}} },
	} {
		h := healthy
		mutate(&h)
		if got := Verdict(&h); got.State != "ATTENTION" {
			t.Fatalf("operational warning lost: %+v", got)
		}
	}
}

// A data-health summary limited only by expected delays (a publisher not out
// yet, IBKR's Saturday Flex maintenance) is not a reason for ATTENTION: the
// contract counts those rows as expected delays, never as source concerns.
// One real concern beside them still is. Status once read ATTENTION with
// "0 source concerns · 1 expected delay".
func TestDataHealthVerdictIgnoresExpectedDelaysAlone(t *testing.T) {
	expected := rpc.HealthResult{Connected: true, DataHealth: &rpc.DataHealthResult{ScopeState: "current", Summary: rpc.DataHealthSummary{
		State: "limited", Label: "0 source concerns · 1 expected delay · 0 unknown coverage", Required: 32, Current: 31, Limited: 1, ExpectedDelays: 1,
	}}}
	if got := Verdict(&expected); got.State != "READY" {
		t.Fatalf("expected delay alone raised %+v", got)
	}
	concern := expected
	concern.DataHealth = &rpc.DataHealthResult{ScopeState: "current", Summary: rpc.DataHealthSummary{
		State: "limited", Required: 32, Current: 30, Limited: 2, ExpectedDelays: 1, Problems: 1,
	}}
	if got := Verdict(&concern); got.State != "ATTENTION" {
		t.Fatalf("a real concern beside an expected delay was hidden: %+v", got)
	}
}

func TestDataHealthDelayedQuoteRetainsOnlyActualClocks(t *testing.T) {
	now := time.Date(2026, 9, 15, 6, 0, 0, 0, time.UTC)
	q := &rpc.Quote{Price: new(100.0), PriceSource: "mark", DataType: rpc.MarketDataDelayedFrozen, PriceAt: now, AsOf: now, ReceivedAt: now.Add(-time.Second)}
	row := QuoteRow(q, nil, now)
	if row.State != "limited" || row.DataType != "delayed-frozen" || !row.SourceAt.IsZero() || row.SourceTimeKind != "" || row.ReceivedAt != q.ReceivedAt {
		t.Fatalf("invented price clock or lost delay: %+v", row)
	}
	q.PriceSource, q.TradeAt = "last", now.Add(-15*time.Minute)
	row = QuoteRow(q, nil, now)
	if !row.SourceAt.IsZero() || q.TradeAt != now.Add(-15*time.Minute) {
		t.Fatal("source adopted an instrument clock or changed quote evidence")
	}
	q.DataType = rpc.MarketDataUnknown
	if row = QuoteRow(q, nil, now); row.State == "current" {
		t.Fatal("untyped data became healthy")
	}
}

func TestDataHealthCauseDedupDoesNotHideIndependentFailure(t *testing.T) {
	now := time.Now()
	rows := []rpc.DataSourceHealth{
		{ID: "broker", Required: true, State: "unavailable", ProblemIDs: []string{"connection"}},
		{ID: "derived", Required: true, State: "unavailable", ProblemIDs: []string{"connection"}, DerivedFrom: []string{"broker"}},
		{ID: "contract", Required: true, State: "unavailable", ProblemIDs: []string{"contract"}},
		{ID: "healthy", Required: true, State: "current"},
		{ID: "unexplained", Required: true, State: "unavailable", ProblemIDs: []string{"independent"}, DerivedFrom: []string{"healthy"}},
	}
	r, err := finalize(rows, "current", now, rpc.DataHealthParams{})
	if err != nil || r.Summary.Problems != 3 {
		t.Fatalf("dedup: %+v %v", r.Summary, err)
	}
}

// A limited row whose cause is expected, such as Cboe's pending VIX3M close
// on regime:vix_term, was counted as a source concern: the summary read "1
// source concerns · 0 unknown coverage" and Desk mirrored it as a gap. The
// row keeps its state and stays in the limited count; the summary counts it
// as an expected delay and the ranked concerns leave it out. A failure, any
// other cause, an unavailable row and unknown coverage still count, and a
// not_due row is on schedule, neither a concern nor a delay.
func TestDataHealthSummaryCountsExpectedDelaysApartFromConcerns(t *testing.T) {
	now := time.Date(2026, 9, 25, 13, 0, 0, 0, time.UTC)
	row := func(id, state, cause string) rpc.DataSourceHealth {
		r := rpc.DataSourceHealth{ID: id, Name: id, Required: true, State: state, Receiving: state, Cause: cause}
		if state == "limited" || state == "unavailable" {
			r.ProblemIDs = []string{id}
		}
		return r
	}
	pending := rpc.DataHealthCauseUpstreamPublicationPending
	failed := row("regime:credit", "limited", "")
	failed.Failure = &rpc.SourceFailure{Code: rpc.SourceFailureTimeout}
	for _, tc := range []struct {
		name     string
		rows     []rpc.DataSourceHealth
		want     rpc.DataHealthSummary
		concerns []string
	}{
		{"expected_delay_only", []rpc.DataSourceHealth{row("market_quotes", "current", ""), row("regime:fx", "not_due", ""), row("regime:vix_term", "limited", pending)},
			rpc.DataHealthSummary{State: "limited", Label: "0 source concerns · 1 expected delay · 0 unknown coverage", Total: 3, Required: 3, Current: 2, Limited: 1, ExpectedDelays: 1}, nil},
		{"on_schedule", []rpc.DataSourceHealth{row("market_quotes", "current", ""), row("regime:fx", "not_due", "")},
			rpc.DataHealthSummary{State: "current", Label: "Required sources are available", Total: 2, Required: 2, Current: 2}, nil},
		{"faults_stay_concerns", []rpc.DataSourceHealth{row("regime:vix_term", "limited", pending), row("regime:vvix", "limited", pending), failed, row("events:borrow_fee", "limited", "unclassified_publisher_delay"), row("gateway", "unavailable", pending), row("calendar", "unknown", "")},
			rpc.DataHealthSummary{State: "unavailable", Label: "3 source concerns · 2 expected delays · 1 unknown coverage", Total: 6, Required: 6, Limited: 4, Unavailable: 1, Unverified: 1, Problems: 3, ExpectedDelays: 2}, []string{"calendar", "events:borrow_fee", "gateway", "regime:credit"}},
		{"one_concern", []rpc.DataSourceHealth{row("market_quotes", "current", ""), failed},
			rpc.DataHealthSummary{State: "limited", Label: "1 source concern · 0 expected delays · 0 unknown coverage", Total: 2, Required: 2, Current: 1, Limited: 1, Problems: 1}, []string{"regime:credit"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := finalize(slices.Clone(tc.rows), "current", now, rpc.DataHealthParams{})
			if err != nil {
				t.Fatal(err)
			}
			if r.Summary != tc.want {
				t.Fatalf("summary:\n got %+v\nwant %+v", r.Summary, tc.want)
			}
			if s := r.Summary; s.Required != s.Current+s.Limited+s.Unavailable+s.Unverified {
				t.Fatalf("row states no longer partition the required rows: %+v", s)
			}
			var concerns []string
			for _, c := range r.Concerns {
				concerns = append(concerns, c.SourceID)
			}
			slices.Sort(concerns)
			if !slices.Equal(concerns, tc.concerns) {
				t.Fatalf("ranked concerns: got %v want %v", concerns, tc.concerns)
			}
			for _, in := range tc.rows {
				i := slices.IndexFunc(r.Sources, func(out rpc.DataSourceHealth) bool { return out.ID == in.ID })
				if i < 0 {
					t.Fatalf("row %s missing from the report", in.ID)
				}
				if out := r.Sources[i]; out.State != in.State || out.Cause != in.Cause || !slices.Equal(out.ProblemIDs, in.ProblemIDs) {
					t.Fatalf("row %s changed: %+v", in.ID, out)
				}
			}
		})
	}
}

func TestDataHealthBoundedPageAndDiagnosticExpiry(t *testing.T) {
	now := time.Now()
	var rows []rpc.DataSourceHealth
	for i := range 64 {
		rows = append(rows, rpc.DataSourceHealth{ID: strings.Repeat("x", i+1), Required: true, State: "unknown", Detail: strings.Repeat("d", 900)})
	}
	r, err := finalize(rows, "current", now, rpc.DataHealthParams{Limit: 64})
	raw, _ := json.Marshal(r)
	if err != nil || len(raw) > 32*1024 || r.NextOffset == nil || r.Summary.Total != 64 {
		t.Fatalf("page budget: %d %+v %v", len(raw), r.Summary, err)
	}
	s := &Ledger{}
	row := rpc.DataSourceHealth{ID: "quote", State: "limited", DataType: "delayed", CheckedAt: now, ValidUntil: now.Add(time.Minute)}
	s.record(row, nil, broker.SessionBinding{}, false, now)
	expired, ok := s.Observed("quote", now.Add(2*time.Minute))
	if !ok || expired.State != "unknown" || len(expired.History) != 1 || expired.DataType != "delayed" || len(expired.ProblemIDs) != 0 {
		t.Fatalf("expiry lost history or fabricated recovery: %+v", expired)
	}
}

// New York midnight makes Friday's statement due at 06:00 CET, while
// Canary's own first Flex check runs at 06:30. With Thursday's statement in,
// the row is on schedule, not a source concern. Missing an older statement it
// still is one.
func TestReportingHealthBeforeTheDailyWindowIsOnSchedule(t *testing.T) {
	now := time.Date(2026, 11, 21, 5, 10, 0, 0, time.UTC)
	waiting := func(coverage time.Time) *rpc.DataSourceHealth {
		return ReportingRow(func(context.Context) (*rpc.ReportingStatusResult, error) {
			return &rpc.ReportingStatusResult{
				State: rpc.ReportingStateBackfilling, Reason: rpc.ReconReportReasonBeforeDailyWindow,
				Broker:   rpc.ReportingBrokerStatus{State: rpc.ReconReportStateWaiting, Reason: rpc.ReconReportReasonBeforeDailyWindow},
				Evidence: rpc.ReportingEvidenceStatus{CoverageTo: coverage},
			}, nil
		}, now)
	}
	if row := waiting(time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)); row == nil || row.State != "not_due" || len(row.ProblemIDs) != 0 {
		t.Fatalf("statement wait before the daily window counted as a concern: %+v", row)
	}
	if row := waiting(time.Date(2026, 11, 18, 0, 0, 0, 0, time.UTC)); row == nil || row.State != "limited" || len(row.ProblemIDs) != 1 {
		t.Fatalf("a missing older statement was hidden behind the daily window: %+v", row)
	}
	// The broker check reports the same wait from local midnight, hours
	// before New York's. Then the newest due statement is the one yesterday
	// morning's check already had its turn at: Tuesday's, still missing on
	// Wednesday night, is a gap and not a statement on schedule.
	now = time.Date(2026, 11, 19, 1, 0, 0, 0, time.UTC)
	if row := waiting(time.Date(2026, 11, 16, 0, 0, 0, 0, time.UTC)); row == nil || row.State != "limited" || len(row.ProblemIDs) != 1 {
		t.Fatalf("a statement that failed all day read as on schedule overnight: %+v", row)
	}
	if row := waiting(time.Date(2026, 11, 17, 0, 0, 0, 0, time.UTC)); row == nil || row.State != "not_due" {
		t.Fatalf("a complete book before the daily window counted as a concern: %+v", row)
	}
}

// A real projection read may queue behind accepted-history work on the single
// SQLite connection. This callback models that wait without acquiring data.
func TestReportingHealthAllowsCompletedReadBeyondOneSecond(t *testing.T) {
	row := ReportingRow(func(ctx context.Context) (*rpc.ReportingStatusResult, error) {
		select {
		case <-time.After(1200 * time.Millisecond):
			return &rpc.ReportingStatusResult{State: rpc.ReportingStateCurrent}, nil
		case <-ctx.Done():
			return &rpc.ReportingStatusResult{State: rpc.ReportingStateUnavailable, Reason: rpc.ReconReportReasonAuthorityUnavailable}, nil
		}
	}, time.Now())
	if row == nil || row.State != "current" || len(row.ProblemIDs) != 0 {
		t.Fatalf("valid slow read became a storage warning: %+v", row)
	}
	// A genuine unavailable authority must retain the failure and its cause.
	row = ReportingRow(func(context.Context) (*rpc.ReportingStatusResult, error) {
		return &rpc.ReportingStatusResult{State: rpc.ReportingStateUnavailable, Reason: rpc.ReconReportReasonAuthorityUnavailable}, nil
	}, time.Now())
	if row == nil || row.State != "unavailable" || row.Detail != rpc.ReconReportReasonAuthorityUnavailable || len(row.ProblemIDs) != 1 {
		t.Fatalf("failed read was hidden: %+v", row)
	}
}

// Saturday's Flex maintenance explains the statement it delays, Friday's. A
// statement that was already missing before the weekend is still a gap.
func TestReportingHealthMaintenanceDoesNotExcuseAnOlderGap(t *testing.T) {
	now := time.Date(2026, 11, 21, 9, 0, 0, 0, time.UTC) // Saturday
	maintenance := func(coverage time.Time) *rpc.DataSourceHealth {
		return ReportingRow(func(context.Context) (*rpc.ReportingStatusResult, error) {
			return &rpc.ReportingStatusResult{
				State: rpc.ReportingStateBackfilling, Reason: rpc.ReportingReasonBrokerMaintenance,
				Evidence: rpc.ReportingEvidenceStatus{CoverageTo: coverage},
			}, nil
		}, now)
	}
	if row := maintenance(time.Date(2026, 11, 19, 0, 0, 0, 0, time.UTC)); row == nil || row.Cause != rpc.DataHealthCauseUpstreamMaintenance {
		t.Fatalf("Friday's statement delayed by maintenance is not an expected delay: %+v", row)
	}
	if row := maintenance(time.Date(2026, 11, 10, 0, 0, 0, 0, time.UTC)); row == nil || row.State != "limited" || row.Cause == rpc.DataHealthCauseUpstreamMaintenance || len(row.ProblemIDs) != 1 {
		t.Fatalf("a gap older than the maintenance read as an expected delay: %+v", row)
	}
}

func TestReportingHealthNamesSetupCommandWhenFlexIsUnconfigured(t *testing.T) {
	row := ReportingRow(func(context.Context) (*rpc.ReportingStatusResult, error) {
		return &rpc.ReportingStatusResult{
			State:  rpc.ReportingStateActionRequired,
			Reason: rpc.ReconReportReasonFlexDisabled,
		}, nil
	}, time.Now())
	if row == nil || row.State != "unavailable" || !strings.Contains(row.Receiving, "canary setup reporting") {
		t.Fatalf("unconfigured reporting data health = %+v, want setup command hint", row)
	}
}

func TestReportingMetadataSkipsUnusedPositionAndFinancingArrays(t *testing.T) {
	now := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	item := flexstatements.Metadata{Version: flexstatements.ProjectionVersion, FromDate: now, ToDate: now, ManifestVersion: flexstmt.ManifestVersion, Financing: &flexstmt.FinancingStatement{}}
	for range 8000 {
		item.PositionSnapshot = append(item.PositionSnapshot, flexstmt.OpenPosition{})
		item.Financing.Loans = append(item.Financing.Loans, flexstmt.LendingLoan{})
	}
	raw, err := json.Marshal(item)
	if err != nil {
		t.Fatal(err)
	}
	records := []corestore.StatementRecord{{Kind: corestore.StatementRecordMetadata, RawJSON: raw, GeneratedAt: now, AccountKey: "SYNTHETIC"}}
	result := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			rows, err := flexstatements.Headers(records)
			if err != nil || len(rows) != 1 || !rows[0].ToDate.Equal(now) || rows[0].ManifestVersion != flexstmt.ManifestVersion {
				b.Fatalf("reporting header lost: %v", err)
			}
		}
	})
	t.Logf("reporting header: %d bytes/op for %d input bytes", result.AllocedBytesPerOp(), len(raw))
	if result.AllocedBytesPerOp() > int64(len(raw)/4) {
		t.Fatal("reporting health decodes unused trading arrays")
	}
	for _, bad := range []string{`{`, `{"version":0}`, `{"version":8,"coverage":"invalid"}`} {
		records[0].RawJSON = []byte(bad)
		if _, err := flexstatements.Headers(records); err == nil {
			t.Fatal("invalid reporting metadata accepted")
		}
	}
}

func syntheticRetainedHealthReport(t *testing.T) (*Ledger, rpc.DataHealthResult) {
	t.Helper()
	now := time.Date(2026, 10, 1, 12, 0, 0, 0, time.UTC)
	rows := []rpc.DataSourceHealth{}
	for i := range 64 {
		row := rpc.DataSourceHealth{ID: fmt.Sprintf("synthetic:%02d", i), Name: fmt.Sprintf("Source %02d", i), State: "unavailable", Required: true, ProblemIDs: []string{fmt.Sprint(i)}}
		for j := range 64 {
			row.History = append(row.History, rpc.DataHealthTransition{At: now.Add(-time.Duration(j) * time.Minute), State: "unavailable", Reason: strings.Repeat("x", 64)})
		}
		rows = append(rows, row)
	}
	full, err := finalize(rows, "current", now, rpc.DataHealthParams{})
	if err != nil {
		t.Fatal(err)
	}
	full.Sources, full.Offset, full.NextOffset, full.Complete = rows, 0, nil, true
	return &Ledger{latest: full, reports: map[string]rpc.DataHealthResult{full.Revision: full}}, full
}

func TestRetainedHealthPageDoesNotReencodeWholeReport(t *testing.T) {
	s, full := syntheticRetainedHealthReport(t)
	result := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			page, err := s.Report(rpc.DataHealthParams{Limit: 1}, full.AsOf, nil)
			if err != nil || page.Revision != full.Revision || len(page.Sources) != 1 {
				b.Fatal("invalid retained page", err)
			}
		}
	})
	t.Logf("retained one-row health page: %d bytes/op", result.AllocedBytesPerOp())
	if result.AllocedBytesPerOp() > 100<<10 {
		t.Fatal("cached page rebuilds full catalogue")
	}
}

func TestRetainedHealthPagesPreserveReportContract(t *testing.T) {
	s, full := syntheticRetainedHealthReport(t)
	for _, p := range []rpc.DataHealthParams{{}, {Limit: 1}, {Offset: 9, Limit: 12, Revision: full.Revision}, {Offset: 64}, {Offset: 65}, {Offset: -1}, {Limit: 65}, {Revision: "unknown"}} {
		want, werr := finalize(slices.Clone(full.Sources), full.ScopeState, full.AsOf, p)
		got, gerr := s.Report(p, full.AsOf, nil)
		if (werr != nil) != (gerr != nil) {
			t.Fatalf("params %+v error differs: %v / %v", p, werr, gerr)
		}
		if werr != nil {
			continue
		}
		a, _ := json.Marshal(want)
		b, _ := json.Marshal(got)
		if string(a) != string(b) {
			t.Fatalf("params %+v changed page contract", p)
		}
		if len(got.Sources) > 0 {
			got.Sources[0].ID = "caller mutation"
		}
		if len(got.Concerns) > 0 {
			got.Concerns[0].Label = "caller mutation"
		}
	}
}

func TestDataHealthPageSizingAvoidsRepeatedFullEncoding(t *testing.T) {
	now := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	result := rpc.DataHealthResult{Sources: []rpc.DataSourceHealth{}, Complete: true}
	for i := range 64 {
		row := rpc.DataSourceHealth{ID: fmt.Sprintf("synthetic:%02d", i), Name: "Synthetic provider", State: "unknown"}
		for j := range 64 {
			row.History = append(row.History, rpc.DataHealthTransition{At: now.Add(-time.Duration(j) * time.Minute), State: "unavailable", Reason: strings.Repeat("x", 64)})
		}
		result.Sources = append(result.Sources, row)
	}
	raw, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	measured := testing.Benchmark(func(b *testing.B) {
		for b.Loop() {
			page, err := fitPage(result)
			if err != nil || len(page.Sources) == 0 || page.NextOffset == nil {
				b.Fatalf("page: %v", err)
			}
		}
	})
	t.Logf("page sizing: %d bytes/op for %d encoded input bytes", measured.AllocedBytesPerOp(), len(raw))
	if measured.AllocedBytesPerOp() > int64(len(raw)*12) {
		t.Fatal("page sizing repeatedly encodes the full shrinking catalogue")
	}
}

func TestDataHealthPageSizingKeepsLargestFittingPrefix(t *testing.T) {
	for _, count := range []int{0, 1, 2, 8, 64} {
		input := rpc.DataHealthResult{Offset: 998, Complete: true}
		for i := range count {
			input.Sources = append(input.Sources, rpc.DataSourceHealth{ID: fmt.Sprint(i), Name: strings.Repeat("x", 1024*(i%4+1))})
		}
		want := input
		for {
			raw, err := json.Marshal(want)
			if err != nil {
				t.Fatal(err)
			}
			if len(raw) <= pageBytes {
				break
			}
			want.Sources = want.Sources[:len(want.Sources)-1]
			next := want.Offset + len(want.Sources)
			want.NextOffset, want.Complete = &next, false
		}
		got, err := fitPage(input)
		if err != nil {
			t.Fatal(err)
		}
		a, _ := json.Marshal(got)
		b, _ := json.Marshal(want)
		if string(a) != string(b) {
			t.Fatalf("count %d: page changed from the largest fitting prefix", count)
		}
	}
	oversize := rpc.DataHealthResult{Sources: []rpc.DataSourceHealth{{Name: strings.Repeat("x", pageBytes)}}}
	if _, err := fitPage(oversize); err == nil {
		t.Fatal("oversize source silently omitted")
	}
}
