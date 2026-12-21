// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/pkg/ibkr/twssim"
)

// Canary's two cancel-and-resend paths against the broker's cancel answers:
// the trail's re-price (cancelTrailSale: a resting sale cancelled to be
// sent again a step nearer the bid) and a cut plan's cancel of its resting
// first sale before the cut sells the line (cancelPlanFirstSale). Each
// meets a cancel held in PendingCancel, a fill that races the cancel, a
// cancel the broker carries out and never reports, and a break of the link
// between TWS and IBKR. Whatever the answer, the line is sold once: the
// broker never sells more than is held, and no sale is sent while an
// earlier one may still work.

// workingSells counts the broker's sells of conID still working.
func (d *simDesk) workingSells(conID int) int {
	n := 0
	for _, o := range d.sim.Book().Orders() {
		if o.ConID == conID && o.Action == "SELL" && o.Working() {
			n++
		}
	}
	return n
}

// requireSoldOnce fails unless the broker sold exactly the line and holds
// none of it, and no two sells ever worked together (checked as it ends).
func requireSoldOnce(t *testing.T, d *simDesk, conID int, line float64) {
	t.Helper()
	if sold := d.planBrokerSold(conID); sold != line {
		t.Fatalf("the broker sold %g of the line of %g", sold, line)
	}
	if p, held := d.sim.Book().Position(conID); held {
		t.Fatalf("the broker still holds %g after the line was sold", p.Quantity)
	}
	if n := d.workingSells(conID); n != 0 {
		t.Fatalf("%d sells still work after the line was sold", n)
	}
}

// trailRestingDesk fires a trail whose sale rests at the mid.
func trailRestingDesk(t *testing.T) (*simDesk, rpc.ContractParams, string, twssim.Order) {
	t.Helper()
	d, opt, trail := planFiredDeskMid(t, true, twssim.Fault{Kind: twssim.FaultHold})
	d.planWaitRecord("the sale to rest at the mid", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthSent })
	return d, opt, trail, d.planBrokerOrder(opt.ConID, 20)
}

// trailCancelDesk is trailRestingDesk with the broker's answer to the next
// cancel scripted and the executor's clock moved past one re-price
// interval, so the re-price cancel meets that answer.
func trailCancelDesk(t *testing.T, cancel twssim.Fault) (*simDesk, rpc.ContractParams, string, twssim.Order) {
	t.Helper()
	d, opt, trail, sale := trailRestingDesk(t)
	d.sim.ArmFault(cancel)
	d.advance(queuedTrailRepriceAfter + time.Second)
	d.waitFor("the re-price cancel", 30*time.Second, func() bool { return d.cancels() >= 1 })
	return d, opt, trail, sale
}

// R1. The re-price cancel is held in PendingCancel: the sale still works,
// nothing is sent again over three re-price intervals, and once the broker
// confirms the cancel the next step sells the line.
func TestSimulatedTWSExitPlanRepriceCancelPending(t *testing.T) {
	d, opt, trail, sale := trailCancelDesk(t, twssim.Fault{Kind: twssim.FaultCancelPending})
	d.waitFor("the cancel to be pending at the broker", 15*time.Second, func() bool {
		return brokerOrder(t, d.sim, sale.OrderID).Status == "PendingCancel"
	})
	for range 3 {
		d.advance(queuedTrailRepriceAfter + time.Second)
		if n := len(d.planSells(opt.ConID)); n != 1 {
			t.Fatalf("a sale was sent while the cancel was pending: %d sells", n)
		}
	}
	if rec := d.queuedRecord(trail); rec.State != rpc.QueuedAuthSent || rec.OrderRef == "" {
		t.Fatalf("while the cancel is pending: %s %s", rec.State, rec.HoldCode)
	}
	if err := d.sim.ConfirmCancel(sale.OrderID); err != nil {
		t.Fatal(err)
	}
	rec := d.planDrive("the next step to sell the line", trail, 120*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if sells := d.planSells(opt.ConID); rec.State != rpc.QueuedAuthFilled || len(sells) != 2 || sells[1].LimitPrice >= sells[0].LimitPrice {
		t.Fatalf("%s %s: %d sells %+v", rec.State, rec.Reason, len(sells), sells)
	}
	requireSoldOnce(t, d, opt.ConID, 20)
}

// R2. The resting sale fills as the re-price cancel arrives, and the broker
// refuses the cancel (10148, Filled): the trail ends filled on that one
// sale and sends nothing again.
func TestSimulatedTWSExitPlanRepriceCancelMeetsAFill(t *testing.T) {
	d, opt, trail, _ := trailCancelDesk(t, twssim.Fault{Kind: twssim.FaultCancelFill})
	rec := d.planDrive("the trail to end on the raced fill", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	for range 2 {
		d.advance(queuedTrailRepriceAfter + time.Second)
	}
	if sells := d.planSells(opt.ConID); rec.State != rpc.QueuedAuthFilled || len(sells) != 1 || rec.Watch.SaleFilled != 20 {
		t.Fatalf("%s %s: %d sells, %+v", rec.State, rec.Reason, len(sells), rec.Watch)
	}
	requireSoldOnce(t, d, opt.ConID, 20)
}

// planDeskReconcilable is planDesk on a daemon whose order journal's clock
// a scenario can step past the reconcile grace (sweepPastGrace).
func planDeskReconcilable(t *testing.T) (*simDesk, rpc.ContractParams, *atomic.Int64) {
	t.Helper()
	book, opt := planBook(t, 3, 50, 20)
	d, skew := startSimDeskSkewed(t, twssim.Options{Book: book})
	d.sim.SetMidFill(opt.ConID, true)
	return d, opt, skew
}

// R3. The broker cancels the resting sale and never says so. The trail
// waits on the cancel and sends nothing again; the journal's sweep (past
// its ten-minute grace) closes the order as gone with its end unknown, and
// the trail then holds for the owner to reconcile: it never sends again on
// an order whose fills it cannot know, so the line stays unsold.
func TestSimulatedTWSExitPlanRepriceCancelUnreported(t *testing.T) {
	d, opt, skew := planDeskReconcilable(t)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
	d.planStock(48)
	d.planWaitRecord("the sale to rest at the mid", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthSent })
	sale := d.planBrokerOrder(opt.ConID, 20)
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultCancelSilent})
	d.advance(queuedTrailRepriceAfter + time.Second)
	d.waitFor("the re-price cancel", 30*time.Second, func() bool { return d.cancels() >= 1 })
	if o := brokerOrder(t, d.sim, sale.OrderID); o.Status != "Cancelled" {
		t.Fatalf("the unreported cancel: %+v", o)
	}
	for range 3 {
		d.advance(queuedTrailRepriceAfter + time.Second)
		if n := len(d.planSells(opt.ConID)); n != 1 {
			t.Fatalf("a sale was sent while the cancel was unanswered: %d sells", n)
		}
	}
	if rec := d.queuedRecord(trail); rec.State != rpc.QueuedAuthSent || rec.OrderRef != sale.OrderRef {
		t.Fatalf("before the sweep: %s %s", rec.State, rec.HoldCode)
	}
	d.sweepPastGrace(skew)
	d.waitStatus(sale.OrderRef, func(v rpc.OrderView) bool { return v.LifecycleStatus == rpc.OrderLifecycleClosedReconciled })
	rec := d.planDrive("the trail to hold the sale whose end is unknown", trail, 60*time.Second, func(r queuedAuthRecord) bool {
		return r.HoldCode == queuedHoldTrailSaleUnconfirmed
	})
	for range 2 {
		d.advance(queuedTrailRepriceAfter + time.Second)
	}
	if n, sold := len(d.planSells(opt.ConID)), d.planBrokerSold(opt.ConID); n != 1 || sold != 0 {
		t.Fatalf("after the sweep: %d sells, broker sold %g", n, sold)
	}
	if r := d.queuedRecord(trail); r.HoldCode != queuedHoldTrailSaleUnconfirmed || r.final() {
		t.Fatalf("after the sweep: %s %s", r.State, r.HoldCode)
	}
	t.Logf("held: %s", rec.HoldReason)
}

// R4. The link between TWS and IBKR breaks while the sale rests, and the
// exchange fills it meanwhile; two re-price intervals pass. Restored with
// its data maintained (1102), the fill arrives, any cancel sent meanwhile
// is refused, and the trail ends filled on the one sale.
func TestSimulatedTWSExitPlanSaleFillsWhileTheLinkIsDown(t *testing.T) {
	d, opt, trail, sale := trailRestingDesk(t)
	d.sim.BreakLink()
	if err := d.sim.Fill(sale.OrderID, 0, 0); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		d.advance(queuedTrailRepriceAfter + time.Second)
	}
	if n := len(d.planSells(opt.ConID)); n != 1 {
		t.Fatalf("%d sells sent while the link was down", n)
	}
	if err := d.sim.RestoreLink(twssim.LinkDataMaintained); err != nil {
		t.Fatal(err)
	}
	rec := d.planDrive("the trail to end on the fill made while the link was down", trail, 120*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if sells := d.planSells(opt.ConID); rec.State != rpc.QueuedAuthFilled || len(sells) != 1 {
		t.Fatalf("%s %s: %d sells", rec.State, rec.Reason, len(sells))
	}
	requireSoldOnce(t, d, opt.ConID, 20)
}

// R5. The link breaks while the sale rests, two re-price intervals pass,
// and it returns with its data lost (1101), nothing filled: the re-price
// resumes, one sale at a time, and the line is sold once.
func TestSimulatedTWSExitPlanRepriceAcrossALinkBreak(t *testing.T) {
	d, opt, trail, _ := trailRestingDesk(t)
	d.sim.BreakLink()
	for range 2 {
		d.advance(queuedTrailRepriceAfter + time.Second)
	}
	if n := len(d.planSells(opt.ConID)); n != 1 {
		t.Fatalf("%d sells sent while the link was down", n)
	}
	if err := d.sim.RestoreLink(twssim.LinkDataLost); err != nil {
		t.Fatal(err)
	}
	rec := d.planDrive("the trail to sell after the link returned", trail, 120*time.Second, func(r queuedAuthRecord) bool {
		if n := d.workingSells(opt.ConID); n > 1 {
			t.Fatalf("%d sells work together", n)
		}
		return r.final()
	})
	if rec.State != rpc.QueuedAuthFilled {
		t.Fatalf("%s %s", rec.State, rec.Reason)
	}
	requireSoldOnce(t, d, opt.ConID, 20)
}

// cutFirstSaleCancelDesk is a cut plan whose first sale (10 of 20) rests at
// the broker; the broker's answer to its next cancel is scripted, and two
// closes under the cut level fire the cut, which cancels the first sale.
// before runs after the first sale rests and before the closes.
func cutFirstSaleCancelDesk(t *testing.T, cancel twssim.Fault, before func(d *simDesk, resting twssim.Order)) (*simDesk, rpc.ContractParams, *planClock, string, twssim.Order) {
	t.Helper()
	d, opt := planDesk(t, 50, 20)
	c, trail, resting := cutFirstSaleCancelOn(t, d, opt, cancel, before)
	return d, opt, c, trail, resting
}

// cutFirstSaleCancelOn is cutFirstSaleCancelDesk on a desk already started.
func cutFirstSaleCancelOn(t *testing.T, d *simDesk, opt rpc.ContractParams, cancel twssim.Fault, before func(d *simDesk, resting twssim.Order)) (*planClock, string, twssim.Order) {
	t.Helper()
	planStartIn(t, 6*time.Second, 0)
	c := planCutClock(d, &atomic.Int64{})
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 0.05}, Trail: planCutTrail()})
	first, trail := ids[0], ids[1]
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold}) // the first sale rests
	d.planWaitRecord("the first sale to be sent", first, 60*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthSent })
	resting := d.planBrokerOrder(opt.ConID, 10)
	if cancel.Kind != "" {
		d.sim.ArmFault(cancel)
	}
	if before != nil {
		before(d, resting)
	}
	c.closeAt(trail, 48.60)
	c.closeAt(trail, 48.40)
	d.waitFor("the cancel of the first sale", 60*time.Second, func() bool { return d.cancels() >= 1 })
	return c, trail, resting
}

// retryCancel moves the plan clock past the first-sale cancel's retry and
// wakes the executor.
func (c *planClock) retryCancel() {
	c.to(c.now().Add(queuedPlanCancelRetry + time.Second))
	c.d.srv.engines.tradeProposals.Kick()
	time.Sleep(2 * time.Second)
}

// C9. The cut's cancel of the resting first sale is held in PendingCancel:
// the cut sells nothing while it is pending, and once the broker confirms
// it the cut sells the whole line.
func TestSimulatedTWSCutPlanFirstSaleCancelPending(t *testing.T) {
	d, opt, c, trail, resting := cutFirstSaleCancelDesk(t, twssim.Fault{Kind: twssim.FaultCancelPending}, nil)
	d.waitFor("the cancel to be pending at the broker", 15*time.Second, func() bool {
		return brokerOrder(t, d.sim, resting.OrderID).Status == "PendingCancel"
	})
	for range 2 {
		c.retryCancel()
		if n := len(d.planSells(opt.ConID)); n != 1 {
			t.Fatalf("the cut sold while the first sale's cancel was pending: %d sells", n)
		}
	}
	if err := d.sim.ConfirmCancel(resting.OrderID); err != nil {
		t.Fatal(err)
	}
	rec := d.planWaitRecord("the cut to sell the line", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 2 || sells[1].Quantity != 20 {
		t.Fatalf("%s %s: %d sells %+v", rec.State, rec.Reason, len(sells), sells)
	}
	requireSoldOnce(t, d, opt.ConID, 20)
}

// C10. The resting first sale fills as the cut's cancel arrives (the fill
// that races the cancel). The cut sells only what is still held: 10, not
// 20, and the account never goes short the call.
func TestSimulatedTWSCutPlanFirstSaleFillsAsItIsCancelled(t *testing.T) {
	d, opt, _, trail, resting := cutFirstSaleCancelDesk(t, twssim.Fault{Kind: twssim.FaultCancelFill}, nil)
	rec := d.planWaitRecord("the cut to sell what is left", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if o := brokerOrder(t, d.sim, resting.OrderID); o.Status != "Filled" || o.Filled != 10 {
		t.Fatalf("the raced first sale: %+v", o)
	}
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 2 || sells[1].Quantity != 10 {
		t.Fatalf("%s %s: %d sells %+v", rec.State, rec.Reason, len(sells), sells)
	}
	requireSoldOnce(t, d, opt.ConID, 20)
}

// C11. The broker cancels the resting first sale and never says so. The
// cut sells nothing while the first sale may still work; once the
// journal's sweep closes that order as gone, what the cut does next is
// logged, and it never sells more than is held.
func TestSimulatedTWSCutPlanFirstSaleCancelUnreported(t *testing.T) {
	d, opt, skew := planDeskReconcilable(t)
	c, trail, resting := cutFirstSaleCancelOn(t, d, opt, twssim.Fault{Kind: twssim.FaultCancelSilent}, nil)
	if o := brokerOrder(t, d.sim, resting.OrderID); o.Status != "Cancelled" {
		t.Fatalf("the unreported cancel: %+v", o)
	}
	for range 2 {
		c.retryCancel()
		if n := len(d.planSells(opt.ConID)); n != 1 {
			t.Fatalf("the cut sold while the first sale's cancel was unanswered: %d sells", n)
		}
	}
	if rec := d.queuedRecord(trail); rec.HoldCode != queuedHoldFirstSaleCancelling {
		t.Fatalf("before the sweep: %s %s", rec.State, rec.HoldCode)
	}
	d.sweepPastGrace(skew)
	d.waitStatus(resting.OrderRef, func(v rpc.OrderView) bool { return v.LifecycleStatus == rpc.OrderLifecycleClosedReconciled })
	skew.Store(0) // the sweep has run; evidence read from here on is fresh again
	for range 2 {
		c.retryCancel()
		if n := d.workingSells(opt.ConID); n > 1 {
			t.Fatalf("%d sells work together", n)
		}
	}
	rec := d.queuedRecord(trail)
	if sold := d.planBrokerSold(opt.ConID); sold > 20 {
		t.Fatalf("the broker sold %g of a line of 20", sold)
	}
	t.Logf("after the sweep: %s hold %s %q; %d sells, broker sold %g", rec.State, rec.HoldCode, rec.HoldReason, len(d.planSells(opt.ConID)), d.planBrokerSold(opt.ConID))
}

// C12. The link breaks while the first sale rests, and the exchange fills
// 4 of it meanwhile. Restored (1102), the part fill arrives; the cut then
// fires, cancels the rest of the first sale and sells the 16 still held.
func TestSimulatedTWSCutPlanFirstSaleAcrossALinkBreak(t *testing.T) {
	d, opt, _, trail, resting := cutFirstSaleCancelDesk(t, twssim.Fault{}, func(d *simDesk, resting twssim.Order) {
		d.sim.BreakLink()
		if err := d.sim.Fill(resting.OrderID, 4, 0); err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Second)
		if o := brokerOrder(t, d.sim, resting.OrderID); o.Filled != 0 {
			t.Fatalf("filled while the link was down: %+v", o)
		}
		if err := d.sim.RestoreLink(twssim.LinkDataMaintained); err != nil {
			t.Fatal(err)
		}
		d.waitStatusOf(resting.OrderID, func(v rpc.OrderView) bool { return v.Filled == 4 })
	})
	rec := d.planWaitRecord("the cut to sell what is left", trail, 120*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if o := brokerOrder(t, d.sim, resting.OrderID); o.Filled != 4 || o.Working() {
		t.Fatalf("the first sale after the cut: %+v", o)
	}
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 2 || sells[1].Quantity != 16 {
		t.Fatalf("%s %s: %d sells %+v", rec.State, rec.Reason, len(sells), sells)
	}
	requireSoldOnce(t, d, opt.ConID, 20)
}

// waitStatusOf waits for the daemon's record of the order the broker holds
// under id to satisfy ok.
func (d *simDesk) waitStatusOf(id int, ok func(rpc.OrderView) bool) rpc.OrderView {
	d.t.Helper()
	ref := brokerOrder(d.t, d.sim, id).OrderRef
	return d.waitStatus(ref, ok)
}
