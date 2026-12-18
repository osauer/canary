// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A simulated session replaces the official calendar for its market only,
// for every Calendar, until cleared.
func TestSimulatedSessionReplacesTheCalendar(t *testing.T) {
	t.Cleanup(ClearSimulatedSessions)
	sunday := time.Date(2026, 11, 22, 15, 0, 0, 0, time.UTC)
	if s, _ := New().SessionAt(MarketUSEquity, sunday); s.IsOpen {
		t.Fatal("the official calendar opens on a Sunday")
	}
	SimulateSession(MarketUSEquity, Window{Open: sunday.Add(-time.Hour), Close: sunday.Add(time.Hour)})
	if s, _ := NewWithClock(func() time.Time { return sunday }).SessionAt(MarketUSEquity, sunday); !s.IsOpen || s.Source != "twssim" {
		t.Fatalf("simulated open: %+v", s)
	}
	if s, _ := New().SessionAt(MarketDEXetra, sunday); s.IsOpen {
		t.Fatal("another market followed the simulated one")
	}
	SimulateSession(MarketUSEquity, Window{Open: sunday.Add(90 * time.Second), Close: sunday.Add(7 * time.Hour)})
	if s, _ := New().SessionAt(MarketUSEquity, sunday); s.IsOpen || s.NextOpen == nil || !s.NextOpen.Equal(sunday.Add(90*time.Second)) {
		t.Fatalf("opens in 90 s: %+v", s)
	}
	SimulateSession(MarketUSEquity, Window{})
	if s, _ := New().SessionAt(MarketUSEquity, sunday.Add(2*time.Hour)); s.IsOpen || s.State != StateClosed {
		t.Fatalf("simulated closed: %+v", s)
	}
	ClearSimulatedSessions()
	if s, _ := New().SessionAt(MarketUSEquity, sunday); s.Source == "twssim" {
		t.Fatal("cleared session still simulated")
	}
}

// Several simulated sessions follow one another: between two the market is
// closed and names the next open, and each is dated a day after the last.
func TestSimulatedSessionsFollowOneAnother(t *testing.T) {
	t.Cleanup(ClearSimulatedSessions)
	at := time.Date(2026, 11, 24, 15, 0, 0, 0, time.UTC)
	day1, day2 := Window{Open: at.Add(-time.Hour), Close: at.Add(time.Minute)}, Window{Open: at.Add(10 * time.Minute), Close: at.Add(time.Hour)}
	SimulateSessions(MarketUSEquity, day1, day2)
	if s, _ := New().SessionAt(MarketUSEquity, at); !s.IsOpen || !s.Close.Equal(day1.Close) || s.Date != "2026-11-24" {
		t.Fatalf("day one: %+v", s)
	}
	night := at.Add(5 * time.Minute)
	if s, _ := New().SessionAt(MarketUSEquity, night); s.IsOpen || s.NextOpen == nil || !s.NextOpen.Equal(day2.Open) || s.Date != "2026-11-25" {
		t.Fatalf("between them: %+v", s)
	}
	if s, _ := New().SessionAt(MarketUSEquity, day2.Open); !s.IsOpen || !s.Close.Equal(day2.Close) {
		t.Fatalf("day two: %+v", s)
	}
	if s, _ := New().SessionAt(MarketUSEquity, day2.Close); s.IsOpen || s.NextOpen != nil {
		t.Fatalf("after the last: %+v", s)
	}
}

// A simulated session is dated as the official calendar dates a real one:
// in its market's zone, one date at every instant, and the close falls on
// that date. A window opened late in New York's evening closes after New
// York midnight; dated by the UTC instant asked about, or by its open, the
// close fell a day after the session's date, and Desk refused every exit
// plan whose trail ran to that close (2026-12-17 23:55 CET, "trail
// not_after"). The instants are pinned; the defect showed only between
// about 23:50 and 01:00 Berlin time.
func TestASimulatedSessionClosesOnItsDate(t *testing.T) {
	t.Cleanup(ClearSimulatedSessions)
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	day := 6*time.Hour + 30*time.Minute // canary-sim's session length
	for _, c := range []struct {
		name string
		open time.Time
	}{
		{"before UTC midnight, closing after New York midnight", time.Date(2026, 12, 17, 22, 35, 0, 0, time.UTC)},
		{"opened at 18:30 New York", time.Date(2026, 12, 17, 18, 30, 0, 0, ny)},
		{"after UTC midnight, before New York midnight", time.Date(2026, 12, 18, 0, 40, 0, 0, time.UTC)},
		{"a New York afternoon", time.Date(2026, 12, 17, 14, 0, 0, 0, ny)},
	} {
		w := Window{Open: c.open, Close: c.open.Add(day)}
		SimulateSession(MarketUSOptions, w)
		want := w.Close.In(ny).Format(time.DateOnly)
		for _, at := range []time.Time{w.Open, w.Open.Add(20 * time.Minute), w.Open.Add(3 * time.Hour), w.Close} {
			s, err := New().SessionAt(MarketUSOptions, at)
			if err != nil || s.Source != "twssim" {
				t.Fatalf("%s: at %s: %+v %v", c.name, at.UTC(), s, err)
			}
			if s.Date != want {
				t.Errorf("%s: at %s the session is dated %s; it closes %s in New York", c.name, at.UTC().Format(time.RFC3339), s.Date, w.Close.In(ny).Format(time.DateTime))
			}
		}
	}
}

// Only the simulator path installs a simulated session or moves the
// simulated clock: cmd/canary-sim and tests. The installed daemon and CLI
// never call either.
func TestOnlyTheSimulatorInstallsSessions(t *testing.T) {
	root := strings.TrimSpace(run(t, "git", "rev-parse", "--show-toplevel"))
	for _, call := range []string{"marketcal.SimulateSession", "marketcal.AdvanceSimulatedClock"} {
		out, _ := exec.Command("git", "-C", root, "grep", "-l", call, "--", "*.go").Output()
		for file := range strings.FieldsSeq(string(out)) {
			if strings.HasSuffix(file, "_test.go") || strings.HasPrefix(file, "cmd/canary-sim/") {
				continue
			}
			t.Errorf("%s calls %s outside the simulator path", file, call)
		}
	}
}

func run(t *testing.T, name string, args ...string) string {
	t.Helper()
	cmd := exec.Command(name, args...)
	cmd.Env = os.Environ()
	out, err := cmd.Output()
	if err != nil {
		t.Skipf("%s unavailable: %v", name, err)
	}
	return string(out)
}

// One simulated session stands for the day it opens on. A day before it
// keeps its official session, so the last real close stays settled while the
// simulated session is open.
func TestASimulatedSessionLeavesEarlierDaysToTheCalendar(t *testing.T) {
	t.Cleanup(ClearSimulatedSessions)
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	saturday := time.Date(2026, 11, 28, 5, 56, 0, 0, ny)
	SimulateSession(MarketUSEquity, Window{Open: saturday.Add(-time.Hour), Close: saturday.Add(6*time.Hour + 30*time.Minute)})
	cal := NewWithClock(func() time.Time { return saturday })
	today, err := cal.Query(Query{Market: MarketUSEquity, Date: "2026-11-28", Days: 1})
	if err != nil || today.Session.Source != "twssim" || !today.Session.Close.After(saturday) {
		t.Fatalf("the simulated day: %+v %v", today.Session, err)
	}
	friday, err := cal.Query(Query{Market: MarketUSEquity, Date: "2026-11-27", Days: 1})
	if err != nil {
		t.Fatal(err)
	}
	if friday.Session.Source == "twssim" || friday.Session.Close.IsZero() || !friday.Session.Close.Before(saturday) {
		t.Fatalf("Friday's session took the simulated window: %+v", friday.Session)
	}
}

// The simulated clock moves forward only, waits for the registered
// executor to finish a pass on the new time, and returns to the wall clock
// when the simulation is cleared.
func TestSimulatedClockAdvancesAndWaitsForTheExecutor(t *testing.T) {
	t.Cleanup(ClearSimulatedSessions)
	if ahead := time.Until(SimulatedNow()); ahead.Abs() > time.Second {
		t.Fatalf("a fresh simulated clock is %s off the wall clock", ahead)
	}
	// No executor registered: the advance returns at once.
	now, err := AdvanceSimulatedClock(5 * time.Minute)
	if err != nil || time.Until(now) < 299*time.Second {
		t.Fatalf("advance: %s ahead, %v", time.Until(now), err)
	}
	if ahead := time.Until(SimulatedNow()); ahead < 299*time.Second || ahead > 301*time.Second {
		t.Fatalf("after five minutes it is %s ahead", ahead)
	}
	for _, d := range []time.Duration{0, -time.Minute} {
		if _, err := AdvanceSimulatedClock(d); err == nil {
			t.Fatalf("an advance of %s was accepted", d)
		}
	}
	// An executor that passes when woken: the advance returns after the
	// second pass since it moved the clock.
	woken := 0
	stop := OnSimulatedClockAdvance(func() { woken++; NoteSimulatedExecutorPass() })
	if _, err := AdvanceSimulatedClock(time.Second); err != nil || woken != 2 {
		t.Fatalf("advance with an executor: %v, woken %d", err, woken)
	}
	stop()
	// An executor that never passes: the advance moves the clock and says so.
	simulatedSettleWithin = 200 * time.Millisecond
	t.Cleanup(func() { simulatedSettleWithin = time.Minute })
	stop = OnSimulatedClockAdvance(func() {})
	if _, err := AdvanceSimulatedClock(time.Second); err == nil {
		t.Fatal("an executor that never passed was reported settled")
	}
	stop()
	ClearSimulatedSessions()
	if ahead := time.Until(SimulatedNow()); ahead.Abs() > time.Second {
		t.Fatalf("cleared, the clock is still %s ahead", ahead)
	}
}
