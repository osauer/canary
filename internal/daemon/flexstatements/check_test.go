// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"context"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/rpc"
)

// flexCheckFixture is a check bound to an empty store, and a run whose fetch
// blocks until its context ends.
func flexCheckFixture(t *testing.T) (*DailyCheck, CheckRun, *atomic.Int32, chan struct{}) {
	t.Helper()
	state := t.TempDir()
	if err := os.Chmod(state, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("XDG_STATE_HOME", state)
	core, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(state, "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	check := &DailyCheck{}
	if err := check.Bind(t.Context(), core); err != nil {
		t.Fatal(err)
	}
	fetches, blocked := &atomic.Int32{}, make(chan struct{})
	// Each look at the clock is an hour later, so the pause between manual
	// checks never hides a second one.
	var hours atomic.Int64
	return check, CheckRun{
		Now: func() time.Time {
			return time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC).Add(time.Duration(hours.Add(1)) * time.Hour)
		},
		Committed: func() bool { return false },
		Retained:  func(context.Context) (time.Time, bool) { return time.Time{}, false },
		Fetch: func(ctx context.Context, _ time.Time) (Outcome, error) {
			fetches.Add(1)
			close(blocked)
			<-ctx.Done()
			return Outcome{}, ctx.Err()
		},
		Project:  func(context.Context) error { t.Error("a failed fetch was projected"); return nil },
		Accepted: func() { t.Error("a failed fetch was accepted") },
		Infof:    func(string, ...any) {},
		Warnf:    func(string, ...any) {},
	}, fetches, blocked
}

func TestFlexCheckRunsOnceAndEndsWithTheDaemon(t *testing.T) {
	check, run, fetches, blocked := flexCheckFixture(t)
	var started atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if check.Start(t.Context(), context.WithoutCancel(t.Context()), true, run) {
				started.Add(1)
			}
		})
	}
	wg.Wait()
	<-blocked
	if started.Load() != 1 || !check.Busy() {
		t.Fatalf("%d checks started, busy=%v; want one running", started.Load(), check.Busy())
	}

	// Shutdown ends the check while its fetch is blocked, and none follows.
	stopped := make(chan struct{})
	go func() { check.StopAndWait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown waits for a blocked fetch")
	}
	if check.Busy() {
		t.Fatal("a stopped check is still busy")
	}
	run.Now = func() time.Time { return time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC) }
	if check.Start(t.Context(), t.Context(), false, run) || fetches.Load() != 1 {
		t.Fatalf("a check started after shutdown (%d fetches)", fetches.Load())
	}
}

// The daily statement check once asked again half an hour after IBKR's
// lockout, each request adding to the count that keeps the lockout on.
func TestFlexCheckWaitsOutALockout(t *testing.T) {
	berlin, err := time.LoadLocation(scheduleZone)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, code string
		now        time.Time
		wait       time.Duration
	}{
		{"lockout", "1025", time.Date(2026, 9, 22, 9, 0, 0, 0, berlin), 6 * time.Hour},
		{"Saturday maintenance", "1025", time.Date(2026, 9, 26, 9, 0, 0, 0, berlin), RetryAfterFail},
		{"busy", "1009", time.Date(2026, 9, 22, 9, 0, 0, 0, berlin), RetryAfterFail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			check, run, _, _ := flexCheckFixture(t)
			run.Now = func() time.Time { return tc.now }
			run.Fetch = func(context.Context, time.Time) (Outcome, error) {
				return Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonResponseInvalid, BrokerCode: tc.code, Retryable: true}
			}
			if !check.Start(t.Context(), t.Context(), true, run) {
				t.Fatal("the check did not start")
			}
			check.wg.Wait()
			if got := check.state.NextAttempt.Sub(tc.now); got != tc.wait {
				t.Fatalf("next attempt after %s, want %s", got, tc.wait)
			}
		})
	}
}
