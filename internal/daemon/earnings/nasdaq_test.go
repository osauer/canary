// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package earnings

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// nasdaqRefreshAgainst refreshes one name once against handler, served over
// HTTP/2 as Nasdaq serves it, and returns the stored attempt and the log.
func nasdaqRefreshAgainst(t *testing.T, timeout time.Duration, handler http.HandlerFunc) (ProviderAttempt, []string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(handler)
	srv.EnableHTTP2 = true
	srv.StartTLS()
	t.Cleanup(srv.Close)
	var lines []string
	cache := newStoredCache(t, func(format string, args ...any) { lines = append(lines, fmt.Sprintf(format, args...)) }, nil)
	cache.client = srv.Client()
	cache.client.Timeout = timeout
	cache.fetchURL = srv.URL + "/api/analyst/%s/earnings-date"
	cache.RefreshTarget(t.Context(), RefreshTarget{Symbol: "SYNTH"})
	return cache.symbols["SYNTH"].Providers[NasdaqProvider].LastAttempt, lines
}

// nasdaqFailures are the ways a Nasdaq read ends without an HTTP answer.
var nasdaqFailures = map[string]struct {
	timeout time.Duration
	handler http.HandlerFunc
	cause   string
	code    string
}{
	"reset before the answer": {fetchTimeout, func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }, "stream_reset_by_peer", rpc.SourceFailureProtocolRejected},
	"reset inside the answer": {fetchTimeout, func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `{"data":`)
		w.(http.Flusher).Flush()
		panic(http.ErrAbortHandler)
	}, "stream_reset_by_peer", rpc.SourceFailureProtocolRejected},
	"silent": {50 * time.Millisecond, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() }, "timeout", rpc.SourceFailureTimeout},
	"silent inside the answer": {200 * time.Millisecond, func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"data":`)
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}, "timeout", rpc.SourceFailureTimeout},
}

// The outcome line names a Nasdaq failure in one fixed word, never in the
// transport's own text, which carries the request URL.
func TestEarningsOutcomeLineNamesTheNasdaqFailure(t *testing.T) {
	t.Parallel()
	for name, tc := range nasdaqFailures {
		t.Run(name, func(t *testing.T) {
			_, lines := nasdaqRefreshAgainst(t, tc.timeout, tc.handler)
			if len(lines) != 1 || !strings.HasSuffix(lines[0], " cause="+tc.cause) || strings.Contains(lines[0], "http") {
				t.Fatalf("log = %q, want one line ending cause=%s", lines, tc.cause)
			}
		})
	}
}

// A reset the publisher sent is its refusal and a deadline is a timeout. Both
// stay retryable on the base wait, as every lost Nasdaq request is.
func TestNasdaqFailureCodesNameTheFailure(t *testing.T) {
	t.Parallel()
	for name, tc := range nasdaqFailures {
		t.Run(name, func(t *testing.T) {
			attempt, _ := nasdaqRefreshAgainst(t, tc.timeout, tc.handler)
			failure := attempt.LastFailure
			if attempt.Status != rpc.EarningsStatusTransportFailure || failure == nil || failure.Code != tc.code ||
				failure.Stage != rpc.SourceFailureStageNasdaqRequest || !failure.Retryable {
				t.Fatalf("attempt = %+v failure = %+v, want retryable %s", attempt, failure, tc.code)
			}
			if wait := attempt.NextAttempt.Sub(attempt.CompletedAt); wait != earningsFailureRetry {
				t.Fatalf("next attempt after %s, want %s", wait, earningsFailureRetry)
			}
		})
	}
}
