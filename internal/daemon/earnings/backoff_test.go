// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// refusingEarningsServer answers like Nasdaq's edge did from 2026-12-17: it
// drops every request without a response while refuse is set, and otherwise
// publishes a future date for any symbol.
func refusingEarningsServer(t *testing.T, refuse *atomic.Bool, requests *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		if refuse.Load() {
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				conn.Close()
			}
			return
		}
		fmt.Fprint(w, `{"data":{"announcement":"Earnings announcement* for SYNTH: Feb 2, 2027"},"message":null,"status":{"rCode":200}}`)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A source that refuses every request is asked less often the longer it
// refuses: the daemon once asked Nasdaq every 15 minutes for 36 hours. The
// first answer ends the streak, and a later refusal starts again at the base
// retry.
func TestEarningsRefusedProviderBacksOff(t *testing.T) {
	t.Parallel()
	var refuse atomic.Bool
	var requests atomic.Int32
	refuse.Store(true)
	srv := refusingEarningsServer(t, &refuse, &requests)
	cache := NewCacheCold(t.TempDir(), nil, nil)
	cache.fetchURL = srv.URL + "/api/analyst/%s/earnings-date"
	now := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	cache.clock = func() time.Time { return now }
	target := RefreshTarget{Symbol: "SYNTH"}

	nextDelay := func() time.Duration {
		t.Helper()
		attempt := cache.symbols["SYNTH"].Providers[NasdaqProvider].LastAttempt
		if attempt.NextAttempt == nil {
			t.Fatal("attempt has no next attempt")
		}
		return attempt.NextAttempt.Sub(attempt.CompletedAt)
	}
	advanceToNext := func() {
		attempt := cache.symbols["SYNTH"].Providers[NasdaqProvider].LastAttempt
		now = *attempt.NextAttempt
	}

	want := []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 4 * time.Hour}
	for i, delay := range want {
		cache.RefreshTarget(context.Background(), target)
		attempt := cache.symbols["SYNTH"].Providers[NasdaqProvider].LastAttempt
		if attempt.Status != rpc.EarningsStatusTransportFailure || attempt.LastFailure == nil || !attempt.LastFailure.Retryable {
			t.Fatalf("refusal %d recorded %+v, want a retryable transport failure", i+1, attempt)
		}
		if got := nextDelay(); got != delay {
			t.Fatalf("refusal %d retries after %s, want %s", i+1, got, delay)
		}
		// Nothing is due before the scheduled retry.
		if cache.anyRefreshDueLocked(cache.symbols["SYNTH"], target, now.Add(delay-time.Second)) {
			t.Fatalf("refusal %d: a refresh is due before its retry", i+1)
		}
		advanceToNext()
	}
	if got := requests.Load(); got != int32(len(want)) {
		t.Fatalf("server saw %d requests, want %d", got, len(want))
	}

	refuse.Store(false)
	cache.RefreshTarget(context.Background(), target)
	if got := cache.symbols["SYNTH"].Providers[NasdaqProvider].LastAttempt.Status; got != rpc.EarningsStatusDate {
		t.Fatalf("answer recorded %q, want date", got)
	}
	if got := nextDelay(); got != FreshWindow {
		t.Fatalf("answer refreshes after %s, want %s", got, FreshWindow)
	}

	refuse.Store(true)
	advanceToNext()
	cache.RefreshTarget(context.Background(), target)
	if got := nextDelay(); got != earningsFailureRetry {
		t.Fatalf("first refusal after an answer retries after %s, want %s", got, earningsFailureRetry)
	}
}

// The backoff reads only the stored previous attempt, so it survives a daemon
// restart and needs no new stored field.
func TestEarningsBackoffReadsStoredAttempt(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	refused := func(stage string, retryable bool, delay time.Duration) ProviderAttempt {
		next := at.Add(delay)
		return ProviderAttempt{
			Status: rpc.EarningsStatusTransportFailure, AttemptedAt: at, CompletedAt: at, NextAttempt: &next,
			LastFailure: &rpc.SourceFailure{Code: rpc.SourceFailureTransportFailed, Stage: stage, FailedAt: at, Retryable: retryable},
		}
	}
	failure := &rpc.SourceFailure{Code: rpc.SourceFailureTransportFailed, Stage: rpc.SourceFailureStageNasdaqRequest, Retryable: true}
	later := at.Add(time.Hour)
	for _, tc := range []struct {
		name     string
		previous ProviderAttempt
		want     time.Duration
	}{
		{"no previous attempt", ProviderAttempt{}, earningsFailureRetry},
		{"after one refusal", refused(rpc.SourceFailureStageNasdaqRequest, true, earningsFailureRetry), 2 * earningsFailureRetry},
		{"at the cap", refused(rpc.SourceFailureStageNasdaqRequest, true, SourceRefusalRetryMax), SourceRefusalRetryMax},
		{"after a non-retryable failure", refused(rpc.SourceFailureStageNasdaqRequest, false, NonRetryableFailureRetry), earningsFailureRetry},
		{"after a contract-resolution retry", refused(rpc.SourceFailureStageWSHContractResolve, true, contractResolutionRetry), earningsFailureRetry},
	} {
		got := earningsNextAttempt(rpc.EarningsStatusTransportFailure, failure, later, tc.previous).Sub(later)
		if got != tc.want {
			t.Errorf("%s: retry after %s, want %s", tc.name, got, tc.want)
		}
	}
}

// Earnings dates have a row in data health, so a source that stops answering
// reaches the source concerns and the alerts. A refusal inside the daily
// refresh cadence leaves the retained dates current; past it the row is
// limited while dates are retained and unavailable when none ever arrived.
func TestEarningsDataHealthRow(t *testing.T) {
	t.Parallel()
	var refuse atomic.Bool
	var requests atomic.Int32
	srv := refusingEarningsServer(t, &refuse, &requests)
	cache := NewCacheCold(t.TempDir(), nil, nil)
	cache.fetchURL = srv.URL + "/api/analyst/%s/earnings-date"
	start := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	now := start
	cache.clock = func() time.Time { return now }

	if row := DataHealth(cache, nil, now); row.State != "not_due" || !row.Required || row.ID != HealthSourceID {
		t.Fatalf("no refresh yet: %+v, want a required not_due row", row)
	}

	cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: "SYNTH"})
	row := DataHealth(cache, nil, now)
	if row.State != "current" || !row.ReceivedAt.Equal(start) || row.Failure != nil {
		t.Fatalf("after an answer: %+v, want current received at %s", row, start)
	}

	refuse.Store(true)
	now = start.Add(FreshWindow)
	cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: "SYNTH"})
	row = DataHealth(cache, nil, now)
	if row.State != "current" || len(row.ProblemIDs) != 0 || row.Detail == "" {
		t.Fatalf("refused within the daily cadence: %+v, want current with the refusal in the detail", row)
	}

	now = start.Add(FreshWindow + earningsFailureRetry)
	cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: "SYNTH"})
	row = DataHealth(cache, nil, now)
	if row.State != "limited" || len(row.ProblemIDs) != 1 || row.Failure == nil || row.Failure.Code != rpc.SourceFailureTransportFailed || row.NextAttempt.IsZero() {
		t.Fatalf("refused past the daily cadence: %+v, want limited with the failure and next attempt", row)
	}

	fresh := NewCacheCold(t.TempDir(), nil, nil)
	fresh.fetchURL = cache.fetchURL
	fresh.clock = cache.clock
	fresh.RefreshTarget(context.Background(), RefreshTarget{Symbol: "SYNTH"})
	if row := DataHealth(fresh, nil, now); row.State != "unavailable" || len(row.ProblemIDs) != 1 {
		t.Fatalf("never answered: %+v, want unavailable", row)
	}
}

// When Nasdaq refuses past the daily cadence, an unentitled WSH feed leaves the
// row limited on Nasdaq and names the optional WSH subscription (never a
// hand-typed date). Once WSH is entitled and answering for every followed name,
// the row reports current via IBKR WSH while disclosing Nasdaq's refusal; if
// any followed name fails on both feeds past the daily cadence, the row fails closed.
func TestEarningsDataHealthUsesEntitledWSHDuringNasdaqRefusal(t *testing.T) {
	t.Parallel()
	var refuse atomic.Bool
	var requests atomic.Int32
	srv := refusingEarningsServer(t, &refuse, &requests)
	cache := NewCacheCold(t.TempDir(), nil, nil)
	cache.fetchURL = srv.URL + "/api/analyst/%s/earnings-date"
	start := time.Date(2026, 12, 16, 15, 0, 0, 0, time.UTC)
	now := start
	cache.clock = func() time.Time { return now }

	wshAccess := SecondaryNotEntitled
	failBroken := false
	cache.SetSecondaryEntitlementProbe(func(context.Context) SecondaryAccess {
		return wshAccess
	})
	if err := cache.SetSecondaryProvider(WSHProvider, func(_ context.Context, sym string) (ProviderFetchResult, error) {
		if sym == "BROKEN" && failBroken {
			return TransportFailureResult(rpc.SourceFailureTimeout, rpc.SourceFailureStageWSHEvent, true, now), fmt.Errorf("wsh timeout")
		}
		if sym == "PRINTED" {
			return ProviderFetchResult{Status: rpc.EarningsStatusNoDatePublished}, nil
		}
		return ProviderFetchResult{
			Status: rpc.EarningsStatusDate,
			Entry:  Entry{Date: "2027-02-02", TimeOfDay: "amc", ObservedAt: now},
		}, nil
	}); err != nil {
		t.Fatal(err)
	}

	cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: "SYNTH"})
	cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: "PRINTED"})

	refuse.Store(true)
	now = start.Add(5 * 24 * time.Hour)
	cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: "SYNTH"})
	cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: "PRINTED"})

	row := DataHealth(cache, nil, now)
	if row.State != "limited" || row.Provider != "Nasdaq" || len(row.ProblemIDs) != 1 {
		t.Fatalf("unentitled WSH + refusing Nasdaq: %+v, want limited Nasdaq row", row)
	}
	if !strings.Contains(row.Action, "Wall Street Horizon") {
		t.Fatalf("Action when Nasdaq refuses without WSH = %q, want Wall Street Horizon guidance", row.Action)
	}
	for _, reject := range []string{"earnings_overrides", "override", "hand-typed"} {
		if strings.Contains(row.Action, reject) || strings.Contains(row.Detail, reject) {
			t.Fatalf("data health asked for a hand-typed override (%q): action=%q detail=%q", reject, row.Action, row.Detail)
		}
	}

	// Account enables WSH: next day WSH answers for every followed name while Nasdaq still refuses.
	wshAccess = SecondaryEntitled
	now = now.Add(NonRetryableFailureRetry + time.Hour)
	cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: "SYNTH"})
	cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: "PRINTED"})

	row = DataHealth(cache, nil, now)
	if row.State != "current" || row.Provider != "IBKR WSH" || row.Availability != "available" || len(row.ProblemIDs) != 0 || row.Failure != nil {
		t.Fatalf("entitled WSH answering for all names while Nasdaq refuses: %+v, want current IBKR WSH row with no problems", row)
	}
	if !strings.Contains(row.Detail, "No answer from Nasdaq since") {
		t.Fatalf("Detail = %q, want Nasdaq refusal disclosure", row.Detail)
	}

	// Negative check: a symbol failing on BOTH feeds past the daily cadence must fail closed.
	failBroken = true
	cache.RefreshTarget(context.Background(), RefreshTarget{Symbol: "BROKEN"})
	row = DataHealth(cache, nil, now)
	if row.State == "current" || len(row.ProblemIDs) != 1 || row.Failure == nil {
		t.Fatalf("symbol failing on both WSH and Nasdaq: %+v, want non-current with problem and failure", row)
	}
}

// A name no longer followed keeps its last attempt for good. The row speaks
// for the names still asked about, so an old failure of a holding that stopped
// reporting must not say that a feed the account does not hold has failed.
func TestEarningsDataHealthIgnoresNamesNoLongerFollowed(t *testing.T) {
	now := time.Date(2026, 12, 23, 16, 0, 0, 0, time.UTC)
	attempt := func(at, next time.Time, code, stage string, retryable bool) ProviderState {
		return ProviderState{LastAttempt: ProviderAttempt{Status: rpc.EarningsStatusTransportFailure, AttemptedAt: at, CompletedAt: at, NextAttempt: &next,
			LastFailure: &rpc.SourceFailure{Code: code, Stage: stage, FailedAt: at, Retryable: retryable}}}
	}
	july := now.AddDate(0, -5, 0)
	cache := NewCacheMemory(nil, nil)
	cache.secondaryProvider, cache.secondaryFetch = WSHProvider, func(context.Context, string) (ProviderFetchResult, error) { return ProviderFetchResult{}, nil }
	cache.symbols = map[string]SymbolState{
		"HELD": {Providers: map[string]ProviderState{
			NasdaqProvider: attempt(now.Add(-time.Hour), now.Add(3*time.Hour), rpc.SourceFailureTransportFailed, rpc.SourceFailureStageNasdaqRequest, true),
			WSHProvider:    attempt(now.Add(-time.Hour), now.Add(23*time.Hour), rpc.SourceFailureNotEntitled, rpc.SourceFailureStageWSHMetadata, false),
		}},
		"GONE": {Providers: map[string]ProviderState{
			WSHProvider: attempt(july, july.Add(contractResolutionRetry), rpc.SourceFailureTransportFailed, rpc.SourceFailureStageWSHContractResolve, true),
		}},
	}
	row := DataHealth(cache, nil, now)
	if row.Provider != "Nasdaq" || strings.Contains(row.Detail, "Horizon refresh") || !strings.Contains(row.Action, "Wall Street Horizon") {
		t.Fatalf("row = %+v, want Nasdaq's refusal alone, with the subscription as the way out", row)
	}
	delete(cache.symbols, "HELD")
	if row := DataHealth(cache, nil, now); row.State != "not_due" {
		t.Fatalf("no followed name left: %+v, want not due", row)
	}
}
