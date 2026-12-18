// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package marketcal

import (
	"fmt"
	"slices"
	"sync"
	"time"
)

// simulatedSessions holds the TWS simulator's synthetic sessions by market;
// empty in every daemon but a simulated one.
var simulatedSessions struct {
	sync.RWMutex
	windows map[Market][]Window
	// phase, when set, is the US stock trade-day phase a simulated session
	// reports in place of regular-or-closed.
	phase string
}

// SimulateSessionPhase names the US stock trade-day phase a simulated
// daemon reports while a simulated US equity session is installed: night,
// pre-market or after-hours ("overnight", "pre_market", "post_market"), which
// one synthetic window cannot express. The empty phase returns to regular
// inside the window and closed outside it. Like SimulateSession, only the
// simulator path calls it. It takes a plain string so that this file and the
// simulator still compile laid over an older daemon (make store-compat-check).
func SimulateSessionPhase(phase string) {
	simulatedSessions.Lock()
	defer simulatedSessions.Unlock()
	simulatedSessions.phase = phase
}

func simulatedPhase() (string, bool) {
	simulatedSessions.RLock()
	defer simulatedSessions.RUnlock()
	return simulatedSessions.phase, simulatedSessions.phase != ""
}

// SimulateSession replaces the official calendar of one market with a single
// synthetic regular session [Open, Close) in wall-clock time; a zero window
// makes the market closed all day, and Clear removes the replacement. Only a
// daemon running against the TWS simulator calls it (cmd/canary-sim): the
// installed daemon never does, and a test holds every caller to that path.
func SimulateSession(market Market, w Window) {
	SimulateSessions(market, w)
}

// SimulateSessions is SimulateSession with consecutive synthetic sessions,
// in order: between two of them the market is closed and names the next
// open, and the k-th is dated k days after the first's close (in the
// market's zone), so a plan can be carried over simulated nights within
// minutes of wall-clock time.
func SimulateSessions(market Market, ws ...Window) {
	simulatedSessions.Lock()
	defer simulatedSessions.Unlock()
	if simulatedSessions.windows == nil {
		simulatedSessions.windows = map[Market][]Window{}
	}
	simulatedSessions.windows[market] = slices.Clone(ws)
}

// ClearSimulatedSessions restores the official calendar for every market and
// puts the simulated clock back on the wall clock.
func ClearSimulatedSessions() {
	simulatedSessions.Lock()
	simulatedSessions.windows = nil
	simulatedSessions.phase = ""
	simulatedSessions.Unlock()
	simulatedClock.Lock()
	simulatedClock.offset = 0
	simulatedClock.Unlock()
}

// simulatedClock is how far a simulated daemon's executor runs ahead of the
// wall clock; zero in every daemon but a simulated one, which alone reads it.
// passes counts the executor's completed passes, which a simulated daemon
// reports, so an advance returns once a pass has read the new time.
var simulatedClock struct {
	sync.Mutex
	offset time.Duration
	passes uint64
	wakes  map[int]func()
	next   int
	moved  chan struct{} // closed at each advance; SimulatedAfter waits on it
}

// movedLocked is the channel the next advance closes.
func movedLocked() chan struct{} {
	if simulatedClock.moved == nil {
		simulatedClock.moved = make(chan struct{})
	}
	return simulatedClock.moved
}

// simulatedSettleWithin bounds how long an advance waits for the executor.
var simulatedSettleWithin = time.Minute

// SimulatedNow is the simulated executor's now: the wall clock plus every
// advance so far. Only a daemon running against the TWS simulator reads it
// (daemon.Options.Simulator); the installed daemon's clock is the wall clock.
func SimulatedNow() time.Time {
	simulatedClock.Lock()
	defer simulatedClock.Unlock()
	return time.Now().Add(simulatedClock.offset)
}

// NoteSimulatedExecutorPass records that a simulated daemon's executor
// finished a pass.
func NoteSimulatedExecutorPass() {
	simulatedClock.Lock()
	defer simulatedClock.Unlock()
	simulatedClock.passes++
}

// AdvanceSimulatedClock moves the simulated executor's clock forward by d,
// so a scenario need not wait real minutes for a period close, an opening
// wait or a re-price. It first waits for a simulated daemon's executor to
// follow the clock (one still starting or restarting registers within
// seconds) and fails, the clock unmoved, when none does: an advance nothing
// acts on proves nothing. The executor is then woken, and the advance returns
// once it has finished a pass that read the new time: a pass under way at
// the advance may have read the old one, the pass after it cannot have. The
// clock never runs backward: d must be positive. Timers keep their
// wall-clock pace; only the reading of now moves. Like SimulateSession, only
// the simulator path calls it.
func AdvanceSimulatedClock(d time.Duration) (time.Time, error) {
	if d <= 0 {
		return time.Time{}, fmt.Errorf("the simulated clock only moves forward; %s is not a positive advance", d)
	}
	deadline := time.Now().Add(simulatedSettleWithin)
	for !SimulatedClockFollowed() {
		if time.Now().After(deadline) {
			return time.Time{}, fmt.Errorf("no simulated daemon's executor followed the clock within %s; the clock was not moved", simulatedSettleWithin)
		}
		time.Sleep(20 * time.Millisecond)
	}
	simulatedClock.Lock()
	simulatedClock.offset += d
	now := time.Now().Add(simulatedClock.offset)
	from := simulatedClock.passes
	close(movedLocked())
	simulatedClock.moved = nil
	simulatedClock.Unlock()
	deadline = time.Now().Add(simulatedSettleWithin)
	for {
		simulatedClock.Lock()
		passes := simulatedClock.passes
		wakes := make([]func(), 0, len(simulatedClock.wakes))
		for _, wake := range simulatedClock.wakes {
			wakes = append(wakes, wake)
		}
		simulatedClock.Unlock()
		if passes >= from+2 {
			return now, nil
		}
		if len(wakes) == 0 {
			return now, fmt.Errorf("the clock moved to %s, but the executor stopped following it before it finished a pass", now.UTC().Format(time.RFC3339))
		}
		if time.Now().After(deadline) {
			return now, fmt.Errorf("the clock moved to %s, but the executor finished no pass on it within %s", now.UTC().Format(time.RFC3339), simulatedSettleWithin)
		}
		for _, wake := range wakes {
			wake()
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// OnSimulatedClockAdvance registers wake to run while an advance waits for
// the executor, until the returned stop is called. A simulated daemon
// registers its executor's kick, so the wait it timed on the wall clock ends
// at once.
func OnSimulatedClockAdvance(wake func()) (stop func()) {
	simulatedClock.Lock()
	defer simulatedClock.Unlock()
	if simulatedClock.wakes == nil {
		simulatedClock.wakes = map[int]func(){}
	}
	id := simulatedClock.next
	simulatedClock.next++
	simulatedClock.wakes[id] = wake
	return func() {
		simulatedClock.Lock()
		defer simulatedClock.Unlock()
		delete(simulatedClock.wakes, id)
	}
}

// SimulatedAfter is time.After on the simulator's clock: the channel
// receives once the clock has passed d from now, by the wall clock running
// or by an advance.
func SimulatedAfter(d time.Duration) <-chan time.Time {
	out := make(chan time.Time, 1)
	deadline := SimulatedNow().Add(d)
	go func() {
		for {
			simulatedClock.Lock()
			now := time.Now().Add(simulatedClock.offset)
			moved := movedLocked()
			simulatedClock.Unlock()
			if !now.Before(deadline) {
				out <- now
				return
			}
			timer := time.NewTimer(deadline.Sub(now))
			select {
			case <-timer.C:
			case <-moved:
				timer.Stop()
			}
		}
	}()
	return out
}

// SimulatedClockFollowed reports whether a simulated daemon's executor
// follows the clock; AdvanceSimulatedClock waits for one.
func SimulatedClockFollowed() bool {
	simulatedClock.Lock()
	defer simulatedClock.Unlock()
	return len(simulatedClock.wakes) > 0
}

// simulatedSession is the synthetic session of a market at an instant, if
// one is installed and answers for that instant's day in the market's zone.
func simulatedSession(spec calendarSpec, at time.Time) (Session, bool) {
	simulatedSessions.RLock()
	ws, ok := simulatedSessions.windows[spec.market]
	simulatedSessions.RUnlock()
	if !ok || len(ws) == 0 {
		return Session{}, false
	}
	// One session stands for the day it opens on. A day before it keeps its
	// official session: answered with this window, the last real close would
	// read as not yet settled for as long as the simulated session is open.
	if len(ws) == 1 && !ws[0].Open.IsZero() {
		if loc, err := time.LoadLocation(spec.timezone); err == nil && at.In(loc).Format(time.DateOnly) < ws[0].Open.In(loc).Format(time.DateOnly) {
			return Session{}, false
		}
	}
	// The session at hand is the window at or after at, else the last.
	k := len(ws) - 1
	for i, w := range ws {
		if at.Before(w.Close) {
			k = i
			break
		}
	}
	w := ws[k]
	// Dated in the market's zone, as the official calendar dates a session,
	// and by the window, never by the instant asked about: a session closes
	// on its date. A window opened in the market's evening closes after its
	// midnight and takes the close's date (the k-th, k days after the
	// first's), so a plan's last date still holds its close.
	loc, err := calendarLocation(spec.timezone)
	if err != nil {
		return Session{}, false
	}
	date := at.In(loc).Format(time.DateOnly)
	if !ws[0].Open.IsZero() {
		date = ws[0].Close.In(loc).AddDate(0, 0, k).Format(time.DateOnly)
	}
	s := Session{
		Market: spec.market, Label: spec.label, Date: date, Timezone: spec.timezone,
		Source: "twssim", Notes: "simulated session: the TWS simulator's exchange hours, not the official calendar",
	}
	if w.Open.IsZero() {
		s.State, s.Reason = StateClosed, "simulated: closed"
		return s, true
	}
	s.State, s.Open, s.Close, s.Windows = StateRegular, w.Open, w.Close, []Window{w}
	s.IsOpen = !at.Before(w.Open) && at.Before(w.Close)
	if at.Before(w.Open) {
		open, closeT := w.Open, w.Close
		s.NextOpen, s.NextClose = &open, &closeT
	}
	return s, true
}
