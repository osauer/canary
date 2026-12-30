// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/settingsdoc"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// buyBackRig is a staging server that holds one synthetic call, whose broker
// reports the test writes: the held quantity, the working orders and the
// executions of a transmitted staged order.
type buyBackRig struct {
	t       *testing.T
	srv     *Server
	sent    *[]*ibkrlib.RawOrder
	held    float64
	working []ibkrlib.OrderLifecycleEvent
	execs   int
	policy  *risk.Constitution
}

func newBuyBackRig(t *testing.T, held float64) *buyBackRig {
	t.Helper()
	srv, sent, _ := stagingOptionServer(t)
	r := &buyBackRig{t: t, srv: srv, sent: sent, held: held}
	srv.testSeams.orderPreviewPositionImpact = func(_ context.Context, _ rpc.ContractParams, action string, qty int) (rpc.OrderPositionImpact, error) {
		after := r.held + float64(qty)
		if strings.EqualFold(action, rpc.OrderActionSell) {
			after = r.held - float64(qty)
		}
		return rpc.OrderPositionImpact{Before: r.held, After: after, Effect: orderbook.ClassifyPositionEffect(r.held, after)}, nil
	}
	srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
		return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow(), Orders: r.working}, srv.currentBrokerStateScope(), nil
	}
	srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
		return []*ibkrlib.RawPosition{{Account: "DU1234567", Contract: ibkrlib.Contract{ConID: 900100, Symbol: "SYNTHB", SecType: "OPT", Currency: "USD"}, Position: r.held}}, nil
	}
	c := testConstitutionV3()
	c.OrderLimits = testOrderLimitsTable(10000)
	c.Capital.BaseCurrency = "USD"
	m := newRiskPolicyManager("", time.Minute, nil)
	m.active, m.status, m.source = c, rpc.RiskPolicyStatusActive, "file"
	srv.policies.riskPolicies = m
	st := newTestRiskCapitalStore(t)
	now := srv.orderNow()
	st.SetNow(func() time.Time { return now })
	srv.policies.riskCapital = st
	reconcileNow(t, st)
	r.policy = c
	return r
}

// brake latches the drawdown brake and lowers the contract cap to 1.
func (r *buyBackRig) brake() {
	r.t.Helper()
	now := r.srv.orderNow()
	r.srv.policies.riskCapital.Observe(260000, now.Add(-3*time.Minute), r.policy, testLiveObserveScope, true)
	r.srv.policies.riskCapital.Observe(240000, now.Add(-2*time.Minute), r.policy, testLiveObserveScope, true)
	if rep := r.srv.policies.riskCapital.Report(r.policy, nil, stateio.BrokerScope{}); !rep.BlockLatched {
		r.t.Fatalf("fixture did not latch: %+v", rep)
	}
	r.policy.OrderLimits.MaxOptionContracts = new(1)
}

func (r *buyBackRig) review(action string, qty int, strike float64, saleRef string) (*rpc.OrderPreviewResult, error) {
	return r.srv.previewOrder(r.t.Context(), rpc.OrderPreviewParams{Action: action, Stage: true, Quantity: qty, LimitPrice: new(2.50), BuyBackOf: saleRef,
		Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "OPT", Expiry: "20300118", Strike: strike, Right: "C"}})
}

func (r *buyBackRig) stage(review *rpc.OrderPreviewResult) (rpc.StagedOrder, error) {
	res, err := r.srv.stageOrder(r.t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: rpc.OrderOriginAgent})
	if err != nil {
		return rpc.StagedOrder{}, err
	}
	return res.Order, nil
}

func (r *buyBackRig) mustStage(action string, qty int, saleRef string) rpc.StagedOrder {
	r.t.Helper()
	review, err := r.review(action, qty, 100, saleRef)
	if err != nil {
		r.t.Fatalf("review %s %d: %v", action, qty, err)
	}
	o, err := r.stage(review)
	if err != nil {
		r.t.Fatalf("stage %s %d: %v", action, qty, err)
	}
	return o
}

func (r *buyBackRig) report(ev ibkrlib.OrderLifecycleEvent) {
	r.t.Helper()
	if !r.srv.appendOrderLifecycleEvent(ev) {
		r.t.Fatalf("report not journalled: %+v", ev)
	}
}

func reportOf(o rpc.StagedOrder) ibkrlib.OrderLifecycleEvent {
	return ibkrlib.OrderLifecycleEvent{OrderID: o.OrderID, PermID: 7000 + o.OrderID, ClientID: 15, ClientIDPresent: true, Account: o.Account, OrderRef: o.OrderRef,
		Symbol: o.Symbol, SecType: "OPT", ConID: o.ConID, Currency: "USD", Expiry: o.Expiry, Strike: o.Strike, Right: o.Right, Multiplier: 100,
		Action: o.Action, OrderType: "LMT", LimitPrice: o.LimitPrice}
}

// transmit is the broker's first report of a staged order a person
// transmitted, for total contracts (a person may have reduced it in TWS).
func (r *buyBackRig) transmit(o rpc.StagedOrder, total float64) {
	r.t.Helper()
	ev := reportOf(o)
	ev.Type, ev.Status, ev.TotalQuantity, ev.Remaining = ibkrlib.OrderLifecycleEventOpenOrder, "Submitted", total, total
	r.report(ev)
}

// execute reports one execution of shares, cumulative cum, and moves the
// held quantity.
func (r *buyBackRig) execute(o rpc.StagedOrder, shares, cum float64) {
	r.t.Helper()
	r.execs++
	ev := reportOf(o)
	ev.Type, ev.ExecID, ev.Shares, ev.CumQty, ev.Price = ibkrlib.OrderLifecycleEventExecDetails, fmt.Sprintf("0001.%d", r.execs), shares, cum, 2.5
	ev.ExecutionSide = "BOT"
	if o.Action == rpc.OrderActionSell {
		ev.ExecutionSide = "SLD"
		r.held -= shares
	} else {
		r.held += shares
	}
	r.report(ev)
}

func (r *buyBackRig) end(o rpc.StagedOrder, status string, filled, remaining float64) {
	r.t.Helper()
	r.report(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventStatus, OrderID: o.OrderID, PermID: 7000 + o.OrderID, ClientID: 15, ClientIDPresent: true, Status: status, Filled: filled, Remaining: remaining})
}

// sold stages a sale of qty, transmits it and fills all of it.
func (r *buyBackRig) sold(qty int) rpc.StagedOrder {
	r.t.Helper()
	sale := r.mustStage("sell", qty, "")
	r.transmit(sale, float64(qty))
	r.execute(sale, float64(qty), float64(qty))
	r.end(sale, "Filled", float64(qty), 0)
	return sale
}

func wantNoBuyBack(t *testing.T, err error, reason string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), "is not a buy-back of") || !strings.Contains(err.Error(), reason) {
		t.Fatalf("err = %v, want a refusal because %q", err, reason)
	}
	if b := previewFailureBlockers(err); len(b) != 1 || b[0].Code != buyBackRefusedCode {
		t.Fatalf("blockers = %+v, want %s", b, buyBackRefusedCode)
	}
}

// Under a latched drawdown brake and a contract cap below its size, the buy
// that restores what a staged sale sold is reviewed, admitted and passes the
// wire guard; a plain buy of the contract is refused as before. The sale's
// quantity is replaced once.
func TestStagedBuyBackPassesTheBrakeAndTheContractCap(t *testing.T) {
	r := newBuyBackRig(t, 4)
	sale := r.sold(3)
	if rec := r.srv.orders.orderStaging.snapshot().Orders[0]; rec.PositionBefore == nil || *rec.PositionBefore != 4 {
		t.Fatalf("the sale does not record the position before it: %+v", rec)
	}
	r.brake()

	if _, err := r.review("buy", 1, 100, ""); err == nil || len(previewFailureBlockers(err)) != 1 || previewFailureBlockers(err)[0].Code != drawdownBrakeCode {
		t.Fatalf("a plain option buy under a latched brake: %v, want drawdown_brake", err)
	}
	if _, err := r.review("buy", 3, 100, ""); err == nil || !strings.Contains(err.Error(), "max_option_contracts") {
		t.Fatalf("a plain option buy above the contract cap: %v", err)
	}

	review, err := r.review("buy", 3, 100, sale.OrderRef)
	if err != nil {
		t.Fatalf("buy-back review: %v", err)
	}
	if b := review.Draft.BuyBack; b == nil || b.SaleRef != sale.OrderRef || b.Sold != 3 || b.Left != 3 || !review.SubmitEligible {
		t.Fatalf("buy-back review = %+v eligible %v", b, review.SubmitEligible)
	}
	if !r.srv.riskAddingOrder(review.Draft, review.Position) {
		t.Fatal("a buy-back must still count as adding risk for the mandate's gates")
	}
	bought, err := r.stage(review)
	if err != nil {
		t.Fatalf("stage the buy-back: %v", err)
	}
	if bought.BuyBackOf != sale.OrderRef || len(*r.sent) != 2 {
		t.Fatalf("record %+v, %d orders sent", bought, len(*r.sent))
	}
	r.transmit(bought, 3)
	r.execute(bought, 3, 3)
	r.end(bought, "Filled", 3, 0)
	_, err = r.review("buy", 1, 100, sale.OrderRef)
	wantNoBuyBack(t, err, "0 of it can still be bought back")
}

// A buy-back above the notional cap in force passes from review to send; a buy
// of the same size that does not qualify is refused by that cap.
func TestStagedBuyBackPassesTheNotionalCap(t *testing.T) {
	r := newBuyBackRig(t, 4)
	sale := r.sold(3)
	// Three contracts at 2.50 are 750; the cap in force is 500.
	r.policy.OrderLimits = testOrderLimitsTable(500)
	r.policy.OrderLimits.MaxOrderCeilingBase = new(500.0)
	r.policy.Capital.DeclaredRiskCapital = nil
	if _, err := r.review("buy", 3, 100, ""); err == nil || !strings.Contains(err.Error(), "exceeds the order cap in force") {
		t.Fatalf("a plain buy above the notional cap: %v", err)
	}
	_, err := r.review("buy", 3, 105, sale.OrderRef)
	wantNoBuyBack(t, err, "another contract")
	r.mustStage("buy", 3, sale.OrderRef)
	if len(*r.sent) != 2 {
		t.Fatalf("%d orders sent, want the sale and its buy-back", len(*r.sent))
	}
}

// Whatever a draft carries, nothing is exempt outside staging, and incomplete
// order limits and the freeze refuse a buy-back as any other order.
func TestStagedBuyBackKeepsTheScopeTheLimitsAndTheFreeze(t *testing.T) {
	r := newBuyBackRig(t, 4)
	sale := r.sold(3)
	r.brake()
	review, err := r.review("buy", 3, 100, sale.OrderRef)
	if err != nil {
		t.Fatal(err)
	}
	limits := r.srv.orderLimitsInForce("USD")
	if got := r.srv.buyBackOrderCaps(limits, limits.CapBase+1, review.Draft, review.Position, false); got.MaxOptionContracts != 1 || got.CapBase != limits.CapBase {
		t.Fatalf("a placed order's caps = %+v", got)
	}
	if b, _ := r.srv.riskPolicyBrakeFor(review.Draft, review.Position, false, false); b == nil {
		t.Fatal("a placed order carrying a buy-back passed the brake")
	}
	r.policy.OrderLimits.MaxOptionContracts = nil
	if _, err := r.review("buy", 3, 100, sale.OrderRef); err == nil {
		t.Fatal("a buy-back was reviewed without complete order limits")
	}
	if _, err := r.stage(review); err == nil {
		t.Fatal("a buy-back was staged without complete order limits")
	}
	r.policy.OrderLimits.MaxOptionContracts = new(1)
	r.srv.policies.platformSettings = &platformSettingsStore{data: settingsdoc.Data{Version: settingsdoc.Version}}
	r.srv.policies.platformSettings.data.Trading.Freeze = new(true)
	if _, err := r.stage(review); err == nil || !errors.Is(err, errTradingFrozen) {
		t.Fatalf("a buy-back while frozen: %v", err)
	}
	if len(*r.sent) != 1 {
		t.Fatal("a frozen buy-back was sent")
	}
}

// A restart keeps what the next buy-back is judged by.
func TestStagedBuyBackRecordSurvivesARestart(t *testing.T) {
	r := newBuyBackRig(t, 4)
	if err := r.srv.orders.orderStaging.bindCore(t.Context(), r.srv.coreStore); err != nil {
		t.Fatal(err)
	}
	sale := r.sold(3)
	r.mustStage("buy", 2, sale.OrderRef)
	restarted := &orderStagingStore{}
	if err := restarted.bindCore(t.Context(), r.srv.coreStore); err != nil {
		t.Fatal(err)
	}
	got := restarted.snapshot().Orders
	if len(got) != 2 || got[0].PositionBefore == nil || *got[0].PositionBefore != 4 || got[1].BuyBackOf != sale.OrderRef || got[1].PositionBefore != nil {
		t.Fatalf("records after a restart = %+v", got)
	}
}

func TestStagedBuyBackDisqualifiers(t *testing.T) {
	record := func(r *buyBackRig, ref string, edit func(*rpc.StagedOrder)) {
		r.t.Helper()
		if _, err := r.srv.orders.orderStaging.update(r.t.Context(), func(d *orderStagingData) error {
			for i := range d.Orders {
				if d.Orders[i].OrderRef == ref {
					edit(&d.Orders[i])
				}
			}
			return nil
		}); err != nil {
			r.t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name   string
		strike float64
		qty    int
		setup  func(r *buyBackRig) (saleRef string)
		reason string
	}{
		{"another contract", 105, 2, func(r *buyBackRig) string { return r.sold(2).OrderRef }, "another contract"},
		{"more than was sold", 100, 3, func(r *buyBackRig) string { return r.sold(2).OrderRef }, "2 of it can still be bought back and the order is for 3"},
		{"sale waits", 100, 2, func(r *buyBackRig) string {
			return r.mustStage("sell", 2, "").OrderRef
		}, "has not finished"},
		{"sale ended without a fill", 100, 2, func(r *buyBackRig) string {
			o := r.mustStage("sell", 2, "")
			r.transmit(o, 2)
			r.end(o, "Cancelled", 0, 2)
			return o.OrderRef
		}, "no fill of the sale"},
		{"sale partly filled and still working", 100, 2, func(r *buyBackRig) string {
			o := r.mustStage("sell", 3, "")
			r.transmit(o, 3)
			r.execute(o, 2, 2)
			return o.OrderRef
		}, "has not finished"},
		{"sale partly filled, then cancelled", 100, 3, func(r *buyBackRig) string {
			o := r.mustStage("sell", 3, "")
			r.transmit(o, 3)
			r.execute(o, 2, 2)
			r.end(o, "Cancelled", 2, 1)
			return o.OrderRef
		}, "the sale filled 2"},
		{"sale reduced in TWS, reported filled", 100, 3, func(r *buyBackRig) string {
			o := r.mustStage("sell", 3, "")
			r.transmit(o, 2)
			r.execute(o, 2, 2)
			r.end(o, "Filled", 2, 0)
			return o.OrderRef
		}, "the sale filled 2"},
		{"an execution is missing", 100, 2, func(r *buyBackRig) string {
			o := r.mustStage("sell", 3, "")
			r.transmit(o, 3)
			r.execute(o, 2, 2)
			r.held--
			r.end(o, "Filled", 3, 0)
			return o.OrderRef
		}, "not established"},
		{"position moved", 100, 2, func(r *buyBackRig) string {
			ref := r.sold(2).OrderRef
			r.held++
			return ref
		}, "something else changed it"},
		{"another buy works at the broker", 100, 2, func(r *buyBackRig) string {
			ref := r.sold(2).OrderRef
			r.working = []ibkrlib.OrderLifecycleEvent{{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 9, PermID: 99, Account: "DU1234567", ConID: 900100, Symbol: "SYNTHB",
				SecType: "OPT", Currency: "USD", Action: "BUY", OrderType: "LMT", TotalQuantity: 1, Remaining: 1, Status: "Submitted"}}
			return ref
		}, "another buy of this contract is working"},
		{"an unknown combination works on the name", 100, 2, func(r *buyBackRig) string {
			ref := r.sold(2).OrderRef
			r.working = []ibkrlib.OrderLifecycleEvent{{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 9, PermID: 99, Account: "DU1234567", Symbol: "SYNTHB",
				SecType: "BAG", Currency: "USD", Action: "BUY", OrderType: "LMT", TotalQuantity: 1, Remaining: 1, Status: "Submitted"}}
			return ref
		}, "cannot be ruled out"},
		{"another account", 100, 2, func(r *buyBackRig) string {
			ref := r.sold(2).OrderRef
			record(r, ref, func(o *rpc.StagedOrder) { o.Account = "DU7654321" })
			return ref
		}, "no order staged on this account"},
		{"a previous day", 100, 2, func(r *buyBackRig) string {
			ref := r.sold(2).OrderRef
			record(r, ref, func(o *rpc.StagedOrder) { o.StagedAt = o.StagedAt.Add(-24 * time.Hour) })
			return ref
		}, "another trading day"},
		{"an earlier build's record", 100, 2, func(r *buyBackRig) string {
			ref := r.sold(2).OrderRef
			record(r, ref, func(o *rpc.StagedOrder) { o.PositionBefore = nil })
			return ref
		}, "was not recorded"},
		{"an unknown reference", 100, 2, func(r *buyBackRig) string { r.sold(2); return "canary-unknown" }, "no order staged on this account"},
		{"a buy named as the sale", 100, 1, func(r *buyBackRig) string {
			declared := r.policy.Capital.DeclaredRiskCapital
			r.policy.Capital.DeclaredRiskCapital = nil
			o := r.mustStage("buy", 1, "")
			r.policy.Capital.DeclaredRiskCapital = declared
			r.transmit(o, 1)
			r.execute(o, 1, 1)
			r.end(o, "Filled", 1, 0)
			return o.OrderRef
		}, "not a sale of an option"},
		{"positions report disagrees", 100, 2, func(r *buyBackRig) string {
			ref := r.sold(2).OrderRef
			r.srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
				return nil, nil
			}
			return ref
		}, "positions report does not confirm"},
	} {
		// The refusal does not depend on another limit refusing the buy.
		for _, brake := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/brake %v", tc.name, brake), func(t *testing.T) {
				r := newBuyBackRig(t, 4)
				ref := tc.setup(r)
				if brake {
					r.brake()
				} else {
					r.policy.Capital.DeclaredRiskCapital = nil
				}
				sent := len(*r.sent)
				_, err := r.review("buy", tc.qty, tc.strike, ref)
				wantNoBuyBack(t, err, tc.reason)
				if len(*r.sent) != sent {
					t.Fatal("a refused buy-back reached the sender")
				}
			})
		}
	}
}

// What a partly filled, then cancelled sale did fill can be bought back.
func TestStagedBuyBackOfAPartlyFilledSale(t *testing.T) {
	r := newBuyBackRig(t, 4)
	sale := r.mustStage("sell", 3, "")
	r.transmit(sale, 3)
	r.execute(sale, 1, 1)
	r.execute(sale, 1, 2)
	r.end(sale, "Cancelled", 2, 1)
	r.brake()
	r.mustStage("buy", 2, sale.OrderRef)
}

// The quantity used is what earlier buy-backs took: a buy-back the broker
// cancelled gives back what it did not fill; one a person cleared does not.
func TestStagedBuyBackQuantityIsUsedOnce(t *testing.T) {
	r := newBuyBackRig(t, 4)
	sale := r.sold(3)
	r.brake()
	first := r.mustStage("buy", 2, sale.OrderRef)
	r.transmit(first, 2)
	r.execute(first, 1, 1)
	r.end(first, "Cancelled", 1, 1)
	_, err := r.review("buy", 3, 100, sale.OrderRef)
	wantNoBuyBack(t, err, "2 of it can still be bought back")
	second := r.mustStage("buy", 1, sale.OrderRef)
	if _, err := r.srv.clearStagedWaiting(t.Context(), rpc.StagingClearParams{Origin: rpc.OrderOriginHumanTTY}); err != nil {
		t.Fatal(err)
	}
	_, err = r.review("buy", 2, 100, sale.OrderRef)
	wantNoBuyBack(t, err, "1 of it can still be bought back")
	third := r.mustStage("buy", 1, sale.OrderRef)
	if second.OrderRef == third.OrderRef {
		t.Fatal("two buy-backs share a reference")
	}
}

// A buy-back that qualified at its review is judged again at admission and at
// the wire.
func TestStagedBuyBackIsJudgedAgainBeforeTheSend(t *testing.T) {
	outsideBuy := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 9, PermID: 99, Account: "DU1234567", ConID: 900100, Symbol: "SYNTHB",
		SecType: "OPT", Currency: "USD", Action: "BUY", OrderType: "LMT", TotalQuantity: 1, Remaining: 1, Status: "Submitted"}
	t.Run("admission", func(t *testing.T) {
		r := newBuyBackRig(t, 4)
		sale := r.sold(3)
		r.brake()
		review, err := r.review("buy", 3, 100, sale.OrderRef)
		if err != nil {
			t.Fatal(err)
		}
		r.working = append(r.working, outsideBuy)
		if _, err := r.stage(review); err == nil || !strings.Contains(err.Error(), "no longer is one: another buy of this contract") {
			t.Fatalf("staging after another buy appeared: %v", err)
		}
		if len(*r.sent) != 1 || len(r.srv.orders.orderStaging.snapshot().Orders) != 1 {
			t.Fatal("a refused buy-back left a line or a record")
		}
	})
	t.Run("wire", func(t *testing.T) {
		r := newBuyBackRig(t, 4)
		sale := r.sold(3)
		r.brake()
		review, err := r.review("buy", 3, 100, sale.OrderRef)
		if err != nil {
			t.Fatal(err)
		}
		// Another buy appears once the slot is reserved: only the wire guard
		// reads the inventory after that.
		read := r.srv.testSeams.openOrderInventoryForTest
		r.srv.testSeams.openOrderInventoryForTest = func(ctx context.Context, fresh bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
			if len(r.srv.orders.orderStaging.snapshot().Orders) == 2 {
				r.working = []ibkrlib.OrderLifecycleEvent{outsideBuy}
			}
			return read(ctx, fresh)
		}
		if _, err := r.stage(review); err == nil || !strings.Contains(err.Error(), "no longer is one: another buy of this contract") {
			t.Fatalf("the wire guard after another buy appeared: %v", err)
		}
		if len(*r.sent) != 1 || len(r.srv.orders.orderStaging.snapshot().Orders) != 1 {
			t.Fatal("an unsent buy-back kept its record or was sent")
		}
	})
}

// Within every other limit, more than the sale filled is refused when the
// order names the sale. The same buy without the sale is an ordinary order.
func TestUnqualifiedBuyBackWithinTheLimitsIsRefused(t *testing.T) {
	r := newBuyBackRig(t, 4)
	sale := r.sold(2)
	r.policy.Capital.DeclaredRiskCapital = nil
	_, err := r.review("buy", 3, 100, sale.OrderRef)
	wantNoBuyBack(t, err, "the sale filled 2, 2 of it can still be bought back and the order is for 3")
	if o := r.mustStage("buy", 3, ""); o.BuyBackOf != "" {
		t.Fatalf("an ordinary buy is recorded as a buy-back: %+v", o)
	}
}

// Only a staged buy of an option may name a sale.
func TestBuyBackRequestShapes(t *testing.T) {
	srv, _ := placingStagingServer(t)
	option := rpc.ContractParams{Symbol: "SYNTHB", SecType: "OPT", Expiry: "20300118", Strike: 100, Right: "C"}
	for name, p := range map[string]rpc.OrderPreviewParams{
		"placed": {Action: "buy", Contract: option},
		"sale":   {Action: "sell", Contract: option, Stage: true},
		"stock":  {Action: "buy", Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK"}, Stage: true},
	} {
		p.Quantity, p.LimitPrice, p.BuyBackOf = 1, new(2.5), "canary-any"
		if _, err := srv.previewOrder(t.Context(), p); err == nil || !strings.Contains(err.Error(), "replace a staged sale") {
			t.Fatalf("%s: %v", name, err)
		}
	}
}
