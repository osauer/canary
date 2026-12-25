// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/flexstmt"
)

// One worker serves every start, its end leaves room for the next, and it
// ends with the daemon while its request is blocked.
func TestFXBackfillRunsOneWorkerAndEndsWithTheDaemon(t *testing.T) {
	t.Parallel()
	var backfill fxBackfill
	var workers sync.WaitGroup
	var launched, reads atomic.Int32
	blocked := make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	deps := fxBackfillDeps{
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
		starts.Go(func() { backfill.start(ctx, deps) })
	}
	starts.Wait()
	<-blocked
	if running, _ := backfill.progress(); !running || launched.Load() != 1 {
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
	if running, _ := backfill.progress(); running {
		t.Fatal("an ended worker still reports work")
	}
	before := reads.Load()
	backfill.start(ctx, deps)
	workers.Wait()
	if reads.Load() != before {
		t.Fatal("a backfill read statements after shutdown")
	}
}
