// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/rpc"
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
// refuses: from 2026-12-17 the daemon asked Nasdaq every 15 minutes for 36
// hours. The first answer ends the streak, and a later refusal starts again
// at the base retry.
func TestEarningsRefusedProviderBacksOff(t *testing.T) {
	t.Parallel()
	var refuse atomic.Bool
	var requests atomic.Int32
	refuse.Store(true)
	srv := refusingEarningsServer(t, &refuse, &requests)
	cache := newEarningsCacheCold(t.TempDir(), nil, nil)
	cache.fetchURL = srv.URL + "/api/analyst/%s/earnings-date"
	now := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	cache.clock = func() time.Time { return now }
	target := earningsRefreshTarget{Symbol: "SYNTH"}

	nextDelay := func() time.Duration {
		t.Helper()
		attempt := cache.symbols["SYNTH"].Providers[earningsNasdaqProvider].LastAttempt
		if attempt.NextAttempt == nil {
			t.Fatal("attempt has no next attempt")
		}
		return attempt.NextAttempt.Sub(attempt.CompletedAt)
	}
	advanceToNext := func() {
		attempt := cache.symbols["SYNTH"].Providers[earningsNasdaqProvider].LastAttempt
		now = *attempt.NextAttempt
	}

	want := []time.Duration{15 * time.Minute, 30 * time.Minute, time.Hour, 2 * time.Hour, 4 * time.Hour, 4 * time.Hour}
	for i, delay := range want {
		cache.refreshTarget(context.Background(), target)
		attempt := cache.symbols["SYNTH"].Providers[earningsNasdaqProvider].LastAttempt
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
	cache.refreshTarget(context.Background(), target)
	if got := cache.symbols["SYNTH"].Providers[earningsNasdaqProvider].LastAttempt.Status; got != rpc.EarningsStatusDate {
		t.Fatalf("answer recorded %q, want date", got)
	}
	if got := nextDelay(); got != earningsFreshWindow {
		t.Fatalf("answer refreshes after %s, want %s", got, earningsFreshWindow)
	}

	refuse.Store(true)
	advanceToNext()
	cache.refreshTarget(context.Background(), target)
	if got := nextDelay(); got != earningsFailureRetry {
		t.Fatalf("first refusal after an answer retries after %s, want %s", got, earningsFailureRetry)
	}
}

// The backoff reads only the stored previous attempt, so it survives a daemon
// restart and needs no new stored field.
func TestEarningsBackoffReadsStoredAttempt(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	refused := func(stage string, retryable bool, delay time.Duration) earningsProviderAttempt {
		next := at.Add(delay)
		return earningsProviderAttempt{
			Status: rpc.EarningsStatusTransportFailure, AttemptedAt: at, CompletedAt: at, NextAttempt: &next,
			LastFailure: &rpc.SourceFailure{Code: rpc.SourceFailureTransportFailed, Stage: stage, FailedAt: at, Retryable: retryable},
		}
	}
	failure := &rpc.SourceFailure{Code: rpc.SourceFailureTransportFailed, Stage: rpc.SourceFailureStageNasdaqRequest, Retryable: true}
	later := at.Add(time.Hour)
	for _, tc := range []struct {
		name     string
		previous earningsProviderAttempt
		want     time.Duration
	}{
		{"no previous attempt", earningsProviderAttempt{}, earningsFailureRetry},
		{"after one refusal", refused(rpc.SourceFailureStageNasdaqRequest, true, earningsFailureRetry), 2 * earningsFailureRetry},
		{"at the cap", refused(rpc.SourceFailureStageNasdaqRequest, true, earningsFailureRetryMax), earningsFailureRetryMax},
		{"after a non-retryable failure", refused(rpc.SourceFailureStageNasdaqRequest, false, earningsNonRetryableFailureRetry), earningsFailureRetry},
		{"after a contract-resolution retry", refused(rpc.SourceFailureStageWSHContractResolve, true, earningsContractResolutionRetry), earningsFailureRetry},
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
	cache := newEarningsCacheCold(t.TempDir(), nil, nil)
	cache.fetchURL = srv.URL + "/api/analyst/%s/earnings-date"
	start := time.Date(2026, 12, 19, 6, 0, 0, 0, time.UTC)
	now := start
	cache.clock = func() time.Time { return now }

	if row := earningsDataHealth(cache, now); row.State != "not_due" || !row.Required || row.ID != earningsHealthSourceID {
		t.Fatalf("no refresh yet: %+v, want a required not_due row", row)
	}

	cache.refreshTarget(context.Background(), earningsRefreshTarget{Symbol: "SYNTH"})
	row := earningsDataHealth(cache, now)
	if row.State != "current" || !row.ReceivedAt.Equal(start) || row.Failure != nil {
		t.Fatalf("after an answer: %+v, want current received at %s", row, start)
	}

	refuse.Store(true)
	now = start.Add(earningsFreshWindow)
	cache.refreshTarget(context.Background(), earningsRefreshTarget{Symbol: "SYNTH"})
	row = earningsDataHealth(cache, now)
	if row.State != "current" || len(row.ProblemIDs) != 0 || row.Detail == "" {
		t.Fatalf("refused within the daily cadence: %+v, want current with the refusal in the detail", row)
	}

	now = start.Add(earningsFreshWindow + earningsFailureRetry)
	cache.refreshTarget(context.Background(), earningsRefreshTarget{Symbol: "SYNTH"})
	row = earningsDataHealth(cache, now)
	if row.State != "limited" || len(row.ProblemIDs) != 1 || row.Failure == nil || row.Failure.Code != rpc.SourceFailureTransportFailed || row.NextAttempt.IsZero() {
		t.Fatalf("refused past the daily cadence: %+v, want limited with the failure and next attempt", row)
	}

	fresh := newEarningsCacheCold(t.TempDir(), nil, nil)
	fresh.fetchURL = cache.fetchURL
	fresh.clock = cache.clock
	fresh.refreshTarget(context.Background(), earningsRefreshTarget{Symbol: "SYNTH"})
	if row := earningsDataHealth(fresh, now); row.State != "unavailable" || len(row.ProblemIDs) != 1 {
		t.Fatalf("never answered: %+v, want unavailable", row)
	}
}
