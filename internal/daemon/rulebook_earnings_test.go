// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefrows"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/rulefacts"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// After a print the vendor answers "no date" until it publishes the next
// quarter. The kept event makes the name read reported on the print's date:
// the rules stay unknown for want of a next date, the source is not degraded,
// and no surface says "no date published" or asks for a hand-typed override.
func TestAssembleEarningsReadsAKeptPrintAsReported(t *testing.T) {
	berlin, _ := time.LoadLocation("Europe/Berlin")
	now := time.Date(2026, 10, 30, 16, 37, 0, 0, berlin)
	cache := earnings.NewCacheMemory(nil, nil)
	cache.SetClockForTest(func() time.Time { return now })
	cache.SetSymbolStateForTest("SYNTH", earnings.SymbolState{
		Resolution: earnings.Resolution{Status: rpc.EarningsStatusNoDatePublished, Reason: rpc.EarningsStatusNoDatePublished},
		Providers: map[string]earnings.ProviderState{earnings.NasdaqProvider: {
			LastAttempt: earnings.ProviderAttempt{Status: rpc.EarningsStatusNoDatePublished, AttemptedAt: now, CompletedAt: now, ParserContractVersion: earnings.NasdaqParserContract},
			LastGood:    &earnings.Entry{Date: "2026-10-29", ObservedAt: now.Add(-48 * time.Hour)},
		}},
		UpdatedAt: now,
	})
	cache.SetEventsForTest("SYNTH", []earnings.Event{{Date: "2026-10-29", Source: earnings.NasdaqProvider, FirstSeen: now.Add(-72 * time.Hour), LastSeen: now.Add(-48 * time.Hour)}})
	s := &Server{
		earningsState: earningsRuntime{
			earnings: cache,
		},
	}

	bySymbol, infos := s.assembleEarnings(t.Context(), []risk.NameInput{{Symbol: "SYNTH"}}, risk.DefaultRulebookPolicy(), nil, now, false)
	e := bySymbol["SYNTH"]
	if e.Known || e.Source != "fetched" || e.Reason != earnings.ReasonReported || e.ReportedOn.Format(time.DateOnly) != "2026-10-29" {
		t.Fatalf("rule input = %+v, want an unknown next date reported on 2026-10-29", e)
	}
	if len(infos) != 1 || infos[0].Status != rpc.EarningsStatusReported || infos[0].ReportedOn != "2026-10-29" || infos[0].Date != "" || infos[0].Source != "fetched" {
		t.Fatalf("info = %+v", infos[0])
	}
	health, degraded := rulefacts.EarningsHealth(infos, now)
	if degraded || health.Status != rpc.SourceStatusOK {
		t.Fatalf("a kept print is a definitive vendor answer, not a degraded source: %+v", health)
	}
	rules := &rpc.RulesResult{Earnings: infos}
	unresolved := briefrows.UnresolvedEarnings(rules)
	if len(unresolved) != 1 || unresolved[0] != "SYNTH (reported on 2026-10-29; next date not yet published)" {
		t.Fatalf("brief wording = %q", unresolved)
	}
	for _, line := range unresolved {
		if strings.Contains(line, "no date published") {
			t.Fatalf("the brief must never say no date published for a kept print: %q", line)
		}
	}
}

// When Nasdaq is in sustained refusal at its backoff cap and IBKR Wall Street
// Horizon is entitled and current, the rulebook evaluates WSH dates as usable
// (non-stale), reads passed prints as reported, and keeps earnings input health
// ok so rulebook alert episodes can still clear while disclosing Nasdaq's refusal.
func TestAssembleEarningsWithEntitledWSHAndRefusingNasdaq(t *testing.T) {
	now := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	nasdaqOld := time.Date(2026, 12, 16, 16, 0, 0, 0, time.UTC)
	nasdaqNext := now.Add(earnings.SourceRefusalRetryMax)
	nasdaqFail := &rpc.SourceFailure{
		Code:      rpc.SourceFailureTransportFailed,
		Stage:     rpc.SourceFailureStageNasdaqRequest,
		FailedAt:  now,
		Retryable: true,
	}
	wshNext := now.Add(earnings.FreshWindow)
	wshEntry := earnings.Entry{Date: "2027-01-28", TimeOfDay: "amc", ObservedAt: now}

	cache := earnings.NewCacheMemory(nil, nil)
	cache.SetClockForTest(func() time.Time { return now })
	cache.SetSymbolStateForTest("SAME", earnings.SymbolState{
		Resolution: earnings.Resolution{Status: rpc.EarningsStatusDate, Reason: "consensus", Entry: &earnings.Entry{Date: "2027-01-28", TimeOfDay: "amc", ObservedAt: nasdaqOld}, Stale: true},
		Providers: map[string]earnings.ProviderState{
			earnings.NasdaqProvider: {
				LastAttempt: earnings.ProviderAttempt{
					Status: rpc.EarningsStatusTransportFailure, AttemptedAt: now, CompletedAt: now,
					NextAttempt: &nasdaqNext, LastFailure: nasdaqFail, ParserContractVersion: earnings.NasdaqParserContract,
				},
				LastGood: &earnings.Entry{Date: "2027-01-28", ObservedAt: nasdaqOld},
			},
			earnings.WSHProvider: {
				LastAttempt: earnings.ProviderAttempt{
					Status: rpc.EarningsStatusDate, Entry: &wshEntry, AttemptedAt: now, CompletedAt: now, NextAttempt: &wshNext,
				},
				LastGood: &wshEntry,
			},
		},
		UpdatedAt: now,
	})
	cache.SetSymbolStateForTest("PRINTED", earnings.SymbolState{
		Resolution: earnings.Resolution{Status: rpc.EarningsStatusTransportFailure, Reason: rpc.EarningsStatusTransportFailure},
		Providers: map[string]earnings.ProviderState{
			earnings.NasdaqProvider: {
				LastAttempt: earnings.ProviderAttempt{
					Status: rpc.EarningsStatusTransportFailure, AttemptedAt: now, CompletedAt: now,
					NextAttempt: &nasdaqNext, LastFailure: nasdaqFail, ParserContractVersion: earnings.NasdaqParserContract,
				},
				LastGood: &earnings.Entry{Date: "2026-12-20", ObservedAt: nasdaqOld},
			},
			earnings.WSHProvider: {
				LastAttempt: earnings.ProviderAttempt{
					Status: rpc.EarningsStatusNoDatePublished, AttemptedAt: now, CompletedAt: now, NextAttempt: &wshNext,
				},
			},
		},
		UpdatedAt: now,
	})
	cache.SetEventsForTest("PRINTED", []earnings.Event{{Date: "2026-12-20", Source: earnings.NasdaqProvider, FirstSeen: nasdaqOld, LastSeen: nasdaqOld}})

	s := &Server{earningsState: earningsRuntime{earnings: cache}}
	names := []risk.NameInput{{Symbol: "SAME"}, {Symbol: "PRINTED"}}
	cal := marketcal.NewWithClock(func() time.Time { return now })
	bySymbol, infos := s.assembleEarnings(t.Context(), names, risk.DefaultRulebookPolicy(), cal, now, false)

	same := bySymbol["SAME"]
	if !same.Known || same.Stale || same.TimeOfDay != "amc" {
		t.Fatalf("SAME rule input = %+v, want known and non-stale from WSH", same)
	}
	printed := bySymbol["PRINTED"]
	if printed.Known || printed.Reason != earnings.ReasonReported || printed.ReportedOn.Format(time.DateOnly) != "2026-12-20" {
		t.Fatalf("PRINTED rule input = %+v, want reported on 2026-12-20", printed)
	}

	health, degraded := rulefacts.EarningsHealth(infos, now)
	if degraded || health.Status != rpc.SourceStatusOK {
		t.Fatalf("earnings source health = %+v (degraded=%v), want ok when entitled WSH covers sustained Nasdaq refusal", health, degraded)
	}
	notes := strings.Join(health.Notes, "\n")
	if !strings.Contains(notes, "retained provider issue: source=nasdaq code=transport_failed stage=nasdaq_request retry=scheduled") {
		t.Fatalf("expected retained Nasdaq refusal disclosure in notes, got %q", notes)
	}

	// Negative check: when Nasdaq refuses and WSH is unentitled, LastFailure on
	// earnings health must report Nasdaq's failure, never WSH's not_entitled notice.
	unentitledAt := now.Add(time.Second)
	unentitledInfo := []rpc.EarningsInfo{{
		Symbol: "SYNA", Source: "fetched", Status: rpc.EarningsStatusTransportFailure, Reason: rpc.EarningsStatusTransportFailure,
		Providers: []rpc.EarningsProviderInfo{
			{Provider: earnings.NasdaqProvider, Status: rpc.EarningsStatusTransportFailure, AttemptedAt: now, NextAttempt: &nasdaqNext, LastFailure: nasdaqFail},
			{Provider: earnings.WSHProvider, Status: rpc.EarningsStatusTransportFailure, AttemptedAt: unentitledAt, LastFailure: &rpc.SourceFailure{
				Code: rpc.SourceFailureNotEntitled, Stage: rpc.SourceFailureStageWSHMetadata, FailedAt: unentitledAt, Retryable: false,
			}},
		},
	}}
	unentitledHealth, unentitledDegraded := rulefacts.EarningsHealth(unentitledInfo, unentitledAt)
	if !unentitledDegraded || unentitledHealth.LastFailure == nil || unentitledHealth.LastFailure.Code != rpc.SourceFailureTransportFailed || unentitledHealth.LastFailure.Stage != rpc.SourceFailureStageNasdaqRequest {
		t.Fatalf("unentitled WSH overwrote Nasdaq's failure on earnings health: %+v", unentitledHealth)
	}
}
