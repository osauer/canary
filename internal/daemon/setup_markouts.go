// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/setuprecord"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Entry markouts: a displayed quote marked
// against an actual fill at t30 (30 regular-session minutes after it) and
// next_close, every result kind entry_diagnostic. It is not a fill, a paper
// portfolio, realised profit or accounting. A target is captured only on a
// live, two-sided, uncrossed quote at most 60 seconds old with displayed size
// at least the fill quantity, a buy marked at the bid and a sale at the ask;
// otherwise it is missing with the first failing reason, never a zero, a
// midpoint or a later quote backdated. Commission is excluded, and stock and
// option captures are never aggregated.

const (
	setupMarkoutFillQueue  = 256
	setupMarkoutSweepEvery = time.Second
)

// setupMarkoutRuntime connects order-journal fills to the durable schedule.
// The lifecycle callback only offers a fill to a bounded queue; persistence
// and quote reads happen on the markout worker so fill handling never waits.
type setupMarkoutRuntime struct {
	store *setuprecord.Markouts
	fills chan orderbook.OrderJournalEvent
	// rescan latches when the queue overflowed; the worker then rebuilds
	// any unscheduled fills from the order journal.
	rescan atomic.Bool

	inFlightMu sync.Mutex
	inFlight   map[string]bool
	// reads is the semaphore for concurrent quote reads; wg tracks them.
	reads chan struct{}
	wg    sync.WaitGroup
	// quote replaces the exact-contract broker read in tests.
	quote func(context.Context, rpc.ContractParams, time.Duration) (setuprecord.MarkoutQuote, error)
}

func newSetupMarkoutRuntime(store *setuprecord.Markouts) *setupMarkoutRuntime {
	return &setupMarkoutRuntime{store: store, fills: make(chan orderbook.OrderJournalEvent, setupMarkoutFillQueue), inFlight: map[string]bool{}, reads: make(chan struct{}, setupMarkoutMaxReads)}
}

// offerSetupMarkoutFill is called after a lifecycle event is durably
// journaled. It never blocks: a full queue latches a journal rescan.
func (s *Server) offerSetupMarkoutFill(ev orderbook.OrderJournalEvent) {
	if s == nil || s.setups.setupMarkouts == nil || !setuprecord.MarkoutEligible(ev) {
		return
	}
	select {
	case s.setups.setupMarkouts.fills <- ev:
	default:
		s.setups.setupMarkouts.rescan.Store(true)
	}
}

func (s *Server) setupMarkoutNow() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) setupMarkoutCalendar() *marketcal.Calendar {
	return marketcal.NewWithClock(s.setupMarkoutNow)
}

// scheduleSetupMarkoutFill persists both horizons for one journaled fill.
func (s *Server) scheduleSetupMarkoutFill(ctx context.Context, ev orderbook.OrderJournalEvent) {
	rt := s.setups.setupMarkouts
	if rt == nil || !setuprecord.MarkoutEligible(ev) {
		return
	}
	now := s.setupMarkoutNow()
	if since := rt.store.TrackingSince(); !ev.At.IsZero() && ev.At.Before(since) {
		return
	}
	if err := rt.store.Add(ctx, setuprecord.MarkoutTargets(ev, s.setupMarkoutCalendar(), now), now); err != nil {
		s.warnf("setup markout schedule for order %s: %v", ev.OrderRef, err)
	}
}

// rescanSetupMarkoutFills schedules every eligible fill journaled since
// tracking began that the schedule does not know yet. It closes the gap left
// by a crash between journal commit and scheduling or by queue overflow; a
// target already past is recorded missing, never captured late.
func (s *Server) rescanSetupMarkoutFills(ctx context.Context) {
	rt := s.setups.setupMarkouts
	if rt == nil || s.orders.orderJournal == nil {
		return
	}
	history, err := s.orders.orderJournal.ReadHistory(ctx)
	if err != nil {
		rt.rescan.Store(true)
		s.warnf("setup markout journal rescan: %v", err)
		return
	}
	since := rt.store.TrackingSince()
	for ev := range orderbook.OrderJournalRows(history.Rows).All() {
		if ctx.Err() != nil {
			return
		}
		if ev.At.Before(since) || !setuprecord.MarkoutEligible(ev) {
			continue
		}
		s.scheduleSetupMarkoutFill(ctx, ev)
	}
}

// sweepSetupMarkouts resolves every pending target whose clock has passed
// without a capture. A later quote is never backdated to the target.
func (s *Server) sweepSetupMarkouts(ctx context.Context, now time.Time) {
	rt := s.setups.setupMarkouts
	if rt == nil {
		return
	}
	var missed []rpc.SetupMarkoutTarget
	for _, t := range rt.store.Pending() {
		if now.After(t.TargetAt) && !rt.isInFlight(t) {
			missed = append(missed, setuprecord.MissingMarkout(t, "capture_window_missed", now))
		}
	}
	if len(missed) == 0 {
		return
	}
	if err := rt.store.Resolve(ctx, missed); err != nil {
		s.warnf("setup markout sweep: %v", err)
	}
}

func (rt *setupMarkoutRuntime) isInFlight(t rpc.SetupMarkoutTarget) bool {
	rt.inFlightMu.Lock()
	defer rt.inFlightMu.Unlock()
	return rt.inFlight[setuprecord.MarkoutKey(t)]
}

// runSetupMarkoutLoop owns scheduling and resolution. It starts with a
// journal rescan so a restart records missed targets with their reason.
func (s *Server) runSetupMarkoutLoop(ctx context.Context) {
	rt := s.setups.setupMarkouts
	if rt == nil {
		return
	}
	s.rescanSetupMarkoutFills(ctx)
	ticker := time.NewTicker(setupMarkoutSweepEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			rt.wg.Wait()
			return
		case ev := <-rt.fills:
			s.scheduleSetupMarkoutFill(ctx, ev)
		case <-ticker.C:
			if rt.rescan.Swap(false) {
				s.rescanSetupMarkoutFills(ctx)
			}
			now := s.setupMarkoutNow()
			s.captureDueSetupMarkouts(ctx, now)
			s.sweepSetupMarkouts(ctx, now)
		}
	}
}
