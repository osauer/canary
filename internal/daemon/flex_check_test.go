// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// The lane belongs to one request until its report has been judged or kept.
func TestFlexLaneServesOneRequestAtATime(t *testing.T) {
	t.Parallel()
	var lane flexLane
	var inside atomic.Int32
	enter := func() {
		if inside.Add(1) != 1 {
			t.Error("two requests share the lane")
		}
		time.Sleep(time.Millisecond)
		inside.Add(-1)
	}
	refused := errors.New("refused")
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Go(func() {
			err := lane.report(t.Context(), flexQuery{Broker: func(context.Context, time.Time, time.Time, int, string, string) ([]byte, error) {
				enter()
				if i%4 == 0 {
					return nil, refused // a failed request leaves the lane too
				}
				return []byte("report"), nil
			}}, func(raw []byte) error {
				enter()
				if string(raw) != "report" {
					t.Errorf("report = %q", raw)
				}
				return nil
			})
			if failed := err != nil; failed != (i%4 == 0) {
				t.Errorf("request %d: %v", i, err)
			}
		})
	}
	wg.Wait()
}

// flexCheckFixture is a check bound to an empty store, and a run whose fetch
// blocks until its context ends.
func flexCheckFixture(t *testing.T) (*flexFetchState, flexCheckRun, *atomic.Int32, chan struct{}) {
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
	check := &flexFetchState{}
	if err := check.bindCore(t.Context(), core); err != nil {
		t.Fatal(err)
	}
	fetches, blocked := &atomic.Int32{}, make(chan struct{})
	// Each look at the clock is an hour later, so the pause between manual
	// checks never hides a second one.
	var hours atomic.Int64
	return check, flexCheckRun{
		Now: func() time.Time {
			return time.Date(2026, 9, 22, 12, 0, 0, 0, time.UTC).Add(time.Duration(hours.Add(1)) * time.Hour)
		},
		Committed: func() bool { return false },
		Retained:  func(context.Context) (time.Time, bool) { return time.Time{}, false },
		Fetch: func(ctx context.Context, _ time.Time) (flexFetchOutcome, error) {
			fetches.Add(1)
			close(blocked)
			<-ctx.Done()
			return flexFetchOutcome{}, ctx.Err()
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
			if check.start(t.Context(), context.WithoutCancel(t.Context()), true, run) {
				started.Add(1)
			}
		})
	}
	wg.Wait()
	<-blocked
	if started.Load() != 1 || !check.isBusy() {
		t.Fatalf("%d checks started, busy=%v; want one running", started.Load(), check.isBusy())
	}

	// Shutdown ends the check while its fetch is blocked, and none follows.
	stopped := make(chan struct{})
	go func() { check.stopAndWait(); close(stopped) }()
	select {
	case <-stopped:
	case <-time.After(10 * time.Second):
		t.Fatal("shutdown waits for a blocked fetch")
	}
	if check.isBusy() {
		t.Fatal("a stopped check is still busy")
	}
	run.Now = func() time.Time { return time.Date(2026, 9, 23, 12, 0, 0, 0, time.UTC) }
	if check.start(t.Context(), t.Context(), false, run) || fetches.Load() != 1 {
		t.Fatalf("a check started after shutdown (%d fetches)", fetches.Load())
	}
}
