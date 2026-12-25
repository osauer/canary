// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionchain

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/chainrec"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Live chain line use. A live chain read (chain.fetch, and chain.expiries'
// ATM IV) opens one short-lived market-data line per option leg. The pool
// holds 100 lines (pkg/ibkr ratelimiter); the live display, held-position
// quotes, protection and order entry need lines of their own at any moment.
// What bounds a read's line use:
//
//   - every live chain read together holds at most maxLines lines
//     (liveLines is the one gate for all of them);
//   - no leg opens a line while chainrec.LineReserve or fewer lines are free, and
//     a chain.fetch that finds the pool at the reserve is refused at once;
//   - a leg holds its line at most legWindow (chain.expiries
//     sets a shorter one for its volatility);
//   - one chain.fetch asks for at most 2*(2*maxWidth+1) legs.
//
// Worst case: 32 lines held for up to 3 s each by live chain reads, while 20
// or more stay free for everything else. Each leg costs two messages
// (subscribe and cancel); legs that finish early free their line sooner, so a
// read can ask for more than the 40 messages a second the limiter sends, and
// the limiter then queues them rather than breach the broker's pacing.
// Contract identities come from one bulk lookup per expiry
// (PrewarmOptionChain), not one lookup per leg, unless that lookup fails.
// A width-15, both-sides read is 62 legs: two waves, at most about 6 s of leg
// time when lines are free; legs wait at most lineWaitMax for lines.
// The call's 50 s budget holds: spot takes up to 15 s, listed strikes 10 s
// and the contract lookup 10 s; legs stop asking for lines a window and a
// second before the call's deadline (linesDeadline).
const (
	maxLines  = 32
	maxWidth  = 15
	legWindow = 3 * time.Second
	// prewarmTimeout bounds the bulk contract lookup for one expiry.
	prewarmTimeout = 10 * time.Second
	// lineWaitMax bounds how long a read keeps asking for lines once
	// its legs start; a leg that has none by then is reported as not read.
	lineWaitMax = 15 * time.Second
	// statusLineBusy marks a leg that got no line before the read's
	// deadline: unobserved, not missing at the broker.
	statusLineBusy = "line_busy"
)

// lineGate admits live chain legs to market-data lines: at most Max at
// once across every read, and only while more than Reserve lines stay free.
// opening counts legs admitted whose line is not yet in the pool's count, so
// concurrent admissions cannot all see the same free line.
type lineGate struct {
	Max, Reserve int

	mu      sync.Mutex
	held    int
	opening int
}

// liveLines is the one line gate every live chain read shares.
var liveLines = &lineGate{Max: maxLines, Reserve: chainrec.LineReserve}

// lineLoad reads the pool; false when no connection is attached.
type lineLoad func() (ibkrlib.MarketDataLoad, bool)

func (g *lineGate) roomLocked(load lineLoad) bool {
	if g.held >= g.Max {
		return false
	}
	l, ok := load()
	if !ok || l.LinesCapacity <= 0 {
		return true
	}
	return l.LinesCapacity-l.LinesHeld-g.opening > g.Reserve
}

// poolAtReserve reports a pool whose free lines are already at the reserve:
// a read started now could only wait.
func (g *lineGate) poolAtReserve(load lineLoad) bool {
	l, ok := load()
	return ok && l.LinesCapacity > 0 && l.LinesCapacity-l.LinesHeld <= g.Reserve
}

// lineTicket is one admitted leg. opened is called once the line's open
// returned; release once the line is released.
type lineTicket struct {
	g                *lineGate
	opening, holding bool
}

func (g *lineGate) admit(ctx context.Context, load lineLoad, deadline time.Time) (*lineTicket, bool) {
	var tick *time.Ticker
	for {
		g.mu.Lock()
		if g.roomLocked(load) {
			g.held++
			g.opening++
			g.mu.Unlock()
			if tick != nil {
				tick.Stop()
			}
			return &lineTicket{g: g, opening: true, holding: true}, true
		}
		g.mu.Unlock()
		if !time.Now().Before(deadline) {
			break
		}
		if tick == nil {
			tick = time.NewTicker(ibkrpoll.Cadence)
		}
		select {
		case <-ctx.Done():
			tick.Stop()
			return nil, false
		case <-tick.C:
		}
	}
	if tick != nil {
		tick.Stop()
	}
	return nil, false
}

func (t *lineTicket) opened() {
	if t == nil {
		return
	}
	t.g.mu.Lock()
	if t.opening {
		t.opening = false
		t.g.opening--
	}
	t.g.mu.Unlock()
}

func (t *lineTicket) release() {
	t.opened()
	t.g.mu.Lock()
	if t.holding {
		t.holding = false
		t.g.held--
	}
	t.g.mu.Unlock()
}

// runOnLines runs fn for every job on a line from gate, with as many legs
// in flight as the gate admits. A job that gets no line before deadline, or
// before ctx ends, goes to busy instead.
func runOnLines[T any](ctx context.Context, gate *lineGate, load lineLoad, deadline time.Time, jobs []T, fn func(T, *lineTicket), busy func(T)) {
	ibkrpoll.RunBounded(jobs, gate.Max, func(j T) {
		ticket, ok := gate.admit(ctx, load, deadline)
		if !ok {
			busy(j)
			return
		}
		defer ticket.release()
		fn(j, ticket)
	})
}

// linesDeadline is the last moment a leg may still ask for a line, so
// that its window and the answer fit the call's own deadline.
func linesDeadline(ctx context.Context, window time.Duration) time.Time {
	limit := time.Now().Add(lineWaitMax)
	if d, ok := ctx.Deadline(); ok {
		if end := d.Add(-window - time.Second); end.Before(limit) {
			limit = end
		}
	}
	return limit
}

// linesBusyError refuses a live chain read when the pool is already at
// the reserve. It is a timeout to callers, who retry.
type linesBusyError struct{}

func (linesBusyError) Error() string {
	return "Market-data lines are nearly all in use, and a live option chain read would take the lines kept free for quotes, protection and order entry; try again in a moment."
}

func (linesBusyError) Unwrap() error { return context.DeadlineExceeded }

// linesBusyWarning says how many legs got no line.
func linesBusyWarning(symbol string, legs int, what string) rpc.DataWarning {
	return rpc.DataWarning{
		Code:     "lines_busy",
		Scope:    symbol,
		Severity: "data_quality",
		Message:  fmt.Sprintf("%d %s were not read: no market-data line came free in time.", legs, what),
		Impact:   "Those values are unobserved, not missing at the broker.",
		Action:   "Read again in a moment, or ask for fewer strikes.",
	}
}
