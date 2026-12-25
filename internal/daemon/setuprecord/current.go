// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package setuprecord

import (
	"context"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/setups"
)

// CurrentBars is the latest current-session read of one contract. A
// live evaluation reuses it until the next five-minute bar should have
// completed, and then reproduces the evaluation at the read's own decision
// and acquisition clocks: an evaluation on retained bars never claims a
// fresher observation than the read. Replays (--at) neither read nor feed it.
type CurrentBars struct {
	binding  broker.SessionBinding
	Session  setups.Session
	At       time.Time // decision clock that bounded the read
	Acquired time.Time // when the read completed
	next     time.Time // latest completed bar end plus five minutes
	complete bool      // every bar to the session's close: no bar is due again
	used     uint64
}

// currentFlight is one outstanding current-session read. Other live
// evaluations of the contract wait for it instead of repeating it; they share
// its failure unless the reader's own caller cancelled it.
type currentFlight struct {
	done   chan struct{}
	err    error
	shared bool
}

// currentLimit bounds retained current-session reads, one per contract.
const currentLimit = rowsMax

// servable reports whether a live evaluation at now may reuse m: same broker
// session and market session, no new bar due yet (a closed session's read is
// complete), and a read no older than the baseline it is paired with.
func (m *CurrentBars) servable(binding broker.SessionBinding, session string, now, baseline time.Time) bool {
	return m != nil && m.binding == binding && m.Session.Date == session && !now.Before(m.At) && (m.complete || now.Before(m.next)) && !m.Acquired.Before(baseline)
}

func newCurrentBars(binding broker.SessionBinding, current setups.Session, bars []broker.Bar, at, acquired time.Time) CurrentBars {
	session := AttachBars([]setups.Session{current}, bars)[0]
	last := current.Open
	for _, b := range session.Bars {
		if !b.End.After(at) && b.End.After(last) {
			last = b.End
		}
	}
	return CurrentBars{binding: binding, Session: session, At: at, Acquired: acquired, next: last.Add(5 * time.Minute), complete: last.Equal(current.Close)}
}

// Current returns the current session's bars for a live evaluation
// decided at at, reading at most once per contract per completed bar. read
// reports whether this call performed the broker read.
func (p *Bars) Current(ctx context.Context, c SessionReader, clock func() time.Time, binding broker.SessionBinding, contract broker.Instrument, key string, current setups.Session, at, baseline time.Time) (bars CurrentBars, read bool, err error) {
	for {
		now := clock()
		p.mu.Lock()
		if m := p.current[key]; m.servable(binding, current.Date, now, baseline) {
			p.tick++
			m.used = p.tick
			out := *m
			p.mu.Unlock()
			return out, false, nil
		}
		if f := p.flights[key]; f != nil {
			wait := p.currentWaitForTest
			p.mu.Unlock()
			if wait != nil {
				wait()
			}
			select {
			case <-f.done:
				if f.err != nil && f.shared {
					return CurrentBars{}, false, f.err
				}
				continue
			case <-ctx.Done():
				return CurrentBars{}, false, ctx.Err()
			}
		}
		f := &currentFlight{done: make(chan struct{})}
		if p.flights == nil {
			p.flights = map[string]*currentFlight{}
		}
		p.flights[key] = f
		p.mu.Unlock()

		raw, err := c.SessionBars(ctx, contract, current.Open, at, 20*time.Second)
		if err == nil {
			bars = newCurrentBars(binding, current, raw, at, clock())
		}
		p.mu.Lock()
		delete(p.flights, key)
		if err == nil {
			p.storeCurrentLocked(key, bars)
		}
		f.err, f.shared = err, err != nil && ctx.Err() == nil
		close(f.done)
		p.mu.Unlock()
		return bars, true, err
	}
}

// storeCurrentLocked keeps m for key. Reads of earlier sessions are dropped;
// at the bound the least recently used read goes.
func (p *Bars) storeCurrentLocked(key string, m CurrentBars) {
	if p.current == nil {
		p.current = map[string]*CurrentBars{}
	}
	for k, old := range p.current {
		if old.Session.Date < m.Session.Date {
			delete(p.current, k)
		}
	}
	if _, ok := p.current[key]; !ok && len(p.current) >= currentLimit {
		victim := ""
		for k, old := range p.current {
			if victim == "" || old.used < p.current[victim].used {
				victim = k
			}
		}
		delete(p.current, victim)
	}
	p.tick++
	m.used = p.tick
	p.current[key] = &m
}
