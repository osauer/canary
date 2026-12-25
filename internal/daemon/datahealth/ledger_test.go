// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	brokerIBKR "github.com/osauer/canary/v5/internal/broker/ibkr"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

// farmsUp says that no historical-data farm is down.
func farmsUp() bool { return false }

// newLedgerStore is a fresh daemon.db that closes with the test.
func newLedgerStore(t *testing.T) *corestore.Store {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	core, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(dir, "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	return core
}

// An instrument that is inactive or has no data leaves no record of its own.
func TestLedgerKeepsNoInstrumentState(t *testing.T) {
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	s := &Ledger{}
	record := func(q *rpc.Quote, err error) {
		s.RecordFeed(QuoteRow(q, err, now), nil, broker.SessionBinding{}, clock, farmsUp)
	}
	record(&rpc.Quote{Price: new(100.0), DataType: rpc.MarketDataLive, ReceivedAt: now}, nil)
	for range 100 {
		record(nil, ibkr.ErrSymbolInactive)
		record(nil, nil)
	}
	if len(s.observations) != 1 || len(s.feedObservations[QuoteSource]) != 1 {
		t.Fatal("health retained per-instrument state")
	}
}

// Producers, the worker and readers share the ledger. The race detector fails
// this test when one of them reaches the ledger without its lock; the counts
// fail it when a read, a check and a write are not one step.
func TestLedgerIsSharedSafely(t *testing.T) {
	now := time.Now().UTC()
	clock := func() time.Time { return now }
	s := &Ledger{}
	core := newLedgerStore(t)
	wake := s.ArmChecks()
	probes := make(chan bool, 8)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			<-start
			probes <- s.HistoryProbeDue(now)
			s.RecordHistoryRead(true, nil, nil, broker.SessionBinding{}, clock, farmsUp)
			s.RecordEvents(rpc.MarketEventsResult{AsOf: now, SourceHealth: []rpc.SourceHealth{{Source: "borrow_fee", Status: rpc.SourceStatusOK, AsOf: now}}}, nil, broker.SessionBinding{}, clock)
			s.Feed(HistorySource, now, farmsUp)
			s.Observed("events:borrow_fee", now)
			s.HistoryLost()
			row := rpc.DataSourceHealth{ID: "macro:synthetic", State: "current", CheckedAt: now}
			s.RecordRetained(&row, now)
			if _, err := s.Report(rpc.DataHealthParams{}, now, func() ([]rpc.DataSourceHealth, string) { return []rpc.DataSourceHealth{row}, "current" }); err != nil {
				t.Error(err)
			}
			if _, err := s.RequestCheck(clock); err != nil {
				t.Error(err)
			}
			s.PersistHistory(t.Context(), core, clock)
		})
	}
	close(start)
	wg.Wait()
	close(probes)
	due := 0
	for p := range probes {
		if p {
			due++
		}
	}
	if due != 1 {
		t.Fatalf("%d of 8 callers sent the one history probe of the window", due)
	}
	if len(wake) != 1 {
		t.Fatalf("%d wakes for one queued check", len(wake))
	}
	if row, ok := s.Observed("macro:synthetic", now); !ok || len(row.History) != 1 {
		t.Fatalf("one state recorded eight times kept %d transitions", len(row.History))
	}
}

func TestDataHealthFrozenModeIsNotSourceFailure(t *testing.T) {
	now := time.Now()
	s := &Ledger{}
	clock := func() time.Time { return now.UTC() }
	s.RecordFeed(QuoteRow(&rpc.Quote{Price: new(100.0), DataType: rpc.MarketDataDelayedFrozen, ReceivedAt: now}, nil, clock()), nil, broker.SessionBinding{}, clock, farmsUp)
	row := s.Feed(QuoteSource, now, farmsUp)
	if row.State != "current" || len(row.ProblemIDs) != 0 || row.DataType != rpc.MarketDataDelayedFrozen {
		t.Fatalf("mode misclassified as source failure: %+v", row)
	}
}

func TestDataHealthBlockedGammaRemainsConcernOutsideSession(t *testing.T) {
	now := time.Date(2026, 9, 12, 12, 0, 0, 0, time.UTC)
	r := &rpc.RegimeSnapshotResult{AsOf: now}
	r.VIXTermStructure.Status, r.VolOfVol.Status = "unavailable", "unavailable"
	r.HYGSPYDivergence.Status, r.CreditSpreads.Status, r.FundingStress.Status = "unavailable", "unavailable", "unavailable"
	r.USDJPY.Status, r.Breadth.Status, r.GammaZero.Status = "unavailable", "unavailable", "ok"
	r.GammaZero.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue}
	r.GammaZero.Envelope.Result = &rpc.GammaZeroComputed{Quality: &rpc.GammaSignalQuality{Rankability: rpc.GammaRankabilityBlocked}}
	r.Fingerprint = rpc.BuildRegimeFingerprint(r)
	raw, _ := json.Marshal(r)
	snapshots := regimecore.NewSnapshotCacheForTest(regimecore.SnapshotCacheTestConfig{Raw: raw, Revision: 1, LastSuccessAt: now, FreshFor: time.Minute, Now: func() time.Time { return now }})
	if _, err := snapshots.Current(); err != nil {
		t.Fatalf("invalid fixture: %v", err)
	}
	for _, row := range RegimeRows(snapshots, nil, now) {
		if row.ID == "regime:gamma" && (row.State != "limited" || len(row.ProblemIDs) == 0) {
			t.Fatalf("closed-session cadence hid blocked gamma: %+v", row)
		}
	}
}

func TestGammaHealthNotDueCarriesNextOptionsOpen(t *testing.T) {
	for _, tc := range []struct{ name, at, retainedAt, want string }{
		{name: "before_open", at: "2026-09-24 07:00", retainedAt: "2026-09-23 16:05", want: "2026-09-24 09:30"},
		{name: "weekend", at: "2026-09-25 17:00", retainedAt: "2026-09-25 16:05", want: "2026-09-28 09:30"},
		{name: "thanksgiving", at: "2026-11-25 17:00", retainedAt: "2026-11-25 16:05", want: "2026-11-27 09:30"},
		{name: "labor_day_weekend", at: "2026-09-05 12:00", retainedAt: "2026-09-04 16:05", want: "2026-09-08 09:30"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := newYorkMinute(t, tc.at)
			r := &rpc.RegimeSnapshotResult{AsOf: now}
			r.VIXTermStructure.Status, r.VolOfVol.Status = "unavailable", "unavailable"
			r.HYGSPYDivergence.Status, r.CreditSpreads.Status, r.FundingStress.Status = "unavailable", "unavailable", "unavailable"
			r.USDJPY.Status, r.Breadth.Status, r.GammaZero.Status = "unavailable", "unavailable", rpc.RegimeStatusStale
			r.GammaZero.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessNotDue}
			r.GammaZero.Envelope = rpc.GammaZeroSPXResult{Status: rpc.GammaZeroStatusReady, Result: &rpc.GammaZeroComputed{
				AsOf: newYorkMinute(t, tc.retainedAt), Quality: &rpc.GammaSignalQuality{Rankability: rpc.GammaRankabilityBlocked},
			}}
			r.Fingerprint = rpc.BuildRegimeFingerprint(r)
			raw, _ := json.Marshal(r)
			snapshots := regimecore.NewSnapshotCacheForTest(regimecore.SnapshotCacheTestConfig{Raw: raw, Revision: 1, LastSuccessAt: now, FreshFor: time.Minute, Now: func() time.Time { return now }})
			if _, err := snapshots.Current(); err != nil {
				t.Fatalf("invalid fixture: %v", err)
			}
			want := newYorkMinute(t, tc.want)
			for _, row := range RegimeRows(snapshots, nil, now) {
				if row.ID != "regime:gamma" {
					continue
				}
				if row.CadenceState != "not_due" || row.Usability != "blocked" {
					t.Fatalf("fixture is not a blocked not-due gamma row: %+v", row)
				}
				if !row.NextAttempt.Equal(want) {
					t.Fatalf("next attempt = %v, want the next options open %v", row.NextAttempt, want)
				}
				return
			}
			t.Fatal("regime:gamma row missing")
		})
	}
}

func TestDataHealthHistoryKeepsWeekAndActualSuccessClock(t *testing.T) {
	now := time.Date(2026, 9, 24, 12, 0, 0, 0, time.UTC)
	observedAt := now
	s := &Ledger{}
	clock := func() time.Time { return (observedAt).UTC() }
	for i := range 12 {
		observedAt = now.Add(time.Duration(i) * time.Hour)
		row := rpc.DataSourceHealth{ID: "synthetic", State: "current", CheckedAt: now.Add(time.Duration(i) * time.Hour), ReceivedAt: now}
		if i%2 != 0 {
			row.State = "not_due"
		}
		s.record(row, nil, broker.SessionBinding{}, false, clock())
	}
	row, _ := s.Observed("synthetic", now.Add(12*time.Hour))
	if len(row.History) != 12 {
		t.Fatalf("retained chronology too short for diagnosis: %d", len(row.History))
	}
	if row.LastSuccess != now {
		t.Fatalf("reading/not-due renewed the success clock: %s", row.LastSuccess)
	}
}

func TestDataHealthMaxHistoryPagination(t *testing.T) {
	now := time.Now().UTC()
	var rows []rpc.DataSourceHealth
	for i := range 36 {
		row := rpc.DataSourceHealth{ID: fmt.Sprintf("synthetic:%02d", i), Name: "Synthetic provider", State: "unknown", Required: true}
		for j := range 128 {
			row.History = append(row.History, rpc.DataHealthTransition{At: now.Add(-time.Duration(j) * time.Minute), State: "unavailable", DataType: "delayed-frozen", Reason: strings.Repeat("x", 64)})
		}
		rows = append(rows, row)
	}
	params := rpc.DataHealthParams{Limit: 24}
	seen := make(map[string]bool)
	for {
		page, err := finalize(rows, "current", now, params)
		if err != nil {
			t.Fatal(err)
		}
		raw, _ := json.Marshal(page)
		if len(raw) > 30*1024 {
			t.Fatalf("page exceeds consumer envelope: %d", len(raw))
		}
		if page.Summary.Total != len(rows) {
			t.Fatal("pagination truncated source catalogue")
		}
		for _, row := range page.Sources {
			if seen[row.ID] || len(row.History) != 128 {
				t.Fatal("lost/duplicated history or row")
			}
			seen[row.ID] = true
		}
		if page.Complete {
			break
		}
		if page.NextOffset == nil || *page.NextOffset <= params.Offset {
			t.Fatal("page does not advance")
		}
		params.Revision, params.Offset = page.Revision, *page.NextOffset
	}
	if len(seen) != len(rows) {
		t.Fatal("source coverage lost")
	}
}

func TestDataHealthRestartGapSurvivesOldProducerClock(t *testing.T) {
	s, core, now := &Ledger{}, newLedgerStore(t), time.Date(2026, 9, 11, 21, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now.UTC() }
	old := now.Add(-time.Hour)
	records := []diagnostic{{ID: "macro:synthetic", FirstObserved: old.Add(-time.Hour), LastSuccess: old, Transitions: []rpc.DataHealthTransition{{At: old, State: "limited", Reason: "timeout"}}}}
	raw, _ := json.Marshal(records)
	if err := stateio.SaveMarketDocument(t.Context(), core, "data-health-diagnostics", historyKind, raw); err != nil {
		t.Fatal(err)
	}
	s.LoadHistory(core, time.Time{}, clock)
	s.record(rpc.DataSourceHealth{ID: "macro:synthetic", State: "limited", CheckedAt: old, ReceivedAt: old}, nil, broker.SessionBinding{}, false, clock())
	got, _ := s.Observed("macro:synthetic", now)
	if len(got.History) != 3 || got.History[1].Reason != "daemon_restart_observation_gap" || got.History[2].At != now || got.LastSuccess != old || !got.HistoryTruncated {
		t.Fatalf("old attempt erased/reordered restart evidence or hid legacy truncation: %+v", got)
	}
	now = now.Add(8 * 24 * time.Hour)
	got, _ = s.Observed("macro:synthetic", now)
	if len(got.History) != 0 || !got.HistoryTruncated {
		t.Fatal("history horizon or truncation lost")
	}
}

func TestDataHealthHistoryLimitsAndOversizeAreExplicit(t *testing.T) {
	now := time.Now().UTC()
	s := &Ledger{}
	clock := func() time.Time { return now.UTC() }
	for i := range 160 {
		now = now.Add(time.Minute)
		state := "current"
		if i%2 != 0 {
			state = "limited"
		}
		s.record(rpc.DataSourceHealth{ID: "synthetic", State: state, CheckedAt: now}, nil, broker.SessionBinding{}, false, clock())
	}
	row, _ := s.Observed("synthetic", now)
	if len(row.History) != 128 || !row.HistoryTruncated {
		t.Fatal("bounded history truncation hidden")
	}
	row.Detail = strings.Repeat("x", pageBytes)
	if _, err := finalize([]rpc.DataSourceHealth{row}, "current", now, rpc.DataHealthParams{}); err == nil {
		t.Fatal("single oversized source silently emitted/dropped")
	}
}

func TestDataHealthFailureDoesNotClaimAvailable(t *testing.T) {
	now := time.Now().UTC()
	health := rpc.SourceHealth{Status: rpc.SourceStatusOK, AsOf: now.Add(-time.Minute), LastFailure: &rpc.SourceFailure{Code: rpc.SourceFailureTimeout, FailedAt: now}, RefreshState: rpc.SourceRefreshNotDue}
	row := EventRow("synthetic", "Synthetic", "test", "market_events", health, now)
	if row.State != "limited" || row.Availability != "unavailable" || row.CadenceState != "not_due" {
		t.Fatalf("schedule hid failed acquisition: %+v", row)
	}
	// An irrelevant scope waives the need, not the provider facts: the failure
	// and the prior delivery stay, and no concern is raised.
	health.Applicability = "not_relevant"
	row = EventRow("synthetic", "Synthetic", "test", "market_events", health, now)
	if row.Required || row.State != "not_relevant" || row.Failure == nil || row.Availability != "unavailable" || len(row.ProblemIDs) != 0 || !row.ReceivedAt.Equal(health.AsOf) {
		t.Fatalf("irrelevant scope rewrote provider facts: %+v", row)
	}
	health.AsOf = time.Time{}
	row = EventRow("synthetic", "Synthetic", "test", "market_events", health, now)
	if !row.ReceivedAt.IsZero() || !row.SourceAt.IsZero() {
		t.Fatal("irrelevant scope established provider receipt")
	}
}

func TestDataHealthInventoryCannotOutliveBrokerSession(t *testing.T) {
	now := time.Now().UTC()
	s := &Ledger{}
	clock := func() time.Time { return now.UTC() }
	result := rpc.MarketEventsResult{AsOf: now, SourceHealth: []rpc.SourceHealth{
		{Source: "borrow_inventory", Status: rpc.SourceStatusOK, AsOf: now, MaxAgeSeconds: 120},
		{Source: "borrow_fee", Status: rpc.SourceStatusOK, AsOf: now, MaxAgeSeconds: 5400},
	}}
	session := brokerIBKR.New(ibkr.NewConnector(&ibkr.ConnectorConfig{}), 1, nil)
	s.RecordEvents(result, session, broker.SessionBinding{}, clock)
	observation := s.observations["events:borrow_inventory"]
	if !observation.broker || observation.session != broker.Session(session) {
		t.Fatal("inventory health lost acquisition session ownership")
	}
	// There is no current binding after session loss. A just-received row's
	// remaining clock lifetime alone must not establish current availability.
	row, _ := s.Observed("events:borrow_inventory", now.Add(time.Second))
	if row.State != "unknown" || row.Availability != "unknown" {
		t.Fatalf("inventory health survived its broker session: %+v", row)
	}
	fee, _ := s.Observed("events:borrow_fee", now.Add(time.Second))
	if fee.State != "current" {
		t.Fatal("broker session incorrectly invalidated independent FTP evidence")
	}
}

func TestDataHealthGammaUsabilityRequiresCurrentPublicationAndInput(t *testing.T) {
	now := time.Date(2026, 9, 24, 16, 0, 0, 0, time.UTC)
	for _, kind := range []string{"current", "failed_publication", "stale_publication", "stale_input", "unavailable_input", "future_input"} {
		t.Run(kind, func(t *testing.T) {
			r := &rpc.RegimeSnapshotResult{AsOf: now}
			r.VIXTermStructure.Status, r.VolOfVol.Status = "unavailable", "unavailable"
			r.HYGSPYDivergence.Status, r.CreditSpreads.Status, r.FundingStress.Status = "unavailable", "unavailable", "unavailable"
			r.USDJPY.Status, r.Breadth.Status, r.GammaZero.Status = "unavailable", "unavailable", "ok"
			r.GammaZero.AsOf = &rpc.RegimeAsOfSummary{Time: now}
			r.GammaZero.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessFresh, MaxAgeSeconds: 300}
			r.GammaZero.Envelope.Result = &rpc.GammaZeroComputed{AsOf: now, Quality: &rpc.GammaSignalQuality{Rankability: rpc.GammaRankabilityRankable}}
			cfg := regimecore.SnapshotCacheTestConfig{Revision: 1, LastSuccessAt: now, FreshFor: time.Minute, Now: func() time.Time { return now }}
			switch kind {
			case "failed_publication":
				cfg.FailureCode = rpc.RegimeAuthorityFailureRefreshFailed
			case "stale_publication":
				cfg.LastSuccessAt = now.Add(-time.Hour)
			case "stale_input":
				r.GammaZero.AsOf.Time = now.Add(-time.Hour)
			case "future_input":
				r.GammaZero.AsOf.Time = now.Add(time.Minute)
			case "unavailable_input":
				r.GammaZero.Status = "unavailable"
			}
			r.Fingerprint = rpc.BuildRegimeFingerprint(r)
			cfg.Fingerprint = r.Fingerprint
			cfg.Raw, _ = json.Marshal(r)
			snapshots := regimecore.NewSnapshotCacheForTest(cfg)
			for _, row := range RegimeRows(snapshots, nil, now) {
				if row.ID != "regime:gamma" {
					continue
				}
				want := "unknown"
				if kind == "current" {
					want = "usable"
				}
				if row.Usability != want {
					t.Fatalf("%s publication/input usability: %+v", kind, row)
				}
			}
		})
	}
}

func newYorkMinute(t *testing.T, value string) time.Time {
	t.Helper()
	at, err := time.ParseInLocation("2006-01-02 15:04", value, marketcal.NewYork())
	if err != nil {
		t.Fatal(err)
	}
	return at
}
