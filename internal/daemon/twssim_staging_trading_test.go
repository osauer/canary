// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// An order staged through the real daemon reaches the broker held: the
// placeOrder frame carries no transmit, the broker lists nothing and trades
// nothing, and the order journal holds no row. Once a person transmits it in
// TWS, the staging record follows it to its fill. A second staging review's
// token cannot place, and the freeze refuses staging.
func TestSimulatedTWSStagedOrderWaitsForAPersonsTransmit(t *testing.T) {
	clearSimulationAtEnd(t)
	now := time.Now()
	marketcal.SimulateSession(marketcal.MarketUSEquity, marketcal.Window{Open: now.Add(-time.Hour), Close: now.Add(6 * time.Hour)})
	d := startSimDesk(t, twssim.Options{}, true)

	review := func(limit float64) rpc.OrderPreviewResult {
		t.Helper()
		res, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: "BUY",
			Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 10,
			OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
		if rerr != nil || !res.SubmitEligible || res.PreviewTokenScope != rpc.OrderTokenScopeStage {
			t.Fatalf("staging review: %+v, scope %q, eligible %v", rerr, res.PreviewTokenScope, res.SubmitEligible)
		}
		return res
	}
	stage := func(token string) (rpc.OrderStageResult, *rpc.Error) {
		return d.stage(rpc.OrderStageParams{PreviewToken: token, Origin: rpc.OrderOriginAgent})
	}
	status := func() rpc.StagingStatus {
		t.Helper()
		st, rerr := dispatchJSON[rpc.StagingStatus](t, d.srv, rpc.MethodStagingStatus, rpc.StagingStatusParams{})
		if rerr != nil {
			t.Fatalf("staging.status: %+v", rerr)
		}
		return st
	}

	// Staged below the bid: a transmitted order works until the market
	// comes to it. The second review is taken first: none passes while an
	// order for the instrument waits.
	first, second := review(49.50), review(49.50)
	// A hand-placed placing review taken while nothing waits, and a helper
	// for one taken later.
	placing := func() (rpc.OrderPreviewResult, *rpc.Error) {
		limit := 49.40
		return dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Action: "BUY",
			Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 5,
			OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	}
	early, rerr := placing()
	if rerr != nil || !early.TokenMinted {
		t.Fatalf("a placing review while nothing waits: %+v", rerr)
	}
	staged, rerr := stage(first.PreviewToken)
	if rerr != nil || !staged.Staged || staged.Order.OrderID <= 0 {
		t.Fatalf("order.stage: %+v %+v", rerr, staged)
	}
	d.waitFor("one order held at the broker", 5*time.Second, func() bool { return len(d.sim.HeldOrders()) == 1 })
	sent := d.realPlaces()
	if len(sent) != 1 || sent[0].Transmit || sent[0].OrderID != staged.Order.OrderID || sent[0].OrderRef != staged.Order.OrderRef {
		t.Fatalf("frames at the broker = %+v, want one held order", sent)
	}
	held := d.sim.HeldOrders()
	if len(held) != 1 || held[0].OrderID != staged.Order.OrderID {
		t.Fatalf("held at the broker = %+v", held)
	}
	time.Sleep(time.Second)
	for _, o := range d.sim.Book().Orders() {
		if o.Working() || o.Filled > 0 {
			t.Fatalf("a staged order works or filled at the broker: %+v", o)
		}
	}
	open, rerr := dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
	if rerr != nil || len(open.Orders) != 0 {
		t.Fatalf("orders.open after staging = %+v, %+v; want none", open.Orders, rerr)
	}
	if st := status(); !st.Enabled || st.Waiting != 1 || len(st.Orders) != 1 || st.Orders[0].State != rpc.StagedOrderWaiting {
		t.Fatalf("staging status while waiting = %+v", st)
	}

	// A staging token places nothing.
	if _, rerr := d.place(second.PreviewToken); rerr == nil || !strings.Contains(rerr.Message, "cannot be used for place") {
		t.Fatalf("placing with a staging token: %+v", rerr)
	}
	// While the staged line waits, no hand-placed order on SYNA is reviewed,
	// and one reviewed before it was staged is refused at the send.
	if _, rerr := placing(); rerr == nil || !strings.Contains(rerr.Message, "already waits in TWS") {
		t.Fatalf("a placing review while a staged order waits on the name: %+v", rerr)
	}
	if _, rerr := d.place(early.PreviewToken); rerr == nil || !strings.Contains(rerr.Message, "already waits in TWS") {
		t.Fatalf("placing a review taken before the order was staged: %+v", rerr)
	}
	// One order per instrument waits: no second review, no second line.
	limit := 50.10
	if _, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: "SELL",
		Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 10,
		OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"}); rerr == nil || !strings.Contains(rerr.Message, "already waits in TWS") {
		t.Fatalf("a review while an order for the instrument waits: %+v", rerr)
	}
	if _, rerr := stage(second.PreviewToken); rerr == nil || !strings.Contains(rerr.Message, "already waits in TWS") {
		t.Fatalf("a second staged order in the instrument: %+v", rerr)
	}
	if n := len(d.realPlaces()); n != 1 {
		t.Fatalf("%d order frames after a refused place, want 1", n)
	}

	// The person presses Transmit in TWS.
	if err := d.sim.TransmitHeld(staged.Order.OrderID); err != nil {
		t.Fatal(err)
	}
	// It works at the broker now: the record says transmitted and the
	// journal lists it as open from the transmit on, not only once it fills.
	deadline := time.Now().Add(10 * time.Second)
	for {
		st := status()
		open, rerr = dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
		if rerr == nil && len(st.Orders) == 1 && st.Orders[0].State == rpc.StagedOrderTransmitted && st.Waiting == 0 &&
			len(open.Orders) == 1 && open.Orders[0].OrderRef == staged.Order.OrderRef && open.Orders[0].ReservedOrderID == staged.Order.OrderID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a transmitted, working order: staging %+v, orders.open %+v, %+v", st, open.Orders, rerr)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if err := d.sim.Fill(staged.Order.OrderID, 0, 0); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		st := status()
		if len(st.Orders) == 1 && st.Orders[0].State == rpc.StagedOrderFilled && st.Waiting == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the staging record did not follow the transmitted order to its fill: %+v", st)
		}
		time.Sleep(100 * time.Millisecond)
	}

	// The review left a journal row, as every review does, so the journal
	// follows the order once a person transmitted it: filled and closed,
	// never open or uncertain. The review that staged nothing stays a review.
	open, rerr = dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
	if rerr != nil || len(open.Orders) != 0 {
		t.Fatalf("orders.open after the fill = %+v, %+v; want none", open.Orders, rerr)
	}
	history, rerr := dispatchJSON[rpc.OrdersHistoryResult](t, d.srv, rpc.MethodOrdersHistory, rpc.OrdersHistoryParams{})
	if rerr != nil {
		t.Fatalf("orders.history: %+v", rerr)
	}
	followed := false
	for _, row := range history.Orders {
		if row.Order.Open || row.Order.SendState == orderbook.OrderSendStateSendAttempted {
			t.Fatalf("the journal holds an order as open or uncertain: %+v", row.Order)
		}
		if row.Order.OrderRef == staged.Order.OrderRef {
			followed = row.Order.Status == "Filled"
		} else if row.Order.Status != "" {
			t.Fatalf("a review that staged nothing has a broker status: %+v", row.Order)
		}
	}
	if !followed {
		t.Fatalf("the journal did not follow the transmitted order to its fill: %+v", history.Orders)
	}

	// Filled, nothing waits: a hand-placed review on SYNA is admitted again.
	if after, rerr := placing(); rerr != nil || !after.TokenMinted {
		t.Fatalf("a placing review after the staged order filled: %+v", rerr)
	}

	// The freeze refuses staging.
	token := review(50.10).PreviewToken
	d.planFreeze(true)
	if _, rerr := stage(token); rerr == nil || !strings.Contains(strings.ToLower(rerr.Message), "freeze") && !strings.Contains(strings.ToLower(rerr.Message), "frozen") {
		t.Fatalf("staging while frozen: %+v", rerr)
	}
	if n := len(d.realPlaces()); n != 1 {
		t.Fatalf("%d order frames after a frozen stage, want 1", n)
	}
}

// One option contract staged through the real daemon reaches the broker
// held, with the option's identity on the frame as the broker's own field
// table reads it. While it waits nothing is listed or filled, a second order
// on its underlying (another option, the stock) is refused, a sold option
// that opens a short is refused under the default policy, and the premium of
// every waiting option buy is counted as committed, once. After a person's
// Transmit the record and the journal follow it to its fill; the staging
// token places nothing and the freeze refuses staging.
func TestSimulatedTWSStagedOptionWaitsForAPersonsTransmit(t *testing.T) {
	d, exps := optionDesk(t, nil, true)
	exp := exps[3]
	// As the assistant names it: the underlying, expiry, strike and right;
	// the broker resolves the contract.
	named := func(symbol string, strike float64, right string) rpc.ContractParams {
		return rpc.ContractParams{Symbol: symbol, SecType: "OPT", Exchange: "SMART", Currency: "USD", Expiry: exp, Strike: strike, Right: right}
	}
	review := func(action string, c rpc.ContractParams, limit float64) (rpc.OrderPreviewResult, *rpc.Error) {
		t.Helper()
		return dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: action,
			Contract: c, Quantity: 1, OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	}
	mustReview := func(action string, c rpc.ContractParams, limit float64) rpc.OrderPreviewResult {
		t.Helper()
		res, rerr := review(action, c, limit)
		if rerr != nil || !res.SubmitEligible || res.PreviewTokenScope != rpc.OrderTokenScopeStage {
			t.Fatalf("staging review of %+v: %+v, scope %q, eligible %v", c, rerr, res.PreviewTokenScope, res.SubmitEligible)
		}
		return res
	}
	stage := func(token string) (rpc.OrderStageResult, *rpc.Error) {
		return d.stage(rpc.OrderStageParams{PreviewToken: token, Origin: rpc.OrderOriginAgent})
	}
	status := func() rpc.StagingStatus {
		t.Helper()
		st, rerr := dispatchJSON[rpc.StagingStatus](t, d.srv, rpc.MethodStagingStatus, rpc.StagingStatusParams{})
		if rerr != nil {
			t.Fatalf("staging.status: %+v", rerr)
		}
		return st
	}
	// The premium committed by waiting and working option buys, as the
	// premium limits read it for an option buy on a third name.
	pending := func() map[string]float64 {
		t.Helper()
		draft := rpc.OrderDraft{Action: "BUY", OrderRef: "judged", Quantity: 1, OrderType: "LMT", LimitPrice: 1, Contract: rpc.ContractParams{Symbol: "SYNX", SecType: "OPT", Currency: "USD", Multiplier: 100}}
		var got map[string]float64
		var err error
		d.waitFor("a current premium reading", 10*time.Second, func() bool {
			got, err = d.srv.mandatePendingPremium(draft, &mandate.Input{}, &rpc.MandateExposureView{AsOf: time.Now()}, "USD")
			return err == nil
		})
		return got
	}

	// A sold call the book does not hold opens a short: refused under the
	// default policy (allow_option_sell_to_open = false), before any line.
	if _, rerr := review("SELL", named("SYNA", 50, "C"), 3); rerr == nil || !strings.Contains(rerr.Message, "allow_option_sell_to_open") {
		t.Fatalf("a staged sell-to-open under the default policy: %+v", rerr)
	}

	// Staged far below the market: a transmitted order works until the
	// market comes to it. The second review is taken while nothing waits.
	const limitA = 0.05
	first, second := mustReview("BUY", named("SYNA", 50, "C"), limitA), mustReview("BUY", named("SYNA", 50, "C"), limitA)
	if c := first.Draft.Contract; c.ConID <= 0 || c.Multiplier != 100 || first.Notional != 5 {
		t.Fatalf("reviewed option: %+v, notional %g", c, first.Notional)
	}
	staged, rerr := stage(first.PreviewToken)
	if rerr != nil || !staged.Staged || staged.Order.OrderID <= 0 {
		t.Fatalf("order.stage: %+v %+v", rerr, staged)
	}
	conID := first.Draft.Contract.ConID
	sent := d.realPlaces()
	if len(sent) != 1 {
		t.Fatalf("frames at the broker = %+v, want one", sent)
	}
	if o := sent[0]; o.Transmit || o.WhatIf || o.OrderID != staged.Order.OrderID || o.OrderRef != staged.Order.OrderRef ||
		o.SecType != "OPT" || o.ConID != conID || o.Symbol != "SYNA" || o.Expiry != exp || o.Strike != 50 || o.Right != "C" || o.Multiplier != 100 ||
		o.Action != "BUY" || o.OrderType != "LMT" || o.LimitPrice != limitA || o.Quantity != 1 || o.TIF != "DAY" || o.OpenClose != "O" || o.ComboLegs != 0 || len(o.Legs) != 0 {
		t.Fatalf("held option frame = %+v", o)
	}
	for _, f := range d.allPlaces() {
		if len(f.IgnoredByBroker) > 0 {
			t.Fatalf("fields the broker drops: %v", f.IgnoredByBroker)
		}
	}
	d.waitFor("one order held at the broker", 5*time.Second, func() bool { return len(d.sim.HeldOrders()) == 1 })
	if held := d.sim.HeldOrders(); len(held) != 1 || held[0].OrderID != staged.Order.OrderID {
		t.Fatalf("held at the broker = %+v", held)
	}
	time.Sleep(time.Second)
	for _, o := range d.sim.Book().Orders() {
		if o.Working() || o.Filled > 0 {
			t.Fatalf("a staged option works or filled at the broker: %+v", o)
		}
	}
	if open, rerr := dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{}); rerr != nil || len(open.Orders) != 0 {
		t.Fatalf("orders.open after staging = %+v, %+v; want none", open.Orders, rerr)
	}
	st := status()
	if !st.Enabled || st.Waiting != 1 || len(st.Orders) != 1 {
		t.Fatalf("staging status while waiting = %+v", st)
	}
	if r := st.Orders[0]; r.State != rpc.StagedOrderWaiting || r.SecType != "OPT" || r.ConID != conID || r.Expiry != exp || r.Strike != 50 || r.Right != "C" || r.Multiplier != 100 || r.Symbol != "SYNA" {
		t.Fatalf("staged option record = %+v", r)
	}

	// One order per underlying waits: another option on SYNA and the stock
	// are refused, naming the contract that waits.
	label := staged.Order.ContractLabel()
	if _, rerr := review("BUY", named("SYNA", 55, "C"), limitA); rerr == nil || !strings.Contains(rerr.Message, label+" (BUY 1) already waits in TWS") {
		t.Fatalf("another option on the underlying: %+v", rerr)
	}
	if _, rerr := review("BUY", rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, 49.5); rerr == nil || !strings.Contains(rerr.Message, "already waits in TWS") {
		t.Fatalf("the stock while an option on it waits: %+v", rerr)
	}
	if _, rerr := stage(second.PreviewToken); rerr == nil || !strings.Contains(rerr.Message, "already waits in TWS") {
		t.Fatalf("a second staged option on the underlying: %+v", rerr)
	}
	// A staging token places nothing.
	if _, rerr := d.place(second.PreviewToken); rerr == nil || !strings.Contains(rerr.Message, "cannot be used for place") {
		t.Fatalf("placing with a staging token: %+v", rerr)
	}

	// A second waiting option buy on another underlying stages, and the
	// premium limits read both as committed: 1 x 100 x the limit each.
	const limitB = 0.10
	other, rerr := stage(mustReview("BUY", named("SYNB", 140, "C"), limitB).PreviewToken)
	if rerr != nil || !other.Staged {
		t.Fatalf("a staged option on another underlying: %+v", rerr)
	}
	if got := pending(); math.Abs(got["SYNA"]-100*limitA) > 1e-9 || math.Abs(got["SYNB"]-100*limitB) > 1e-9 {
		t.Fatalf("premium committed by the waiting option buys = %v, want SYNA %g and SYNB %g", got, 100*limitA, 100*limitB)
	}
	if n := len(d.realPlaces()); n != 2 {
		t.Fatalf("%d order frames, want 2", n)
	}

	// The person presses Transmit in TWS on the first.
	if err := d.sim.TransmitHeld(staged.Order.OrderID); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for {
		st = status()
		open, rerr := dispatchJSON[rpc.OrdersOpenResult](t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
		var rec rpc.StagedOrder
		for _, o := range st.Orders {
			if o.OrderRef == staged.Order.OrderRef {
				rec = o
			}
		}
		if rerr == nil && rec.State == rpc.StagedOrderTransmitted && st.Waiting == 1 &&
			len(open.Orders) == 1 && open.Orders[0].OrderRef == staged.Order.OrderRef && open.Orders[0].ReservedOrderID == staged.Order.OrderID {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("a transmitted, working option: staging %+v, orders.open %+v, %+v", st, open.Orders, rerr)
		}
		time.Sleep(100 * time.Millisecond)
	}
	// Working at the broker now, its premium is counted once: by the broker's
	// report and the journal, no longer by the staging record.
	if got := pending(); math.Abs(got["SYNA"]-100*limitA) > 1e-9 || math.Abs(got["SYNB"]-100*limitB) > 1e-9 {
		t.Fatalf("premium after the transmit = %v, want SYNA %g once and SYNB %g", got, 100*limitA, 100*limitB)
	}
	if err := d.sim.Fill(staged.Order.OrderID, 0, 0); err != nil {
		t.Fatal(err)
	}
	deadline = time.Now().Add(10 * time.Second)
	for {
		st = status()
		filled := false
		for _, o := range st.Orders {
			filled = filled || o.OrderRef == staged.Order.OrderRef && o.State == rpc.StagedOrderFilled
		}
		if filled {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the staging record did not follow the transmitted option to its fill: %+v", st)
		}
		time.Sleep(100 * time.Millisecond)
	}
	history, rerr := dispatchJSON[rpc.OrdersHistoryResult](t, d.srv, rpc.MethodOrdersHistory, rpc.OrdersHistoryParams{})
	if rerr != nil {
		t.Fatalf("orders.history: %+v", rerr)
	}
	followed := false
	for _, row := range history.Orders {
		if row.Order.SendState == orderbook.OrderSendStateSendAttempted {
			t.Fatalf("the journal holds an order as uncertain: %+v", row.Order)
		}
		if row.Order.OrderRef == staged.Order.OrderRef {
			followed = row.Order.Status == "Filled" && !row.Order.Open && row.Order.SecType == "OPT"
		}
	}
	if !followed {
		t.Fatalf("the journal did not follow the transmitted option to its fill: %+v", history.Orders)
	}
	if p, ok := d.sim.Book().Position(conID); !ok || p.Quantity < 1 {
		t.Fatalf("broker position after the fill: %+v", p)
	}

	// A limit off every option price increment (0.053) is sent as given:
	// Canary checks no increment for an explicit limit, and the broker's
	// WhatIf refuses it with 110, as paper TWS did (order-staging.md), so
	// nothing is eligible to stage.
	heldBefore := len(d.sim.HeldOrders())
	off, rerr := review("BUY", named("SYNA", 50, "C"), 0.053)
	if rerr == nil && off.SubmitEligible || off.Draft.LimitPrice != 0 && off.Draft.LimitPrice != 0.053 {
		t.Fatalf("an off-increment limit: eligible %t at %g (%+v)", off.SubmitEligible, off.Draft.LimitPrice, rerr)
	}
	if n := len(d.sim.HeldOrders()); n != heldBefore {
		t.Fatalf("an off-increment limit was staged: %d held, %d before", n, heldBefore)
	}

	// The freeze refuses staging.
	token := mustReview("BUY", named("SYNA", 50, "C"), limitA).PreviewToken
	d.planFreeze(true)
	if _, rerr := stage(token); rerr == nil || !strings.Contains(strings.ToLower(rerr.Message), "freeze") && !strings.Contains(strings.ToLower(rerr.Message), "frozen") {
		t.Fatalf("staging while frozen: %+v", rerr)
	}
	if n := len(d.realPlaces()); n != 2 {
		t.Fatalf("%d order frames after a frozen stage, want 2", n)
	}
}

// stockEntryDesk is a simulated desk under stock-entry admission
// (position_add.admission_contract = stock-entry-v1): twssim.IndexProtectedBook
// (long SYNA with one SYNX index put), so the Rulebook's protection rule passes and the book-wide
// risk budget sizes every Add.
func stockEntryDesk(t *testing.T) *simDesk {
	t.Helper()
	setSessions(t, true)
	return startSimDeskPolicies(t, twssim.Options{Book: twssim.IndexProtectedBook(time.Now())}, true, func(dir string) {
		path := filepath.Join(dir, "risk-policy.toml")
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		body = append(body, "\n[position_add]\nadmission_contract = \"stock-entry-v1\"\nmax_stock_pct_nlv = 60.0\nmax_underlying_stock_pct_nlv = 100.0\n"...)
		if err := os.WriteFile(path, body, 0o600); err != nil {
			t.Fatal(err)
		}
	})
}

// Under stock-entry admission a staged stock buy that waits in TWS is a
// pending purchase like a working one: the next Add review counts its cost
// against free cash and the margin headroom and its shares against the
// book, so two waiting buys on different names cannot each pass alone.
func TestSimulatedTWSStagedStockBuyCountsInStockEntryAdmission(t *testing.T) {
	d := stockEntryDesk(t)
	plan := func(symbol string, limit float64) rpc.AddPlanResult {
		t.Helper()
		res, rerr := dispatchJSON[rpc.AddPlanResult](t, d.srv, rpc.MethodAddPlan, rpc.AddParams{Contract: rpc.ContractParams{Symbol: symbol, Currency: "USD"}, LimitPrice: limit, Max: true})
		if rerr != nil {
			t.Fatalf("add.plan %s: %+v", symbol, rerr)
		}
		return res
	}
	before := plan("SYNA", 50.10)
	if before.Quantity <= 0 || before.Cash == nil || before.Cash.Committed != 0 {
		t.Fatalf("SYNA before anything waits: %d, cash %+v, blockers %+v", before.Quantity, before.Cash, before.Blockers)
	}
	// Stage 30 SYNB under the book's room: an Add review without warnings.
	// The index put is 30 to 32 percent of the 30,000 gross long, by weekday;
	// 3,600 more dilutes it to 26.8 at the least. Sixty shares took it to 24.2
	// to 25.8, across the band's floor of 25, and the review warned on some
	// weekdays.
	const qty, limit = 30, 119.50 // under the bid: once transmitted it works, unfilled
	l := limit
	review, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: "BUY",
		Contract: rpc.ContractParams{Symbol: "SYNB", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: qty,
		OrderType: "LMT", LimitPrice: &l, Strategy: "explicit-limit", TIF: "DAY"})
	if rerr != nil || !review.SubmitEligible || review.Draft.Add == nil {
		t.Fatalf("staging review of SYNB under stock-entry admission: %+v, add %+v", rerr, review.Draft.Add)
	}
	staged, rerr := d.stage(rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: rpc.OrderOriginAgent})
	if rerr != nil || !staged.Staged {
		t.Fatalf("staging SYNB: %+v", rerr)
	}
	d.waitFor("one order held at the broker", 5*time.Second, func() bool { return len(d.sim.HeldOrders()) == 1 })
	if held := d.sim.HeldOrders(); len(held) != 1 {
		t.Fatalf("held at the broker = %+v", held)
	}
	// The next Add counts the waiting buy: its cost is committed cash and
	// its shares are in the book, so SYNA's room shrinks.
	after := plan("SYNA", 50.10)
	if after.Cash == nil || after.Cash.Committed < qty*limit || after.Quantity >= before.Quantity {
		t.Fatalf("SYNA beside a waiting staged SYNB buy: %d (was %d), cash %+v; the waiting buy was not counted", after.Quantity, before.Quantity, after.Cash)
	}
	t.Logf("SYNA --max: %d alone, %d beside %d waiting SYNB (committed %.2f)", before.Quantity, after.Quantity, qty, after.Cash.Committed)
	// The person transmits it. It works at the broker now, an order Canary
	// did not send, so no journal send attempt carries its commission bound;
	// the staging record does, and the next Add counts the working buy once,
	// cost plus that bound, as it counted it while it waited.
	if err := d.sim.TransmitHeld(staged.Order.OrderID); err != nil {
		t.Fatal(err)
	}
	d.waitFor("the transmitted SYNB buy", 10*time.Second, func() bool {
		st, rerr := dispatchJSON[rpc.StagingStatus](t, d.srv, rpc.MethodStagingStatus, rpc.StagingStatusParams{})
		return rerr == nil && len(st.Orders) == 1 && st.Orders[0].State == rpc.StagedOrderTransmitted
	})
	var working rpc.AddPlanResult
	var workingErr *rpc.Error
	deadline := time.Now().Add(10 * time.Second)
	for {
		working, workingErr = dispatchJSON[rpc.AddPlanResult](t, d.srv, rpc.MethodAddPlan, rpc.AddParams{Contract: rpc.ContractParams{Symbol: "SYNA", Currency: "USD"}, LimitPrice: 50.10, Max: true})
		if workingErr == nil && working.Cash != nil && len(working.Blockers) == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("SYNA beside the transmitted, working SYNB buy: %+v, blockers %+v; want it sized with the buy counted", workingErr, working.Blockers)
		}
		time.Sleep(100 * time.Millisecond)
	}
	if math.Abs(working.Cash.Committed-after.Cash.Committed) > 0.005 || working.Quantity != after.Quantity {
		t.Fatalf("SYNA beside the working SYNB buy: %d, committed %.2f; beside it waiting: %d, %.2f (counted twice or lost)", working.Quantity, working.Cash.Committed, after.Quantity, after.Cash.Committed)
	}
	// Filled, it is a position: nothing is committed and the book holds it.
	if err := d.sim.Fill(staged.Order.OrderID, 0, 0); err != nil {
		t.Fatal(err)
	}
	var filled rpc.AddPlanResult
	d.waitFor("an Add plan after the SYNB fill", 15*time.Second, func() bool {
		res, rerr := dispatchJSON[rpc.AddPlanResult](t, d.srv, rpc.MethodAddPlan, rpc.AddParams{Contract: rpc.ContractParams{Symbol: "SYNA", Currency: "USD"}, LimitPrice: 50.10, Max: true})
		filled = res
		return rerr == nil && res.Cash != nil && len(res.Blockers) == 0
	})
	if filled.Cash.Committed != 0 || filled.Quantity >= before.Quantity || filled.Quantity <= 0 {
		t.Fatalf("SYNA after the SYNB fill: %d (alone %d), committed %.2f", filled.Quantity, before.Quantity, filled.Cash.Committed)
	}
	t.Logf("SYNA --max after the SYNB fill: %d", filled.Quantity)
}

// Orders a person starts by a command other than order.preview are refused
// while a staged line waits on their underlying: a `strategies open` review,
// and its token taken before the line was staged at the send; and a
// `reduce` of a held line. Once the staged order fills, the strategy review
// is admitted again.
func TestSimulatedTWSStagedLineHoldsStrategyAndReduce(t *testing.T) {
	d, exps := spreadDesk(t, 900003, []float64{90, 95, 100, 105, 110})
	long := d.listedOption(900003, "SYNC", exps[3], 100, "C")
	ev := d.spreads("SYNC", long)
	if ev.Default < 0 || len(ev.Candidates) == 0 || ev.Candidates[ev.Default].NetAsk == nil {
		t.Fatalf("no default spread: %s", ev.DefaultReason)
	}
	short, limit := *ev.Candidates[ev.Default].Short.Contract, *ev.Candidates[ev.Default].NetAsk
	early, rerr := d.openPreview(long, short, 1, &limit)
	if rerr != nil || !early.SubmitEligible {
		t.Fatalf("a strategy review while nothing waits: %+v", rerr)
	}
	stageOn := func(symbol string, price float64) rpc.OrderStageResult {
		t.Helper()
		l := price
		review, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: "BUY",
			Contract: rpc.ContractParams{Symbol: symbol, SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 1,
			OrderType: "LMT", LimitPrice: &l, Strategy: "explicit-limit", TIF: "DAY"})
		if rerr != nil || !review.SubmitEligible {
			t.Fatalf("staging review of %s: %+v", symbol, rerr)
		}
		staged, rerr := d.stage(rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: rpc.OrderOriginAgent})
		if rerr != nil || !staged.Staged {
			t.Fatalf("staging %s: %+v", symbol, rerr)
		}
		return staged
	}
	sync := stageOn("SYNC", 99)
	if _, rerr := d.openPreview(long, short, 1, &limit); rerr == nil || !strings.Contains(rerr.Message, "already waits in TWS") {
		t.Fatalf("a strategy review while a staged line waits on SYNC: %+v", rerr)
	}
	if _, rerr := d.place(early.PreviewToken); rerr == nil || !strings.Contains(rerr.Message, "already waits in TWS") {
		t.Fatalf("a strategy token reviewed before the line was staged: %+v", rerr)
	}
	// A reduce of the held SYNA line while a staged line waits on SYNA.
	stageOn("SYNA", 49)
	res, rerr := dispatchJSON[rpc.TradeProposalReduceResult](t, d.srv, rpc.MethodTradeProposalsReducePreview, rpc.TradeProposalReduceParams{ConID: 900001, Percent: 25})
	if rerr != nil || res.Accepted || len(res.Blockers) == 0 || !strings.Contains(res.Blockers[0].Message, "already waits in TWS") {
		t.Fatalf("a reduce of SYNA while a staged line waits on it: %+v %+v", res, rerr)
	}
	if n := len(d.realPlaces()); n != 2 {
		t.Fatalf("%d order frames, want the 2 staged lines", n)
	}
	// The SYNC line is transmitted and fills: the strategy review is admitted.
	if err := d.sim.TransmitHeld(sync.Order.OrderID); err != nil {
		t.Fatal(err)
	}
	d.waitFor("the SYNC line working", 10*time.Second, func() bool {
		st, rerr := dispatchJSON[rpc.StagingStatus](t, d.srv, rpc.MethodStagingStatus, rpc.StagingStatusParams{})
		for _, o := range st.Orders {
			if rerr == nil && o.OrderRef == sync.Order.OrderRef && o.State == rpc.StagedOrderTransmitted {
				return true
			}
		}
		return false
	})
	if err := d.sim.Fill(sync.Order.OrderID, 0, 0); err != nil {
		t.Fatal(err)
	}
	d.waitFor("a strategy review after the SYNC line filled", 10*time.Second, func() bool {
		pv, rerr := d.openPreview(long, short, 1, &limit)
		return rerr == nil && pv.SubmitEligible
	})
}

// stage sends a staged order and waits until the simulator has read it: the
// call returns once the frame is written.
func (d *simDesk) stage(p rpc.OrderStageParams) (rpc.OrderStageResult, *rpc.Error) {
	d.t.Helper()
	res, rerr := dispatchJSON[rpc.OrderStageResult](d.t, d.srv, rpc.MethodOrderStage, p)
	if rerr == nil && res.Staged {
		d.settleOnTheWire(res.Order.OrderRef)
	}
	return res, rerr
}
