// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

const mandateCutPolicy = `
[mandate]
max_loss_pct = 5.0
vol_target_pct = 15.0
tax_reserve_base = 1000.0
started_at = "2026-10-01"
gap_shock_pct = 25.0
gap_room_pct = 33.3

[mandate.reduction]
unfilled_step_after_minutes = 2
unfilled_steps = 2
`

// mandateCutDesk is a daemon a scenario can restart, on a book whose calls
// carry more premium than the mandate's loss room, with the forced reduction
// pre-authorised and the standing authority armed. It returns the call.
func mandateCutDesk(t *testing.T) (*stopDesk, int) {
	t.Helper()
	setSessions(t, true)
	book, call := singleCallBook(t, 3, 55, 150)
	book.SetPosition(call, 40, 150)
	d := startStopDeskPolicies(t, twssim.Options{Book: book}, func(dir string) {
		for name, edit := range map[string]func(string) string{
			"risk-policy.toml": func(s string) string { return s + mandateCutPolicy },
			"protection-policy.toml": func(s string) string {
				return strings.Replace(s, "# pre_authorised = []", `pre_authorised = ["`+rpc.PreAuthorisedBucketMandateReduction+`"]`, 1)
			},
		} {
			path := filepath.Join(dir, name)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			edited := edit(string(raw))
			if edited == string(raw) {
				t.Fatalf("%s is unchanged", name)
			}
			if err := os.WriteFile(path, []byte(edited), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	})
	d.armProtection()
	return d, call
}

// mandateReading has the daemon take one scheduled mandate reading now. A
// breach needs two of them five minutes apart: past moves the last one back.
func (d *stopDesk) mandateReading(past time.Duration) {
	c := &d.srv.engines.mandateVerdicts
	c.mu.Lock()
	if !c.scheduledAt.IsZero() {
		c.scheduledAt = c.scheduledAt.Add(-past)
	}
	if !c.streakAt.IsZero() {
		c.streakAt = c.streakAt.Add(-past)
	}
	c.mu.Unlock()
	d.srv.refreshMandateHistoryOnce(d.t.Context())
	d.srv.refreshMandateVerdict(d.t.Context())
}

// passVetoWindow lets the veto window of the row's waiting record end now, as
// if its notice had gone out in time, and wakes the scheduler.
func (d *stopDesk) passVetoWindow(key string) {
	d.t.Helper()
	e := d.srv.engines.tradeProposals
	if err := e.automatic.update(d.t.Context(), func(records map[string]*automaticSubmissionRecord) (events []automaticSubmissionEvent) {
		for _, r := range records {
			if r.Key == key && r.pending() && r.SubmitAt.After(e.clock()) {
				now := e.clock()
				r.CreatedAt, r.NoticedAt, r.SubmitAt = now.Add(-31*time.Minute), now.Add(-31*time.Minute), now.Add(-time.Second)
				events = append(events, automaticSubmissionEvent{At: now, Type: automaticEventRescheduled, Key: r.Key, Revision: r.Revision, Bucket: r.Bucket, State: r.State, SubmitAt: r.SubmitAt})
			}
		}
		return events
	}); err != nil && !strings.Contains(err.Error(), "context canceled") {
		d.t.Fatal(err)
	}
	e.Kick()
}

// The daemon is stopped as its forced reduction reaches the broker, so the
// outcome of the send is in the order record alone. The next daemon finds the
// order working and unfilled in a market that has fallen through it: it moves
// that one order's limit to the worst price the order was placed under, and
// no lower, and sends no second order.
func TestSimulatedTWSMandateCutKeepsItsBoundsAcrossARestart(t *testing.T) {
	d, call := mandateCutDesk(t)
	d.mandateReading(0)
	d.mandateReading(6 * time.Minute)
	row := d.exitRow(call, rpc.TradeProposalBucketMandateReduction)
	worst := queuedDefaultWorstPrice(rpc.OrderActionSell, *row.LimitPrice, row.Contract)

	srv := d.srv
	stopped := make(chan (<-chan struct{}), 1)
	srv.testSeams.orderWriteBeforeBrokerSend = func() {
		c := srv.gatewayConnectorForTest()
		session, _ := c.CaptureSession()
		srv.testSeams.orderPlaceBroker = func(ctx context.Context, contract *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
			err := c.SubmitOrderForSessionGuarded(ctx, session, contract, order, nil)
			stopped <- d.beginStop()
			return err
		}
	}
	// The daemon's own executor places the cut once its window has passed.
	var stopping <-chan struct{}
	d.waitFor("the forced reduction at the broker", 60*time.Second, func() bool {
		select {
		case stopping = <-stopped:
			return true
		default:
		}
		d.passVetoWindow(row.Key)
		time.Sleep(200 * time.Millisecond)
		return false
	})
	<-stopping
	sent := d.realPlaces()
	if len(sent) != 1 || sent[0].ConID != call || sent[0].Action != rpc.OrderActionSell || sent[0].LimitPrice <= worst {
		t.Fatalf("the forced reduction on the wire: %+v, worst price %v", sent, worst)
	}

	// While no daemon runs the bid falls through the worst price.
	if err := d.sim.SetTouch(call, worst-0.10, worst-0.08); err != nil {
		t.Fatal(err)
	}
	d.start(t, d.sim)
	// The step's two minutes pass in short moves: a refresh under way across
	// one long move would leave proposals too old to step on.
	stepWait := func() {
		for range 4 {
			d.advance(30 * time.Second)
		}
		d.advance(time.Second)
	}
	var rec automaticSubmissionRecord
	d.waitFor("the cut in the next daemon's record", 30*time.Second, func() bool {
		for _, r := range d.automaticRecords(row.Key) {
			if r.OrderRef == sent[0].OrderRef {
				rec = r
			}
		}
		return rec.State == rpc.TradeProposalAutomaticSubmitted
	})
	d.waitStatus(rec.OrderRef, func(v rpc.OrderView) bool { return v.Open && v.ModifyEligible })
	d.mandateReading(0)
	if n := len(d.realPlaces()); n != 1 {
		t.Fatalf("%d orders on the wire before the wait had passed", n)
	}
	stepWait()
	stepped := func() bool { return len(d.realPlaces()) > 1 }
	if !d.drive(60*time.Second, func() bool { d.mandateReading(3 * time.Minute); return stepped() }) {
		now, _ := d.srv.engines.tradeProposals.automatic.get(rec.Key, rec.Revision)
		t.Fatalf("the recovered cut rests at %v with the bid at %.2f; its record holds the bounds %+v, reason %q", sent[0].LimitPrice, worst-0.10, now.Step, now.Reason)
	}
	// The next step's wait passes as well: the limit is at its lowest.
	stepWait()
	d.advance(time.Second)
	sent = d.realPlaces()
	if len(sent) != 2 || sent[1].OrderID != sent[0].OrderID || sent[1].Quantity != sent[0].Quantity || sent[1].LimitPrice != worst {
		t.Fatalf("after the restart the broker got %+v; want the one order moved to its worst price %v", sent, worst)
	}
	if b := brokerOrder(t, d.sim, sent[0].OrderID); b.Status != "Submitted" || b.Filled != 0 || b.LimitPrice != worst {
		t.Fatalf("the broker holds %+v", b)
	}
}

// budgetHoldDesk is a daemon a scenario can restart, on a book of two calls
// over the Rulebook's premium budget. The Rulebook names the first, an
// in-the-money line, so it is sold first; time value alone would sell the
// second instead (it stays below rule 2's 5% watch). It returns both contracts, with their rows served once.
func budgetHoldDesk(t *testing.T, first, second, maxOrder, premiumPct float64, mandate bool) (d *stopDesk, sold, other int) {
	t.Helper()
	setSessions(t, true)
	book := simOptionsBook(t)
	expiries := twssim.OptionExpiries(simNow(t))
	call := func(strike float64) int {
		id, ok := book.OptionConIDFor(900001, expiries[3], strike, "C")
		if !ok {
			t.Fatalf("no listed call at %v", strike)
		}
		return id
	}
	for _, held := range []struct {
		underlying, expiry int
		strike             float64
		right              string
	}{{900001, 3, 55, "C"}, {900001, 2, 60, "C"}, {900001, 2, 45, "P"}, {900002, 3, 120, "P"}, {900002, 3, 110, "P"}} {
		id, ok := book.OptionConIDFor(held.underlying, expiries[held.expiry], held.strike, held.right)
		if !ok {
			t.Fatalf("no listed option %+v", held)
		}
		book.SetPosition(id, 0, 0)
	}
	sold, other = call(45), call(55)
	for id, quantity := range map[int]float64{sold: first, other: second} {
		in, _ := book.Contract(id)
		book.SetPosition(id, quantity, in.Price*100)
	}
	d = startStopDeskPolicies(t, twssim.Options{Book: book}, func(dir string) {
		editPolicy(t, filepath.Join(dir, "protection-policy.toml"), func(s string) string {
			return s + fmt.Sprintf("\n[buckets.budget_reduction]\nenabled = true\nmode = \"active\"\nbasis = \"rulebook\"\nmax_order_notional = %.0f\n", maxOrder)
		})
		editPolicy(t, filepath.Join(dir, "rulebook-policy.toml"), func(s string) string {
			return regexp.MustCompile(`(premium_budget_(?:watch|act)_pct)\s*=\s*[0-9.]+`).ReplaceAllString(s, fmt.Sprintf("$1 = %.1f", premiumPct))
		})
		if mandate {
			editPolicy(t, filepath.Join(dir, "risk-policy.toml"), func(s string) string {
				return s + strings.Replace(mandateCutPolicy, "max_loss_pct = 5.0", "max_loss_pct = 0.5", 1)
			})
		}
	})
	if _, err := d.srv.handleAccountSummary(t.Context()); err != nil {
		t.Fatal(err)
	}
	if mandate {
		d.mandateReading(0)
		d.mandateReading(6 * time.Minute)
	}
	d.srv.rulesForPreview(t.Context())
	return d, sold, other
}

// budgetRows refreshes the proposals and returns the budget's sales by
// contract, with the whole set.
func (d *stopDesk) budgetRows() (map[int]rpc.TradeProposal, rpc.TradeProposalSnapshot) {
	d.t.Helper()
	if _, err := d.srv.engines.tradeProposals.Refresh(d.t.Context(), false); err != nil {
		d.t.Fatal(err)
	}
	snap := d.srv.engines.tradeProposals.Snapshot(false)
	rows := map[int]rpc.TradeProposal{}
	for _, p := range snap.Proposals {
		if p.Bucket == rpc.TradeProposalBucketBudgetReduction {
			rows[p.Contract.ConID] = p
		}
	}
	return rows, snap
}

// offered reports a row the owner could send now.
func offered(p rpc.TradeProposal) bool {
	return p.Key != "" && len(p.Blockers) == 0 && p.Readiness != nil && p.Readiness.Code == "ready"
}

// waitServed waits for the restarted daemon's first own generation.
func (d *stopDesk) waitServed() {
	d.t.Helper()
	d.waitFor("the restarted daemon's own proposals", 30*time.Second, func() bool {
		snap, err := d.srv.engines.tradeProposals.Refresh(d.t.Context(), false)
		return err == nil && !snap.LoadedFromState && len(snap.Blockers) == 0
	})
}

// prepare reviews a row as the owner does and returns the prepared reference.
func (d *stopDesk) prepare(p rpc.TradeProposal) rpc.TradeProposalPrepareResult {
	d.t.Helper()
	res, err := d.srv.engines.tradeProposals.Prepare(d.t.Context(), rpc.TradeProposalPreviewParams{Key: p.Key, Revision: p.Revision})
	if err != nil {
		d.t.Fatal(err)
	}
	return res
}

// After a restart the Rulebook result is missing until its first check. The
// budget then ranked its lines without it and offered a whole other line for
// sale. The sale it had proposed waits instead, unsendable, and comes back
// unchanged with the result.
func TestSimulatedTWSBudgetSaleWaitsForTheRulebookAfterARestart(t *testing.T) {
	d, sold, other := budgetHoldDesk(t, 22, 45, 12000, 9, false)
	rows, _ := d.budgetRows()
	before := rows[sold]
	if !offered(before) || rows[other].Key != "" {
		t.Fatalf("before the restart: %+v", rows)
	}
	d.stop()
	d.start(t, d.sim)
	d.srv.rules.rulesEvaluationMu.Lock() // the first check has not finished
	finish := sync.OnceFunc(d.srv.rules.rulesEvaluationMu.Unlock)
	defer finish()
	d.srv.rules.expireResult()
	d.waitServed()
	rows, snap := d.budgetRows()
	places := len(d.realPlaces())
	if rows[other].Key != "" || offered(rows[sold]) {
		t.Fatalf("a budget sale is offered without a Rulebook result: %+v", rows)
	}
	if got := rows[sold]; got.Quantity != before.Quantity || got.Revision != before.Revision {
		t.Errorf("the waiting sale is %d at %s, want %d at %s", got.Quantity, got.Revision, before.Quantity, before.Revision)
	}
	if st := snap.BudgetReduction; st == nil || !strings.Contains(st.Reason, "waiting for the Rulebook") {
		t.Errorf("the status does not say what it waits for: %+v", st)
	}
	for _, p := range rows {
		if res := d.prepare(p); res.PreparedRef != "" || len(res.Blockers) == 0 {
			t.Errorf("a sale of %d was prepared without a Rulebook result", p.Quantity)
		}
		res, err := d.srv.engines.tradeProposals.Submit(t.Context(), rpc.TradeProposalSubmitParams{Key: p.Key, Revision: p.Revision, FastPath: true, Origin: rpc.OrderOriginHumanTTY})
		if err != nil || res.Accepted || len(res.Blockers) == 0 {
			t.Errorf("a sale of %d was submitted without a Rulebook result: %+v %v", p.Quantity, res.Blockers, err)
		}
	}
	if got := len(d.realPlaces()); got != places {
		t.Errorf("%d orders reached the broker", got-places)
	}
	finish()
	// Nobody asks: the held sale itself asked for the check.
	d.waitFor("the sale to return", 20*time.Second, func() bool {
		rows, _ := d.budgetRows()
		return offered(rows[sold]) && rows[sold].Quantity == before.Quantity && rows[sold].Revision == before.Revision && rows[other].Key == ""
	})
}

// An order tells the Rulebook nothing. Its frames made the last result
// uncurrent for about a minute, and the budget offered a whole other line.
func TestSimulatedTWSAnOrderLeavesTheBudgetRankingStanding(t *testing.T) {
	d, sold, other := budgetHoldDesk(t, 22, 45, 12000, 9, false)
	rows, _ := d.budgetRows()
	res := d.prepare(rows[sold])
	if res.PreparedRef == "" {
		t.Fatalf("prepare: %+v", res.Blockers)
	}
	sent, err := d.srv.engines.tradeProposals.Submit(t.Context(), rpc.TradeProposalSubmitParams{PreparedRef: res.PreparedRef, Key: rows[sold].Key, Revision: rows[sold].Revision, FastPath: true, Origin: rpc.OrderOriginHumanTTY})
	if err != nil || !sent.Accepted {
		t.Fatalf("submit: %+v %v", sent.Blockers, err)
	}
	d.waitFor("the order to work", 20*time.Second, func() bool {
		rows, _ := d.budgetRows()
		if rows[other].Key != "" {
			t.Fatalf("the order made the budget offer another line: sell %d", rows[other].Quantity)
		}
		return slices.ContainsFunc(rows[sold].Blockers, func(b rpc.TradingBlocker) bool { return b.Code == "existing_reduction_order" })
	})
}

// The mandate asks to sell more of one call than the budget does, so its sale
// covers the budget's. While no verdict measures the book after a restart the
// mandate's sale is held, and the smaller one must not be offered in its
// place.
func TestSimulatedTWSBudgetSaleWaitsBehindTheHeldMandateSale(t *testing.T) {
	d, sold, _ := budgetHoldDesk(t, 50, 50, 6000, 25, true)
	mandateRow := func(snap rpc.TradeProposalSnapshot) rpc.TradeProposal {
		for _, p := range snap.Proposals {
			if p.Bucket == rpc.TradeProposalBucketMandateReduction && p.Contract.ConID == sold {
				return p
			}
		}
		return rpc.TradeProposal{}
	}
	rows, snap := d.budgetRows()
	cut := mandateRow(snap)
	if !offered(cut) || rows[sold].CoveredBy != cut.Key || rows[sold].Quantity >= cut.Quantity {
		t.Fatalf("before the restart: mandate %+v budget %+v", cut, rows[sold])
	}
	d.stop()
	d.start(t, d.sim)
	d.waitServed()
	d.srv.rulesForPreview(t.Context())
	rows, snap = d.budgetRows()
	if got := mandateRow(snap); got.Mandate == nil || !got.Mandate.Held {
		t.Fatalf("the mandate's sale is not held: %+v", got)
	}
	if rows[sold].Key == "" || offered(rows[sold]) {
		t.Errorf("the smaller budget sale took the held sale's place: %+v", rows[sold])
	}
	if res := d.prepare(rows[sold]); res.PreparedRef != "" {
		t.Errorf("the smaller sale of %d was prepared", rows[sold].Quantity)
	}
	if _, err := d.srv.handleMandateRisk(t.Context(), &rpc.Request{}); err != nil {
		t.Fatal(err)
	}
	_, snap = d.budgetRows()
	if got := mandateRow(snap); !offered(got) || got.Quantity != cut.Quantity {
		t.Errorf("the mandate's sale did not return: %+v", got)
	}
}
