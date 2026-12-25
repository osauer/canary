// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

type setupEvaluation struct {
	result *rpc.SetupResult
	err    error
}

func goEvaluateSetup(ctx context.Context, s *Server, symbol string) <-chan setupEvaluation {
	out := make(chan setupEvaluation, 1)
	go func() {
		r, err := evaluateSetupForTest(ctx, s, symbol, 0, time.Time{})
		out <- setupEvaluation{r, err}
	}()
	return out
}

func TestSetupCachedProfileDoesNotWaitForColdAcquisition(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 17, 0, 0, ny)}
	src := newFakeSetupSource()
	s := setupTestServer(src, clock)
	if r := mustEvaluateSetup(t, s, "AAA", time.Time{}); r.State != "watching" {
		t.Fatalf("warm-up evaluation: %+v", r)
	}
	baseline, current := src.reads("AAA")
	if baseline != 1 || current != 1 {
		t.Fatalf("cold acquisition reads baseline=%d current=%d", baseline, current)
	}
	// BBB's cold acquisition holds the serializing gate while its broker read
	// is outstanding.
	release := src.holdSymbol("BBB")
	defer release()
	cold := goEvaluateSetup(t.Context(), s, "BBB")
	within(t, src.entered, "BBB's cold read")
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	r, err := evaluateSetupForTest(ctx, s, "AAA", 0, time.Time{})
	if err != nil || r.State != "watching" || r.BaselineSessions != 20 {
		t.Fatalf("cached profile waited behind a cold acquisition: %+v %v", r, err)
	}
	// Same bar: the retained current-session read answers too.
	if baseline, current = src.reads("AAA"); baseline != 1 || current != 1 {
		t.Fatalf("cached profile re-read history: baseline=%d current=%d", baseline, current)
	}
	release()
	if got := within(t, cold, "BBB's evaluation"); got.err != nil || got.result.State != "watching" {
		t.Fatalf("cold acquisition: %+v %v", got.result, got.err)
	}
}

func TestSetupColdAcquisitionRechecksCacheAfterGate(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 17, 0, 0, ny)}
	src := newFakeSetupSource()
	s := setupTestServer(src, clock)
	waiting := make(chan struct{}, 1)
	s.setups.setupProfiles.OnGateWaitForTest(func() { waiting <- struct{}{} })
	release := src.holdSymbol("AAA")
	defer release()
	first := goEvaluateSetup(t.Context(), s, "AAA")
	within(t, src.entered, "the first cold read")
	second := goEvaluateSetup(t.Context(), s, "AAA")
	within(t, waiting, "the second request at the gate")
	release()
	for _, ch := range []<-chan setupEvaluation{first, second} {
		if got := within(t, ch, "an evaluation"); got.err != nil || got.result.State != "watching" {
			t.Fatalf("evaluation: %+v %v", got.result, got.err)
		}
	}
	// The waiter found the profile its predecessor stored instead of
	// collecting the same twenty sessions again, and shared its current read.
	if baseline, current := src.reads("AAA"); baseline != 1 || current != 1 {
		t.Fatalf("duplicate cold acquisition: baseline=%d current=%d", baseline, current)
	}
}

func setupResultJSONWithoutBaselineClock(t *testing.T, r *rpc.SetupResult) string {
	t.Helper()
	c := *r
	c.BaselineObservedAt, c.InputHash = time.Time{}, ""
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestSetupProfileRollsForwardInsteadOfRebuilding(t *testing.T) {
	ny := setupNY(t)
	day1 := time.Date(2026, 9, 30, 10, 17, 0, 0, ny)
	clock := &setupTestClock{t: day1}
	src := newFakeSetupSource()
	s := setupTestServer(src, clock)
	if r := mustEvaluateSetup(t, s, "AAA", time.Time{}); r.State != "watching" || !r.BaselineObservedAt.Equal(day1) {
		t.Fatalf("day 1: %+v", r)
	}
	// A stock never read before costs one broker request for its whole window.
	// It once cost five, each queued behind the daemon's other history reads,
	// and the first evaluation ran out of time.
	if reads := src.baselineReads("AAA"); len(reads) != 1 {
		t.Fatalf("cold window used %d reads", len(reads))
	}

	// The next session needs Sep 2..Sep 30; nineteen are held, so only Sep 30
	// is read and Sep 1 leaves the window.
	day2 := time.Date(2026, 10, 1, 10, 17, 0, 0, ny)
	clock.set(day2)
	spike := time.Date(2026, 10, 1, 10, 5, 0, 0, ny)
	src.setVolume(spike, 1000)
	r := mustEvaluateSetup(t, s, "AAA", time.Time{})
	reads := src.baselineReads("AAA")
	if len(reads) != 2 || !reads[1].start.Equal(time.Date(2026, 9, 30, 9, 30, 0, 0, ny)) || !reads[1].end.Equal(time.Date(2026, 9, 30, 16, 0, 0, 0, ny)) {
		t.Fatalf("roll-forward reads: %+v", reads)
	}
	if r.State != "confirmed" || len(r.Baseline) != 20 || r.Baseline[0].Date != "2026-09-02" || r.Baseline[19].Date != "2026-09-30" {
		t.Fatalf("rolled window: %+v", r)
	}
	// Nineteen sessions were read on day 1, so the baseline clock stays there.
	if !r.BaselineObservedAt.Equal(day1) {
		t.Fatalf("baseline clock %s, want oldest acquisition %s", r.BaselineObservedAt, day1)
	}
	// The evaluator receives exactly the evidence a full rebuild would read.
	fresh := newFakeSetupSource()
	fresh.setVolume(spike, 1000)
	cold := mustEvaluateSetup(t, setupTestServer(fresh, clock), "AAA", time.Time{})
	if got, want := setupResultJSONWithoutBaselineClock(t, r), setupResultJSONWithoutBaselineClock(t, cold); got != want {
		t.Fatalf("rolled evaluation differs from rebuild:\n%s\n%s", got, want)
	}

	// After a long weekend the two missing sessions share one read.
	clock.set(time.Date(2026, 10, 5, 10, 17, 0, 0, ny))
	if r = mustEvaluateSetup(t, s, "AAA", time.Time{}); r.State != "watching" {
		t.Fatalf("after weekend: %+v", r)
	}
	reads = src.baselineReads("AAA")
	if len(reads) != 3 || !reads[2].start.Equal(time.Date(2026, 10, 1, 9, 30, 0, 0, ny)) || !reads[2].end.Equal(time.Date(2026, 10, 2, 16, 0, 0, 0, ny)) {
		t.Fatalf("weekend roll reads: %+v", reads)
	}
	for _, row := range s.setups.setupProfiles.HeldForTest() {
		if len(row.Dates) != 20 {
			t.Fatalf("row kept %d sessions outside the window", len(row.Dates)-20)
		}
		if slices.Contains(row.Dates, "2026-09-02") {
			t.Fatal("session outside the window was retained")
		}
	}
}

func TestSetupReplayKeepsItsOwnProfile(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 17, 0, 0, ny)}
	src := newFakeSetupSource()
	s := setupTestServer(src, clock)
	mustEvaluateSetup(t, s, "AAA", time.Time{})
	// A same-session replay has the live window and reads no history.
	if r := mustEvaluateSetup(t, s, "AAA", time.Date(2026, 9, 30, 10, 5, 0, 0, ny)); r.EvidenceKind != "historical_reconstruction" || r.State != "watching" {
		t.Fatalf("same-session replay: %+v", r)
	}
	if reads := src.baselineReads("AAA"); len(reads) != 1 {
		t.Fatalf("same-session replay re-read the baseline: %d", len(reads))
	}
	// A replay on another session builds its own window and leaves the live
	// window intact; repeating it reuses the replay window.
	past := time.Date(2026, 9, 15, 10, 17, 0, 0, ny)
	var afterReplay int
	for i := range 2 {
		if r := mustEvaluateSetup(t, s, "AAA", past); r.State != "watching" || r.SessionDate != "2026-09-15" {
			t.Fatalf("replay: %+v", r)
		}
		baseline, _ := src.reads("AAA")
		if i == 0 && baseline != 2 {
			t.Fatalf("replay window used %d reads", baseline-1)
		}
		if i == 1 && baseline != afterReplay {
			t.Fatalf("repeated replay re-read %d sessions", baseline-afterReplay)
		}
		afterReplay = baseline
	}
	mustEvaluateSetup(t, s, "AAA", time.Time{})
	if baseline, _ := src.reads("AAA"); baseline != afterReplay {
		t.Fatalf("live window was rebuilt after a replay: %d reads", baseline-afterReplay)
	}
}

func TestSetupIncompleteWindowKeepsCompleteSessions(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 17, 0, 0, ny)}
	src := newFakeSetupSource()
	src.setGap("2026-09-16", true)
	s := setupTestServer(src, clock)
	r := mustEvaluateSetup(t, s, "AAA", time.Time{})
	if r.State != "unavailable" || len(r.Reasons) != 1 || r.Reasons[0] != "baseline_history_unavailable: baseline_bars_incomplete (retry after 10:32)" {
		t.Fatalf("incomplete window: %+v", r.Reasons)
	}
	src.setGap("2026-09-16", false)
	clock.set(time.Date(2026, 9, 30, 10, 32, 0, 0, ny))
	if r = mustEvaluateSetup(t, s, "AAA", time.Time{}); r.State != "watching" {
		t.Fatalf("after repair: %+v", r)
	}
	// Only the incomplete session is read again.
	reads := src.baselineReads("AAA")
	if len(reads) != 2 || !reads[1].start.Equal(time.Date(2026, 9, 16, 9, 30, 0, 0, ny)) || !reads[1].end.Equal(time.Date(2026, 9, 16, 16, 0, 0, 0, ny)) {
		t.Fatalf("repair reads: %+v", reads)
	}
}

func TestSetupBaselineMissIsRememberedForFifteenMinutes(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 17, 30, 0, ny)}
	src := newFakeSetupSource()
	src.setGap("2026-09-16", true)
	src.setFail("BBB", errors.New("historical data farm returned no data"))
	s := setupTestServer(src, clock)
	reason := func(symbol string) string {
		t.Helper()
		r := mustEvaluateSetup(t, s, symbol, time.Time{})
		if r.State != "unavailable" || len(r.Reasons) != 1 {
			return r.State
		}
		return r.Reasons[0]
	}
	const incomplete = "baseline_history_unavailable: baseline_bars_incomplete (retry after 10:33)"
	const failed = "baseline_history_unavailable: historical data farm returned no data (retry after 10:33)"
	if got := reason("AAA"); got != incomplete {
		t.Fatalf("incomplete window: %s", got)
	}
	if got := reason("BBB"); got != failed {
		t.Fatalf("failed read: %s", got)
	}
	aaa, _ := src.reads("AAA")
	bbb, _ := src.reads("BBB")
	// Within fifteen minutes the remembered reason answers without a read,
	// even after the history was repaired.
	src.setGap("2026-09-16", false)
	src.setFail("BBB", nil)
	for _, at := range []time.Time{time.Date(2026, 9, 30, 10, 20, 0, 0, ny), time.Date(2026, 9, 30, 10, 32, 29, 0, ny)} {
		clock.set(at)
		if got := reason("AAA"); got != incomplete {
			t.Fatalf("remembered incomplete window: %s", got)
		}
		if got := reason("BBB"); got != failed {
			t.Fatalf("remembered failed read: %s", got)
		}
	}
	if a, _ := src.reads("AAA"); a != aaa {
		t.Fatalf("memo re-read AAA %d times", a-aaa)
	}
	if b, _ := src.reads("BBB"); b != bbb {
		t.Fatalf("memo re-read BBB %d times", b-bbb)
	}
	// After expiry the next evaluation reads again: only the incomplete
	// session for AAA, the whole window for BBB.
	clock.set(time.Date(2026, 9, 30, 10, 32, 30, 0, ny))
	if got := reason("AAA"); got != "watching" {
		t.Fatalf("retry after expiry: %s", got)
	}
	if got := reason("BBB"); got != "watching" {
		t.Fatalf("retry after expiry: %s", got)
	}
	if a, _ := src.reads("AAA"); a != aaa+1 {
		t.Fatalf("AAA retry used %d reads", a-aaa)
	}
}

func TestSetupBaselineMissIgnoresCancellationAndReconnect(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 17, 0, 0, ny)}
	src := newFakeSetupSource()
	s := setupTestServer(src, clock)
	release := src.holdSymbol("AAA")
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan setupEvaluation, 1)
	go func() {
		r, err := evaluateSetupForTest(ctx, s, "AAA", 0, time.Time{})
		done <- setupEvaluation{r, err}
	}()
	within(t, src.entered, "the read")
	cancel()
	got := within(t, done, "the cancelled evaluation")
	release()
	if got.err != nil || got.result.State != "unavailable" || got.result.Reasons[0] != "baseline_history_unavailable: context canceled" {
		t.Fatalf("cancelled read: %+v %v", got.result, got.err)
	}
	if r := mustEvaluateSetup(t, s, "AAA", time.Time{}); r.State != "watching" {
		t.Fatalf("a cancelled caller blocked the next read: %+v", r.Reasons)
	}

	// A read cut off by a broker reconnect is not a verdict on the history.
	src.setFail("BBB", errors.New("broker session changed during setup history"))
	src.mu.Lock()
	src.stale = true
	src.mu.Unlock()
	if r := mustEvaluateSetup(t, s, "BBB", time.Time{}); r.Reasons[0] != "baseline_history_unavailable: broker session changed during setup history" {
		t.Fatalf("reconnect: %+v", r.Reasons)
	}
	src.setFail("BBB", nil)
	src.mu.Lock()
	src.stale = false
	src.mu.Unlock()
	if r := mustEvaluateSetup(t, s, "BBB", time.Time{}); r.State != "watching" {
		t.Fatalf("a reconnect blocked the next read: %+v", r.Reasons)
	}
}

// setupRowSessions maps each cached row's symbol (with an @date suffix for
// replay rows) to the latest session it served.
func setupRowSessions(t *testing.T, s *Server) map[string]string {
	t.Helper()
	out := map[string]string{}
	for key, row := range s.setups.setupProfiles.HeldForTest() {
		raw, suffix, _ := strings.Cut(key, "}@")
		if suffix != "" {
			raw += "}"
			suffix = "@" + suffix
		}
		var c rpc.ContractParams
		if err := json.Unmarshal([]byte(raw), &c); err != nil {
			t.Fatal(err)
		}
		out[c.Symbol+suffix] = row.Session
	}
	return out
}

func TestSetupReplaysAndOneOffNamesKeepWatchedProfiles(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 17, 0, 0, ny)}
	src := newFakeSetupSource()
	s := setupTestServer(src, clock)
	watched := make([]string, 20)
	for i := range watched {
		watched[i] = fmt.Sprintf("SYNX%02d", i)
		mustEvaluateSetup(t, s, watched[i], time.Time{})
	}
	// A replay of another session on a watched name is served but not kept:
	// every row serves the live session.
	if r := mustEvaluateSetup(t, s, watched[0], time.Date(2026, 9, 15, 10, 17, 0, 0, ny)); r.State != "watching" {
		t.Fatalf("replay: %+v", r.Reasons)
	}
	if rows := setupRowSessions(t, s); len(rows) != 20 {
		t.Fatalf("replay changed the live rows: %v", rows)
	}
	// A one-off live name grows the bound instead of evicting a watched one.
	mustEvaluateSetup(t, s, "BBB", time.Time{})
	if rows := setupRowSessions(t, s); len(rows) != 21 {
		t.Fatalf("one-off name: %v", rows)
	}
	before := map[string]int{}
	for _, name := range watched {
		mustEvaluateSetup(t, s, name, time.Time{})
		before[name], _ = src.reads(name)
	}
	for _, name := range watched[1:] {
		if before[name] != 1 {
			t.Fatalf("%s re-read its window: %d reads", name, before[name])
		}
	}

	// Next session: half the watchlist has rolled when a new name arrives at
	// the bound. The least recently used row outside the live session goes:
	// yesterday's one-off, not a watched name that has not rolled yet.
	clock.set(time.Date(2026, 10, 1, 10, 17, 0, 0, ny))
	for _, name := range watched[:10] {
		mustEvaluateSetup(t, s, name, time.Time{})
	}
	mustEvaluateSetup(t, s, "SYNX99", time.Time{})
	rows := setupRowSessions(t, s)
	if _, ok := rows["BBB"]; ok || len(rows) != 21 {
		t.Fatalf("eviction after the session change: %v", rows)
	}
	for _, name := range watched {
		mustEvaluateSetup(t, s, name, time.Time{})
		if after, _ := src.reads(name); after != before[name]+1 {
			t.Fatalf("%s used %d reads to roll", name, after-before[name])
		}
	}
}

func TestSetupCurrentBarsAreReadOncePerCompletedBar(t *testing.T) {
	ny := setupNY(t)
	first := time.Date(2026, 9, 30, 10, 17, 0, 0, ny)
	clock := &setupTestClock{t: first}
	src := newFakeSetupSource()
	s := setupTestServer(src, clock)
	r1 := mustEvaluateSetup(t, s, "AAA", time.Time{})
	// Until the 10:15-10:20 bar completes, the retained read answers with
	// its own decision and acquisition clocks and the same evidence hash.
	clock.set(time.Date(2026, 9, 30, 10, 19, 59, 0, ny))
	r2 := mustEvaluateSetup(t, s, "AAA", time.Time{})
	if _, current := src.reads("AAA"); current != 1 {
		t.Fatalf("current reads = %d before a new bar completed", current)
	}
	if r2.State != "watching" || !r2.EvaluatedAt.Equal(first) || !r2.ObservedAt.Equal(first) || r2.InputHash != r1.InputHash || len(r2.Bars) != 9 {
		t.Fatalf("reused read: %+v", r2)
	}
	second := time.Date(2026, 9, 30, 10, 20, 0, 0, ny)
	clock.set(second)
	r3 := mustEvaluateSetup(t, s, "AAA", time.Time{})
	if _, current := src.reads("AAA"); current != 2 || !r3.EvaluatedAt.Equal(second) || len(r3.Bars) != 10 {
		t.Fatalf("new bar: reads=%d %+v", current, r3)
	}
	// A replay always reads and never feeds the live memo.
	replay := mustEvaluateSetup(t, s, "AAA", time.Date(2026, 9, 30, 10, 18, 0, 0, ny))
	if _, current := src.reads("AAA"); current != 3 || replay.EvidenceKind != "historical_reconstruction" || len(replay.Bars) != 9 {
		t.Fatalf("replay: reads=%d %+v", current, replay)
	}
	clock.set(time.Date(2026, 9, 30, 10, 21, 0, 0, ny))
	r5 := mustEvaluateSetup(t, s, "AAA", time.Time{})
	if _, current := src.reads("AAA"); current != 3 || !r5.EvaluatedAt.Equal(second) || r5.EvidenceKind != "current_observation" {
		t.Fatalf("live read after replay: reads=%d %+v", current, r5)
	}
}

func TestSetupCurrentBarsWaitForThePublishedBar(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 20, 5, 0, ny)}
	src := newFakeSetupSource()
	src.setUnpublished(time.Date(2026, 9, 30, 10, 15, 0, 0, ny))
	s := setupTestServer(src, clock)
	if r := mustEvaluateSetup(t, s, "AAA", time.Time{}); len(r.Bars) != 9 {
		t.Fatalf("lagging farm: %d bars", len(r.Bars))
	}
	// The 10:15-10:20 bar should have completed but was not in the read, so
	// the next evaluation reads again instead of reusing it.
	clock.set(time.Date(2026, 9, 30, 10, 20, 40, 0, ny))
	src.setUnpublished(time.Time{})
	if r := mustEvaluateSetup(t, s, "AAA", time.Time{}); len(r.Bars) != 10 {
		t.Fatalf("published bar: %d bars", len(r.Bars))
	}
	clock.set(time.Date(2026, 9, 30, 10, 22, 0, 0, ny))
	mustEvaluateSetup(t, s, "AAA", time.Time{})
	if _, current := src.reads("AAA"); current != 2 {
		t.Fatalf("current reads = %d", current)
	}
}

func TestSetupCurrentBarsNeverPrecedeTheirBaseline(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 17, 0, 0, ny)}
	src := newFakeSetupSource()
	s := setupTestServer(src, clock)
	mustEvaluateSetup(t, s, "AAA", time.Time{})
	// The profile is rebuilt later in the same bar (as after an eviction): a
	// read older than the baseline is not reused.
	s.setups.setupProfiles.ForgetBaselinesForTest()
	later := time.Date(2026, 9, 30, 10, 18, 0, 0, ny)
	clock.set(later)
	r := mustEvaluateSetup(t, s, "AAA", time.Time{})
	if _, current := src.reads("AAA"); current != 2 || !r.BaselineObservedAt.Equal(later) || r.ObservedAt.Before(r.BaselineObservedAt) {
		t.Fatalf("current reads=%d baseline=%s observed=%s", current, r.BaselineObservedAt, r.ObservedAt)
	}
}

func TestSetupConcurrentLiveEvaluationsShareOneCurrentRead(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 17, 0, 0, ny)}
	src := newFakeSetupSource()
	s := setupTestServer(src, clock)
	mustEvaluateSetup(t, s, "AAA", time.Time{})
	waiting := make(chan struct{}, 1)
	s.setups.setupProfiles.OnCurrentWaitForTest(func() { waiting <- struct{}{} })
	for _, tc := range []struct {
		at   time.Time
		fail error
	}{
		{at: time.Date(2026, 9, 30, 10, 20, 30, 0, ny)},
		{at: time.Date(2026, 9, 30, 10, 25, 30, 0, ny), fail: errors.New("historical data farm timed out")},
	} {
		clock.set(tc.at)
		src.setFail("AAA", tc.fail)
		_, before := src.reads("AAA")
		release := src.holdSymbol("AAA")
		first := goEvaluateSetup(t.Context(), s, "AAA")
		within(t, src.entered, "the first current read")
		second := goEvaluateSetup(t.Context(), s, "AAA")
		within(t, waiting, "the second request waiting for that read")
		release()
		for _, ch := range []<-chan setupEvaluation{first, second} {
			got := within(t, ch, "an evaluation")
			if got.err != nil {
				t.Fatal(got.err)
			}
			if tc.fail == nil && (got.result.State != "watching" || !got.result.EvaluatedAt.Equal(tc.at)) {
				t.Fatalf("shared read: %+v", got.result)
			}
			if tc.fail != nil && got.result.Reasons[0] != "current_history_unavailable: historical data farm timed out" {
				t.Fatalf("shared failure: %+v", got.result.Reasons)
			}
		}
		if _, after := src.reads("AAA"); after != before+1 {
			t.Fatalf("concurrent evaluations used %d current reads", after-before)
		}
		src.mu.Lock()
		delete(src.hold, "AAA")
		src.mu.Unlock()
	}
}

func TestSetupContractIsResolvedOncePerBrokerSession(t *testing.T) {
	ny := setupNY(t)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 10, 17, 0, 0, ny)}
	src := newFakeSetupSource()
	s := setupTestServer(src, clock)
	mustEvaluateSetup(t, s, "AAA", time.Time{})
	clock.set(time.Date(2026, 9, 30, 10, 21, 0, 0, ny))
	if r := mustEvaluateSetup(t, s, "AAA", time.Time{}); r.State != "watching" || r.Contract.ConID == 0 {
		t.Fatalf("second evaluation: %+v", r)
	}
	if got := src.resolutions(); got != 1 {
		t.Fatalf("resolutions = %d, want one per broker session", got)
	}
	// A binding that is no longer current is never reused, and its entry goes.
	src.setStale(true)
	if r := mustEvaluateSetup(t, s, "AAA", time.Time{}); r.Reasons[0] != "broker_session_changed" {
		t.Fatalf("stale session: %+v", r.Reasons)
	}
	src.setStale(false)
	mustEvaluateSetup(t, s, "AAA", time.Time{})
	mustEvaluateSetup(t, s, "AAA", time.Time{})
	if got := src.resolutions(); got != 3 {
		t.Fatalf("resolutions after session change = %d, want 3", got)
	}
	// The memo is bounded, least recently used first.
	for i := range setupResolutionLimit + 6 {
		if _, err := s.resolveSetupContract(t.Context(), src, fakeSession, broker.Instrument{Symbol: fmt.Sprintf("SYNX%02d", i), SecType: "STK", Currency: "USD"}); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(s.setups.setupResolutions.rows); n != setupResolutionLimit {
		t.Fatalf("resolution memo holds %d", n)
	}
}

func TestSetupOutsideTheSessionReadsTheLastSessionAtItsClose(t *testing.T) {
	ny := setupNY(t)
	closeAt := time.Date(2026, 9, 30, 16, 0, 0, 0, ny)
	clock := &setupTestClock{t: time.Date(2026, 9, 30, 18, 30, 0, 0, ny)}
	src := newFakeSetupSource()
	// A closing spike: the last bar of the day trades five times its usual.
	src.setVolume(time.Date(2026, 9, 30, 15, 55, 0, 0, ny), 1<<40)
	s := setupTestServer(src, clock)
	r := mustEvaluateSetup(t, s, "AAA", time.Time{})
	if r.EvidenceKind != "last_session" || r.SessionDate != "2026-09-30" || !r.EvaluatedAt.Equal(closeAt) || len(r.Bars) != 78 {
		t.Fatalf("after the close: %+v", r)
	}
	// Nothing outlives the close: a spike in the last bar has no window left.
	if r.SetupMatch == nil || *r.SetupMatch || r.State != "expired" || r.ValidUntil != nil {
		t.Fatalf("a closed session carried a live setup: match=%v state=%s valid=%v", r.SetupMatch, r.State, r.ValidUntil)
	}
	if len(r.RecentSessions) == 0 {
		t.Fatal("the closed session lost its recent sessions")
	}
	first := len(src.symbolReads("AAA"))
	// The closed session is complete: later reads that night and before the
	// next open reuse it without another broker read.
	for _, at := range []time.Time{time.Date(2026, 9, 30, 23, 0, 0, 0, ny), time.Date(2026, 10, 1, 8, 0, 0, 0, ny)} {
		clock.set(at)
		if again := mustEvaluateSetup(t, s, "AAA", time.Time{}); again.SessionDate != "2026-09-30" || again.InputHash != r.InputHash {
			t.Fatalf("at %s: %+v", at, again)
		}
	}
	if reads := len(src.symbolReads("AAA")); reads != first {
		t.Fatalf("broker reads = %d after the first answer, %d at it", reads, first)
	}
	// A weekend shows Friday's session.
	clock.set(time.Date(2026, 10, 3, 12, 0, 0, 0, ny))
	if w := mustEvaluateSetup(t, s, "AAA", time.Time{}); w.EvidenceKind != "last_session" || w.SessionDate != "2026-10-02" {
		t.Fatalf("weekend: %s %s", w.EvidenceKind, w.SessionDate)
	}
	// A weekend after a regular Friday in the same weeks as the early close
	// below still reads Friday.
	clock.set(time.Date(2026, 11, 22, 12, 0, 0, 0, ny))
	if w := mustEvaluateSetup(t, s, "AAA", time.Time{}); w.EvidenceKind != "last_session" || w.SessionDate != "2026-11-20" || w.State == "unavailable" {
		t.Fatalf("weekend after a regular Friday: %s %s %s %v", w.EvidenceKind, w.SessionDate, w.State, w.Reasons)
	}
	// A replay keeps its own clock: outside the session it still answers so.
	if replay := mustEvaluateSetup(t, s, "AAA", time.Date(2026, 9, 30, 17, 0, 0, 0, ny)); replay.EvidenceKind != "historical_reconstruction" || replay.Reasons[0] != "outside_regular_session" {
		t.Fatalf("replay outside the session: %+v", replay)
	}
}

// The day after Thanksgiving closes at 13:00 and no comparable early close
// lies inside the baseline scan: the weekend answers with that session and the
// reason it cannot be read, never outside_regular_session.
func TestSetupWeekendAfterAnEarlyCloseNamesThatSessionAndItsReason(t *testing.T) {
	ny := setupNY(t)
	src := newFakeSetupSource()
	s := setupTestServer(src, &setupTestClock{t: time.Date(2026, 11, 29, 20, 0, 0, 0, time.UTC)})
	r := mustEvaluateSetup(t, s, "AAA", time.Time{})
	if r.State != "unavailable" || len(r.Reasons) != 1 || r.Reasons[0] != "comparable_baseline_sessions_unavailable" {
		t.Fatalf("state %s reasons %v", r.State, r.Reasons)
	}
	closeAt := time.Date(2026, 11, 27, 13, 0, 0, 0, ny)
	if r.EvidenceKind != "last_session" || r.SessionDate != "2026-11-27" || !r.EvaluatedAt.Equal(closeAt) || r.SetupMatch != nil {
		t.Fatalf("unreadable last session: kind %s date %s at %s match %v", r.EvidenceKind, r.SessionDate, r.EvaluatedAt, r.SetupMatch)
	}
	if reads := len(src.symbolReads("AAA")); reads != 0 {
		t.Fatalf("an unreadable session issued %d broker reads", reads)
	}
}
