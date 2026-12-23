// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package riskcapital

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// The equity cache is committed at most once a minute; a forced write (latch,
// peak, tier, scope, events) always commits. Before 2026-12 the throttle only
// guarded the legacy file and every account read rewrote the SQLite document.
func TestRiskCapitalEquityCacheCommitsAtMostOncePerMinute(t *testing.T) {
	st, _, now := recoveryStore(t)
	revision := func() int64 {
		t.Helper()
		rev, _, ok, err := st.core.StateDocumentDigest(t.Context(), st.scopeKey, stateio.StateKindRiskCapital)
		if err != nil || !ok {
			t.Fatalf("risk capital document: ok=%v err=%v", ok, err)
		}
		return rev
	}
	st.mu.Lock()
	defer st.mu.Unlock()

	// The fixture's last observation just committed; a cache-only change
	// inside the minute is held in memory.
	start := revision()
	*now = now.Add(10 * time.Second)
	st.state.LastEquityBase = 241000
	if err := st.persistLocked(false); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != start {
		t.Fatalf("cache-only change inside the minute committed: revision %d -> %d", start, got)
	}

	// A forced write commits at once, carrying the held change.
	if err := st.persistLocked(true); err != nil {
		t.Fatal(err)
	}
	forced := revision()
	if forced != start+1 {
		t.Fatalf("forced write: revision %d, want %d", forced, start+1)
	}
	if st.committed.State.LastEquityBase != 241000 {
		t.Fatalf("forced write did not carry the held cache change: %v", st.committed.State.LastEquityBase)
	}

	// Once the minute has passed, a cache-only change commits again.
	*now = now.Add(PersistEvery + time.Second)
	st.state.LastEquityBase = 242000
	if err := st.persistLocked(false); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != forced+1 {
		t.Fatalf("cache change after the minute: revision %d, want %d", got, forced+1)
	}
}
