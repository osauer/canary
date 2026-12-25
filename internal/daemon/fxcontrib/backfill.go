// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxcontrib

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// ErrAuthorityChanged: the authority moved during the read. The backfill
// worker tells it and flexstatements.ErrInventoryChanged apart from other read
// failures.
var ErrAuthorityChanged = errors.New("reporting_authority_changed")

// Backfill fetches the daily statements the year's attribution lacks. Its
// zero value is ready; at most one worker runs.
type Backfill struct {
	mu sync.Mutex
	// working is true while a worker exists, running while it has days left
	// to fetch.
	working, running bool
	wake             chan struct{}
	reason           string
}

// BackfillDeps is what the backfill worker needs from the daemon.
type BackfillDeps struct {
	// Go runs the worker on a wait group the daemon drains at shutdown.
	Go  func(func())
	Now func() time.Time
	// Query is the fingerprint of the configured Flex query.
	Query func() string
	// Statements reads the accepted statements of the current account.
	Statements func(ctx context.Context) ([]flexstmt.Statement, error)
	// Refresh brings the store's view up to the retained files.
	Refresh func(ctx context.Context) error
	// Fetch retains the statement of one inclusive date range.
	Fetch         func(ctx context.Context, from, to time.Time) error
	Warnf, Debugf func(format string, args ...any)
}

// Progress reports whether the worker still has days to fetch and why its
// last attempt failed.
func (b *Backfill) Progress() (running bool, reason string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running, b.reason
}

// The worker resumes from accepted daily statements. It shares the existing
// Flex request lane with ten seconds between SendRequests (at most six/minute).
// A read never starts a job; startup and the owner's CLI backfill do. Only
// the owner's backfill asks again for a day whose own report cannot be used.
func (b *Backfill) Start(ctx context.Context, d BackfillDeps) {
	b.mu.Lock()
	if b.working {
		select {
		case b.wake <- struct{}{}:
		default:
		}
		b.mu.Unlock()
		return
	}
	b.working = true
	b.running = true
	b.wake = make(chan struct{}, 1)
	wake := b.wake
	b.reason = ""
	b.mu.Unlock()
	d.Go(func() {
		attempted := map[string]bool{}
		// Set by the owner's backfill, until that round has nothing left.
		retryUnusable := false
		activeQuery := ""
		var backoff retryBackoff
		defer func() { b.mu.Lock(); b.running = false; b.working = false; b.mu.Unlock() }()
		for ctx.Err() == nil {
			delay := time.Duration(0)
			parked := false
			attemptedDay := ""
			query := d.Query()
			if query != activeQuery {
				attempted = map[string]bool{}
				activeQuery = query
			}
			rows, err := d.Statements(ctx)
			if errors.Is(err, flexstatements.ErrInventoryChanged) || errors.Is(err, ErrAuthorityChanged) {
				// The daily Flex check saves its report under the shared lane and
				// refreshes the projection only after leaving it, so a read in
				// between sees files the projection does not list yet. Reconcile
				// (a no-op when current) and read once more; a mismatch that
				// survives fails like any other read.
				if err = projectionFailure(d.Refresh(ctx)); err == nil {
					rows, err = d.Statements(ctx)
				}
			}
			if err == nil {
				now := d.Now()
				latest := flexstatements.LatestCompletedDate(now)
				from := time.Date(now.Year(), 1, 1, 0, 0, 0, 0, time.UTC)
				seedFrom, seedTo, seeded := nextSeed(rows, from, latest.Format(time.DateOnly))
				if !seeded {
					err = d.Fetch(ctx, seedFrom, seedTo)
				} else {
					dates := backfillDates(rows, Build(rows, now), attempted, retryUnusable)
					b.mu.Lock()
					b.running = len(dates) > 0
					b.mu.Unlock()
					if len(dates) == 0 {
						delay = time.Minute
						retryUnusable = false
					} else {
						attemptedDay = dates[0]
						attempted[dates[0]] = true
						day, _ := time.Parse(time.DateOnly, dates[0])
						err = d.Fetch(ctx, day, day)
					}
				}
				if err == nil {
					err = projectionFailure(d.Refresh(ctx))
				}
			}
			b.mu.Lock()
			if err != nil {
				if attemptedDay != "" {
					delete(attempted, attemptedDay)
				}
				b.reason = "backfill_fetch_or_acceptance_failed"
				if failure, ok := errors.AsType[*flexfetch.Failure](err); ok {
					b.reason = "backfill_" + failure.Reason
				}
				// err is a read code, a redacted Flex failure, a redacted
				// projection failure or a context error: no broker values.
				var changed bool
				delay, changed = backoff.fail(b.reason)
				parked, delay = failureWait(err, delay)
				if parked {
					d.Warnf("FX backfill: %s: %v; stopped until the reporting setup is fixed or the daemon restarts", b.reason, err)
				} else if changed {
					d.Warnf("FX backfill: %s: %v; retrying in %s, then less often while it lasts", b.reason, err, delay)
				} else {
					d.Debugf("FX backfill: %s: %v (failure %d; next in %s)", b.reason, err, backoff.failures, delay)
				}
			} else {
				if failures, reason := backoff.succeed(); failures > 0 {
					d.Warnf("FX backfill: recovered after %d failed attempts (%s)", failures, reason)
				}
				b.reason = ""
			}
			b.mu.Unlock()
			timer := time.NewTimer(delay)
			due := timer.C
			if parked {
				timer.Stop()
				due = nil
			}
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-due:
			case <-wake:
				timer.Stop()
				attempted = map[string]bool{}
				retryUnusable = true
				backoff.failures = 0
			}
		}
	})
}

// backfillDates lists the days whose single-day report the worker should
// request next, lending days first, then newest first. A day is requested
// when it has no report, or when its figure fails for a reason between
// reports that a newer generation can cure (a restated NAV, a boundary that
// does not meet). A day whose own newest report was read and cannot be used
// is requested only with retryUnusable, and neither that day nor its
// neighbours are requested on its account: the broker sends the same content
// again. Without that, a dividend accrual the attribution does not support
// had nine days requested at every daemon start, one more each trading day.
func backfillDates(rows []flexstmt.Statement, result rpc.FXResult, attempted map[string]bool, retryUnusable bool) []string {
	lending := map[string]bool{}
	for _, st := range rows {
		if st.FX != nil {
			for _, day := range st.FX.LendingDays {
				lending[day] = true
			}
		}
	}
	complete := map[string]bool{}
	unusable := map[string]string{}
	selected := map[string]bool{}
	sort.SliceStable(rows, func(i, j int) bool { return rows[i].WhenGenerated.After(rows[j].WhenGenerated) })
	for _, st := range rows {
		if st.FX != nil && st.FX.SingleDay && !selected[st.FX.Day] {
			selected[st.FX.Day] = true
			complete[st.FX.Day] = st.FX.Reason == ""
			unusable[st.FX.Day] = st.FX.Reason
		}
	}
	required := map[string]bool{}
	for _, d := range result.Days {
		if d.Contribution != nil {
			continue
		}
		required[d.Day] = true
		if d.PreviousDay != "" {
			required[d.PreviousDay] = true
		}
		if d.Reason == "daily_snapshot_missing" || d.Reason == "opening_snapshot_missing" {
			continue
		}
		if own, opening := unusable[d.Day], unusable[d.PreviousDay]; own != "" && d.Reason == own || opening != "" && d.Reason == "opening_"+opening {
			continue
		}
		complete[d.Day] = false
		complete[d.PreviousDay] = false
	}
	dates := []string{}
	for day := range required {
		if !complete[day] && !attempted[day] && (retryUnusable || unusable[day] == "") {
			dates = append(dates, day)
		}
	}
	sort.Slice(dates, func(i, j int) bool {
		if lending[dates[i]] != lending[dates[j]] {
			return lending[dates[i]]
		}
		return dates[i] > dates[j]
	})
	return dates
}

// retryBackoff spaces the FX backfill's retries while one failure lasts: a
// minute after the first, doubling to the Flex check's own retry interval
// (flexstatements.RetryAfterFail). The worker warns when the failure starts or its
// reason changes and once when it recovers, never on every attempt
// (an outage of the Flex service once wrote 870 identical warnings a minute
// apart). A wake (the owner's backfill) retries at once and starts
// the spacing again.
type retryBackoff struct {
	failures int
	reason   string
}

// fail records one failed attempt and returns the delay before the next and
// whether the failure is new or its reason changed.
func (b *retryBackoff) fail(reason string) (time.Duration, bool) {
	changed := b.failures == 0 || reason != b.reason
	if reason != b.reason {
		b.failures = 0
	}
	b.reason = reason
	b.failures++
	delay := time.Minute << min(b.failures-1, 10)
	return min(delay, flexstatements.RetryAfterFail), changed
}

// succeed ends a failure, returning how many attempts it lasted and its
// last reason; zero when none was running.
func (b *retryBackoff) succeed() (int, string) {
	failures, reason := b.failures, b.reason
	b.failures, b.reason = 0, ""
	return failures, reason
}

// failureWait adjusts the backfill's wait after one failure. A failure no
// retry can cure (an expired or invalid token, a service switched off) parks
// the worker until the owner's backfill or a daemon restart, which a new token
// brings: every further request counts as a failed attempt at IBKR, which
// then locks the account's Flex service, for a new token too.
func failureWait(err error, delay time.Duration) (parked bool, wait time.Duration) {
	failure, ok := errors.AsType[*flexfetch.Failure](err)
	switch {
	case !ok:
		return false, delay
	case !failure.Retryable:
		return true, 0
	case failure.BrokerCode == flexfetch.CodeTooManyFailures:
		return false, max(delay, flexfetch.LockoutWait)
	}
	return false, delay
}

// projectionFailure names a failed projection refresh without its text: a
// retained-statement parse error can quote broker values. A store block keeps
// its cause, so the warning says so and joins an open authority incident.
func projectionFailure(err error) error {
	if err == nil {
		return nil
	}
	failure := &flexfetch.Failure{Reason: rpc.ReconReportReasonProjectionFailed, Retryable: true, Detail: "statement projection refresh failed"}
	if errors.Is(err, corestore.ErrBlocked) {
		return fmt.Errorf("%w: %w", failure, corestore.ErrBlocked)
	}
	return failure
}
