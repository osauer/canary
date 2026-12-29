// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/daemon/settingsdoc"
	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// Exit plan scenarios: the real daemon against the TWS simulator. The plan
// waits 20 minutes after the open; each scenario's session opened just under
// that long ago (the wall-clock workaround: the simulated daemon has no clock
// seam), so the plan starts seconds from now. SYNA trades at 50.00 a share
// (a cent either side); its options reprice from the stock whenever the stock
// moves. Every figure is invented.

const (
	planSYNA = 900001
	planWait = 20 // minutes after the open
)

// planStartIn opens the US equity and options sessions so a plan's wait ends
// in from now; the sessions close close after that start (zero: 6.5 hours
// after the open, or before the New York day ends). A simulated session is
// dated by its close, so one that ran past midnight would carry tomorrow's
// date, and a scenario that later closes it early would change the date under
// the daemon, which the official calendar never does.
func planStartIn(t *testing.T, in, close time.Duration) time.Time {
	t.Helper()
	clearSimulationAtEnd(t)
	now := time.Now()
	open := now.Add(in - planWait*time.Minute)
	end := open.Add(6*time.Hour + 30*time.Minute)
	ny := marketcal.NYTime(now)
	if day := time.Date(ny.Year(), ny.Month(), ny.Day()+1, 0, 0, -1, 0, ny.Location()); end.After(day) && day.Sub(now) > 20*time.Minute {
		end = day
	}
	if close > 0 {
		end = now.Add(in + close)
	}
	w := marketcal.Window{Open: open, Close: end}
	marketcal.SimulateSession(marketcal.MarketUSEquity, w)
	marketcal.SimulateSession(marketcal.MarketUSOptions, w)
	return now.Add(in)
}

// planDesk is a simulated desk on the option book holding qty of one SYNA
// call (strike, the fourth expiry), with the option's broker contract.
func planDesk(t *testing.T, strike float64, qty float64) (*simDesk, rpc.ContractParams) {
	t.Helper()
	return planDeskOn(t, 3, strike, qty)
}

// planDeskOn is planDesk on the call of the expiry'th listed expiry.
func planDeskOn(t *testing.T, expiry int, strike float64, qty float64) (*simDesk, rpc.ContractParams) {
	t.Helper()
	book, opt := planBook(t, expiry, strike, qty)
	d := startSimDesk(t, twssim.Options{Book: book}, true)
	// The option's market has buyers inside the spread: a sale at the mid
	// fills (a scenario turns it off, or scripts a resting answer).
	d.sim.SetMidFill(opt.ConID, true)
	return d, opt
}

// planBook is planDeskOn's book and the option's broker contract.
func planBook(t *testing.T, expiry int, strike float64, qty float64) (*twssim.Book, rpc.ContractParams) {
	t.Helper()
	now := time.Now()
	setSessions(t, true)
	book := simOptionsBook(t)
	exps := twssim.OptionExpiries(now)
	id, ok := book.OptionConIDFor(planSYNA, exps[expiry], strike, "C")
	if !ok {
		t.Fatalf("no SYNA %s %v call listed", exps[expiry], strike)
	}
	in, _ := book.Contract(id)
	book.SetPosition(id, qty, in.Price*100*0.8)
	// A book long its stock, as an owner's is: a call sale lowers both the
	// stock's and the book's delta, so the exit passes the option cap as a
	// delta-reducing exit.
	book.SetPosition(planSYNA, 2000, 48)
	return book, rpc.ContractParams{ConID: id, Symbol: "SYNA", SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: exps[expiry], Strike: strike, Right: "C", Multiplier: 100, TradingClass: "SYNA"}
}

// planEURDesk is a desk on a EUR-base book holding the same USD line: 20
// SYNA calls at 50 beside 2,000 SYNA shares, with USD cash.
func planEURDesk(t *testing.T) (*simDesk, rpc.ContractParams) {
	t.Helper()
	setSessions(t, true)
	book, err := twssim.ParseBook([]byte(`{"account": "U1234567", "base_currency": "EUR", "cash": {"EUR": 40000, "USD": 100000}, "fx": {"USD": 0.92},
  "positions": [
    {"con_id": 900001, "symbol": "SYNA", "sec_type": "STK", "currency": "USD", "exchange": "SMART", "primary_exchange": "NASDAQ", "quantity": 2000, "avg_cost": 48, "last": 50},
    {"con_id": 930101, "symbol": "SYNA", "sec_type": "OPT", "currency": "USD", "exchange": "SMART", "trading_class": "SYNA", "underlying_con_id": 900001, "right": "C", "strike": 50, "expiry": "+8w", "multiplier": 100, "quantity": 20, "avg_cost": 250, "last": 3}
  ]}`))
	if err != nil {
		t.Fatal(err)
	}
	book.SetPrice(planSYNA, 50) // the call takes its model price from the stock
	in, ok := book.Contract(930101)
	if !ok || book.Base() != "EUR" {
		t.Fatalf("EUR book: %+v", in)
	}
	d := startSimDesk(t, twssim.Options{Book: book}, true)
	d.sim.SetMidFill(in.ConID, true)
	return d, rpc.ContractParams{ConID: in.ConID, Symbol: "SYNA", SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: in.Expiry, Strike: 50, Right: "C", Multiplier: 100, TradingClass: "SYNA"}
}

// forEachPlanBook runs a scenario on the USD-base option book and on a
// EUR-base book holding the same USD line.
func forEachPlanBook(t *testing.T, run func(*testing.T, *simDesk, rpc.ContractParams)) {
	t.Run("usd-base", func(t *testing.T) {
		d, opt := planDesk(t, 50, 20)
		run(t, d, opt)
	})
	t.Run("eur-base", func(t *testing.T) {
		d, opt := planEURDesk(t)
		run(t, d, opt)
	})
}

func (d *simDesk) optionPrice(conID int) float64 {
	in, _ := d.sim.Book().Contract(conID)
	return in.Price
}

// preparePlan is Desk's prepare over RPC.
func (d *simDesk) preparePlan(plan rpc.QueuedExitPlanParams) rpc.TradeProposalQueuePrepareResult {
	d.t.Helper()
	scope := d.srv.engines.tradeProposals.currentScope()
	res, rerr := dispatchJSON[rpc.TradeProposalQueuePrepareResult](d.t, d.srv, rpc.MethodTradeProposalsQueuePrepare,
		rpc.TradeProposalQueuePrepareParams{OwnerOrder: true, AccountID: scope.Account, AccountMode: scope.Mode, ExitPlan: &plan})
	if rerr != nil {
		d.t.Fatalf("prepare: %+v", rerr)
	}
	return res
}

func (d *simDesk) armPlanWith(refs []string, digest string) rpc.TradeProposalQueueResult {
	d.t.Helper()
	res, rerr := dispatchJSON[rpc.TradeProposalQueueResult](d.t, d.srv, rpc.MethodTradeProposalsQueueArm,
		rpc.TradeProposalQueueArmParams{QueuedRefs: refs, PlanDigest: digest, DeskActionID: "desk-action-1", Credential: "passkey", Envelope: `{"signature":"synthetic"}`, Origin: rpc.OrderOriginAgent})
	if rerr != nil {
		d.t.Fatalf("arm: %+v", rerr)
	}
	return res
}

// queuePlan prepares and arms a plan and returns its records' ids, first
// sale (when present) then trail.
func (d *simDesk) queuePlan(plan rpc.QueuedExitPlanParams) []string {
	d.t.Helper()
	q := d.preparePlan(plan)
	if !q.Accepted || q.Plan == nil {
		d.t.Fatalf("plan prepare refused: %+v", q.Blockers)
	}
	res := d.armPlanWith(q.Plan.QueuedRefs, q.Plan.PlanDigest)
	if !res.Accepted || len(res.Queues) != len(q.Plan.Queues) {
		d.t.Fatalf("plan arm refused: %+v", res.Blockers)
	}
	var ids []string
	for _, v := range q.Plan.Queues {
		ids = append(ids, v.Terms.QueueID)
	}
	return ids
}

func planTrail(stop float64) *rpc.QueuedPlanTrail {
	return &rpc.QueuedPlanTrail{TrailPercent: 3, InitialStopPrice: stop}
}

// stock moves SYNA and wakes the executor, as the next tick would.
func (d *simDesk) planStock(price float64) {
	d.sim.Book().SetPrice(planSYNA, price)
	d.srv.engines.tradeProposals.Kick()
}

// planWaitRecord waits on the wall clock for id's record to satisfy ok,
// kicking the executor about once a second so the wait is for the
// executor's work, not its ten-second tick. The executor's clock does not
// move (planDrive moves it).
func (d *simDesk) planWaitRecord(what string, id string, budget time.Duration, ok func(queuedAuthRecord) bool) queuedAuthRecord {
	d.t.Helper()
	deadline := time.Now().Add(budget)
	kicked := time.Now()
	for {
		rec := d.queuedRecord(id)
		if ok(rec) {
			d.settleOnTheWire(rec.OrderRef)
			return rec
		}
		if time.Since(kicked) >= time.Second {
			d.srv.engines.tradeProposals.Kick()
			kicked = time.Now()
		}
		if time.Now().After(deadline) {
			var lines []string
			for line := range strings.SplitSeq(d.log.String(), "\n") {
				if strings.Contains(line, "queued") || strings.Contains(line, "exit plan") || strings.Contains(line, "level=WARN") {
					lines = append(lines, line)
				}
			}
			var states []string
			for _, r := range d.srv.engines.tradeProposals.queued.list() {
				states = append(states, fmt.Sprintf("%s %s %s hold=%s %q reason=%s %q watch=%+v", r.Terms.QueueID, r.Terms.Key, r.State, r.HoldCode, r.HoldReason, r.ReasonCode, r.Reason, r.Watch))
			}
			for _, o := range d.sim.Book().Orders() {
				in, _ := d.sim.Book().Contract(o.ConID)
				states = append(states, fmt.Sprintf("broker order %d %s %g %s lmt %g status %s filled %g (price %g spread %g)", o.OrderID, o.Action, o.Quantity, o.OrderType, o.LimitPrice, o.Status, o.Filled, in.Price, in.Spread))
			}
			d.t.Fatalf("no %s within %s\nrecords:\n%s\nlog:\n%s", what, budget, strings.Join(states, "\n"), tail(strings.Join(lines, "\n"), 6000))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// sells are the transmitted option sells, in order.
func (d *simDesk) planSells(conID int) []twssim.PlaceOrder {
	var out []twssim.PlaceOrder
	for _, o := range d.realPlaces() {
		if o.ConID == conID && o.Action == "SELL" {
			out = append(out, o)
		}
	}
	return out
}

func (d *simDesk) planBrokerOrder(conID int, qty float64) twssim.Order {
	d.t.Helper()
	for _, o := range d.sim.Book().Orders() {
		if o.ConID == conID && o.Action == "SELL" && o.Quantity == qty {
			return o
		}
	}
	d.t.Fatalf("no broker sell of %g for %d", qty, conID)
	return twssim.Order{}
}

func requirePlainLimitSell(t *testing.T, o twssim.PlaceOrder, conID int, qty float64) {
	t.Helper()
	if o.ConID != conID || o.Action != "SELL" || o.Quantity != qty || o.OrderType != "LMT" || o.TIF != "DAY" || o.LimitPrice <= 0 || o.OutsideRTH {
		t.Fatalf("not a plain DAY limit sell of %g: %+v", qty, o)
	}
}

func (d *simDesk) planWatchView(id string) rpc.QueuedTrailWatch {
	d.t.Helper()
	st := d.srv.engines.tradeProposals.QueueStatus(rpc.TradeProposalQueueStatusParams{QueueID: id})
	if st.Queue == nil || st.Queue.Watch == nil {
		d.t.Fatalf("no watch on %s: %+v", id, st)
	}
	return *st.Queue.Watch
}

// X1. Rally then give-back: the first sale sends 10 after the wait and
// fills; the stock rises and the line rises with it; the stock falls to the
// line and the trail sells the remaining 10, once.
func TestSimulatedTWSExitPlanRallyThenGiveBack(t *testing.T) { forEachPlanBook(t, rallyThenGiveBack) }

func rallyThenGiveBack(t *testing.T, d *simDesk, opt rpc.ContractParams) {
	start := planStartIn(t, 8*time.Second, 0)
	minPrice := orderprice.Round(d.optionPrice(opt.ConID) * 0.9)
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: minPrice}, Trail: planTrail(48.50)})
	first, trail := ids[0], ids[1]
	if w := d.planWatchView(trail); w.State != rpc.QueuedWatchWaiting || w.StopPrice != 48.50 {
		t.Fatalf("before the start: %+v", w)
	}
	sent := d.planDrive("the first sale to be sent", first, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if sent.SentAt.Before(start) {
		t.Fatalf("sent at %s, before the wait ended at %s", sent.SentAt, start)
	}
	sells := d.planSells(opt.ConID)
	if len(sells) != 1 {
		t.Fatalf("first sale: %d sells", len(sells))
	}
	requirePlainLimitSell(t, sells[0], opt.ConID, 10)
	if sells[0].LimitPrice < minPrice {
		t.Fatalf("first sale below its minimum: %+v", sells[0])
	}
	d.planWaitRecord("the first sale to fill", first, 30*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthFilled })
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater >= 50 })
	d.planStock(52)
	d.planWaitRecord("the stop to rise with the stock", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 52 && r.Watch.StopPrice == 50.44 })
	d.planStock(53)
	rec := d.planWaitRecord("the stop to rise again", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.StopPrice == 51.41 })
	if w := d.planWatchView(trail); w.State != rpc.QueuedWatchWatching || w.HighWater != 53 || w.StockPrice != 53 {
		t.Fatalf("watching: %+v", w)
	}
	if n := len(d.planSells(opt.ConID)); n != 1 || rec.State != rpc.QueuedAuthArmed {
		t.Fatalf("the rally sold: %d sells, %s", n, rec.State)
	}
	d.planStock(51.40)
	rec = d.planDrive("the trail to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	sells = d.planSells(opt.ConID)
	if len(sells) != 2 {
		t.Fatalf("give-back: %d sells", len(sells))
	}
	requirePlainLimitSell(t, sells[1], opt.ConID, 10)
	if rec.Watch.TriggerPrice != 51.40 || rec.Watch.TriggeredAt.IsZero() || rec.QuantitySent != 10 {
		t.Fatalf("trigger: %+v sent %d", rec.Watch, rec.QuantitySent)
	}
	if w := d.planWatchView(trail); w.State != rpc.QueuedWatchTriggered || w.TriggerPrice != 51.40 {
		t.Fatalf("triggered view: %+v", w)
	}
	d.pass(12 * time.Second)
	if n := len(d.planSells(opt.ConID)); n != 2 {
		t.Fatalf("the trail sold %d times", n-1)
	}
}

// X2. A red open: the stock is under the starting stop at the first check.
// The first sale is withdrawn unsent and one order sells all 20.
func TestSimulatedTWSExitPlanRedOpen(t *testing.T) { forEachPlanBook(t, redOpen) }

func redOpen(t *testing.T, d *simDesk, opt rpc.ContractParams) {
	planStartIn(t, 6*time.Second, 0)
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 0.05}, Trail: planTrail(50.50)})
	first, trail := ids[0], ids[1]
	rec := d.planDrive("the trail to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if f := d.queuedRecord(first); f.State != rpc.QueuedAuthCancelled || f.ReasonCode != queuedReasonPlanStopTriggered || f.PreviewTokenID != "" {
		t.Fatalf("first sale: %s %s", f.State, f.ReasonCode)
	}
	sells := d.planSells(opt.ConID)
	if len(sells) != 1 {
		t.Fatalf("red open: %d sells", len(sells))
	}
	requirePlainLimitSell(t, sells[0], opt.ConID, 20)
	if rec.Watch.TriggerPrice > 50.50 || rec.Watch.StopPrice != 50.50 {
		t.Fatalf("trigger %+v", rec.Watch)
	}
}

// X3. A steady rise to the close: the first sale sends; the trail never
// fires and expires at the window's end with the high recorded. A today-only
// plan ends there, saying the line was not crossed (carry-over scenario d).
func TestSimulatedTWSExitPlanSteadyRiseToTheClose(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, 6*time.Second, 40*time.Second)
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 0.05}, Trail: planTrail(48.50)})
	first, trail := ids[0], ids[1]
	d.planDrive("the first sale to be sent", first, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	for _, p := range []float64{50.5, 51, 51.5} {
		d.planStock(p)
		d.planWaitRecord("the high to follow", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == p })
	}
	rec := d.planDrive("the trail to expire at the close", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	// A today-only plan ends at the close, and says it simply was not crossed.
	if rec.State != rpc.QueuedAuthExpired || rec.ReasonCode != queuedReasonPlanValidityEnded || rec.Watch.HighWater != 51.5 || !rec.Watch.TriggeredAt.IsZero() ||
		!strings.HasPrefix(rec.Reason, "the plan's validity ended and the exit line was not crossed; nothing was sold") || rec.Terms.Version != queuedPlanTermsVersion {
		t.Fatalf("at the close: %s %s %q %+v", rec.State, rec.ReasonCode, rec.Reason, rec.Watch)
	}
	if n := len(d.planSells(opt.ConID)); n != 1 {
		t.Fatalf("%d sells", n)
	}
	if w := d.planWatchView(trail); w.HighWater != 51.5 || w.State != rpc.QueuedWatchUnwatched || w.ReasonCode != queuedReasonPlanValidityEnded {
		t.Fatalf("ended view %+v", w)
	}
}

// X4. The first sale rests unfilled when the line is crossed: its order is
// cancelled at the broker first, then one sale of what is held; two sells
// never work together.
func TestSimulatedTWSExitPlanCancelsTheRestingFirstSale(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, 6*time.Second, 0)
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 0.05}, Trail: planTrail(48.50)})
	first, trail := ids[0], ids[1]
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold}) // the first sale rests
	d.planDrive("the first sale to be sent", first, 60*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthSent })
	resting := d.planBrokerOrder(opt.ConID, 10)
	d.planStock(48)
	d.planDrive("the trail to hold for the cancel", trail, 60*time.Second, func(r queuedAuthRecord) bool {
		return !r.Watch.TriggeredAt.IsZero() && (r.HoldCode == queuedHoldFirstSaleCancelling || r.State == rpc.QueuedAuthSent)
	})
	rec := d.planWaitRecord("the trail to sell", trail, 90*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if f := d.queuedRecord(first); f.State != rpc.QueuedAuthExpiredUnfilled {
		t.Fatalf("first sale %s %s", f.State, f.ReasonCode)
	}
	if o := brokerOrder(t, d.sim, resting.OrderID); o.Status != "Cancelled" {
		t.Fatalf("resting first sale %s", o.Status)
	}
	sells := d.planSells(opt.ConID)
	if len(sells) != 2 || d.cancels() != 1 || rec.QuantitySent != 20 {
		t.Fatalf("%d sells, %d cancels, sent %d", len(sells), d.cancels(), rec.QuantitySent)
	}
	requirePlainLimitSell(t, sells[1], opt.ConID, 20)
	// The cancel went out before the trail's sale.
	frames := d.sim.Recorder().Frames()
	cancelAt := slices.IndexFunc(frames, func(f twssim.Frame) bool { return f.Name == "cancelOrder" })
	saleAt := slices.IndexFunc(frames, func(f twssim.Frame) bool {
		return f.Order != nil && !f.Order.WhatIf && f.Order.ConID == opt.ConID && f.Order.Quantity == 20
	})
	if cancelAt < 0 || saleAt < cancelAt {
		t.Fatalf("cancel frame %d, sale frame %d", cancelAt, saleAt)
	}
}

// X5. The first sale's minimum is never met: it expires unsent, and the
// trail still covers all 20.
func TestSimulatedTWSExitPlanFirstSaleMinimumNeverMet(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, 6*time.Second, 0)
	high := orderprice.Round(d.optionPrice(opt.ConID) * 3)
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: high}, Trail: planTrail(48.50)})
	first, trail := ids[0], ids[1]
	d.planDrive("the first sale to wait for its minimum", first, 60*time.Second, func(r queuedAuthRecord) bool { return r.HoldCode == queuedHoldWorstPrice })
	// Its signed window ends early in the fixture, as at its hour's end, by
	// the executor's clock.
	end := marketcal.SimulatedNow().Add(3 * time.Second)
	if err := d.srv.engines.tradeProposals.queued.update(t.Context(), time.Now(), func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		r := records[first]
		r.Terms.NotAfter = end.UTC()
		r.TermsDigest, _ = queuedTermsDigest(r.Terms)
		return []queuedAuthEvent{r.note("fixture", r.State, time.Now())}
	}); err != nil {
		t.Fatal(err)
	}
	d.planDrive("the first sale to expire unsent", first, 40*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthExpired })
	if n := len(d.planSells(opt.ConID)); n != 0 {
		t.Fatalf("%d sells before the trail", n)
	}
	d.planStock(48)
	rec := d.planDrive("the trail to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	sells := d.planSells(opt.ConID)
	if len(sells) != 1 || rec.QuantitySent != 20 {
		t.Fatalf("%d sells, sent %d", len(sells), rec.QuantitySent)
	}
	requirePlainLimitSell(t, sells[0], opt.ConID, 20)
}

// X6. A trail-only plan in session starts at once. A stale, delayed,
// one-sided or missing stock quote leaves it unwatched: nothing is sent,
// even with the stock under the line, and it resumes when quotes return.
func TestSimulatedTWSExitPlanUnusableStockQuote(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	if err := d.sim.SetFeed(planSYNA, twssim.FeedNone); err != nil {
		t.Fatal(err)
	}
	d.sim.Book().SetPrice(planSYNA, 47)
	before := time.Now()
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})
	trail := ids[0]
	if rec := d.queuedRecord(trail); rec.Terms.NotBefore.Before(before.Add(-time.Second)) || rec.Terms.NotBefore.After(time.Now()) {
		t.Fatalf("a trail-only plan in session starts at once: %s", rec.Terms.NotBefore)
	}
	for _, feed := range []string{twssim.FeedNone, twssim.FeedDelayed, twssim.FeedOneSided} {
		if err := d.sim.SetFeed(planSYNA, feed); err != nil {
			t.Fatal(err)
		}
		d.srv.engines.tradeProposals.Kick()
		rec := d.planWaitRecord("the trail held unwatched ("+feed+")", trail, 40*time.Second, func(r queuedAuthRecord) bool { return r.HoldCode == queuedHoldStockQuote })
		d.pass(12 * time.Second)
		rec = d.queuedRecord(trail)
		if w := d.planWatchView(trail); w.State != rpc.QueuedWatchUnwatched || w.ReasonCode != queuedHoldStockQuote || rec.State != rpc.QueuedAuthHeld || !rec.Watch.TriggeredAt.IsZero() {
			t.Fatalf("%s: %+v %s", feed, w, rec.State)
		}
		if n := len(d.planSells(opt.ConID)); n != 0 {
			t.Fatalf("%s: sold on an unusable quote", feed)
		}
		live, _ := d.srv.engines.tradeProposals.trailLiveFor(trail)
		t.Logf("%s: %s", feed, live.reason)
	}
	if err := d.sim.SetFeed(planSYNA, twssim.FeedLive); err != nil {
		t.Fatal(err)
	}
	d.srv.engines.tradeProposals.Kick()
	rec := d.planDrive("the trail to resume and sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if rec.Watch.TriggerPrice != 47 || len(d.planSells(opt.ConID)) != 1 {
		t.Fatalf("resumed: %+v, %d sells", rec.Watch, len(d.planSells(opt.ConID)))
	}
}

// X7. One bad print below the line for a single check sells nothing.
func TestSimulatedTWSExitPlanOneBadPrint(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	d.sim.Book().SetPrice(planSYNA, 47)
	d.srv.engines.tradeProposals.Kick()
	d.waitFor("one read below the line", 30*time.Second, func() bool {
		live, ok := d.srv.engines.tradeProposals.trailLiveFor(trail)
		return ok && !live.breachAt.IsZero()
	})
	d.sim.Book().SetPrice(planSYNA, 50)
	d.pass(15 * time.Second)
	rec := d.queuedRecord(trail)
	live, _ := d.srv.engines.tradeProposals.trailLiveFor(trail)
	if n := len(d.planSells(opt.ConID)); n != 0 || !rec.Watch.TriggeredAt.IsZero() || !live.breachAt.IsZero() || rec.State != rpc.QueuedAuthArmed {
		t.Fatalf("a single bad print: %d sells, %+v, breach %s, %s", n, rec.Watch, live.breachAt, rec.State)
	}
}

// restartSimDesk stops d's daemon and starts another on the same state, as
// a daemon restart does, against the same simulator.
func restartExitPlanDesk(t *testing.T, d *simDesk, stop func(), db string) (*simDesk, func()) {
	t.Helper()
	stop()
	return startExitPlanDaemon(t, d.sim, db)
}

// startSimDaemon starts a daemon on an existing simulator and state
// database, as startSimDeskPolicies does, and returns its stop. prepare
// changes the daemon before it starts, its clock for one.
func startExitPlanDaemon(t *testing.T, sim *twssim.Server, db string, prepare ...func(*Server)) (*simDesk, func()) {
	t.Helper()
	port := sim.Port()
	cfg, err := (&config.Config{
		Gateway: config.Gateway{Host: "127.0.0.1", Port: &port, ClientID: new(15), Account: SimulatorAccount, TLS: new(false)},
		Trading: config.Trading{Mode: "live"},
	}).Resolve()
	if err != nil {
		t.Fatal(err)
	}
	cfg.CashLedger.URL = "http://127.0.0.1:1/never"
	cfg.Daemon.SetIdleTimeout(0)
	var out *lockedBuffer
	var srv *Server
	var cancel context.CancelFunc
	started := make(chan error, 1)
	// The stopped daemon gives its instance lock back as it winds down; the
	// next one starts once it has, never beside it.
	for attempt := 0; ; attempt++ {
		out = &lockedBuffer{}
		srv = New(Options{Config: cfg, SocketPath: filepath.Join(filepath.Dir(db), "ibkr.sock"), Version: "v3.44.1", Logger: NewLogger(out, "info"),
			StateDatabasePath: db, DisableMacroSources: true, Simulator: true})
		for _, change := range prepare {
			change(srv)
		}
		serving := make(chan struct{}, 1)
		srv.testSeams.initialAcceptLoopStartedForTest = func() { serving <- struct{}{} }
		var ctx context.Context
		ctx, cancel = context.WithCancel(context.Background())
		go func() { started <- srv.Start(ctx) }()
		select {
		case <-serving:
		case err := <-started:
			cancel()
			if errors.Is(err, dial.ErrAlreadyRunning) && attempt < 40 {
				time.Sleep(500 * time.Millisecond)
				continue
			}
			t.Fatalf("daemon stopped at start: %v\n%s", err, out.String())
		case <-time.After(60 * time.Second):
			cancel()
			t.Fatal("daemon did not start")
		}
		break
	}
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		cancel()
		select {
		case <-started:
		case <-time.After(30 * time.Second):
			t.Error("daemon did not stop")
		}
	}
	t.Cleanup(stop)
	d := &simDesk{t: t, sim: sim, srv: srv, log: out}
	d.waitFor("a ready session against the simulator", 30*time.Second, func() bool {
		c := srv.gatewayConnectorForTest()
		return c != nil && c.IsReady() && srv.gateway.postConnectSetupDone.Load()
	})
	dispatchedRegime(t, srv)
	return d, stop
}

// X8. A daemon restart mid-watch: the high water and the stop survive, the
// stop is not lowered, and nothing is sent twice.
// restartablePlanDesk is planDesk (20 calls at 50, sessions in the plan's
// window) with the state database's path, for restarts.
func restartablePlanDesk(t *testing.T) (*simDesk, func(), string, rpc.ContractParams) {
	t.Helper()
	requireSimTier(t)
	planStartIn(t, -10*time.Minute, 0)
	now := time.Now()
	book := simOptionsBook(t)
	exps := twssim.OptionExpiries(now)
	id, _ := book.OptionConIDFor(planSYNA, exps[3], 50, "C")
	book.SetPosition(id, 20, 250)
	book.SetPosition(planSYNA, 2000, 48)
	sim := startSim(t, twssim.Options{Book: book})
	dir := shortTempDir(t)
	for key, sub := range map[string]string{"XDG_STATE_HOME": "state", "XDG_CONFIG_HOME": "config", "XDG_CACHE_HOME": "cache", "XDG_DATA_HOME": "data", "HOME": "home"} {
		t.Setenv(key, filepath.Join(dir, sub))
	}
	if err := WriteSimulatorPolicies(config.PolicyDir(), sim.Book().Base()); err != nil {
		t.Fatal(err)
	}
	db := filepath.Join(dir, "daemon.db")
	sim.SetMidFill(id, true)
	d, stop := startExitPlanDaemon(t, sim, db)
	return d, stop, db, rpc.ContractParams{ConID: id, Symbol: "SYNA", SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: exps[3], Strike: 50, Right: "C", Multiplier: 100, TradingClass: "SYNA"}
}

func TestSimulatedTWSExitPlanSurvivesARestart(t *testing.T) {
	d, stop, db, opt := restartablePlanDesk(t)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planStock(53)
	d.planWaitRecord("the stop to rise", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.StopPrice == 51.41 })
	d, stop = restartExitPlanDesk(t, d, stop, db)
	if rec := d.queuedRecord(trail); rec.Watch.HighWater != 53 || rec.Watch.StopPrice != 51.41 || !rec.waiting() {
		t.Fatalf("after the restart: %+v %s", rec.Watch, rec.State)
	}
	// Below the high, above the line: the stop the high set stands, not one
	// from this lower price.
	d.planStock(52)
	d.waitFor("a read after the restart", 30*time.Second, func() bool {
		live, ok := d.srv.engines.tradeProposals.trailLiveFor(trail)
		return ok && live.price == 52
	})
	if rec := d.queuedRecord(trail); rec.Watch.StopPrice != 51.41 || rec.Watch.HighWater != 53 || len(d.planSells(opt.ConID)) != 0 {
		t.Fatalf("after a lower read: %+v", rec.Watch)
	}
	d.planStock(51)
	d.planDrive("the trail to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	d, _ = restartExitPlanDesk(t, d, stop, db)
	time.Sleep(15 * time.Second)
	if n := len(d.planSells(opt.ConID)); n != 1 {
		t.Fatalf("sent %d times across restarts", n)
	}
	if rec := d.queuedRecord(trail); rec.State != rpc.QueuedAuthSent && rec.State != rpc.QueuedAuthFilled && rec.State != rpc.QueuedAuthExpiredUnfilled {
		t.Fatalf("after the second restart: %s %s", rec.State, rec.ReasonCode)
	}
}

// X9. The option is quoted 60% wide when the line is crossed: the sale
// still works an order. It rests at the mid, says so in the watch with the
// spread and the floor, and fills when a buyer lifts it.
func TestSimulatedTWSExitPlanWideSpreadAtTheTrigger(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	d.sim.SetMidFill(opt.ConID, false)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	if err := d.sim.SetSpread(opt.ConID, 60); err != nil {
		t.Fatal(err)
	}
	d.planStock(48)
	rec := d.planWaitRecord("the sale to rest at the mid", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthSent })
	sells := d.planSells(opt.ConID)
	q := rec.SendQuote
	mid := (*q.Bid + *q.Ask) / 2
	if len(sells) != 1 || math.Abs(sells[0].LimitPrice-mid) > 0.011 || *q.SpreadPct < 55 {
		t.Fatalf("first attempt: %d sells, limit %g, mid %g, spread %g", len(sells), sells[0].LimitPrice, mid, *q.SpreadPct)
	}
	requirePlainLimitSell(t, sells[0], opt.ConID, 20)
	if w := d.planWatchView(trail); w.State != rpc.QueuedWatchTriggered || w.ReasonCode != queuedTrailSaleWideSpread || w.SaleSpreadPct < 55 || math.Abs(w.SaleFloor-mid*0.875) > 1e-6 {
		t.Fatalf("wide view: %+v", w)
	}
	o := d.planBrokerOrder(opt.ConID, 20)
	if err := d.sim.Fill(o.OrderID, 0, o.LimitPrice); err != nil {
		t.Fatal(err)
	}
	rec = d.planWaitRecord("the sale to fill", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if rec.State != rpc.QueuedAuthFilled || d.planBrokerSold(opt.ConID) != 20 {
		t.Fatalf("%s %q, sold %g", rec.State, rec.Reason, d.planBrokerSold(opt.ConID))
	}
}

// X9c. A wide quote that narrows: on the wide quote the steps go no lower
// than mid × (1 − 25/200); once the quote is inside the limit the ordinary
// steps resume and the line sells at the bid.
func TestSimulatedTWSExitPlanWideSpreadNarrows(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	d.sim.SetMidFill(opt.ConID, false)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	if err := d.sim.SetSpread(opt.ConID, 60); err != nil {
		t.Fatal(err)
	}
	d.planStock(48)
	d.planDrive("the steps to reach the floor", trail, 90*time.Second, func(r queuedAuthRecord) bool {
		return r.Watch.SaleStep >= 2 && r.State == rpc.QueuedAuthSent
	})
	if rec := d.queuedRecord(trail); rec.final() {
		t.Fatalf("sold on the wide quote: %s", rec.State)
	}
	for _, ev := range queuedEventsFor(t, d, trail) {
		if ev.Type != queuedEventSending || ev.Quote == nil || ev.Quote.Bid == nil || ev.Quote.Ask == nil {
			continue
		}
		mid := (*ev.Quote.Bid + *ev.Quote.Ask) / 2
		if ev.Limit+1e-9 < mid*0.875 || ev.Limit <= *ev.Quote.Bid {
			t.Fatalf("a wide attempt at %g below the floor of mid %g (bid %g)", ev.Limit, mid, *ev.Quote.Bid)
		}
	}
	if err := d.sim.SetSpread(opt.ConID, 0); err != nil {
		t.Fatal(err)
	}
	d.srv.engines.tradeProposals.Kick()
	rec := d.planDrive("the line to sell at the bid", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if rec.State != rpc.QueuedAuthFilled || d.planBrokerSold(opt.ConID) != 20 {
		t.Fatalf("%s %q, sold %g", rec.State, rec.Reason, d.planBrokerSold(opt.ConID))
	}
	var last queuedAuthEvent
	for _, ev := range queuedEventsFor(t, d, trail) {
		if ev.Type == queuedEventSending {
			last = ev
		}
	}
	if q := last.Quote; q == nil || q.SpreadPct == nil || *q.SpreadPct > 25 || last.SaleStep != "bid" || math.Abs(last.Limit-*q.Bid) > 1e-9 {
		t.Fatalf("the narrow quote did not sell at the bid: %+v", last)
	}
}

// X10. The owner cancels before the trigger: cancelling one record leaves
// the other as it is, and nothing is sent once both are cancelled.
func TestSimulatedTWSExitPlanOwnerCancels(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, 8*time.Second, 0)
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 0.05}, Trail: planTrail(50.50)})
	first, trail := ids[0], ids[1]
	e := d.srv.engines.tradeProposals
	if res, err := e.QueueCancel(t.Context(), rpc.TradeProposalQueueCancelParams{QueueID: first, Origin: rpc.OrderOriginAgent}); err != nil || !res.Accepted {
		t.Fatalf("cancel first sale: %+v %v", res, err)
	}
	if rec := d.queuedRecord(trail); rec.State != rpc.QueuedAuthArmed {
		t.Fatalf("the trail after its first sale was cancelled: %s", rec.State)
	}
	if res, err := e.QueueCancel(t.Context(), rpc.TradeProposalQueueCancelParams{QueueID: trail, Origin: rpc.OrderOriginAgent}); err != nil || !res.Accepted {
		t.Fatalf("cancel trail: %+v %v", res, err)
	}
	d.pass(25 * time.Second)
	if n := len(d.realPlaces()); n != 0 {
		t.Fatalf("sent %d after the owner cancelled", n)
	}
	for _, id := range ids {
		if rec := d.queuedRecord(id); rec.State != rpc.QueuedAuthCancelled || rec.ReasonCode != queuedReasonOwnerCancelled {
			t.Fatalf("%s: %s %s", id, rec.State, rec.ReasonCode)
		}
	}
}

// X11. A hand order working on the same contract holds the trail as today;
// once it is cancelled the trail sells what is held.
func TestSimulatedTWSExitPlanHandOrderHolds(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	high := orderprice.Round(d.optionPrice(opt.ConID) * 3)
	prev, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "SELL", Contract: opt, Quantity: 5, OrderType: "LMT", LimitPrice: &high, Strategy: "explicit-limit", TIF: "DAY"})
	if rerr != nil || !prev.SubmitEligible {
		t.Fatalf("hand preview: %+v %+v", rerr, prev)
	}
	placed, rerr := d.place(prev.PreviewToken)
	if rerr != nil || !placed.Accepted {
		t.Fatalf("hand place: %+v", rerr)
	}
	d.waitStatus(placed.OrderRef, func(v rpc.OrderView) bool { return v.LifecycleStatus == rpc.OrderLifecycleSubmitted })
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planStock(48)
	d.planDrive("the trail to hold behind the hand order", trail, 60*time.Second, func(r queuedAuthRecord) bool {
		return !r.Watch.TriggeredAt.IsZero() && r.HoldCode == queuedHoldHandOrder
	})
	if n := len(d.planSells(opt.ConID)); n != 1 {
		t.Fatalf("%d sells beside the hand order", n)
	}
	if _, rerr := dispatchJSON[rpc.OrderCancelResult](t, d.srv, rpc.MethodOrderCancel, rpc.OrderCancelParams{ID: placed.OrderRef, Origin: rpc.OrderOriginAgent}); rerr != nil {
		t.Fatalf("hand cancel: %+v", rerr)
	}
	rec := d.planWaitRecord("the trail to sell", trail, 90*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	sells := d.planSells(opt.ConID)
	if len(sells) != 2 || rec.QuantitySent != 20 {
		t.Fatalf("%d sells, sent %d", len(sells), rec.QuantitySent)
	}
	requirePlainLimitSell(t, sells[1], opt.ConID, 20)
}

// X12. A 200-call line above both order caps passes as a delta-reducing
// exit. While the exemption fails closed (here the stock is held short
// beside the calls, so the sale would raise the line's absolute delta) the
// trail holds under the cap and
// retries each cycle; it is never cancelled, and it sells the whole line
// once the exemption passes.
func TestSimulatedTWSExitPlanLargeLine(t *testing.T) {
	d, opt := planDesk(t, 50, 200)
	planStartIn(t, -10*time.Minute, 0)
	limits := d.srv.orderLimitsInForce("USD")
	notional := 200 * d.optionPrice(opt.ConID) * 100
	t.Logf("caps: %d contracts, %g notional; the line: 200 at %g (%g)", limits.MaxOptionContracts, limits.CapBase, d.optionPrice(opt.ConID), notional)
	if limits.MaxOptionContracts >= 200 || limits.CapBase >= notional {
		t.Fatalf("the line is not above both caps: %+v", limits)
	}
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.sim.Book().SetPosition(planSYNA, -12000, 48)
	d.sim.PushAccount()
	d.planStock(48)
	rec := d.planDrive("the trail to hold under the cap", trail, 60*time.Second, func(r queuedAuthRecord) bool {
		return !r.Watch.TriggeredAt.IsZero() && r.HoldCode == "order_risk_limit"
	})
	t.Logf("held: %s", rec.HoldReason)
	d.pass(15 * time.Second)
	if rec = d.queuedRecord(trail); !rec.waiting() || len(d.planSells(opt.ConID)) != 0 {
		t.Fatalf("under the cap: %s %s, %d sells", rec.State, rec.ReasonCode, len(d.planSells(opt.ConID)))
	}
	d.sim.Book().SetPosition(planSYNA, 2000, 48)
	d.sim.PushAccount()
	d.srv.engines.tradeProposals.Kick()
	rec = d.planWaitRecord("the trail to sell the line", trail, 120*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) || r.final() })
	sells := d.planSells(opt.ConID)
	if !trailSold(rec) || len(sells) != 1 || rec.QuantitySent != 200 {
		t.Fatalf("%s %s %s: %d sells, sent %d", rec.State, rec.ReasonCode, rec.Reason, len(sells), rec.QuantitySent)
	}
	requirePlainLimitSell(t, sells[0], opt.ConID, 200)
}

// X13. The position is reduced by hand before the trigger: the trail sells
// only what is held. A flat line ends the plan.
func TestSimulatedTWSExitPlanPositionChangedByHand(t *testing.T) {
	t.Run("reduced", func(t *testing.T) {
		d, opt := planDesk(t, 50, 20)
		planStartIn(t, -10*time.Minute, 0)
		trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
		d.planSetLine(opt.ConID, 12)
		d.planStock(48)
		rec := d.planDrive("the trail to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) || r.final() })
		sells := d.planSells(opt.ConID)
		if !trailSold(rec) || len(sells) != 1 || rec.QuantitySent != 12 {
			t.Fatalf("%s %s: %d sells, sent %d", rec.State, rec.ReasonCode, len(sells), rec.QuantitySent)
		}
		requirePlainLimitSell(t, sells[0], opt.ConID, 12)
	})
	t.Run("flat", func(t *testing.T) {
		d, opt := planDesk(t, 50, 20)
		planStartIn(t, 30*time.Second, 0)
		ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 9999}, Trail: planTrail(48.50)})
		d.sim.Book().ClosePosition(opt.ConID)
		d.sim.PushAccount()
		for _, id := range ids {
			rec := d.planDrive("the plan to end", id, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
			if rec.State != rpc.QueuedAuthCancelled || rec.ReasonCode != queuedReasonPositionChanged {
				t.Fatalf("%s: %s %s", id, rec.State, rec.ReasonCode)
			}
		}
		if n := len(d.realPlaces()); n != 0 {
			t.Fatalf("%d sent for a closed line", n)
		}
	})
}

// X14. Plan arm is all-or-nothing: part of the plan, a wrong plan digest or
// the single-record form arms nothing; a third record for the contract and
// side is refused.
func TestSimulatedTWSExitPlanArmIsAllOrNothing(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, 10*time.Minute, 0)
	q := d.preparePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 0.05}, Trail: planTrail(48.50)})
	if !q.Accepted || q.Plan == nil || len(q.Plan.Queues) != 2 || len(q.Plan.QueuedRefs) != 2 || q.Queue != nil || q.QueuedRef != "" {
		t.Fatalf("prepare: %+v", q)
	}
	digests := []string{q.Plan.Queues[0].TermsDigest, q.Plan.Queues[1].TermsDigest}
	if q.Plan.PlanDigest != exitPlanDigest(digests) || q.Plan.Queues[0].Terms.OwnerOrder.Plan.Role != rpc.QueuedPlanRoleFirstSale {
		t.Fatalf("plan digest or order: %+v", q.Plan)
	}
	ft, tt := q.Plan.Queues[0].Terms, q.Plan.Queues[1].Terms
	st := tt.OwnerOrder.StockTrail
	if ft.Version != 3 || tt.Version != 3 || ft.Style != "midpoint_bounded" || ft.MaxQuantity != 10 || ft.WorstPrice != 0.05 || tt.Style != rpc.QueuedAuthStyleStockTrail ||
		tt.MaxQuantity != 20 || tt.PositionQuantity != 20 || tt.WorstPrice != 0 || st == nil || st.Underlying.ConID != planSYNA || st.ReferencePrice != 50 ||
		!ft.NotBefore.Equal(tt.NotBefore) || !ft.NotAfter.Equal(ft.NotBefore.Add(time.Hour)) || tt.NotAfter.Before(ft.NotAfter) {
		t.Fatalf("terms: %+v\n%+v", ft, tt)
	}
	for name, res := range map[string]rpc.TradeProposalQueueResult{
		"one record":   d.armPlanWith(q.Plan.QueuedRefs[1:], exitPlanDigest(digests[1:])),
		"wrong digest": d.armPlanWith(q.Plan.QueuedRefs, exitPlanDigest([]string{digests[1], digests[0]})),
		"single form": func() rpc.TradeProposalQueueResult {
			res, _ := d.srv.engines.tradeProposals.QueueArm(t.Context(), rpc.TradeProposalQueueArmParams{QueuedRef: q.Plan.QueuedRefs[1], TermsDigest: digests[1]})
			return res
		}(),
	} {
		if res.Accepted || len(res.Blockers) == 0 {
			t.Fatalf("%s armed: %+v", name, res)
		}
		for _, v := range q.Plan.Queues {
			if rec := d.queuedRecord(v.Terms.QueueID); rec.State != rpc.QueuedAuthPrepared {
				t.Fatalf("%s: %s left %s", name, v.Terms.QueueID, rec.State)
			}
		}
		t.Logf("%s: %s", name, res.Blockers[0].Code)
	}
	res := d.armPlanWith(q.Plan.QueuedRefs, q.Plan.PlanDigest)
	if !res.Accepted || len(res.Queues) != 2 {
		t.Fatalf("arm: %+v", res.Blockers)
	}
	for _, v := range res.Queues {
		if v.State != rpc.QueuedAuthArmed {
			t.Fatalf("armed view %s", v.State)
		}
	}
	// A third record for the contract and side: another plan, or an owner
	// order.
	again := d.preparePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})
	if again.Accepted || len(again.Blockers) == 0 || again.Blockers[0].Code != queuedIntentExistsCode {
		t.Fatalf("a second plan: %+v", again)
	}
	scope := d.srv.engines.tradeProposals.currentScope()
	limit := 0.05
	order, err := d.srv.engines.tradeProposals.QueuePrepare(t.Context(), rpc.TradeProposalQueuePrepareParams{OwnerOrder: true, AccountID: scope.Account, AccountMode: scope.Mode,
		Order: &rpc.OrderPreviewParams{Contract: opt, Action: "SELL", Quantity: 5, OrderType: "LMT", TIF: "DAY", LimitPrice: &limit}})
	if err != nil || order.Accepted || len(order.Blockers) == 0 || order.Blockers[0].Code != queuedIntentExistsCode {
		t.Fatalf("an owner order beside the plan: %+v %v", order, err)
	}
	// A first sale while the session is past the wait is refused.
	planStartIn(t, -time.Minute, 0)
	late := d.preparePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 0.05}, Trail: planTrail(48.50)})
	if late.Accepted || late.Blockers[0].Code != "queue_not_offered" {
		t.Fatalf("a first sale past the wait: %+v", late)
	}
	short := d.preparePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: 10, Trail: planTrail(48.50)})
	if short.Accepted || short.Blockers[0].Code != "queue_wait_invalid" {
		t.Fatalf("a wait below the opening offset: %+v", short)
	}
}

// X8b. The latch survives a restart: a trail that fired and is held on a
// one-sided option quote restarts still triggered, sells nothing while the stock
// recovers, and sells once the spread narrows.
func TestSimulatedTWSExitPlanLatchSurvivesARestart(t *testing.T) {
	d, stop, db, opt := restartablePlanDesk(t)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	// One-sided: there is no mid, so the fired trail holds with its own
	// reason, distinct from a wide quote's.
	if err := d.sim.SetFeed(opt.ConID, twssim.FeedOneSided); err != nil {
		t.Fatal(err)
	}
	d.planStock(48)
	d.planDrive("the trail to hold on the one-sided quote", trail, 60*time.Second, func(r queuedAuthRecord) bool {
		return !r.Watch.TriggeredAt.IsZero() && r.HoldCode == rpc.ReadinessQuoteUnusable
	})
	if w := d.planWatchView(trail); w.ReasonCode != rpc.ReadinessQuoteUnusable || len(d.planSells(opt.ConID)) != 0 {
		t.Fatalf("one-sided view: %+v", w)
	}
	d, _ = restartExitPlanDesk(t, d, stop, db)
	d.planStock(52)
	time.Sleep(15 * time.Second)
	rec := d.queuedRecord(trail)
	if rec.Watch.TriggeredAt.IsZero() || !rec.waiting() || len(d.planSells(opt.ConID)) != 0 {
		t.Fatalf("after the restart: %+v %s, %d sells", rec.Watch, rec.State, len(d.planSells(opt.ConID)))
	}
	if err := d.sim.SetFeed(opt.ConID, twssim.FeedLive); err != nil {
		t.Fatal(err)
	}
	d.srv.engines.tradeProposals.Kick()
	rec = d.planWaitRecord("the latched trail to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if sells := d.planSells(opt.ConID); len(sells) != 1 || rec.QuantitySent != 20 {
		t.Fatalf("%d sells, sent %d", len(sells), rec.QuantitySent)
	}
}

// planFreeze sets the trading freeze as the owner's settings write does.
func (d *simDesk) planFreeze(on bool) {
	d.t.Helper()
	if err := d.srv.policies.platformSettings.updateWithAudit(d.t.Context(), time.Now(), rpc.OrderOriginHumanTTY, []string{"trading.freeze"}, func(s *settingsdoc.Data) error {
		s.Trading.Freeze = new(on)
		return nil
	}); err != nil {
		d.t.Fatal(err)
	}
}

// X15. At a stress open the plan's signed wait stands for the trail, a
// protective exit; the first sale, a discretionary sale, waits the longer
// of the plan's wait and the stress open's 30 minutes.
func TestSimulatedTWSExitPlanStressOpen(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, 10*time.Minute, 0)
	d.srv.rules.rulesRegimeStageMu.Lock()
	d.srv.rules.rulesRegimeStage = rulesRegimeStageState{Version: rulesRegimeStageStateVer, Bucket: risk.RegimeBucketConfirmed, Stage: rpc.LifecycleQuiet, AsOf: time.Now()}
	d.srv.rules.rulesRegimeStageMu.Unlock()
	if !d.srv.regimeStressOpen(time.Now()) {
		t.Fatal("the fixture does not read confirmed stress")
	}
	q := d.preparePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 0.05}, Trail: planTrail(48.50)})
	if !q.Accepted {
		t.Fatalf("prepare at a stress open: %+v", q.Blockers)
	}
	session, _ := d.srv.previewSession(marketcal.MarketUSOptions, time.Now())
	first, trail := q.Plan.Queues[0].Terms, q.Plan.Queues[1].Terms
	if !trail.NotBefore.Equal(session.Open.Add(planWait*time.Minute).UTC()) || !first.NotBefore.Equal(session.Open.Add(readinessStressOptionsOpeningOffset).UTC()) ||
		!first.NotAfter.Equal(first.NotBefore.Add(time.Hour)) {
		t.Fatalf("open %s: first sale from %s to %s, trail from %s", session.Open, first.NotBefore, first.NotAfter, trail.NotBefore)
	}
	// A wait above the stress offset stands for both.
	long := d.preparePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: 45, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10, MinPrice: 0.05}, Trail: planTrail(48.50)})
	if !long.Accepted || !long.Plan.Queues[0].Terms.NotBefore.Equal(long.Plan.Queues[1].Terms.NotBefore) {
		t.Fatalf("a 45-minute wait at a stress open: %+v", long)
	}
}

// X16. Trading frozen and configuration pausing automation each hold a
// fired trail as the queue rules say; the watch keeps reading the stock
// meanwhile. A protection policy changed after signing does not stop a fired
// trail: it sells on its signed terms once the other holds clear.
func TestSimulatedTWSExitPlanHoldsUnderFreezePauseAndPolicyChange(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planFreeze(true)
	d.planStock(52)
	d.planWaitRecord("the watch to raise the stop under the freeze", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.StopPrice == 50.44 })
	d.planStock(50)
	d.planDrive("the trail to fire and hold frozen", trail, 60*time.Second, func(r queuedAuthRecord) bool {
		return !r.Watch.TriggeredAt.IsZero() && r.HoldCode == rpc.ReadinessTradingFrozen
	})
	if w := d.planWatchView(trail); w.State != rpc.QueuedWatchTriggered || w.ReasonCode != rpc.ReadinessTradingFrozen || w.Reason == "" {
		t.Fatalf("a held, fired trail says why: %+v", w)
	}
	d.srv.addConfigIssue(config.Issue{Key: "[trading]", Problem: "synthetic: runs on Canary's defaults"})
	d.planFreeze(false)
	d.srv.engines.tradeProposals.Kick()
	d.planWaitRecord("the trail to hold on the paused configuration", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.HoldCode == queuedHoldConfigPaused })
	if n := len(d.planSells(opt.ConID)); n != 0 {
		t.Fatalf("%d sells under the freeze or pause", n)
	}
	planChangePolicy(t, d, trail)
	d.srv.policies.configIssuesMu.Lock()
	d.srv.policies.configIssues = nil
	d.srv.policies.configIssuesMu.Unlock()
	d.srv.engines.tradeProposals.Kick()
	rec := d.planWaitRecord("the fired trail to sell despite the policy change", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if n := len(d.planSells(opt.ConID)); n != 1 || rec.QuantitySent != 20 {
		t.Fatalf("%d sells, sent %d", n, rec.QuantitySent)
	}
}

// planChangePolicy makes the policy a record was signed under differ from
// the one in force, as an edit after signing does.
func planChangePolicy(t *testing.T, d *simDesk, id string) {
	t.Helper()
	if err := d.srv.engines.tradeProposals.queued.update(t.Context(), time.Now(), func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		r := records[id]
		r.Terms.PolicyFingerprint.Key += "-before"
		r.TermsDigest, _ = queuedTermsDigest(r.Terms)
		return []queuedAuthEvent{r.note("fixture", r.State, time.Now())}
	}); err != nil {
		t.Fatal(err)
	}
}

// X16b. A trail that has not fired keeps the queue's rule: a policy changed
// after signing holds it, and it never fires, even under the line.
func TestSimulatedTWSExitPlanPolicyChangeHoldsAnUnfiredTrail(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	planChangePolicy(t, d, trail)
	d.planStock(47)
	d.planWaitRecord("the trail to hold on the policy change", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.HoldCode == "queue_policy_changed" })
	d.pass(15 * time.Second)
	rec := d.queuedRecord(trail)
	if n := len(d.planSells(opt.ConID)); n != 0 || !rec.Watch.TriggeredAt.IsZero() || !rec.waiting() {
		t.Fatalf("an unfired trail under a changed policy: %+v %s, %d sells", rec.Watch, rec.State, n)
	}
}

// X17. The broker link drops and returns mid-watch, with the stock moved
// under the line meanwhile: the trail fires only on reads after the link
// returned and sells once.
func TestSimulatedTWSExitPlanBrokerLinkDrops(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	d.sim.Book().SetPrice(planSYNA, 47)
	d.sim.DropSessions()
	rec := d.planDrive("the trail to sell after the link returned", trail, 120*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if sells := d.planSells(opt.ConID); len(sells) != 1 || rec.QuantitySent != 20 || rec.Watch.TriggerPrice != 47 {
		t.Fatalf("%d sells, sent %d, %+v", len(sells), rec.QuantitySent, rec.Watch)
	}
	// It was unwatched while the link was down, and fired only after.
	var order []string
	for _, ev := range queuedEventsFor(t, d, trail) {
		switch {
		case ev.Type == queuedEventHeld && ev.ReasonCode == queuedHoldStockQuote:
			order = append(order, "unwatched")
		case ev.Type == queuedEventResumed:
			order = append(order, "resumed")
		case ev.Type == queuedEventTriggered:
			order = append(order, "triggered")
		}
	}
	// The simulator's reconnect can beat the next read, so a read while the
	// link is down is logged when it happens, not required; when one did, it
	// held the trail unwatched and a later read resumed it before it fired.
	if i := slices.Index(order, "unwatched"); i >= 0 && !slices.Contains(order[i:slices.Index(order, "triggered")], "resumed") {
		t.Fatalf("watch transitions %v", order)
	}
	t.Logf("watch transitions: %v", order)
}

func queuedEventsFor(t *testing.T, d *simDesk, id string) []queuedAuthEvent {
	t.Helper()
	d.srv.engines.tradeProposals.queued.mu.Lock()
	core := d.srv.engines.tradeProposals.queued.core
	d.srv.engines.tradeProposals.queued.mu.Unlock()
	rows, err := core.LoadEvents(t.Context(), corestore.EventQuery{Type: queuedCoreEventType})
	if err != nil {
		t.Fatal(err)
	}
	var out []queuedAuthEvent
	for _, row := range rows {
		var ev queuedAuthEvent
		if json.Unmarshal(row.PayloadJSON, &ev) == nil && ev.QueueID == id {
			out = append(out, ev)
		}
	}
	return out
}

// X18. The stock drops under the line once and its quote then stays as it
// is: the trail fires on the second read, five seconds or more after the
// first by the executor's clock.
func TestSimulatedTWSExitPlanStockRestsUnderTheLine(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	d.planStock(48)
	var first time.Time
	d.waitFor("the first read under the line", 30*time.Second, func() bool {
		live, ok := d.srv.engines.tradeProposals.trailLiveFor(trail)
		first = live.breachAt
		return ok && !first.IsZero()
	})
	rec := d.planDrive("the trail to fire on the unchanged quote", trail, 60*time.Second, func(r queuedAuthRecord) bool { return !r.Watch.TriggeredAt.IsZero() })
	if gap := rec.Watch.TriggeredAt.Sub(first); gap < queuedTrailConfirmAfter || rec.Watch.TriggerPrice != 48 {
		t.Fatalf("fired %s after the first read, at %g", gap, rec.Watch.TriggerPrice)
	}
	d.planWaitRecord("the trail to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if n := len(d.planSells(opt.ConID)); n != 1 {
		t.Fatalf("%d sells", n)
	}
}

// trailSold reports a fired trail whose sale reached the broker: working,
// or filled (a sale at the mid fills at once on a planDesk option).
func trailSold(r queuedAuthRecord) bool {
	return r.State == rpc.QueuedAuthSent || r.State == rpc.QueuedAuthFilled
}

// planFiredDesk is a 20-call desk with a trail-only plan whose first sale
// attempt meets the scripted broker answers, fired by a drop to 48.
func planFiredDesk(t *testing.T, faults ...twssim.Fault) (*simDesk, rpc.ContractParams, string) {
	t.Helper()
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	for _, f := range faults {
		d.sim.ArmFault(f)
	}
	d.planStock(48)
	return d, opt, trail
}

// sold is what the broker filled of the trail's sells.
func (d *simDesk) planBrokerSold(conID int) float64 {
	total := 0.0
	for _, o := range d.sim.Book().Orders() {
		if o.ConID == conID && o.Action == "SELL" {
			total += o.Filled
		}
	}
	return total
}

// X19. The fired trail works its price down: the mid rests, halfway to the
// bid rests, the bid fills; one order at a time, the line sold once.
func TestSimulatedTWSExitPlanStepsDownToTheBid(t *testing.T) {
	d, opt, trail := planFiredDeskMid(t, false)
	rec := d.planDrive("the sale to fill at the bid", trail, 120*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 3 || d.cancels() != 2 || rec.Watch.SaleFilled != 20 || d.planBrokerSold(opt.ConID) != 20 {
		t.Fatalf("%s %s: %d sells, %d cancels, %+v", rec.State, rec.Reason, len(sells), d.cancels(), rec.Watch)
	}
	if !(sells[0].LimitPrice > sells[1].LimitPrice && sells[1].LimitPrice > sells[2].LimitPrice) {
		t.Fatalf("limits did not step down: %g %g %g", sells[0].LimitPrice, sells[1].LimitPrice, sells[2].LimitPrice)
	}
	if got := planSendSteps(t, d, trail); !slices.Equal(got, []string{"mid", "half", "bid"}) {
		t.Fatalf("steps %v", got)
	}
}

// planFiredDeskMid is planFiredDesk with the option's mid fills on or off.
func planFiredDeskMid(t *testing.T, midFill bool, faults ...twssim.Fault) (*simDesk, rpc.ContractParams, string) {
	t.Helper()
	d, opt := planDesk(t, 50, 20)
	d.sim.SetMidFill(opt.ConID, midFill)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	for _, f := range faults {
		d.sim.ArmFault(f)
	}
	d.planStock(48)
	return d, opt, trail
}

// planSendSteps are the price steps of the trail's sends, in order.
func planSendSteps(t *testing.T, d *simDesk, id string) []string {
	var out []string
	for _, ev := range queuedEventsFor(t, d, id) {
		if ev.Type == queuedEventSending {
			out = append(out, ev.SaleStep)
		}
	}
	return out
}

// X19b. A wide option whose market has buyers inside the spread fills at the
// mid on the first attempt. Its midpoint, 1.755, lies between two ticks: the
// sale asks the tick above, and the touch is fixed so that it does so on
// every run, whatever the hour has done to the option's time value.
func TestSimulatedTWSExitPlanWideOptionFillsAtTheMid(t *testing.T) {
	d, opt, trail := planFiredDeskMid(t, true)
	if err := d.sim.SetTouch(opt.ConID, 1.58, 1.93); err != nil {
		t.Fatal(err)
	}
	rec := d.planDrive("the sale to fill", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 1 || d.cancels() != 0 || d.planBrokerSold(opt.ConID) != 20 {
		t.Fatalf("%s: %d sells %+v, %d cancels", rec.State, len(sells), sells, d.cancels())
	}
	if w := d.planWatchView(trail); w.SaleStep != "mid" || w.SaleAttempts != 1 {
		t.Fatalf("watch %+v", w)
	}
}

// X19c. The mid rests; halfway to the bid fills.
func TestSimulatedTWSExitPlanHalfwayFills(t *testing.T) {
	d, opt, trail := planFiredDeskMid(t, true, twssim.Fault{Kind: twssim.FaultHold})
	rec := d.planDrive("the sale to fill", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 2 || d.cancels() != 1 || d.planBrokerSold(opt.ConID) != 20 || sells[1].LimitPrice >= sells[0].LimitPrice {
		t.Fatalf("%s: %d sells %+v, %d cancels", rec.State, len(sells), sells, d.cancels())
	}
	if got := planSendSteps(t, d, trail); !slices.Equal(got, []string{"mid", "half"}) {
		t.Fatalf("steps %v", got)
	}
}

// X19d. On a one-tick market the halfway step would repeat the mid's limit
// on the same quote, so it goes straight to the bid.
func TestSimulatedTWSExitPlanOneTickGoesToTheBid(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	d.sim.SetMidFill(opt.ConID, false)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	if err := d.sim.SetTouch(opt.ConID, 1.60, 1.61); err != nil {
		t.Fatal(err)
	}
	d.planStock(48)
	rec := d.planDrive("the sale to fill", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 2 || sells[1].LimitPrice != 1.60 || d.planBrokerSold(opt.ConID) != 20 {
		t.Fatalf("%s: %d sells %+v", rec.State, len(sells), sells)
	}
	if got := planSendSteps(t, d, trail); !slices.Equal(got, []string{"mid", "bid"}) {
		t.Fatalf("steps %v", got)
	}
	skipped := slices.ContainsFunc(queuedEventsFor(t, d, trail), func(ev queuedAuthEvent) bool { return ev.Type == queuedEventSaleStepSkipped })
	if !skipped {
		t.Fatal("no skipped step journaled")
	}
}

// X20. A partial fill at the mid, then the remainder steps down: only the
// remainder is sent.
func TestSimulatedTWSExitPlanRepriceSellsTheRemainder(t *testing.T) {
	d, opt, trail := planFiredDeskMid(t, true, twssim.Fault{Kind: twssim.FaultPartial, Quantity: 8})
	d.planDrive("the partial fill", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.FilledQuantity == 8 || r.Watch.SaleFilled == 8 })
	rec := d.planDrive("the remainder to sell", trail, 120*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 2 || sells[1].Quantity != 12 || rec.Watch.SaleFilled != 20 || d.planBrokerSold(opt.ConID) != 20 {
		t.Fatalf("%s: %d sells (%+v), %+v, broker sold %g", rec.State, len(sells), sells, rec.Watch, d.planBrokerSold(opt.ConID))
	}
	if got := planSendSteps(t, d, trail); !slices.Equal(got, []string{"mid", "half"}) {
		t.Fatalf("steps %v", got)
	}
}

// X21. The broker rejects the first attempt: the trail stays fired, shows
// the broker's words, and the second attempt sends and fills.
func TestSimulatedTWSExitPlanRetriesARejectedSale(t *testing.T) {
	d, opt, trail := planFiredDesk(t, twssim.Fault{Kind: twssim.FaultReject, Message: "Order rejected - reason:synthetic venue refusal"})
	rec := d.planDrive("the trail to sell after the reject", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 2 || rec.Watch.SaleAttempts != 2 || d.planBrokerSold(opt.ConID) != 20 {
		t.Fatalf("%s %s: %d sells, %+v", rec.State, rec.Reason, len(sells), rec.Watch)
	}
	held := false
	for _, ev := range queuedEventsFor(t, d, trail) {
		if ev.Type == queuedEventHeld && ev.ReasonCode == queuedHoldTrailSaleEnded {
			held = true
			t.Logf("between attempts: %s", ev.Reason)
		}
	}
	if !held {
		t.Fatal("the rejected attempt was not shown as held between attempts")
	}
}

// X22. The connection drops as the sale is sent: whatever the broker did
// with it, it is never sent again blindly. The attempt stays the trail's own
// (sent, or held for reconciliation once the broker shows it gone), the
// re-price only asks for a cancel, and the view says why the line has not
// sold.
func TestSimulatedTWSExitPlanUnclearSaleIsNotRetried(t *testing.T) {
	d, opt, trail := planFiredDesk(t, twssim.Fault{Kind: twssim.FaultDrop})
	d.planWaitRecord("the attempt", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.Watch.SaleAttempts == 1 && r.State != rpc.QueuedAuthSending })
	// The session is back, and four re-price intervals pass on the
	// executor's clock: none sends the attempt again.
	d.waitFor("the broker session to return", 60*time.Second, func() bool {
		c := d.srv.gatewayConnectorForTest()
		return c != nil && c.IsReady()
	})
	for range 4 {
		d.advance(queuedTrailRepriceAfter)
	}
	rec := d.queuedRecord(trail)
	if n := len(d.planSells(opt.ConID)); n != 1 || rec.Watch.SaleAttempts != 1 {
		t.Fatalf("an attempt lost on the wire was sent %d times (%d attempts, %s %s)", n, rec.Watch.SaleAttempts, rec.State, rec.HoldCode)
	}
	w := d.planWatchView(trail)
	if w.State != rpc.QueuedWatchTriggered || w.ReasonCode == "" || w.Reason == "" {
		t.Fatalf("view of an unconfirmed sale: %+v (record %s %s)", w, rec.State, rec.HoldCode)
	}
	t.Logf("record %s; view %s: %s", rec.State, w.ReasonCode, w.Reason)
}

// X23. Re-pricing stops at the window's end: no attempt after it, and the
// record ends with what was sold once the day's order ends.
func TestSimulatedTWSExitPlanRepricingStopsAtTheClose(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 10*time.Minute+100*time.Second)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	for range 10 {
		d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
	}
	d.planStock(48)
	end := d.queuedRecord(trail).Terms.NotAfter
	// The executor's clock walks to the close one re-price interval at a
	// time, so the resting sale is cancelled and sent again on the way.
	d.waitFor("the first attempt", 60*time.Second, func() bool { return len(d.planSells(opt.ConID)) >= 1 })
	for marketcal.SimulatedNow().Before(end.Add(-queuedTrailRepriceAfter - 5*time.Second)) {
		sent := len(d.planSells(opt.ConID))
		d.advance(queuedTrailRepriceAfter + time.Second)
		d.waitFor("the re-priced attempt", 60*time.Second, func() bool { return len(d.planSells(opt.ConID)) > sent })
	}
	d.advanceTo(end.Add(2 * time.Second))
	atClose := len(d.planSells(opt.ConID))
	for range 3 {
		d.advance(15 * time.Second)
	}
	if n := len(d.planSells(opt.ConID)); n != atClose || n < 2 {
		t.Fatalf("%d attempts at the close, %d after", atClose, n)
	}
	d.sim.EndDay()
	rec := d.planWaitRecord("the trail to end with the day's order", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if rec.State != rpc.QueuedAuthExpiredUnfilled && rec.State != rpc.QueuedAuthExpired || rec.ReasonCode != queuedReasonPlanValidityEnded {
		t.Fatalf("at the close: %s %s %s", rec.State, rec.ReasonCode, rec.Reason)
	}
	t.Logf("%d attempts before the close; ended %s", atClose, rec.State)
}

// X24. A restart between the cancel of a resting sale and its re-send
// resumes without a double sell.
func TestSimulatedTWSExitPlanRestartBetweenCancelAndResend(t *testing.T) {
	d, stop, db, opt := restartablePlanDesk(t)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
	d.planStock(48)
	d.planDrive("the resting sale to be cancelled", trail, 90*time.Second, func(r queuedAuthRecord) bool { return !r.Watch.SaleCancelAt.IsZero() })
	// The restart falls between the cancel and the resend, so the broker has
	// ended the sale first. The record notes the cancel before it is sent; in
	// two runs of six under 32 side-by-side copies the restart came first,
	// and the next daemon refused to cancel an order the simulator did not
	// report on the new connection.
	d.waitFor("the broker to end the resting sale", 30*time.Second, func() bool {
		for _, o := range d.sim.Book().Orders() {
			if o.ConID == opt.ConID && o.Action == "SELL" && o.Working() {
				return false
			}
		}
		return true
	})
	d, _ = restartExitPlanDesk(t, d, stop, db)
	rec := d.planWaitRecord("the sale to complete after the restart", trail, 120*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	time.Sleep(15 * time.Second)
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 2 || d.planBrokerSold(opt.ConID) != 20 {
		t.Fatalf("%s %s: %d sells, broker sold %g", rec.State, rec.Reason, len(sells), d.planBrokerSold(opt.ConID))
	}
	if got := planSendSteps(t, d, trail); !slices.Equal(got, []string{"mid", "half"}) || sells[1].LimitPrice >= sells[0].LimitPrice {
		t.Fatalf("after the restart: steps %v, limits %g then %g", got, sells[0].LimitPrice, sells[1].LimitPrice)
	}
}

// X25. A plan signed before the open with no minimum on its first sale: the
// first sale sends its 10 at the mid once its window opens, and the trail
// then covers the remaining 10.
func TestSimulatedTWSExitPlanFirstSaleWithoutMinimum(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, 6*time.Second, 0)
	q := d.preparePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10}, Trail: planTrail(48.50)})
	if !q.Accepted || len(q.Plan.Queues) != 2 {
		t.Fatalf("prepare without a minimum: %+v", q.Blockers)
	}
	if ft := q.Plan.Queues[0].Terms; ft.WorstPrice != 0 || ownerQueueProblem(ft) != "" {
		t.Fatalf("first-sale terms: %+v", ft)
	}
	res := d.armPlanWith(q.Plan.QueuedRefs, q.Plan.PlanDigest)
	if !res.Accepted {
		t.Fatalf("arm: %+v", res.Blockers)
	}
	first, trail := q.Plan.Queues[0].Terms.QueueID, q.Plan.Queues[1].Terms.QueueID
	rec := d.planDrive("the first sale to fill", first, 60*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthFilled })
	sells := d.planSells(opt.ConID)
	if len(sells) != 1 || rec.QuantitySent != 10 {
		t.Fatalf("first sale: %d sells, sent %d", len(sells), rec.QuantitySent)
	}
	requirePlainLimitSell(t, sells[0], opt.ConID, 10)
	if b, a := rec.SendQuote.Bid, rec.SendQuote.Ask; b == nil || a == nil || sells[0].LimitPrice <= *b || sells[0].LimitPrice > *a {
		t.Fatalf("first sale at %g, not at the mid of %+v", sells[0].LimitPrice, rec.SendQuote)
	}
	d.planStock(48)
	tr := d.planDrive("the trail to sell the rest", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells = d.planSells(opt.ConID)
	if tr.State != rpc.QueuedAuthFilled || len(sells) != 2 || sells[1].Quantity != 10 || d.planBrokerSold(opt.ConID) != 20 {
		t.Fatalf("trail %s: %d sells %+v, broker sold %g", tr.State, len(sells), sells, d.planBrokerSold(opt.ConID))
	}
}

// planSetLine sets the held option line as a hand trade would and returns
// once the daemon holds the new quantity.
func (d *simDesk) planSetLine(conID int, qty float64) {
	d.t.Helper()
	d.sim.Book().SetPosition(conID, qty, 250)
	d.sim.PushAccount()
	d.waitHeld(conID, qty)
}

// waitHeld waits until the broker's portfolio rows, as the daemon last read
// them, hold qty of a contract. The simulator's book is ahead of them.
func (d *simDesk) waitHeld(conID int, qty float64) {
	d.t.Helper()
	d.waitFor(fmt.Sprintf("%g of contract %d in the daemon's holdings", qty, conID), 30*time.Second, func() bool {
		c := d.srv.gatewayConnectorForTest()
		if c == nil {
			return false
		}
		rows, err := c.CachedPositions()
		return err == nil && slices.ContainsFunc(rows, func(p *ibkrlib.RawPosition) bool { return p.Contract.ConID == conID && p.Position == qty })
	})
}

// X26. The owner adds to the line before the first sale: it still sends its
// signed 10.
func TestSimulatedTWSExitPlanAddedBeforeTheFirstSale(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, 10*time.Second, 0)
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10}, Trail: planTrail(48.50)})
	d.planSetLine(opt.ConID, 30)
	rec := d.planDrive("the first sale", ids[0], 60*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if rec.State != rpc.QueuedAuthFilled || rec.QuantitySent != 10 {
		t.Fatalf("first sale after an addition: %s %s %q, sent %d", rec.State, rec.ReasonCode, rec.Reason, rec.QuantitySent)
	}
}

// X27. The owner adds to the line before the exit line is crossed: the trail
// sells the whole line held when it fires.
func TestSimulatedTWSExitPlanSellsTheIncreasedLine(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	if st := d.queuedRecord(trail).Terms.OwnerOrder.StockTrail; !st.WholeLine {
		t.Fatal("a new plan's trail is not whole-line")
	}
	d.planSetLine(opt.ConID, 30)
	d.planStock(48)
	rec := d.planDrive("the whole line to sell", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if rec.State != rpc.QueuedAuthFilled || rec.Watch.LineAtTrigger != 30 || rec.Watch.SaleFilled != 30 || d.planBrokerSold(opt.ConID) != 30 {
		t.Fatalf("%s %s: %+v, broker sold %g", rec.State, rec.Reason, rec.Watch, d.planBrokerSold(opt.ConID))
	}
}

// X28. Less is held than the first sale signed: it is withdrawn and says
// why; the trail still covers what is held.
func TestSimulatedTWSExitPlanFirstSaleWithdrawnWhenLessIsHeld(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, 10*time.Second, 0)
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10}, Trail: planTrail(48.50)})
	d.planSetLine(opt.ConID, 6)
	rec := d.planDrive("the first sale to be withdrawn", ids[0], 60*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if rec.State != rpc.QueuedAuthCancelled || rec.ReasonCode != queuedReasonPositionChanged || !strings.Contains(rec.Reason, "less is held") || len(d.planSells(opt.ConID)) != 0 {
		t.Fatalf("first sale: %s %s %q", rec.State, rec.ReasonCode, rec.Reason)
	}
	d.planStock(48)
	tr := d.planDrive("the trail to sell what is held", ids[1], 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if tr.State != rpc.QueuedAuthFilled || d.planBrokerSold(opt.ConID) != 6 {
		t.Fatalf("trail %s, broker sold %g", tr.State, d.planBrokerSold(opt.ConID))
	}
}

// X29. A trail signed in the capped form keeps its cap: an increased line
// sells only the signed maximum.
func TestSimulatedTWSExitPlanCappedTrailKeepsItsCap(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	if err := d.srv.engines.tradeProposals.queued.update(t.Context(), time.Now(), func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		r := records[trail]
		st := *r.Terms.OwnerOrder.StockTrail
		st.WholeLine = false
		o := *r.Terms.OwnerOrder
		o.StockTrail = &st
		r.Terms.OwnerOrder = &o
		r.TermsDigest, _ = queuedTermsDigest(r.Terms)
		return []queuedAuthEvent{r.note("fixture", r.State, time.Now())}
	}); err != nil {
		t.Fatal(err)
	}
	d.planSetLine(opt.ConID, 30)
	d.planStock(48)
	rec := d.planDrive("the capped sale", trail, 90*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if rec.State != rpc.QueuedAuthFilled || d.planBrokerSold(opt.ConID) != 20 {
		t.Fatalf("%s %s, broker sold %g", rec.State, rec.Reason, d.planBrokerSold(opt.ConID))
	}
}

// X30. A plan signed during the session with start in 0: the first sale is
// accepted and sent at once at the mid, and the line watches from the first
// read.
func TestSimulatedTWSExitPlanSignedInSessionStartsNow(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -40*time.Minute, 0)
	signed := time.Now()
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, StartInMinutes: new(0), FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10}, Trail: planTrail(48.50)})
	first, trail := d.queuedRecord(ids[0]), d.queuedRecord(ids[1])
	for _, r := range []queuedAuthRecord{first, trail} {
		if p := r.Terms.OwnerOrder.Plan; p.StartInMinutes == nil || *p.StartInMinutes != 0 || p.WaitMinutes != 0 || r.Terms.NotBefore.Before(signed.Add(-time.Second)) || r.Terms.NotBefore.After(time.Now()) {
			t.Fatalf("%s terms: %+v from %s", p.Role, p, r.Terms.NotBefore)
		}
	}
	if !first.Terms.NotAfter.Equal(first.Terms.NotBefore.Add(time.Hour)) {
		t.Fatalf("first sale window %s to %s", first.Terms.NotBefore, first.Terms.NotAfter)
	}
	rec := d.planWaitRecord("the first sale at once", ids[0], 30*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if rec.State != rpc.QueuedAuthFilled || rec.QuantitySent != 10 {
		t.Fatalf("first sale %s, sent %d", rec.State, rec.QuantitySent)
	}
	if b, a := rec.SendQuote.Bid, rec.SendQuote.Ask; b == nil || a == nil || rec.LimitPrice <= *b || rec.LimitPrice > *a {
		t.Fatalf("first sale at %g, not the mid of %+v", rec.LimitPrice, rec.SendQuote)
	}
	d.planWaitRecord("the line to watch", ids[1], 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
}

// X31. Start in 5 minutes: both records start then, and nothing is sent
// before.
func TestSimulatedTWSExitPlanSignedInSessionStartsLater(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -40*time.Minute, 0)
	signed := time.Now()
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, StartInMinutes: new(5), FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10}, Trail: planTrail(48.50)})
	for _, id := range ids {
		r := d.queuedRecord(id)
		if at := r.Terms.NotBefore.Sub(signed); at < 5*time.Minute-2*time.Second || at > 5*time.Minute+2*time.Second {
			t.Fatalf("%s starts %s after signing", r.Terms.OwnerOrder.Plan.Role, at)
		}
	}
	d.pass(15 * time.Second)
	if n := len(d.realPlaces()); n != 0 {
		t.Fatalf("%d sent before the start", n)
	}
	if w := d.planWatchView(ids[1]); w.State != rpc.QueuedWatchWaiting {
		t.Fatalf("watch before the start: %+v", w)
	}
}

// X32. Signed near the close: the first sale's hour is clipped at the close,
// as is the line's window. Before the open, start_in_minutes is refused.
func TestSimulatedTWSExitPlanSignedNearTheClose(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -40*time.Minute, 60*time.Minute) // closes 20 minutes from now
	ids := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, StartInMinutes: new(0), FirstSale: &rpc.QueuedPlanFirstSale{Quantity: 10}, Trail: planTrail(48.50)})
	first, trail := d.queuedRecord(ids[0]), d.queuedRecord(ids[1])
	session, _ := d.srv.previewSession(marketcal.MarketUSOptions, time.Now())
	if !first.Terms.NotAfter.Equal(session.Close.UTC()) || !trail.Terms.NotAfter.Equal(session.Close.UTC()) {
		t.Fatalf("close %s: first sale until %s, line until %s", session.Close, first.Terms.NotAfter, trail.Terms.NotAfter)
	}
	planStartIn(t, 30*time.Minute, 0) // the session opens later
	marketcal.SimulateSession(marketcal.MarketUSOptions, marketcal.Window{Open: time.Now().Add(30 * time.Minute), Close: time.Now().Add(7 * time.Hour)})
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{Open: time.Now().Add(30 * time.Minute), Close: time.Now().Add(7 * time.Hour)})
	before := d.preparePlan(rpc.QueuedExitPlanParams{Contract: opt, StartInMinutes: new(0), Trail: planTrail(48.50)})
	if before.Accepted || before.Blockers[0].Code != "queue_wait_invalid" {
		t.Fatalf("start_in before the open: %+v", before)
	}
}

// Carry-over plans (version 4). The simulator's sessions follow one another
// within minutes of wall-clock time (marketcal.SimulateSessions); a later
// session is re-installed opening just under the plan's wait ago, so its
// watch starts seconds from now, as planStartIn does for the first.

// planSessions installs consecutive sessions on the US equity and options
// markets alike.
func planSessions(t *testing.T, ws ...marketcal.Window) {
	t.Helper()
	clearSimulationAtEnd(t)
	marketcal.SimulateSessions(marketcal.MarketUSEquity, ws...)
	marketcal.SimulateSessions(marketcal.MarketUSOptions, ws...)
}

// planOpenIn is a later session re-installed to open so its watch (the
// plan's wait after the open) starts in from now on the executor's clock; it
// closes an hour later.
func planOpenIn(in time.Duration) marketcal.Window {
	open := marketcal.SimulatedNow().Add(in - planWait*time.Minute)
	return marketcal.Window{Open: open, Close: open.Add(time.Hour + planWait*time.Minute)}
}

// planClosed is a session re-installed to have closed two seconds ago on the
// executor's clock, so a scenario reaches the close without waiting for it.
func planClosed(w marketcal.Window) marketcal.Window {
	w.Close = marketcal.SimulatedNow().Add(-2 * time.Second)
	return w
}

// queuePlanFor prepares and arms a plan and returns its trail's terms.
func (d *simDesk) queuePlanFor(plan rpc.QueuedExitPlanParams) rpc.QueuedAuthTerms {
	d.t.Helper()
	q := d.preparePlan(plan)
	if !q.Accepted || q.Plan == nil {
		d.t.Fatalf("plan prepare refused: %+v", q.Blockers)
	}
	if res := d.armPlanWith(q.Plan.QueuedRefs, q.Plan.PlanDigest); !res.Accepted {
		d.t.Fatalf("plan arm refused: %+v", res.Blockers)
	}
	return q.Plan.Queues[len(q.Plan.Queues)-1].Terms
}

// simDate is the date of the k-th simulated session after w: k days after
// w's close in New York, as marketcal dates it.
func simDate(t *testing.T, w marketcal.Window, k int) string {
	t.Helper()
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	return w.Close.In(ny).AddDate(0, 0, k).Format(time.DateOnly)
}

// X30 (carry-over a). A three-session plan not crossed on day one survives
// the close and a daemon restart overnight with its high and line, never
// watches between sessions, and is crossed on day two after its wait, then
// sells down the ladder in plain DAY limits.
func TestSimulatedTWSExitPlanCarriesOverTheNight(t *testing.T) {
	d, stop, db, opt := restartablePlanDesk(t)
	now := time.Now()
	day1 := marketcal.Window{Open: now.Add(-30 * time.Minute), Close: now.Add(40 * time.Second)}
	day2 := marketcal.Window{Open: now.Add(2 * time.Hour), Close: now.Add(3 * time.Hour)}
	day3 := marketcal.Window{Open: now.Add(4 * time.Hour), Close: now.Add(5 * time.Hour)}
	planSessions(t, day1, day2, day3)
	terms := d.queuePlanFor(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50), Validity: "3d"})
	plan := terms.OwnerOrder.Plan
	if terms.Version != queuedPlanSessionsTermsVersion || !terms.NotAfter.Equal(day3.Close) || plan.Validity != "3d" || plan.ValidUntil != simDate(t, day1, 2) ||
		plan.ResumeWaitMinutes != planWait || terms.TIF != rpc.OrderTIFDay {
		t.Fatalf("carry-over terms: v%d %s %+v", terms.Version, terms.NotAfter, plan)
	}
	trail := terms.QueueID
	d.planStock(53)
	d.planWaitRecord("the stop to rise", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.StopPrice == 51.41 })
	day1 = planClosed(day1)
	planSessions(t, day1, day2, day3)
	d.sim.EndDay()
	d.srv.engines.tradeProposals.Kick()
	d.planWaitRecord("the trail to wait for day two", trail, 30*time.Second, func(r queuedAuthRecord) bool {
		return r.State == rpc.QueuedAuthHeld && r.HoldCode == rpc.ReadinessMarketClosed
	})
	if w := d.planWatchView(trail); w.State != rpc.QueuedWatchWaiting || !w.NextWatchAt.Equal(day2.Open.Add(planWait*time.Minute)) {
		t.Fatalf("overnight view: %+v", w)
	}
	// Overnight the daemon restarts and the stock trades under the line in
	// the dark: nothing is read, nothing fires.
	d, stop = restartExitPlanDesk(t, d, stop, db)
	defer stop()
	rec := d.queuedRecord(trail)
	if rec.final() || rec.Watch.HighWater != 53 || rec.Watch.StopPrice != 51.41 {
		t.Fatalf("after the restart: %s %+v", rec.State, rec.Watch)
	}
	d.planStock(51)
	d.pass(12 * time.Second)
	if rec = d.queuedRecord(trail); !rec.Watch.TriggeredAt.IsZero() || len(d.planSells(opt.ConID)) != 0 {
		t.Fatalf("fired overnight: %+v, %d sells", rec.Watch, len(d.planSells(opt.ConID)))
	}
	if _, seen := d.srv.engines.tradeProposals.trailLiveFor(trail); seen {
		t.Fatal("the stock was read between sessions")
	}
	// Day two opens above the line; the trail watches from its wait, then
	// the stock gives back and the sale walks from the mid to the bid.
	d.planStock(52)
	d.sim.SetMidFill(opt.ConID, false)
	day2 = planOpenIn(4 * time.Second)
	watchFrom := day2.Open.Add(planWait * time.Minute)
	planSessions(t, day1, day2, day3)
	d.srv.engines.tradeProposals.Kick()
	d.driveUntil("day two's first read", 40*time.Second, func() bool {
		live, ok := d.srv.engines.tradeProposals.trailLiveFor(trail)
		return ok && live.price == 52
	})
	if marketcal.SimulatedNow().Before(watchFrom) {
		t.Fatal("watched before the wait after the open")
	}
	if rec = d.queuedRecord(trail); rec.Watch.StopPrice != 51.41 || !rec.Watch.TriggeredAt.IsZero() {
		t.Fatalf("day two: %+v", rec.Watch)
	}
	d.planStock(51)
	rec = d.planDrive("the sale to fill at the bid", trail, 120*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || len(sells) != 3 || rec.Watch.SaleFilled != 20 || rec.Watch.TriggeredAt.Before(watchFrom) {
		t.Fatalf("%s %s: %d sells, %+v", rec.State, rec.Reason, len(sells), rec.Watch)
	}
	for _, o := range sells {
		requirePlainLimitSell(t, o, opt.ConID, 20)
	}
	if got := planSendSteps(t, d, trail); !slices.Equal(got, []string{"mid", "half", "bid"}) {
		t.Fatalf("steps %v", got)
	}
}

// X31 (carry-over b). The stock gaps under the line overnight: at the next
// open the trail fires once its wait after the open has passed, never in
// the opening minutes.
func TestSimulatedTWSExitPlanGapBelowTheLineAtTheOpen(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	now := time.Now()
	day1 := marketcal.Window{Open: now.Add(-30 * time.Minute), Close: now.Add(30 * time.Second)}
	day2 := marketcal.Window{Open: now.Add(2 * time.Hour), Close: now.Add(3 * time.Hour)}
	planSessions(t, day1, day2)
	trail := d.queuePlanFor(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50), Validity: "2d"}).QueueID
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	day1 = planClosed(day1)
	planSessions(t, day1, day2)
	d.advance(time.Second) // the executor has seen the close before the stock moves
	d.planStock(47)
	// Day two opens with the stock already under the line; the opening wait
	// still holds the trail for its last 10 seconds.
	day2 = planOpenIn(10 * time.Second)
	watchFrom := day2.Open.Add(planWait * time.Minute)
	planSessions(t, day1, day2)
	d.srv.engines.tradeProposals.Kick()
	d.planWaitRecord("the opening wait", trail, 10*time.Second, func(r queuedAuthRecord) bool { return r.HoldCode == rpc.ReadinessOpeningWindow })
	rec := d.planDrive("the trail to sell", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	if rec.Watch.TriggeredAt.Before(watchFrom) || rec.Watch.TriggerPrice != 47 {
		t.Fatalf("fired %s, the wait ended %s: %+v", rec.Watch.TriggeredAt, watchFrom, rec.Watch)
	}
	sells := d.planSells(opt.ConID)
	if len(sells) != 1 {
		t.Fatalf("gap: %d sells", len(sells))
	}
	requirePlainLimitSell(t, sells[0], opt.ConID, 20)
}

// X32 (carry-over c). Until cancelled ends with the contract: the plan's
// last session is the option's last trading day, however many sessions the
// calendar lists after it, and its end says so.
func TestSimulatedTWSExitPlanUntilCancelledEndsWithTheContract(t *testing.T) {
	d, opt := planDeskOn(t, 0, 50, 20)
	now := time.Now()
	ws := []marketcal.Window{{Open: now.Add(-30 * time.Minute), Close: now.Add(30 * time.Minute)}}
	expiry, _ := time.Parse("20060102", opt.Expiry)
	last := int(expiry.Sub(ws[0].Open.UTC().Truncate(24*time.Hour)) / (24 * time.Hour))
	for k := 1; k <= last+2; k++ {
		open := now.Add(time.Duration(k) * time.Hour)
		ws = append(ws, marketcal.Window{Open: open, Close: open.Add(30 * time.Minute)})
	}
	planSessions(t, ws...)
	for _, validity := range []string{"gtc", "40d"} {
		terms := d.queuePlanFor(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50), Validity: validity})
		if plan := terms.OwnerOrder.Plan; terms.Version != queuedPlanSessionsTermsVersion || plan.ValidUntil != expiry.Format(time.DateOnly) ||
			!terms.NotAfter.Equal(ws[last].Close) || plan.Validity != validity {
			t.Fatalf("%s: until %s at %s, want %s at %s", validity, plan.ValidUntil, terms.NotAfter, expiry.Format(time.DateOnly), ws[last].Close)
		}
		rec := d.queuedRecord(terms.QueueID)
		if code, reason := d.srv.engines.tradeProposals.planEndReason(rec); code != queuedReasonPlanContractExpired || !strings.Contains(reason, "last trading day") {
			t.Fatalf("%s: ends %s %q", validity, code, reason)
		}
		if res, err := d.srv.engines.tradeProposals.QueueCancel(t.Context(), rpc.TradeProposalQueueCancelParams{QueueID: terms.QueueID, Origin: rpc.OrderOriginAgent}); err != nil || !res.Accepted {
			t.Fatalf("cancel: %+v %v", res, err)
		}
	}
}

// X33. A sale in progress at the close: the line was crossed and the sale
// rests unfilled when the session ends; the day's order ends with it, and
// the next session sells what is held, starting again at the mid.
func TestSimulatedTWSExitPlanSaleResumesAtTheNextOpen(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	now := time.Now()
	day1 := marketcal.Window{Open: now.Add(-30 * time.Minute), Close: now.Add(45 * time.Second)}
	day2 := marketcal.Window{Open: now.Add(2 * time.Hour), Close: now.Add(3 * time.Hour)}
	planSessions(t, day1, day2)
	trail := d.queuePlanFor(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50), Validity: "2d"}).QueueID
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	for range 10 {
		d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
	}
	d.planStock(48)
	d.planWaitRecord("the sale to be sent", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthSent })
	day1 = planClosed(day1)
	planSessions(t, day1, day2)
	d.sim.EndDay()
	d.sim.ClearFaults()
	d.srv.engines.tradeProposals.Kick()
	rec := d.planWaitRecord("the sale to wait for day two", trail, 30*time.Second, func(r queuedAuthRecord) bool {
		return r.State == rpc.QueuedAuthHeld && r.HoldCode == rpc.ReadinessMarketClosed && r.OrderRef == ""
	})
	dayOne := len(d.planSells(opt.ConID))
	if rec.Watch.TriggeredAt.IsZero() || rec.Watch.SaleFilled != 0 || dayOne < 1 {
		t.Fatalf("at the close: %+v, %d sells", rec.Watch, dayOne)
	}
	if w := d.planWatchView(trail); w.State != rpc.QueuedWatchTriggered || !w.NextWatchAt.Equal(day2.Open.Add(planWait*time.Minute)) {
		t.Fatalf("overnight view: %+v", w)
	}
	d.pass(12 * time.Second)
	if n := len(d.planSells(opt.ConID)); n != dayOne {
		t.Fatalf("sold between sessions: %d then %d", dayOne, n)
	}
	day2 = planOpenIn(4 * time.Second)
	planSessions(t, day1, day2)
	d.srv.engines.tradeProposals.Kick()
	rec = d.planDrive("the sale to complete on day two", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	steps := planSendSteps(t, d, trail)
	if rec.State != rpc.QueuedAuthFilled || rec.Watch.SaleFilled != 20 || len(steps) != dayOne+1 || steps[dayOne] != "mid" {
		t.Fatalf("day two: %s %s, steps %v", rec.State, rec.Reason, steps)
	}
	requirePlainLimitSell(t, d.planSells(opt.ConID)[dayOne], opt.ConID, 20)
}

// carriedSale fires a two-session plan on day one with its sale resting at
// the broker, stops the daemon, runs down (the broker meanwhile), closes the
// session, restarts the daemon and opens day two with its watch seconds
// away. It returns the desk, the option and the trail.
func carriedSale(t *testing.T, down func(d *simDesk, opt rpc.ContractParams, working twssim.Order)) (*simDesk, rpc.ContractParams, string) {
	t.Helper()
	d, stop, db, opt := restartablePlanDesk(t)
	now := time.Now()
	day1 := marketcal.Window{Open: now.Add(-30 * time.Minute), Close: now.Add(45 * time.Second)}
	day2 := marketcal.Window{Open: now.Add(2 * time.Hour), Close: now.Add(3 * time.Hour)}
	planSessions(t, day1, day2)
	trail := d.queuePlanFor(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50), Validity: "2d"}).QueueID
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	for range 10 {
		d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultHold})
	}
	d.planStock(48)
	d.planWaitRecord("the sale to be sent", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.State == rpc.QueuedAuthSent })
	stop()
	var working twssim.Order
	for _, o := range d.sim.Book().Orders() {
		if o.ConID == opt.ConID && o.Action == "SELL" && o.Working() {
			working = o
		}
	}
	if working.OrderID == 0 {
		t.Fatal("no resting sale at the close")
	}
	if down != nil {
		down(d, opt, working)
	}
	day1 = planClosed(day1)
	planSessions(t, day1, day2)
	d.sim.EndDay()
	d.sim.ClearFaults()
	d, stop = startExitPlanDaemon(t, d.sim, db)
	t.Cleanup(stop)
	if rec := d.queuedRecord(trail); rec.State != rpc.QueuedAuthSent || rec.OrderRef == "" {
		t.Fatalf("after the restart: %s %q", rec.State, rec.OrderRef)
	}
	planSessions(t, day1, planOpenIn(4*time.Second))
	d.srv.engines.tradeProposals.Kick()
	return d, opt, trail
}

// X34. The daemon is down when the session closes on a resting sale: the
// broker ends the DAY order unseen. At the next session's resume the sale is
// settled from the broker's open orders and position, and what is held is
// sold from the mid; nothing waits for the rest of the validity.
func TestSimulatedTWSExitPlanSaleAcrossAClosedRestart(t *testing.T) {
	d, opt, trail := carriedSale(t, nil)
	rec := d.planDrive("the sale to complete on day two", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells := d.planSells(opt.ConID)
	steps := planSendSteps(t, d, trail)
	if rec.State != rpc.QueuedAuthFilled || d.planBrokerSold(opt.ConID) != 20 || len(sells) != 2 || steps[len(steps)-1] != "mid" {
		t.Fatalf("day two: %s %q, %d sells, steps %v", rec.State, rec.Reason, len(sells), steps)
	}
	requirePlainLimitSell(t, sells[1], opt.ConID, 20)
}

// X35. Part of the resting sale filled before the close, unseen by the
// daemon: the next session sells only what is still held.
func TestSimulatedTWSExitPlanPartFilledAcrossAClosedRestart(t *testing.T) {
	d, opt, trail := carriedSale(t, func(d *simDesk, _ rpc.ContractParams, working twssim.Order) {
		if err := d.sim.Fill(working.OrderID, 8, 0); err != nil {
			t.Fatal(err)
		}
	})
	rec := d.planDrive("the rest to sell on day two", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	sells := d.planSells(opt.ConID)
	if rec.State != rpc.QueuedAuthFilled || d.planBrokerSold(opt.ConID) != 20 || len(sells) != 2 {
		t.Fatalf("day two: %s %q, %d sells, sold %g", rec.State, rec.Reason, len(sells), d.planBrokerSold(opt.ConID))
	}
	requirePlainLimitSell(t, sells[1], opt.ConID, 12)
}

// X36. The resting sale filled while the daemon was down: the line is gone,
// and the plan ends sold at the next session without another order.
func TestSimulatedTWSExitPlanFilledWhileDown(t *testing.T) {
	d, opt, trail := carriedSale(t, func(d *simDesk, _ rpc.ContractParams, working twssim.Order) {
		if err := d.sim.Fill(working.OrderID, 0, 0); err != nil {
			t.Fatal(err)
		}
	})
	rec := d.planDrive("the plan to end sold", trail, 60*time.Second, func(r queuedAuthRecord) bool { return r.final() })
	if rec.State != rpc.QueuedAuthFilled || len(d.planSells(opt.ConID)) != 1 {
		t.Fatalf("day two: %s %s %q, %d sells", rec.State, rec.ReasonCode, rec.Reason, len(d.planSells(opt.ConID)))
	}
}

// X37. A hand order resting on another contract (a GTC stop on the stock,
// entered in TWS after signing) does not hold the plan's sale; one on the
// option itself still does (X11).
func TestSimulatedTWSExitPlanHandOrderElsewhereDoesNotHold(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	planStartIn(t, -10*time.Minute, 0)
	trail := d.queuePlan(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50)})[0]
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	// A GTC stop on the stock entered in TWS after the plan was signed.
	if _, err := d.sim.AddOutsideStop(planSYNA, 100, 30); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	d.planStock(48)
	rec := d.planWaitRecord("the trail to sell beside the stock order", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) || r.HoldCode == queuedHoldHandOrder })
	if rec.HoldCode == queuedHoldHandOrder || len(d.planSells(opt.ConID)) != 1 {
		t.Fatalf("held behind an order on another contract: %s %q", rec.HoldCode, rec.HoldReason)
	}
	requirePlainLimitSell(t, d.planSells(opt.ConID)[0], opt.ConID, 20)
}

// X38. Part of a carry-over plan's line is sold on day two while the plan
// only watches: the plan keeps watching what is left and sells it when the
// line is crossed.
func TestSimulatedTWSExitPlanReductionBesideAStandingPlan(t *testing.T) {
	d, opt := planDesk(t, 50, 20)
	now := time.Now()
	day1 := marketcal.Window{Open: now.Add(-30 * time.Minute), Close: now.Add(30 * time.Second)}
	day3 := marketcal.Window{Open: now.Add(4 * time.Hour), Close: now.Add(5 * time.Hour)}
	planSessions(t, day1, marketcal.Window{Open: now.Add(2 * time.Hour), Close: now.Add(3 * time.Hour)}, day3)
	trail := d.queuePlanFor(rpc.QueuedExitPlanParams{Contract: opt, WaitMinutes: planWait, Trail: planTrail(48.50), Validity: "3d"}).QueueID
	d.planWaitRecord("the high to seed", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50 })
	day1 = planClosed(day1)
	planSessions(t, day1, planOpenIn(4*time.Second), day3)
	d.srv.engines.tradeProposals.Kick()
	d.planStock(50.2)
	d.driveUntil("day two's watch", 40*time.Second, func() bool {
		live, ok := d.srv.engines.tradeProposals.trailLiveFor(trail)
		return ok && live.price == 50.2
	})
	d.planSetLine(opt.ConID, 12)
	d.planStock(50.4)
	d.planWaitRecord("the watch to go on beside the smaller line", trail, 30*time.Second, func(r queuedAuthRecord) bool { return r.Watch.HighWater == 50.4 })
	d.planStock(48)
	rec := d.planDrive("the trail to sell what is left", trail, 60*time.Second, func(r queuedAuthRecord) bool { return trailSold(r) })
	sells := d.planSells(opt.ConID)
	if len(sells) != 1 || rec.QuantitySent != 12 {
		t.Fatalf("%d sells, sent %d", len(sells), rec.QuantitySent)
	}
	requirePlainLimitSell(t, sells[0], opt.ConID, 12)
}
