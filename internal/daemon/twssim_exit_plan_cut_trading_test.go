// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/pkg/ibkr/twssim"
)

// Cut plan scenarios: an exit plan whose line is a cut level (49.00) above
// its stop level (47.00), with SYNA at 50.00. The cut sells after two
// five-minute periods in a row whose last usable read was under it; the stop
// level sells as an exit line does. A scenario moves the plan engine's clock
// (the wall clock plus a skew) to the edges of the periods, so two closes
// take seconds; the periods themselves stay five minutes, as signed.

const (
	planCutLevel  = 49.00
	planStopLevel = 47.00
)

func planCutTrail() *rpc.QueuedPlanTrail {
	return &rpc.QueuedPlanTrail{InitialStopPrice: planStopLevel, CutPrice: planCutLevel}
}

type planClock struct {
	d    *simDesk
	skew *atomic.Int64
}

// planCutClock puts the plan engine of d on the wall clock plus skew.
func planCutClock(d *simDesk, skew *atomic.Int64) *planClock {
	d.srv.engines.tradeProposals.now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	return &planClock{d: d, skew: skew}
}

func (c *planClock) now() time.Time { return time.Now().Add(time.Duration(c.skew.Load())) }

func (c *planClock) to(target time.Time) { c.skew.Store(int64(time.Until(target))) }

// read waits for a usable read of the stock at price taken at or after from
// by the engine's clock.
func (c *planClock) read(trail string, price float64, from time.Time) {
	c.d.t.Helper()
	// Long enough for a plan held unwatched to take up a restored feed; the
	// executor is kicked every second while it waits, as planWaitRecord does.
	kicked := time.Time{}
	c.d.waitFor("a read of the stock", 2*time.Minute, func() bool {
		if time.Since(kicked) >= time.Second {
			c.d.srv.engines.tradeProposals.Kick()
			kicked = time.Now()
		}
		live, ok := c.d.srv.engines.tradeProposals.trailLiveFor(trail)
		return ok && live.code == "" && live.cutLast == price && !live.cutLastAt.Before(from)
	})
}

// periodEndAfter is the first five-minute period end more than lead after
// now: a scenario that moves the clock to lead before it never moves it back.
// Taking the next end whatever the hour put the target behind the plan's
// start in a period's last minutes, and the trail then went unread until the
// wall clock caught up (100 s, and a period end crossed unread).
func (c *planClock) periodEndAfter(lead time.Duration) time.Time {
	const period = queuedCutPeriodMinutes * time.Minute
	return c.now().Add(lead).Truncate(period).Add(period)
}

// closeAt ends a five-minute period with the stock at price: a read twenty
// seconds before its end, then the first read of the next period, which is
// the read that counts the close.
func (c *planClock) closeAt(trail string, price float64) {
	c.d.t.Helper()
	c.d.sim.Book().SetPrice(planSYNA, price)
	end := c.periodEndAfter(20 * time.Second)
	c.to(end.Add(-20 * time.Second))
	c.read(trail, price, end.Add(-20*time.Second))
	c.to(end.Add(time.Second))
	c.read(trail, price, end.Add(time.Second))
}

func planCutDesk(t *testing.T) (*simDesk, rpc.ContractParams, *planClock, string) {
	t.Helper()
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	c := planCutClock(d, &atomic.Int64{})
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planCutTrail()})[0]
	return d, opt, c, trail
}

func cutCloseEvents(t *testing.T, d *simDesk, id string) (counted, restarted int) {
	t.Helper()
	for _, ev := range queuedEventsFor(t, d, id) {
		if ev.Type == queuedEventCutClose {
			if strings.Contains(ev.Reason, "starts again") {
				restarted++
			} else {
				counted++
			}
		}
	}
	return counted, restarted
}

// C1. The terms a cut plan signs, and what is refused: a cut at or under its
// stop level, a cut with a trail percent, a cut that carries over sessions.
func TestSimulatedTWSCutPlanTermsAndRefusals(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	for name, plan := range map[string]rpc.QueuedExitPlanParams{
		"a cut at its stop level":  {Contract: opt, WaitMinutes: planWait, Trail: &rpc.QueuedPlanTrail{InitialStopPrice: 49, CutPrice: 49}},
		"a cut with a trail":       {Contract: opt, WaitMinutes: planWait, Trail: &rpc.QueuedPlanTrail{InitialStopPrice: 47, CutPrice: 49, TrailPercent: 3}},
		"a cut that carries over":  {Contract: opt, WaitMinutes: planWait, Validity: "3d", Trail: planCutTrail()},
		"a cut that is not finite": {Contract: opt, WaitMinutes: planWait, Trail: &rpc.QueuedPlanTrail{InitialStopPrice: 47, CutPrice: -1}},
	} {
		if q := d.preparePlan(plan); q.Accepted || len(q.Blockers) == 0 || q.Blockers[0].Code != "queue_request_invalid" {
			t.Fatalf("%s was not refused: %+v", name, q)
		}
	}
	q := d.preparePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planCutTrail()})
	if !q.Accepted || q.Plan == nil || len(q.Plan.Queues) != 1 {
		t.Fatalf("cut plan refused: %+v", q.Blockers)
	}
	terms := q.Plan.Queues[0].Terms
	st := terms.OwnerOrder.StockTrail
	if terms.Version != queuedPlanCutTermsVersion || st == nil || st.Cut == nil || st.TrailPercent != 0 || st.InitialStopPrice != planStopLevel ||
		*st.Cut != (rpc.QueuedStockCut{Level: planCutLevel, Closes: 2, PeriodMinutes: 5}) || terms.OwnerOrder.Plan.Validity != "" {
		t.Fatalf("cut terms: v%d %+v", terms.Version, st)
	}
	// A plan without a cut signs what it always did.
	old := d.preparePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})
	if !old.Accepted || old.Plan.Queues[0].Terms.Version != queuedPlanTermsVersion || old.Plan.Queues[0].Terms.OwnerOrder.StockTrail.Cut != nil {
		t.Fatalf("trail plan: %+v", old)
	}
}

// C2. A dip of seconds under the cut level sends nothing and counts
// nothing, and a rally never moves the stop level.
func TestSimulatedTWSCutPlanADipDoesNotSell(t *testing.T) {
	d, opt, c, trail := planCutDesk(t)
	// The dip sits a minute inside a period. On the bare wall clock it could
	// fall in a period's last seconds and be that period's close, which
	// counts (one close counted, a release stopped).
	c.to(c.periodEndAfter(time.Minute).Add(-time.Minute))
	d.sim.Book().SetPrice(planSYNA, 48.60)
	c.read(trail, 48.60, c.now().Add(-time.Second))
	c.closeAt(trail, 50)
	c.closeAt(trail, 53)
	rec := d.queuedRecord(trail)
	counted, _ := cutCloseEvents(t, d, trail)
	if n := len(d.planSells(opt.ConID)); n != 0 || counted != 0 || rec.Watch.CutCloses != 0 || !rec.Watch.TriggeredAt.IsZero() {
		t.Fatalf("a dip: %d sells, %d closes counted, %+v", n, counted, rec.Watch)
	}
	// The watch's own state is not asserted: the scenario's clock runs ahead
	// of the wall clock the quotes are timed by, so the view calls them old.
	if w := d.planWatchView(trail); w.StopPrice != planStopLevel || w.HighWater != 0 || w.CutLevel != planCutLevel || w.StockPrice != 53 {
		t.Fatalf("after a rally to 53 the stop level moved: %+v", w)
	}
}

// C3. One close under the cut level, then a close above it: the count
// starts again, and the next close under is the first again.
func TestSimulatedTWSCutPlanACloseBackAboveRestartsTheCount(t *testing.T) {
	d, opt, c, trail := planCutDesk(t)
	c.closeAt(trail, 48.60)
	if rec := d.queuedRecord(trail); rec.Watch.CutCloses != 1 || rec.Watch.CutPeriod.IsZero() {
		t.Fatalf("one close under: %+v", rec.Watch)
	}
	if w := d.planWatchView(trail); w.CutCloses != 1 {
		t.Fatalf("the watch does not show the count: %+v", w)
	}
	c.closeAt(trail, 49.40)
	if rec := d.queuedRecord(trail); rec.Watch.CutCloses != 0 {
		t.Fatalf("a close back above: %+v", rec.Watch)
	}
	c.closeAt(trail, 48.60)
	rec := d.queuedRecord(trail)
	counted, restarted := cutCloseEvents(t, d, trail)
	if n := len(d.planSells(opt.ConID)); n != 0 || rec.Watch.CutCloses != 1 || !rec.Watch.TriggeredAt.IsZero() || counted != 2 || restarted != 1 {
		t.Fatalf("under, above, under: %d sells, %+v, %d counted, %d restarts", n, rec.Watch, counted, restarted)
	}
}

// C4. Two closes in a row under the cut level send one sale of the line.
func TestSimulatedTWSCutPlanTwoClosesSell(t *testing.T) {
	d, opt, c, trail := planCutDesk(t)
	c.closeAt(trail, 48.60)
	if n := len(d.planSells(opt.ConID)); n != 0 {
		t.Fatalf("sold on the first close")
	}
	c.closeAt(trail, 48.40)
	rec := d.planWaitRecord("the cut to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	sells := d.planSells(opt.ConID)
	if len(sells) != 1 || rec.Watch.TriggerKind != queuedTriggerCut || rec.Watch.TriggerPrice != 48.40 || rec.Watch.CutCloses != 2 {
		t.Fatalf("%d sells, %+v", len(sells), rec.Watch)
	}
	requirePlainLimitSell(t, sells[0], opt.ConID, 20)
	if w := d.planWatchView(trail); w.TriggerKind != queuedTriggerCut || w.State != rpc.QueuedWatchTriggered {
		t.Fatalf("watch %+v", w)
	}
	// Staying under the level sends nothing more: the plan has sold its line.
	d.sim.Book().SetPrice(planSYNA, 48.20)
	c.to(c.now().Add(6 * time.Minute))
	d.srv.engines.tradeProposals.Kick()
	time.Sleep(12 * time.Second)
	if n := len(d.planSells(opt.ConID)); n != 1 {
		t.Fatalf("sent %d times", n)
	}
}

// C5. A straight fall to the stop level sells at once, before two closes.
func TestSimulatedTWSCutPlanStraightFallSellsAtTheStopLevel(t *testing.T) {
	d, opt, c, trail := planCutDesk(t)
	// The fall sits two minutes inside a period, as the dip in C2 does: on the
	// bare wall clock a period could end during the fall, under the cut level,
	// and count as its first close.
	c.to(c.periodEndAfter(2 * time.Minute).Add(-2 * time.Minute))
	d.planStock(46.50)
	rec := d.planWaitRecord("the stop level to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if n := len(d.planSells(opt.ConID)); n != 1 || rec.Watch.TriggerKind != queuedTriggerStop || rec.Watch.TriggerPrice != 46.50 || rec.Watch.CutCloses != 0 {
		t.Fatalf("%d sells, %+v", n, rec.Watch)
	}
}

// C6. A period whose end could not be read is no close: under the cut level
// two minutes before the end, no quote across it, under again afterwards
// counts nothing for that period.
func TestSimulatedTWSCutPlanAnUnreadPeriodEndIsNoClose(t *testing.T) {
	d, opt, c, trail := planCutDesk(t)
	end := c.periodEndAfter(2 * time.Minute)
	c.to(end.Add(-2 * time.Minute))
	d.sim.Book().SetPrice(planSYNA, 48.60)
	c.read(trail, 48.60, end.Add(-2*time.Minute))
	if err := d.sim.SetFeed(planSYNA, twssim.FeedNone); err != nil {
		t.Fatal(err)
	}
	c.to(end.Add(-40 * time.Second))
	d.srv.engines.tradeProposals.Kick()
	d.planWaitRecord("the plan held unwatched", trail, 40*time.Second, func(r queuedAuthRecord) bool { return r.HoldCode == queuedHoldStockQuote })
	c.to(end.Add(time.Second))
	if err := d.sim.SetFeed(planSYNA, twssim.FeedLive); err != nil {
		t.Fatal(err)
	}
	c.read(trail, 48.60, end.Add(time.Second))
	rec := d.queuedRecord(trail)
	if counted, _ := cutCloseEvents(t, d, trail); counted != 0 || rec.Watch.CutCloses != 0 || len(d.planSells(opt.ConID)) != 0 {
		t.Fatalf("an unread period end counted: %d, %+v", counted, rec.Watch)
	}
	// The next period, read to its end, is the first close.
	c.closeAt(trail, 48.60)
	if rec := d.queuedRecord(trail); rec.Watch.CutCloses != 1 || len(d.planSells(opt.ConID)) != 0 {
		t.Fatalf("after the gap: %+v", rec.Watch)
	}
}

// C7. A restart between the two closes resumes the count from the record.
func TestSimulatedTWSCutPlanCountSurvivesARestart(t *testing.T) {
	d, stop, db, opt := restartablePlanDesk(t)
	skew := &atomic.Int64{}
	c := planCutClock(d, skew)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planCutTrail()})[0]
	c.closeAt(trail, 48.60)
	if rec := d.queuedRecord(trail); rec.Watch.CutCloses != 1 {
		t.Fatalf("before the restart: %+v", rec.Watch)
	}
	d, _ = restartExitPlanDesk(t, d, stop, db)
	c = planCutClock(d, skew)
	if rec := d.queuedRecord(trail); rec.Watch.CutCloses != 1 || !rec.waiting() || len(d.planSells(opt.ConID)) != 0 {
		t.Fatalf("after the restart: %+v %s", rec.Watch, rec.State)
	}
	c.closeAt(trail, 48.40)
	rec := d.planWaitRecord("the cut to sell after the restart", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if n := len(d.planSells(opt.ConID)); n != 1 || rec.Watch.TriggerKind != queuedTriggerCut {
		t.Fatalf("%d sells, %+v", n, rec.Watch)
	}
}

// C8. A first sale still working at the broker is cancelled before the cut
// sells the line.
func TestSimulatedTWSCutPlanCancelsTheRestingFirstSale(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, 6*time.Second, 0)
	c := planCutClock(d, &atomic.Int64{})
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 0.05}, Trail: planCutTrail()})
	first, trail := ids[0], ids[1]
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold}) // the first sale rests
	d.planWaitRecord("the first sale to be sent", first, 60*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthSent })
	resting := d.planBrokerOrder(opt.ConID, 10)
	c.closeAt(trail, 48.60)
	c.closeAt(trail, 48.40)
	rec := d.planWaitRecord("the cut to sell", trail, 90*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if o := brokerOrder(t, d.sim, resting.OrderID); o.Status != "Cancelled" {
		t.Fatalf("resting first sale %s", o.Status)
	}
	sells := d.planSells(opt.ConID)
	if len(sells) != 2 || rec.QuantitySent != 20 || rec.Watch.TriggerKind != queuedTriggerCut {
		t.Fatalf("%d sells, sent %d, %+v", len(sells), rec.QuantitySent, rec.Watch)
	}
	requirePlainLimitSell(t, sells[1], opt.ConID, 20)
	frames := d.sim.Recorder().Frames()
	cancelAt := slices.IndexFunc(frames, func(f twssim.Frame) bool { return f.Name == "cancelOrder" })
	saleAt := slices.IndexFunc(frames, func(f twssim.Frame) bool {
		return f.Order != nil && !f.Order.WhatIf && f.Order.ConID == opt.ConID && f.Order.Quantity == 20
	})
	if cancelAt < 0 || saleAt < cancelAt {
		t.Fatalf("cancel frame %d, sale frame %d", cancelAt, saleAt)
	}
}
