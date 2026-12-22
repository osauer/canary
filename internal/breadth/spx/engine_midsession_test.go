// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package spx

import (
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/marketcal"
)

// When the broker comes back mid-session with the previous day's refresh still
// owed, IBKR's daily bars end with the current day's forming bar, every
// window's last bar moves a day past the session being measured, and four
// passes of 503 reads each published nothing (coverage 0/503) until the
// session rolled. A catch-up refresh that runs while the next
// session is trading must publish the last completed session: the forming
// daily bar is not a close.
func TestEngineCatchUpDuringNextSessionPublishesCompletedSession(t *testing.T) {
	ny := marketcal.NewYork()
	now := time.Date(2026, 12, 4, 11, 0, 0, 0, ny) // Friday, mid-session
	today := time.Date(2026, 12, 4, 0, 0, 0, 0, time.UTC)
	members := []string{"A", "B", "C", "D", "E"}
	fake := &FakeBarFetcher{Bars: map[string][]Bar{}}
	for _, m := range members {
		fake.Bars[m] = makeSeries(100, 1, WindowSize+5, today) // last bar dated 2026-12-04, forming
	}
	e := newTestEngine(t, fake, frozenClock(now), members)
	if got := CompletedSessionKey(now); got != "2026-12-03" {
		t.Fatalf("target session = %s", got)
	}
	if err := e.Refresh(t.Context()); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	snap, ok := e.Get()
	if !ok {
		cov, mc := e.LastRefreshCoverage()
		t.Fatalf("no snapshot: coverage %d/%d", cov, mc)
	}
	if snap.SessionKey != "2026-12-03" || snap.Coverage != len(members) {
		t.Fatalf("snapshot session %s coverage %d", snap.SessionKey, snap.Coverage)
	}
	if e.windows["A"].LastBarAt != "2026-12-03" {
		t.Fatalf("window advanced to forming bar %s", e.windows["A"].LastBarAt)
	}
}
