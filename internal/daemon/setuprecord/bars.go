// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/setups"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// SessionReader reads session bars at the broker and says whether a broker
// session is still the connected one.
type SessionReader interface {
	Current(broker.SessionBinding) bool
	SessionBars(context.Context, broker.Instrument, time.Time, time.Time, time.Duration) ([]broker.Bar, error)
}

// Bars holds complete, comparable prior sessions per contract,
// and the latest current-session read per contract (current.go). It is
// disposable market evidence, not a candidate or execution ledger, and a
// restart discards it.
//
// A live profile is keyed by exact contract, not by date: when the session
// moves on, the sessions still inside the new 20-session window are kept and
// only the missing ones are read, so a watched name costs one historical read
// per new session instead of a full rebuild. A replay (--at) on another
// session date keeps its own row so it never rewrites the live window.
//
// The cache holds max(20, distinct contracts evaluated in the live session)
// rows, never more than 40. A new row at that size evicts one row, least
// recently used first among rows whose latest session is not the live one
// (replays and names not yet evaluated today), then among the rest. A replay
// row never evicts a live row; it is served without being kept instead.
//
// mu guards the rows; gate serializes cold acquisition only, so a cached
// profile never waits behind another contract's broker reads.
type Bars struct {
	mu   sync.Mutex
	gate chan struct{}
	rows map[string]*baselineRow
	// misses remembers incomplete or failed baseline reads per contract and
	// session date, so a symbol with a gap in its history is not re-read on
	// every poll.
	misses map[missKey]baselineMiss
	// Live is the session date of the latest current (non --at) evaluation;
	// today holds the distinct contracts evaluated on it.
	live  string
	today map[string]bool
	// tick orders row use for least-recently-used eviction.
	tick uint64
	// current holds the latest current-session read per contract, and
	// flights the reads in progress (current.go).
	current map[string]*CurrentBars
	flights map[string]*currentFlight
	// waitForTest observes a request blocking on a busy gate;
	// currentWaitForTest one waiting for another request's current read.
	waitForTest        func()
	currentWaitForTest func()
}

// Row bounds: at least rowsMin rows, growing with the distinct
// contracts evaluated in the live session up to rowsMax.
const (
	rowsMin = 20
	rowsMax = 40
)

// baselineRow holds one contract's complete prior sessions by date.
type baselineRow struct {
	sessions map[string]heldSession
	// Session is the latest session date this row served; used is its last
	// use on the cache tick.
	session string
	used    uint64
}

// heldSession is one complete comparable prior session and the daemon
// time the read that returned its bars completed.
type heldSession struct {
	session  setups.Session
	acquired time.Time
}

// missTTL is how long an incomplete or failed baseline read is
// answered from memory before the next evaluation reads again.
const missTTL = 15 * time.Minute

// missLimit bounds remembered misses; expired ones go first.
const missLimit = 256

type missKey struct{ contract, session string }

// baselineMiss is why a baseline window could not be completed, and when.
type baselineMiss struct {
	reason string
	at     time.Time
}

// text is the miss as a reason detail naming when the next read may happen,
// on the daemon clock rounded up to the minute.
func (m baselineMiss) text() string {
	retry := m.at.Add(missTTL)
	if minute := retry.Truncate(time.Minute); !minute.Equal(retry) {
		retry = minute.Add(time.Minute)
	}
	return m.reason + " (retry after " + retry.Format("15:04") + ")"
}

// miss returns the remembered reason for contract and session while it is
// younger than missTTL.
func (p *Bars) miss(contract, session string, now time.Time) (string, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	m, ok := p.misses[missKey{contract, session}]
	if !ok || !now.Before(m.at.Add(missTTL)) {
		return "", false
	}
	return m.text(), true
}

// rememberMiss records a failed acquisition and returns its reason detail.
func (p *Bars) rememberMiss(contract, session, reason string, at time.Time) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.misses == nil {
		p.misses = map[missKey]baselineMiss{}
	}
	for k, m := range p.misses {
		if !at.Before(m.at.Add(missTTL)) {
			delete(p.misses, k)
		}
	}
	key := missKey{contract, session}
	if _, ok := p.misses[key]; !ok && len(p.misses) >= missLimit {
		var oldest missKey
		var oldestAt time.Time
		for k, m := range p.misses {
			if oldestAt.IsZero() || m.at.Before(oldestAt) {
				oldest, oldestAt = k, m.at
			}
		}
		delete(p.misses, oldest)
	}
	m := baselineMiss{reason: reason, at: at}
	p.misses[key] = m
	return m.text()
}

func (p *Bars) clearMiss(contract, session string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.misses, missKey{contract, session})
}

func (p *Bars) lock(ctx context.Context) error {
	p.mu.Lock()
	if p.gate == nil {
		p.gate = make(chan struct{}, 1)
	}
	gate, wait := p.gate, p.waitForTest
	p.mu.Unlock()
	select {
	case gate <- struct{}{}:
		return nil
	default:
	}
	if wait != nil {
		wait()
	}
	select {
	case gate <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (p *Bars) unlock() { <-p.gate }

// rowKey names the row serving an evaluation of contract on session. Current
// evaluations advance the live session; a replay of that same session shares
// the live row because its window is identical.
func (p *Bars) rowKey(contract, session string, historical bool) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !historical && session > p.live {
		p.live, p.today = session, nil
	}
	if session == p.live {
		if p.today == nil {
			p.today = map[string]bool{}
		}
		p.today[contract] = true
		return contract
	}
	return contract + "@" + session
}

// capacity is the row bound for the live session.
func (p *Bars) capacity() int {
	return min(rowsMax, max(rowsMin, len(p.today)))
}

// admit makes room for a new row serving session and reports whether it may
// be kept. At capacity one row is evicted: the least recently used row not
// serving the live session, else, for a live row only, the least recently
// used row overall.
func (p *Bars) admit(session string) bool {
	if len(p.rows) < p.capacity() {
		return true
	}
	victim, victimLive := "", false
	var victimUsed uint64
	for k, row := range p.rows {
		live := row.session == p.live
		if victim == "" || (victimLive && !live) || (victimLive == live && row.used < victimUsed) {
			victim, victimLive, victimUsed = k, live, row.used
		}
	}
	if victim == "" || (victimLive && session != p.live) {
		return false
	}
	delete(p.rows, victim)
	return true
}

// assemble returns the window's sessions in order with their oldest
// acquisition, or the window sessions the row does not hold. It marks the
// row used for session.
func (p *Bars) assemble(key, session string, window []setups.Session) ([]setups.Session, time.Time, []setups.Session) {
	p.mu.Lock()
	defer p.mu.Unlock()
	row := p.rows[key]
	if row != nil {
		p.touch(row, session)
	}
	return assembleRow(row, window)
}

func (p *Bars) touch(row *baselineRow, session string) {
	p.tick++
	row.used = p.tick
	if session > row.session {
		row.session = session
	}
}

func assembleRow(row *baselineRow, window []setups.Session) ([]setups.Session, time.Time, []setups.Session) {
	prior := make([]setups.Session, 0, len(window))
	var observed time.Time
	var missing []setups.Session
	for _, w := range window {
		if row != nil {
			held, ok := row.sessions[w.Date]
			if ok && held.session.Open.Equal(w.Open) && held.session.Close.Equal(w.Close) {
				prior = append(prior, held.session)
				// BaselineObservedAt is the oldest acquisition still in use: every
				// baseline bar was read at or after it. The newest acquisition
				// would claim corrections were checked for sessions read on
				// earlier days. For a single read this is that read's completion
				// time, the value a full rebuild always reported.
				if observed.IsZero() || held.acquired.Before(observed) {
					observed = held.acquired
				}
				continue
			}
		}
		missing = append(missing, w)
	}
	if len(missing) > 0 {
		return nil, time.Time{}, missing
	}
	return prior, observed, nil
}

// fill stores newly read complete sessions, drops sessions that fell out of
// the window, and returns the window as assemble would. A row that may not be
// kept still serves this evaluation.
func (p *Bars) fill(key, session string, window []setups.Session, complete []heldSession) ([]setups.Session, time.Time, []setups.Session) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.rows == nil {
		p.rows = map[string]*baselineRow{}
	}
	row := p.rows[key]
	if row == nil {
		row = &baselineRow{sessions: map[string]heldSession{}}
		if len(complete) > 0 && p.admit(session) {
			p.rows[key] = row
		}
	}
	p.touch(row, session)
	for _, c := range complete {
		row.sessions[c.session.Date] = c
	}
	inWindow := make(map[string]bool, len(window))
	for _, w := range window {
		inWindow[w.Date] = true
	}
	for date := range row.sessions {
		if !inWindow[date] {
			delete(row.sessions, date)
		}
	}
	return assembleRow(row, window)
}

// Baseline returns the window's complete sessions for one contract, read at
// most once, and the oldest acquisition among them. Otherwise it says why there
// is no baseline.
func (p *Bars) Baseline(ctx context.Context, c SessionReader, clock func() time.Time, binding broker.SessionBinding, contract broker.Instrument, contractKey, session string, window []setups.Session, now time.Time, historical bool) ([]setups.Session, time.Time, string) {
	key := p.rowKey(contractKey, session, historical)
	// A cached profile is read without the gate. Cold collection is serialized
	// so one watchlist cannot fan out into hundreds of HMDS reads; the
	// underlying client retains its own pacing.
	profile, observed, missing := p.assemble(key, session, window)
	if len(missing) > 0 {
		// A remembered miss answers without a read until it expires.
		if reason, ok := p.miss(contractKey, session, now); ok {
			return nil, time.Time{}, "baseline_history_unavailable: " + reason
		}
		if err := p.lock(ctx); err != nil {
			return nil, time.Time{}, "profile_acquisition_cancelled"
		}
		// Another request may have filled the profile, or failed to, while
		// this one waited.
		profile, observed, missing = p.assemble(key, session, window)
		var reason string
		if len(missing) > 0 {
			reason, _ = p.miss(contractKey, session, clock())
		}
		if len(missing) > 0 && reason == "" {
			var e error
			profile, observed, e = p.acquire(ctx, c, clock, contract, key, session, window, missing)
			switch {
			case e == nil:
				p.clearMiss(contractKey, session)
			case ctx.Err() != nil || !c.Current(binding):
				// The caller's cancellation or a broker reconnect says nothing
				// about the history; the next evaluation reads again.
				reason = e.Error()
			default:
				reason = p.rememberMiss(contractKey, session, e.Error(), clock())
			}
		}
		p.unlock()
		if reason != "" {
			return nil, time.Time{}, "baseline_history_unavailable: " + reason
		}
	}
	return profile, observed, ""
}

// acquire reads only the window sessions the cache lacks, keeps
// every complete session it received, and reports an incomplete window.
func (p *Bars) acquire(ctx context.Context, c SessionReader, clock func() time.Time, contract broker.Instrument, key, session string, window, missing []setups.Session) ([]setups.Session, time.Time, error) {
	var bars []broker.Bar
	var readErr error
	for _, r := range fetchRanges(missing) {
		got, err := collectHistory(ctx, r[0], r[1], func(ctx context.Context, start, end time.Time) ([]broker.Bar, error) {
			return c.SessionBars(ctx, contract, start, end, baselineReadTimeout)
		})
		if err == nil && len(bars)+len(got) > 2000 {
			err = fmt.Errorf("setup_history_exceeds_2000_bars")
		}
		if err != nil {
			readErr = err
			break
		}
		bars = append(bars, got...)
	}
	acquired := clock()
	var complete []heldSession
	for _, session := range AttachBars(missing, bars) {
		if setups.ValidateSession(session, true) == nil {
			complete = append(complete, heldSession{session: session, acquired: acquired})
		}
	}
	prior, observed, still := p.fill(key, session, window, complete)
	if readErr != nil {
		return nil, time.Time{}, readErr
	}
	if len(still) > 0 {
		return nil, time.Time{}, fmt.Errorf("baseline_bars_incomplete")
	}
	return prior, observed, nil
}

// fetchRanges groups sessions (ordered by open) into reads spanning at
// most ReadSpan, so each range is one paced historical request. A range
// may cover sessions already held; their bars are not re-attached.
func fetchRanges(missing []setups.Session) [][2]time.Time {
	var out [][2]time.Time
	for _, m := range missing {
		if n := len(out); n > 0 && !m.Close.After(out[n-1][0].Add(ReadSpan)) {
			out[n-1][1] = m.Close
			continue
		}
		out = append(out, [2]time.Time{m.Open, m.Close})
	}
	return out
}

// ReadSpan is the longest stretch one baseline request covers: five
// weeks hold a 20-session window, so a stock never read before costs one
// request. Every history request queues for a pacing token behind the
// daemon's other reads; one request has waited 27 to 80
// seconds, and the five weekly requests a new stock then needed outran the
// evaluation's 150 seconds.
const ReadSpan = ibkrlib.SetupBarsMaxSpan

// baselineReadTimeout is the broker's time to answer one baseline
// request, which may carry a whole window.
const baselineReadTimeout = time.Minute
