// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/marketcal"
	"github.com/osauer/canary/v3/internal/rpc"
)

// The simulated clock in a scenario: the executor reads the simulator's
// clock (marketcal.SimulatedNow), and an advance ends a wait the product
// times in minutes without changing the minutes it times. Sessions, quotes
// and the preview gates stay on the wall clock, so a scenario keeps its
// advances inside an open session.

// advance moves the executor's clock forward by by and returns once the
// executor has finished a pass that read the new time.
func (d *simDesk) advance(by time.Duration) {
	d.t.Helper()
	d.t.Cleanup(marketcal.ClearSimulatedSessions)
	if _, err := marketcal.AdvanceSimulatedClock(by); err != nil {
		d.t.Fatalf("%v\nlog tail:\n%s", err, tail(d.log.String(), 4000))
	}
}

// advanceTo moves the executor's clock forward to at.
func (d *simDesk) advanceTo(at time.Time) {
	d.t.Helper()
	d.advance(at.Sub(marketcal.SimulatedNow()))
}

// X14b. The opening wait on the simulated clock: a plan armed ten minutes
// before its watch starts reads nothing and sends nothing until the
// executor's clock reaches the start; from there it watches the stock and
// sells the line when the stock falls through it.
func TestSimulatedTWSExitPlanOpeningWaitOnTheSimulatedClock(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	start := planStartIn(t, 10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	if rec := d.queuedRecord(trail); rec.Terms.NotBefore.Sub(start).Abs() > time.Second {
		t.Fatalf("the plan starts at %s, not %s", rec.Terms.NotBefore, start)
	}
	d.advanceTo(start.Add(-30 * time.Second))
	if _, seen := d.srv.tradeProposals.trailLiveFor(trail); seen || len(d.planSells(opt.ConID)) != 0 {
		t.Fatal("the trail read the stock or sold inside its opening wait")
	}
	d.advanceTo(start.Add(time.Second))
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	d.planStock(48)
	d.advance(queuedTrailConfirmAfter)
	d.advance(time.Second)
	rec := d.planWaitRecord("the trail to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	sells := d.planSells(opt.ConID)
	if len(sells) != 1 || rec.QuantitySent != 20 || rec.Watch.TriggeredAt.Before(start) {
		t.Fatalf("%d sells, sent %d, fired %s (start %s)", len(sells), rec.QuantitySent, rec.Watch.TriggeredAt, start)
	}
	requirePlainLimitSell(t, sells[0], opt.ConID, 20)
}

// planDriveStep is how far planDrive moves the executor's clock between
// checks: the trail's confirmation interval, a divisor of its tick and of
// every re-price interval, so a timed step is never overshot by more.
const planDriveStep = queuedTrailConfirmAfter

// planDrive waits for id's record to satisfy ok while time passes for the
// executor: after each second of wall-clock waiting it moves the
// executor's clock planDriveStep forward. It serves a wait the product
// times (a plan's start, the confirmation, a re-price, a window's end);
// a wait on the broker or the account is planWaitRecord's. budget is wall
// time.
func (d *simDesk) planDrive(what, id string, budget time.Duration, ok func(queuedAuthRecord) bool) queuedAuthRecord {
	d.t.Helper()
	deadline := time.Now().Add(budget)
	for {
		if rec := d.queuedRecord(id); ok(rec) {
			return rec
		}
		if time.Now().After(deadline) {
			return d.planWaitRecord(what, id, 0, ok)
		}
		settle := time.Now().Add(time.Second)
		for time.Now().Before(settle) {
			if rec := d.queuedRecord(id); ok(rec) {
				return rec
			}
			time.Sleep(20 * time.Millisecond)
		}
		d.advance(planDriveStep)
	}
}

// pass lets dur pass for the executor, at most one tick at a time, each
// step returning once the executor has finished a pass on it: the
// "nothing more happens" stretch of a scenario, without waiting it out.
func (d *simDesk) pass(dur time.Duration) {
	d.t.Helper()
	for dur > 0 {
		step := min(dur, queuedTrailCheckEvery)
		d.advance(step)
		dur -= step
	}
}
