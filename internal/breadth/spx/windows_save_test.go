// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package spx

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// tickingClock moves at every reading, as the daemon's clock does: two saves
// of the same windows then differ in their as_of.
func tickingClock(start time.Time) func() time.Time {
	var readings atomic.Int64
	return func() time.Time { return start.Add(time.Duration(readings.Add(1)) * time.Millisecond) }
}

func syntheticMembers(n int) []string {
	members := make([]string, n)
	for i := range members {
		members[i] = fmt.Sprintf("SYN%03d", i)
	}
	return members
}

func windowsRevision(t *testing.T, core *corestore.Store) int64 {
	t.Helper()
	revision, _, _, err := core.StateDocumentDigest(t.Context(), breadthAuthorityScope, breadthWindowsStateKind)
	if err != nil {
		t.Fatal(err)
	}
	return revision
}

// passStoppedAt starts a one-worker pass whose read number blockAt hangs until
// the pass is cancelled, and returns while it hangs. finish cancels the pass
// and waits for its end.
func passStoppedAt(t *testing.T, core *corestore.Store, start time.Time, members []string, blockAt int) (e *Engine, finish func()) {
	t.Helper()
	fetcher := &checkpointBlockingFetcher{bars: makeSeries(100, 1, WindowSize, start), blockAt: blockAt, blocked: make(chan struct{})}
	e = newStoredEngine(t, core, fetcher, Options{Clock: tickingClock(start), Workers: 1, Members: members})
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- e.Refresh(ctx) }()
	<-fetcher.blocked
	return e, func() {
		t.Helper()
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("refresh error=%v, want context cancellation", err)
		}
	}
}

var windowsSaveTestStart = time.Date(2026, 5, 18, 21, 30, 0, 0, time.UTC)

// The windows are one document of several megabytes, and each save rewrites it
// whole. A pass over the largest member list writes it at most five times, the
// last names included, and a pass that reads nothing new does not write it.
func TestAFullPassWritesTheWindowsAHandfulOfTimes(t *testing.T) {
	const maxSaves = 5
	for _, count := range []int{503, MaxMembers} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			members := syntheticMembers(count)
			fake := &FakeBarFetcher{Bars: map[string][]Bar{}}
			for _, sym := range members {
				fake.Bars[sym] = makeSeries(100, 1, WindowSize, windowsSaveTestStart)
			}
			_, core := openTestAuthority(t)
			e := newStoredEngine(t, core, fake, Options{Clock: tickingClock(windowsSaveTestStart), Members: members})
			before := windowsRevision(t, core)
			if err := e.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			after := windowsRevision(t, core)
			if saves := after - before; saves < 1 || saves > maxSaves {
				t.Errorf("a pass over %d names wrote the windows %d times, want 1 to %d", count, saves, maxSaves)
			}
			stored, err := e.store.LoadWindows()
			if err != nil || len(stored) != count {
				t.Fatalf("stored windows=%d err=%v, want all %d", len(stored), err, count)
			}
			if err := e.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			if fake.CallCount() != count {
				t.Fatalf("the second pass read %d names again", fake.CallCount()-count)
			}
			if again := windowsRevision(t, core); again != after {
				t.Errorf("a pass with nothing to read wrote the windows %d times", again-after)
			}
		})
	}
}

func TestACancelledPassKeepsEveryCompletedName(t *testing.T) {
	const completed = 137
	_, core := openTestAuthority(t)
	members := syntheticMembers(503)
	_, finish := passStoppedAt(t, core, windowsSaveTestStart, members, completed+1)
	finish()
	stored, err := (&Store{authority: core}).LoadWindows()
	if err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(stored)); !slices.Equal(got, members[:completed]) {
		t.Fatalf("stored %d names after the stop, want the %d completed", len(got), completed)
	}
}

// A second engine on the store while the first pass still hangs is a start
// after a crash: nothing the first would still save is there.
func TestARestartAfterACrashReadsOnlyTheUnsavedNames(t *testing.T) {
	const completed, mostLost = 287, 119
	_, core := openTestAuthority(t)
	members := syntheticMembers(503)
	running, finish := passStoppedAt(t, core, windowsSaveTestStart, members, completed+1)
	defer finish()

	if got := len(running.Windows()); got != 280 {
		t.Errorf("the running pass serves %d of %d completed names, want the last full ten", got, completed)
	}
	stored, err := (&Store{authority: core}).LoadWindows()
	if err != nil {
		t.Fatal(err)
	}
	if lost := completed - len(stored); lost < 0 || lost > mostLost {
		t.Fatalf("a crash after %d names loses %d, want at most %d", completed, lost, mostLost)
	}
	restarted := newStoredEngine(t, core, &FakeBarFetcher{}, Options{Clock: tickingClock(windowsSaveTestStart), Members: members})
	var planned []string
	for _, item := range restarted.planFetches(members, restarted.Windows()) {
		planned = append(planned, item.Symbol)
	}
	if !slices.Equal(planned, members[len(stored):]) {
		t.Fatalf("the restart plans %d names, want the %d that were not stored", len(planned), len(members)-len(stored))
	}
}

// Names served from memory are not read again, so a save that failed has to be
// made up for later in the pass, or by the next pass though it reads nothing.
func TestAFailedWindowsSaveIsRetried(t *testing.T) {
	bars := makeSeries(100, 1, WindowSize, windowsSaveTestStart)
	for name, tc := range map[string]struct {
		members    int
		back       int // the read at which the store works again, 0 for after the pass
		savedInRun bool
	}{
		"later in the pass": {members: 200, back: 125, savedInRun: true},
		"by the next pass":  {members: 50},
	} {
		t.Run(name, func(t *testing.T) {
			_, core := openTestAuthority(t)
			members := syntheticMembers(tc.members)
			var e *Engine
			reads, savedAtEnd := 0, 0
			e = newStoredEngine(t, core, recoveryFetcherFunc(func(context.Context, string, int) ([]Bar, error) {
				reads++
				switch reads {
				case 1:
					e.store.authority = nil
				case tc.back:
					e.store.authority = core
				case tc.members:
					stored, err := (&Store{authority: core}).LoadWindows()
					if err != nil {
						t.Error(err)
					}
					savedAtEnd = len(stored)
				}
				return slices.Clone(bars), nil
			}), Options{Clock: tickingClock(windowsSaveTestStart), Workers: 1, Members: members})
			if err := e.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			if progress, _ := e.Progress(); progress.LastFailure != RefreshFailurePersist {
				t.Errorf("last failure=%q, want %q", progress.LastFailure, RefreshFailurePersist)
			}
			if tc.savedInRun != (savedAtEnd > 0) {
				t.Errorf("%d names stored before the pass ended", savedAtEnd)
			}
			e.store.authority = core
			if err := e.Refresh(t.Context()); err != nil {
				t.Fatal(err)
			}
			if reads != tc.members {
				t.Errorf("the next pass read %d names again", reads-tc.members)
			}
			stored, err := e.store.LoadWindows()
			if err != nil || len(stored) != tc.members {
				t.Fatalf("stored windows=%d err=%v, want all %d", len(stored), err, tc.members)
			}
		})
	}
}
