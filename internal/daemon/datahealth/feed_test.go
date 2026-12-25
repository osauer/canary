// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestDataHealthDelayedReceiptKeepsAccessInformational(t *testing.T) {
	now := time.Now()
	s := &Ledger{}
	clock := func() time.Time { return now.UTC() }
	delayed := QuoteRow(&rpc.Quote{Price: new(100.0), DataType: rpc.MarketDataDelayed, ReceivedAt: now}, nil, now)
	s.RecordFeed(delayed, nil, broker.SessionBinding{}, clock, farmsUp)
	if row := s.Feed(QuoteSource, now, farmsUp); row.State != "current" || len(row.ProblemIDs) != 0 || row.DataType != rpc.MarketDataDelayed {
		t.Fatalf("usable delayed receipt became a source problem: %+v", row)
	}
	delayed.Access = &rpc.DataAccessObservation{Code: 354, Reason: "not_subscribed", ObservedAt: now, RetryAt: now.Add(30 * time.Minute)}
	s.RecordFeed(delayed, nil, broker.SessionBinding{}, clock, farmsUp)
	if row := s.Feed(QuoteSource, now, farmsUp); row.State != "current" || len(row.ProblemIDs) != 0 || row.Access == nil {
		t.Fatalf("usable delayed fallback became a source problem or lost access evidence: %+v", row)
	}
	now = now.Add(time.Minute)
	s.RecordFeed(QuoteRow(&rpc.Quote{Price: new(100.0), DataType: rpc.MarketDataDelayed, ReceivedAt: now}, nil, clock()), nil, broker.SessionBinding{}, clock, farmsUp)
	if row := s.Feed(QuoteSource, now, farmsUp); row.Access == nil || row.Access.Code != 354 || !row.NextAttempt.Equal(delayed.Access.RetryAt) {
		t.Fatal("same-mode success hid another segment's source restriction")
	}
	s.RecordFeed(QuoteRow(&rpc.Quote{Price: new(100.0), DataType: rpc.MarketDataLive, ReceivedAt: now}, nil, clock()), nil, broker.SessionBinding{}, clock, farmsUp)
	row := s.Feed(QuoteSource, now, farmsUp)
	if row.State != "current" || row.DataType != "mixed" || row.Access == nil || row.Access.Code != 354 || len(row.ProblemIDs) != 0 {
		t.Fatalf("mixed receipt became a source problem or lost access evidence: %+v", row)
	}
	if !row.SourceAt.IsZero() || !strings.Contains(row.Receiving, "delayed") || !strings.Contains(row.Receiving, "live") {
		t.Fatal("aggregate invented an instrument clock or lost modes")
	}
	report, err := finalize([]rpc.DataSourceHealth{row}, "current", now, rpc.DataHealthParams{})
	if err != nil || report.Summary.State != "current" || report.Summary.Problems != 0 || report.Summary.Limited != 0 || len(report.Concerns) != 0 {
		t.Fatalf("informational feed mode became an aggregate warning: %+v, %v", report, err)
	}
	now = now.Add(5 * time.Minute)
	if row = s.Feed(QuoteSource, now, farmsUp); row.State != "unknown" || row.Access != nil {
		t.Fatal("expired evidence established availability or entitlement")
	}
}

// One instrument's problem beside a working feed belongs to that instrument,
// not to the source: one instrument failing does not mark the data sources
// as unhealthy. An untyped line, a request that timed out and an instrument
// the account is not entitled to stay visible on the row, its failure and its
// access evidence, but the row reads current. One held option line with only
// TWS's model mark once held the required quote source limited for a whole
// daemon run.
func TestDataHealthOneInstrumentProblemStaysOnTheInstrument(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct {
		name    string
		quote   *rpc.Quote
		err     error
		access  *rpc.DataAccessObservation
		wording string
	}{
		{name: "unknown mode", quote: &rpc.Quote{Price: new(100.0), DataType: rpc.MarketDataUnknown, ReceivedAt: now}, wording: "unverified mode"},
		{name: "request timeout", err: context.DeadlineExceeded, wording: "some instrument requests failed"},
		{name: "denied without fallback", quote: &rpc.Quote{}, access: &rpc.DataAccessObservation{Code: 354, Reason: "not_subscribed", ObservedAt: now}, wording: "some instrument requests failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := &Ledger{}
			clock := func() time.Time { return now.UTC() }
			s.RecordFeed(QuoteRow(&rpc.Quote{Price: new(100.0), DataType: rpc.MarketDataDelayed, ReceivedAt: now}, nil, clock()), nil, broker.SessionBinding{}, clock, farmsUp)
			problem := QuoteRow(tc.quote, tc.err, now)
			problem.Access = tc.access
			s.RecordFeed(problem, nil, broker.SessionBinding{}, clock, farmsUp)
			// The service then answers another instrument.
			later := now.Add(time.Second)
			clock = func() time.Time { return later.UTC() }
			s.RecordFeed(QuoteRow(&rpc.Quote{Price: new(100.0), DataType: rpc.MarketDataDelayed, ReceivedAt: later}, nil, clock()), nil, broker.SessionBinding{}, clock, farmsUp)
			row := s.Feed(QuoteSource, later, farmsUp)
			if row.State != "current" || len(row.ProblemIDs) != 0 || !strings.Contains(row.Receiving, "delayed") || !strings.Contains(row.Receiving, tc.wording) {
				t.Fatalf("one instrument's problem degraded the source or vanished: %+v", row)
			}
			if tc.err != nil && (row.Failure == nil || row.Failure.Code != rpc.SourceFailureTimeout) {
				t.Fatalf("timeout evidence lost: %+v", row)
			}
			if tc.access != nil && (row.Access == nil || row.Failure == nil || row.Failure.Code != rpc.SourceFailureNotEntitled) {
				t.Fatalf("entitlement evidence lost: %+v", row)
			}
			report, err := finalize([]rpc.DataSourceHealth{row}, "current", later, rpc.DataHealthParams{})
			if err != nil || report.Summary.State != "current" || report.Summary.Problems != 0 || len(report.Concerns) != 0 {
				t.Fatalf("one instrument's problem reached the aggregate: %+v, %v", report, err)
			}
		})
	}
}

// What the service itself does still marks it: every line untyped, a
// service-wide failure beside a success, a declared history stall beside an
// older success, and a failure with nothing received.
func TestDataHealthServiceProblemsStillMarkTheSource(t *testing.T) {
	now := time.Now()
	t.Run("every line untyped", func(t *testing.T) {
		s := &Ledger{}
		clock := func() time.Time { return now.UTC() }
		s.RecordFeed(QuoteRow(&rpc.Quote{Price: new(100.0), ReceivedAt: now}, nil, clock()), nil, broker.SessionBinding{}, clock, farmsUp)
		if row := s.Feed(QuoteSource, now, farmsUp); row.State != "limited" || len(row.ProblemIDs) != 1 {
			t.Fatalf("an untyped feed read healthy: %+v", row)
		}
	})
	t.Run("service-wide failure beside a success", func(t *testing.T) {
		s := &Ledger{}
		clock := func() time.Time { return now.UTC() }
		s.RecordFeed(QuoteRow(&rpc.Quote{Price: new(100.0), DataType: rpc.MarketDataFrozen, ReceivedAt: now}, nil, clock()), nil, broker.SessionBinding{}, clock, farmsUp)
		s.RecordFeed(QuoteRow(nil, ibkr.ErrIBKRUnavailable, clock()), nil, broker.SessionBinding{}, clock, farmsUp)
		if row := s.Feed(QuoteSource, now, farmsUp); row.State != "limited" || len(row.ProblemIDs) != 1 {
			t.Fatalf("a gateway failure beside a success read healthy: %+v", row)
		}
	})
	t.Run("declared history stall beside an older success", func(t *testing.T) {
		s := &Ledger{}
		clock := func() time.Time { return now.Add(-10 * time.Minute).UTC() }
		s.RecordHistoryRead(true, nil, nil, broker.SessionBinding{}, clock, farmsUp)
		clock = func() time.Time { return now.UTC() }
		s.RecordHistoryRead(false, ibkr.ErrHistoricalServiceStalled, nil, broker.SessionBinding{}, clock, farmsUp)
		if row := s.Feed(HistorySource, now, farmsUp); row.State == "current" || len(row.ProblemIDs) != 1 {
			t.Fatalf("a declared stall hid behind a ten-minute-old success: %+v", row)
		}
	})
	t.Run("one slow history request beside a success", func(t *testing.T) {
		s := &Ledger{}
		clock := func() time.Time { return now.UTC() }
		s.RecordHistoryRead(false, context.DeadlineExceeded, nil, broker.SessionBinding{}, clock, farmsUp)
		clock = func() time.Time { return now.Add(time.Second).UTC() }
		s.RecordHistoryRead(true, nil, nil, broker.SessionBinding{}, clock, farmsUp)
		if row := s.Feed(HistorySource, now.Add(time.Second), farmsUp); row.State != "current" || len(row.ProblemIDs) != 0 {
			t.Fatalf("one timed-out history request degraded the source: %+v", row)
		}
	})
	t.Run("stall refusal then the probe's ordinary timeout", func(t *testing.T) {
		s := &Ledger{}
		clock := func() time.Time { return now.Add(-10 * time.Minute).UTC() }
		s.RecordHistoryRead(true, nil, nil, broker.SessionBinding{}, clock, farmsUp)
		clock = func() time.Time { return now.Add(-time.Minute).UTC() }
		s.RecordHistoryRead(false, ibkr.ErrHistoricalServiceStalled, nil, broker.SessionBinding{}, clock, farmsUp)
		clock = func() time.Time { return now.UTC() }
		s.RecordHistoryRead(false, context.DeadlineExceeded, nil, broker.SessionBinding{}, clock, farmsUp)
		if row := s.Feed(HistorySource, now, farmsUp); row.State == "current" {
			t.Fatalf("the probe's timeout cleared a stall: %+v", row)
		}
	})
	t.Run("a history answer after a stall ends it", func(t *testing.T) {
		s := &Ledger{}
		clock := func() time.Time { return now.Add(-time.Minute).UTC() }
		s.RecordHistoryRead(false, ibkr.ErrHistoricalServiceStalled, nil, broker.SessionBinding{}, clock, farmsUp)
		clock = func() time.Time { return now.UTC() }
		s.RecordHistoryRead(true, nil, nil, broker.SessionBinding{}, clock, farmsUp)
		if row := s.Feed(HistorySource, now, farmsUp); row.State != "current" {
			t.Fatalf("a stall outlived the answer that ended it: %+v", row)
		}
	})
	t.Run("every request failing beside an old success", func(t *testing.T) {
		s := &Ledger{}
		clock := func() time.Time { return now.Add(-20 * time.Minute).UTC() }
		s.RecordHistoryRead(true, nil, nil, broker.SessionBinding{}, clock, farmsUp)
		clock = func() time.Time { return now.UTC() }
		s.RecordHistoryRead(false, ibkr.ErrContractDetailsTimeout, nil, broker.SessionBinding{}, clock, farmsUp)
		if row := s.Feed(HistorySource, now, farmsUp); row.State == "current" || len(row.ProblemIDs) != 1 {
			t.Fatalf("failures after the last success read healthy: %+v", row)
		}
	})
	t.Run("timeouts while a history farm is down", func(t *testing.T) {
		s, farmDown := &Ledger{}, func() bool { return true }
		clock := func() time.Time { return now.UTC() }
		s.RecordHistoryRead(false, context.DeadlineExceeded, nil, broker.SessionBinding{}, clock, farmDown)
		clock = func() time.Time { return now.Add(time.Second).UTC() }
		s.RecordHistoryRead(true, nil, nil, broker.SessionBinding{}, clock, farmDown)
		if row := s.Feed(HistorySource, now.Add(time.Second), farmDown); row.State == "current" {
			t.Fatalf("a broken history farm read healthy beside another farm's answers: %+v", row)
		}
	})
	t.Run("failure with nothing received", func(t *testing.T) {
		s := &Ledger{}
		clock := func() time.Time { return now.UTC() }
		s.RecordFeed(QuoteRow(nil, context.DeadlineExceeded, clock()), nil, broker.SessionBinding{}, clock, farmsUp)
		if row := s.Feed(QuoteSource, now, farmsUp); row.State != "unavailable" {
			t.Fatalf("a failing feed read available: %+v", row)
		}
	})
}

func TestDataHealthHistoryTracksServiceNotRequestedWindow(t *testing.T) {
	now := time.Now()
	s := &Ledger{}
	clock := func() time.Time { return now.UTC() }
	s.RecordHistoryRead(true, nil, nil, broker.SessionBinding{}, clock, farmsUp)
	s.RecordHistoryRead(false, ibkr.ErrContractNoDefinition, nil, broker.SessionBinding{}, clock, farmsUp)
	s.RecordHistoryRead(false, nil, nil, broker.SessionBinding{}, clock, farmsUp)
	if row := s.Feed(HistorySource, now, farmsUp); row.State != "current" || row.Failure != nil {
		t.Fatalf("empty instrument history poisoned service: %+v", row)
	}
	s.RecordHistoryRead(false, &ibkr.HistoricalRequestError{Category: rpc.SourceFailurePacing}, nil, broker.SessionBinding{}, clock, farmsUp)
	if row := s.Feed(HistorySource, now, farmsUp); row.State != "limited" || row.Failure == nil || row.Failure.Code != rpc.SourceFailurePacing {
		t.Fatalf("provider failure lost: %+v", row)
	}
}

func TestDataHealthDeniedQuoteShellKeepsSourceRestriction(t *testing.T) {
	now := time.Now()
	s := &Ledger{}
	clock := func() time.Time { return now.UTC() }
	row := QuoteRow(&rpc.Quote{}, nil, now)
	row.Access = &rpc.DataAccessObservation{Code: 200, ObservedAt: now}
	s.RecordFeed(row, nil, broker.SessionBinding{}, clock, farmsUp)
	if len(s.feedObservations) != 0 {
		t.Fatal("contract refusal became a source problem")
	}
	row.Access = &rpc.DataAccessObservation{Code: 354, Reason: "not_subscribed", ObservedAt: now}
	s.RecordFeed(row, nil, broker.SessionBinding{}, clock, farmsUp)
	got := s.Feed(QuoteSource, now, farmsUp)
	if got.State == "current" || got.Failure == nil || got.Failure.Code != rpc.SourceFailureNotEntitled || got.Access == nil || len(got.ProblemIDs) != 1 {
		t.Fatalf("quote shell hid a source restriction: %+v", got)
	}
}

func TestDataHealthDiscardsLegacyInstrumentDiagnostics(t *testing.T) {
	s, core, now := &Ledger{}, newLedgerStore(t), time.Date(2026, 9, 11, 21, 0, 0, 0, time.UTC)
	clock := func() time.Time { return now.UTC() }
	legacy := []diagnostic{{ID: "quote:legacy", FirstObserved: now}, {ID: "history:legacy", FirstObserved: now}, {ID: QuoteSource, FirstObserved: now}}
	raw, _ := json.Marshal(legacy)
	if err := stateio.SaveMarketDocument(t.Context(), core, "data-health-diagnostics", historyKind, raw); err != nil {
		t.Fatal(err)
	}
	s.LoadHistory(core, time.Time{}, clock)
	if len(s.observations) != 1 {
		t.Fatal("legacy instrument health was restored")
	}
	s.record(rpc.DataSourceHealth{ID: "quote:legacy"}, nil, broker.SessionBinding{}, false, clock())
	s.PersistHistory(t.Context(), core, clock)
	raw, _, err := stateio.LoadMarketState(core, "data-health-diagnostics", historyKind)
	if err != nil || strings.Contains(string(raw), "legacy") {
		t.Fatal("instrument diagnostics persisted after migration")
	}
}

func TestHistoryHealthTimeoutExpiresWithoutAnotherRequest(t *testing.T) {
	now := time.Now().UTC()
	s := &Ledger{}
	clock := func() time.Time { return now.UTC() }
	s.RecordHistoryRead(true, nil, nil, broker.SessionBinding{}, clock, farmsUp)
	now = now.Add(time.Minute)
	s.RecordHistoryRead(false, context.DeadlineExceeded, nil, broker.SessionBinding{}, clock, farmsUp)
	failureAt := now

	now = now.Add(time.Minute)
	s.RecordHistoryRead(true, nil, nil, broker.SessionBinding{}, clock, farmsUp)
	successAt := now
	row := s.Feed(HistorySource, now, farmsUp)
	// A newer success shows the service answering: the timeout was that one
	// request's, kept on the row but not a source concern.
	if row.State != "current" || row.Failure == nil || row.Failure.Code != rpc.SourceFailureTimeout || !strings.Contains(row.Receiving, "some instrument requests failed") {
		t.Fatalf("a newer success must keep the timeout on the row without a source concern: %+v", row)
	}
	report, err := finalize([]rpc.DataSourceHealth{row}, "current", now, rpc.DataHealthParams{})
	if err != nil {
		t.Fatal(err)
	}
	health := &rpc.HealthResult{Connected: true, DataHealth: &report}
	if verdict := Verdict(health); verdict.State != "READY" {
		t.Fatalf("one instrument's timeout raised the verdict: %+v", verdict)
	}

	// Expiry is evaluated on a passive status read. No new producer receipt
	// is necessary, and reading status must not manufacture a new success.
	now = failureAt.Add(5 * time.Minute)
	row = s.Feed(HistorySource, now, farmsUp)
	if row.State != "current" || row.Failure != nil || len(row.ProblemIDs) != 0 || !row.LastSuccess.Equal(successAt) {
		t.Fatalf("expired failure must stop degrading the still-current success: %+v", row)
	}
	report, err = finalize([]rpc.DataSourceHealth{row}, "current", now, rpc.DataHealthParams{})
	if err != nil {
		t.Fatal(err)
	}
	health.DataHealth = &report
	if verdict := Verdict(health); verdict.State != "READY" {
		t.Fatalf("passive timeout expiry must clear its attention verdict: %+v", verdict)
	}
	now = successAt.Add(30 * time.Minute)
	if row = s.Feed(HistorySource, now, farmsUp); row.State != "unknown" || !row.LastSuccess.Equal(successAt) {
		t.Fatalf("expired success must leave historical evidence, not claim current availability: %+v", row)
	}
}
