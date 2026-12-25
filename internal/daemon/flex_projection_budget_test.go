// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The statement check's local re-projection is local work, never an HTTP
// round trip: it once ran out of the 30-second HTTP timeout it borrowed,
// failed as projection_failed with no line in the log (the daemon logs at
// WARN, the failure at INFO) and waited the download's 30 minutes to try
// again. The projection now has the whole check's budget; a failure is a
// warning naming its class and time, and a local failure is retried on the
// check loop's own cadence.
func TestStatementProjectionHasALocalBudgetAndAFailureIsSeen(t *testing.T) {
	now := berlinTestTime(t, 2026, 11, 24, 6, 33)
	s, _ := newFlexScheduleTestServer(t, &now)
	var logs bytes.Buffer
	s.logger = NewLogger(&logs, "warn")
	s.testSeams.flexFetchOnceFn = func(context.Context, time.Time) (flexstatements.Outcome, error) {
		return flexstatements.Outcome{Path: "flex-test.xml", CoverageTo: utcDate(2026, 11, 23)}, nil
	}
	var budget time.Duration
	projection := func(ctx context.Context) error {
		if deadline, ok := ctx.Deadline(); ok {
			budget = time.Until(deadline)
		}
		return context.DeadlineExceeded
	}
	s.testSeams.flexProjectionFn = func(ctx context.Context) error { return projection(ctx) }
	if !s.startFlexFetch(t.Context(), false) {
		t.Fatal("setup: the statement check did not start")
	}
	waitFlexCheck(t, s)
	if budget <= 30*time.Second {
		t.Fatalf("the projection ran under %s, no more than the HTTP timeout %s", budget, 30*time.Second)
	}
	state := readFlexCheckState(t, s.coreStore)
	if state.LastReason != rpc.ReconReportReasonProjectionFailed || !state.LastRetryable {
		t.Fatalf("state = %+v, want a retryable projection failure", state)
	}
	if next := state.NextAttempt.Sub(now); next != flexstatements.CheckInterval {
		t.Fatalf("a local projection failure retries in %s, want the check loop's %s", next, flexstatements.CheckInterval)
	}
	line := logs.String()
	if !strings.Contains(line, "level=WARN") || !strings.Contains(line, "Flex report check failed: projection_failed") || !strings.Contains(line, "ran out of time") {
		t.Fatalf("the failure left no warning with its detail: %q", line)
	}

	// The local retry is due on the check loop's cadence, not the download's.
	now = now.Add(flexstatements.CheckInterval)
	if got := s.flexFetchStatusAt(now); got.State != rpc.ReconReportStateDue {
		t.Fatalf("status after the local retry interval = %+v, want due", got)
	}
}
