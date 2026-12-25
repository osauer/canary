// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxcontrib

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// One worker serves every start, its end leaves room for the next, and it
// ends with the daemon while its request is blocked.
func TestFXBackfillRunsOneWorkerAndEndsWithTheDaemon(t *testing.T) {
	t.Parallel()
	var backfill Backfill
	var workers sync.WaitGroup
	var launched, reads atomic.Int32
	blocked := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deps := BackfillDeps{
		Go:         func(work func()) { launched.Add(1); workers.Go(work) },
		Now:        func() time.Time { return time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC) },
		Query:      func() string { return "query" },
		Statements: func(context.Context) ([]flexstmt.Statement, error) { reads.Add(1); return nil, nil },
		Refresh:    func(context.Context) error { return nil },
		Fetch: func(ctx context.Context, _, _ time.Time) error {
			close(blocked)
			<-ctx.Done()
			return ctx.Err()
		},
		Warnf:  func(string, ...any) {},
		Debugf: func(string, ...any) {},
	}
	var starts sync.WaitGroup
	for range 16 {
		starts.Go(func() { backfill.Start(ctx, deps) })
	}
	starts.Wait()
	<-blocked
	if running, _ := backfill.Progress(); !running || launched.Load() != 1 {
		t.Fatalf("running=%v after %d launches, want one worker", running, launched.Load())
	}

	cancel()
	stopped := make(chan struct{})
	go func() { workers.Wait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown waits for a blocked request")
	}
	if running, _ := backfill.Progress(); running {
		t.Fatal("an ended worker still reports work")
	}
	before := reads.Load()
	backfill.Start(ctx, deps)
	workers.Wait()
	if reads.Load() != before {
		t.Fatal("a backfill read statements after shutdown")
	}
}

// The FX backfill spaces its retries while one failure lasts and warns when
// it starts, when its reason changes and when it recovers, never on every
// attempt: one Flex outage wrote 870 identical warnings a minute apart.
func TestFXBackfillBacksOffAndWarnsOnChange(t *testing.T) {
	var b retryBackoff
	var delays []time.Duration
	warned := 0
	for range 8 {
		d, changed := b.fail("backfill_network_unavailable")
		delays = append(delays, d)
		if changed {
			warned++
		}
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, flexstatements.RetryAfterFail, flexstatements.RetryAfterFail, flexstatements.RetryAfterFail}
	for i := range want {
		if delays[i] != want[i] {
			t.Fatalf("retry delays %v, want %v", delays, want)
		}
	}
	if warned != 1 {
		t.Fatalf("one outage warned %d times, want once", warned)
	}
	if d, changed := b.fail("backfill_response_invalid"); !changed || d != time.Minute {
		t.Fatalf("a new reason: delay %s changed %v, want a minute and a warning", d, changed)
	}
	if n, reason := b.succeed(); n != 1 || reason != "backfill_response_invalid" {
		t.Fatalf("recovery = %d %q", n, reason)
	}
	if d, changed := b.fail("backfill_network_unavailable"); !changed || d != time.Minute {
		t.Fatalf("after recovery: delay %s changed %v, want a fresh start", d, changed)
	}
}

// A day whose own single-day report cannot be used is not requested again by
// the automatic backfill, nor are its neighbours on its account: the broker
// sends the same content, and only a restart-scoped list ended the loop
// (nine days were requested at every daemon start). The owner's backfill
// still retries them, and a day that lacks a report or whose figure a newer
// generation can cure is still requested.
func TestFXBackfillLeavesUnusableReportsToTheOwner(t *testing.T) {
	now := time.Date(2026, 1, 9, 12, 0, 0, 0, time.UTC)
	dates := []string{"2025-12-31", "2026-01-01", "2026-01-02", "2026-01-05", "2026-01-06", "2026-01-07", "2026-01-08"}
	fixture := func() []flexstmt.Statement {
		rows := []flexstmt.Statement{}
		equity := []flexstmt.EquityRow{}
		for i, d := range dates {
			day, _ := time.Parse(time.DateOnly, d)
			f := testSnapshot(d, "2025-12-30", 1000, 0, .9)
			if i > 0 {
				f.PreviousDay = dates[i-1]
			}
			if d == "2026-01-05" || d == "2026-01-06" {
				f.Reason = "unsupported_native_nav_component"
			}
			rows = append(rows, flexstmt.Statement{FromDate: day, ToDate: day, WhenGenerated: now, FX: f})
			equity = append(equity, flexstmt.EquityRow{ReportDate: day, TotalBase: 1000})
		}
		return append(rows, flexstmt.Statement{FromDate: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), ToDate: time.Date(2026, 1, 8, 0, 0, 0, 0, time.UTC), WhenGenerated: now, Equity: equity})
	}
	pick := func(rows []flexstmt.Statement, attempted map[string]bool, owner bool) []string {
		return backfillDates(rows, Build(rows, now), attempted, owner)
	}
	rows := fixture()
	result := Build(rows, now)
	for _, d := range result.Days {
		if failing := d.Day >= "2026-01-05" && d.Day <= "2026-01-07"; failing != (d.Contribution == nil) {
			t.Fatalf("fixture: %s contribution=%v reason=%q", d.Day, d.Contribution, d.Reason)
		}
	}
	if got := pick(rows, map[string]bool{}, false); len(got) != 0 {
		t.Fatalf("automatic backfill requests %v again; no refetch can cure an unusable report", got)
	}
	if got := pick(fixture(), map[string]bool{}, true); !slices.Equal(got, []string{"2026-01-06", "2026-01-05"}) {
		t.Fatalf("owner backfill requests %v, want the two unusable days", got)
	}
	if got := pick(fixture(), map[string]bool{"2026-01-06": true}, true); !slices.Equal(got, []string{"2026-01-05"}) {
		t.Fatalf("owner backfill after one attempt requests %v", got)
	}

	// The opening day of an unusable day has no report yet: requested once.
	rows = fixture()
	rows = append(rows[:2], rows[3:]...) // drop the 2026-01-02 report
	if got := pick(rows, map[string]bool{}, false); !slices.Equal(got, []string{"2026-01-02"}) {
		t.Fatalf("missing report beside unusable days: requests %v, want 2026-01-02", got)
	}

	// A restated NAV on a day with a readable report is cured by a newer
	// generation: still requested, with its opening day.
	rows = fixture()
	rows[7].Equity[6].TotalBase++
	if got := pick(rows, map[string]bool{}, false); !slices.Equal(got, []string{"2026-01-08", "2026-01-07"}) {
		t.Fatalf("restated NAV: requests %v, want 2026-01-08 and its opening day", got)
	}
}

// A blocked store is a real failure: the redacted projection failure keeps
// the block in its text and its chain, so it warns (or joins an open
// authority incident) instead of reading as a catch-all.
func TestFXProjectionFailureKeepsStoreBlockVisible(t *testing.T) {
	err := projectionFailure(fmt.Errorf("replace statement projection: %w", corestore.ErrBlocked))
	failure, ok := errors.AsType[*flexfetch.Failure](err)
	if !ok || failure.Reason != rpc.ReconReportReasonProjectionFailed || !errors.Is(err, corestore.ErrBlocked) ||
		err.Error() != "statement projection refresh failed: corestore: health is blocked" {
		t.Fatalf("blocked projection failure=%v", err)
	}
	if projectionFailure(nil) != nil {
		t.Fatal("successful refresh reported a failure")
	}
}

// Each request with a dead token is a failed attempt at IBKR, which then
// refuses every Flex request, a new token's included. The backfill once
// repeated an expired token every half hour.
func TestFXBackfillStopsWhereNoRetryCanHelp(t *testing.T) {
	const delay = time.Minute
	for _, tc := range []struct {
		code   string
		parked bool
		wait   time.Duration
	}{
		{"1011", true, 0}, {"1012", true, 0}, {"1013", true, 0}, {"1015", true, 0},
		{"1025", false, flexfetch.LockoutWait},
		{"1009", false, delay}, {"1018", false, delay}, {"1021", false, delay},
	} {
		// Which codes a retry can cure is flexstatements.TestFlexEnvelopeFailureRecognizesCurrentV3Codes.
		failure := &flexfetch.Failure{BrokerCode: tc.code, Retryable: !tc.parked}
		if parked, wait := failureWait(failure, delay); parked != tc.parked || wait != tc.wait {
			t.Errorf("code %s: parked %v, wait %s; want %v, %s", tc.code, parked, wait, tc.parked, tc.wait)
		}
	}
	if parked, wait := failureWait(flexstatements.ErrInventoryChanged, delay); parked || wait != delay {
		t.Errorf("a local read failure: parked %v, wait %s", parked, wait)
	}
}
