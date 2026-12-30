// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/optionroll"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The contract IDs of rollRig's options: the held near call, the later call
// at the same strike and the later one at a higher strike.
const (
	rollNear = 901100
	rollFar  = 906100
)

// rollRig is buyBackRig with positions by contract: a roll reads two.
type rollRig struct {
	*buyBackRig
	pos   map[int]float64
	asked []rpc.OrderDraft // what the broker's WhatIf was asked about
}

func newRollRig(t *testing.T, held float64) *rollRig {
	t.Helper()
	r := &rollRig{buyBackRig: newBuyBackRig(t, held), pos: map[int]float64{rollNear: held}}
	srv := r.srv
	srv.testSeams.orderContractResolverForTest = func(_ context.Context, c rpc.ContractParams, _ time.Duration) (rpc.ContractParams, error) {
		// 900000 + the expiry month's thousand + the strike, puts 500 up.
		c.ConID = 900000 + 1000*int(c.Expiry[5]-'0') + int(c.Strike)
		if c.Right == "P" {
			c.ConID += 500
		}
		c.Multiplier, c.TradingClass, c.Exchange, c.Currency = 100, c.Symbol, "SMART", "USD"
		return c, nil
	}
	srv.testSeams.orderPreviewPositionImpact = func(_ context.Context, c rpc.ContractParams, action string, qty int) (rpc.OrderPositionImpact, error) {
		before, after := r.pos[c.ConID], r.pos[c.ConID]+float64(qty)
		if strings.EqualFold(action, rpc.OrderActionSell) {
			after = before - float64(qty)
		}
		return rpc.OrderPositionImpact{Before: before, After: after, Effect: orderbook.ClassifyPositionEffect(before, after)}, nil
	}
	srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
		var out []*ibkrlib.RawPosition
		for id, q := range r.pos {
			out = append(out, &ibkrlib.RawPosition{Account: "DU1234567", Contract: ibkrlib.Contract{ConID: id, Symbol: "SYNTHB", SecType: "OPT", Currency: "USD"}, Position: q})
		}
		return out, nil
	}
	whatIf := srv.testSeams.orderPreviewWhatIf
	srv.testSeams.orderPreviewWhatIf = func(ctx context.Context, d rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
		r.asked = append(r.asked, d)
		return whatIf(ctx, d)
	}
	return r
}

func rollParams(qty int, limit float64) rpc.OrderPreviewParams {
	leg := func(expiry string) rpc.ContractParams {
		return rpc.ContractParams{Symbol: "SYNTHB", SecType: "OPT", Expiry: expiry, Strike: 100, Right: "C"}
	}
	return rpc.OrderPreviewParams{Action: "BUY", Stage: true, Quantity: qty, LimitPrice: &limit,
		Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "BAG"},
		Roll:     &rpc.OptionRollContracts{Sell: leg("20300118"), Buy: leg("20300621")}}
}

func (r *rollRig) reviewRoll(qty int, limit float64) (*rpc.OrderPreviewResult, error) {
	return r.srv.previewOrder(r.t.Context(), rollParams(qty, limit))
}

func (r *rollRig) mustStageRoll(qty int, limit float64) rpc.StagedOrder {
	r.t.Helper()
	review, err := r.reviewRoll(qty, limit)
	if err != nil {
		r.t.Fatalf("review roll %d at %g: %v", qty, limit, err)
	}
	o, err := r.stage(review)
	if err != nil {
		r.t.Fatalf("stage roll %d at %g: %v", qty, limit, err)
	}
	return o
}

// rollReport is the broker's open order for a transmitted roll.
func rollReport(o rpc.StagedOrder, filled float64) ibkrlib.OrderLifecycleEvent {
	return ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: o.OrderID, PermID: 7000 + o.OrderID, ClientID: 15, ClientIDPresent: true,
		Account: o.Account, OrderRef: o.OrderRef, Symbol: o.Symbol, SecType: "BAG", ConID: 28812380, Currency: "USD", Action: "BUY", OrderType: "LMT", LimitPrice: o.LimitPrice,
		TotalQuantity: float64(o.Quantity), Filled: filled, Remaining: float64(o.Quantity) - filled, Status: "Submitted"}
}

func soleBlocker(err error) string {
	if b := previewFailureBlockers(err); len(b) == 1 {
		return b[0].Code
	}
	return ""
}

// Under a latched drawdown brake a roll whose net price paid fits the
// notional cap is reviewed, admitted and passes the wire guard as one
// two-leg order; a plain buy of the same option stays refused. The order's
// money is quantity x 100 x the net price, never the combination's own size
// or the sum of the legs.
func TestStagedRollPassesTheBrake(t *testing.T) {
	r := newRollRig(t, 4)
	r.brake()
	r.policy.OrderLimits.MaxOptionContracts = new(5)
	if _, err := r.srv.previewOrder(t.Context(), rpc.OrderPreviewParams{Action: "BUY", Stage: true, Quantity: 1, LimitPrice: new(1.5), Contract: rollParams(1, 1).Roll.Buy}); soleBlocker(err) != drawdownBrakeCode {
		t.Fatalf("a plain option buy under a latched brake: %v", err)
	}
	review, err := r.reviewRoll(3, 1.50)
	if err != nil {
		t.Fatalf("roll review: %v", err)
	}
	if roll := review.Draft.Roll; roll == nil || roll.Sell.Contract.ConID != rollNear || roll.Sell.Before != 4 || roll.Sell.After != 1 || roll.Buy.Contract.ConID != rollFar || roll.Buy.After != 3 {
		t.Fatalf("roll = %+v", roll)
	}
	if review.Notional != 450 || review.Position.Effect != rpc.OrderPositionEffectRoll || review.PreviewTokenScope != rpc.OrderTokenScopeStage || !review.SubmitEligible {
		t.Fatalf("notional %g, position %+v, scope %q, eligible %v", review.Notional, review.Position, review.PreviewTokenScope, review.SubmitEligible)
	}
	if !hasWarning(review.Warnings, rpc.RollPassesBrakeCode) {
		t.Fatalf("the review does not say the brake let the roll through: %+v", review.Warnings)
	}
	if !r.srv.riskAddingOrder(review.Draft, review.Position) {
		t.Fatal("a roll must still count as adding risk for the mandate's gates")
	}
	if len(r.asked) != 1 || r.asked[0].Roll == nil {
		t.Fatalf("the broker was asked about %+v", r.asked)
	}
	o, err := r.stage(review)
	if err != nil {
		t.Fatalf("stage the roll: %v", err)
	}
	if o.SecType != "BAG" || o.ConID != 0 || o.Multiplier != 100 || o.LimitPrice != 1.5 || o.Quantity != 3 || o.Roll == nil || o.Roll.Buy.Contract.ConID != rollFar ||
		o.ContractLabel() != "SYNTHB roll from 2030-01-18 100 C to 2030-06-21 100 C" {
		t.Fatalf("record = %+v", o)
	}
	sent := (*r.sent)[0]
	if len(*r.sent) != 1 || sent.Action != "BUY" || sent.TotalQty != 3 || sent.LmtPrice != 1.5 || sent.OrderType != "LMT" || sent.TIF != "DAY" || sent.OpenClose != "O" {
		t.Fatalf("order sent = %+v", sent)
	}
	bag := previewIBKRStrategyContract(review.Draft)
	want := []ibkrlib.ComboLeg{{ConID: rollNear, Ratio: 1, Action: "SELL", Exchange: "SMART"}, {ConID: rollFar, Ratio: 1, Action: "BUY", Exchange: "SMART"}}
	if bag.SecType != "BAG" || bag.Symbol != "SYNTHB" || bag.Multiplier != 0 || bag.ConID != 0 || len(bag.ComboLegs) != 2 || bag.ComboLegs[0] != want[0] || bag.ComboLegs[1] != want[1] {
		t.Fatalf("combination sent = %+v", bag)
	}
}

func hasWarning(warnings []rpc.DataWarning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}

// The brake also refuses while the capital evidence is missing or stale. A
// fitting roll passes that too, and says so; a plain buy and a roll above the
// cap do not. A strategy reduction passes a latched brake as it always did,
// and never by a roll's exemption.
func TestRollPassesTheBrakeOnUnknownCapitalEvidence(t *testing.T) {
	r := newRollRig(t, 4)
	plain := rpc.OrderPreviewParams{Action: "BUY", Stage: true, Quantity: 1, LimitPrice: new(1.5), Contract: rollParams(1, 1).Roll.Buy}
	for _, name := range []string{"missing", "stale"} {
		if name == "stale" {
			r.srv.policies.riskCapital.Observe(260000, r.srv.orderNow().Add(-time.Duration(*r.policy.Capital.MaxEquityAgeMinutes+1)*time.Minute), r.policy, testLiveObserveScope, true)
		}
		if _, err := r.srv.previewOrder(t.Context(), plain); soleBlocker(err) != drawdownBrakeCode || !strings.Contains(err.Error(), name) {
			t.Fatalf("a plain buy on %s evidence: %v", name, err)
		}
		if _, err := r.reviewRoll(2, orderPriceOver(r.srv.orderLimitsInForce("USD").CapBase, 2)); soleBlocker(err) != previewRiskLimitCode {
			t.Fatalf("a roll above the cap on %s evidence: %v", name, err)
		}
		review, err := r.reviewRoll(2, 1.5)
		if err != nil || !hasWarning(review.Warnings, rpc.RollPassesBrakeCode) {
			t.Fatalf("a fitting roll on %s evidence: %v", name, err)
		}
	}
	r.brake()
	group := strategyBindingDraft(rpc.StrategyOperationReduce, 1)
	reduce := rpc.OrderDraft{Action: rpc.OrderActionSell, Quantity: 1, Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "BAG", Currency: "USD"}, StrategyGroup: &group}
	if b, warnings := r.srv.riskPolicyBrakeFor(reduce, rpc.OrderPositionImpact{Before: 2, After: 1, Effect: rpc.OrderPositionEffectReduce}, false, false); b != nil || hasWarning(warnings, rpc.RollPassesBrakeCode) {
		t.Fatalf("a strategy reduction under a latched brake: %+v, %+v", b, warnings)
	}
	if b, _ := r.srv.riskPolicyBrakeFor(reduce, rpc.OrderPositionImpact{Before: 2, After: 3, Effect: rpc.OrderPositionEffectIncrease}, false, false); b == nil {
		t.Fatal("a strategy add under a latched brake passed")
	}
}

// Every roll is judged on its own: a second one the same day passes the brake
// as the first did. Without the brake there is nothing to let through, and
// the review says so by carrying no such warning.
func TestStagedRollsAreJudgedOneByOne(t *testing.T) {
	r := newRollRig(t, 4)
	r.policy.OrderLimits.MaxOrderCeilingBase = new(500.0)
	r.policy.OrderLimits.MaxOrderFloorBase = new(500.0)
	r.brake()
	r.policy.OrderLimits.MaxOptionContracts = new(5)
	first := r.mustStageRoll(2, 2)
	if _, err := r.reviewRoll(2, 2); soleBlocker(err) != rollRefusedCode {
		t.Fatalf("a second roll while the first waits: %v", err)
	}
	r.report(rollReport(first, 0))
	r.report(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventStatus, OrderID: first.OrderID, PermID: 7000 + first.OrderID, ClientID: 15, ClientIDPresent: true, Status: "Filled", Filled: 2})
	if o := r.srv.orders.orderStaging.snapshot().Orders[0]; o.State != rpc.StagedOrderFilled {
		t.Fatalf("the filled roll's record = %+v", o)
	}
	r.pos[rollNear], r.pos[rollFar] = 2, 2
	r.mustStageRoll(2, 2)
}

func TestStagedRollKeepsTheOrderCaps(t *testing.T) {
	for _, brake := range []bool{true, false} {
		r := newRollRig(t, 20)
		if brake {
			r.brake()
		}
		r.policy.OrderLimits.MaxOptionContracts = new(5)
		limits := r.srv.orderLimitsInForce("USD")
		over := orderPriceOver(limits.CapBase, 5)
		if _, err := r.reviewRoll(5, over); soleBlocker(err) != previewRiskLimitCode || !strings.Contains(err.Error(), "net price paid) exceeds the order cap in force") {
			t.Fatalf("brake %v: a roll above the notional cap: %v", brake, err)
		}
		if _, err := r.reviewRoll(6, 0.10); soleBlocker(err) != previewRiskLimitCode || !strings.Contains(err.Error(), "max_option_contracts") {
			t.Fatalf("brake %v: a roll above the contract cap: %v", brake, err)
		}
		if len(*r.sent) != 0 {
			t.Fatal("a refused roll reached the sender")
		}
	}
}

// orderPriceOver is a price at which qty contracts cost just more than cap.
func orderPriceOver(limit float64, qty int) float64 {
	return math.Ceil(limit/float64(qty)) / 100 * 1.01
}

func TestStagedRollRefusals(t *testing.T) {
	outside := func(conID int, action string) ibkrlib.OrderLifecycleEvent {
		return ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 9, PermID: 99, Account: "DU1234567", ConID: conID, Symbol: "SYNTHB",
			SecType: "OPT", Currency: "USD", Action: action, OrderType: "LMT", TotalQuantity: 1, Remaining: 1, Status: "Submitted"}
	}
	for _, tc := range []struct {
		name  string
		edit  func(*rpc.OrderPreviewParams)
		setup func(*rollRig)
		why   string
	}{
		{name: "same expiry", edit: func(p *rpc.OrderPreviewParams) { p.Roll.Buy.Expiry, p.Roll.Buy.Strike = "20300118", 105 }, why: "expire later"},
		{name: "earlier expiry", edit: func(p *rpc.OrderPreviewParams) { p.Roll.Sell, p.Roll.Buy = p.Roll.Buy, p.Roll.Sell }, why: "expire later"},
		{name: "another underlying", edit: func(p *rpc.OrderPreviewParams) { p.Roll.Buy.Symbol = "SYNTHC" }, why: "same underlying"},
		{name: "another underlying on the combination", edit: func(p *rpc.OrderPreviewParams) { p.Contract.Symbol = "SYNTHC" }, why: "same underlying"},
		{name: "another right", edit: func(p *rpc.OrderPreviewParams) { p.Roll.Buy.Right = "P" }, why: "a put into a put"},
		{name: "more than is held", edit: func(p *rpc.OrderPreviewParams) { p.Quantity = 5 }, why: "the book holds 4"},
		{name: "a net price of zero", edit: func(p *rpc.OrderPreviewParams) { p.LimitPrice = new(0.0) }, why: "above zero"},
		{name: "a credit", edit: func(p *rpc.OrderPreviewParams) { p.LimitPrice = new(-0.5) }, why: "above zero"},
		{name: "no price", edit: func(p *rpc.OrderPreviewParams) { p.LimitPrice = nil }, why: "above zero"},
		{name: "a stock leg", edit: func(p *rpc.OrderPreviewParams) { p.Roll.Buy.SecType = "STK" }, why: "no other leg"},
		{name: "sold as a combination", edit: func(p *rpc.OrderPreviewParams) { p.Action = "SELL" }, why: "one combination"},
		{name: "asked for as one option", edit: func(p *rpc.OrderPreviewParams) { p.Contract = p.Roll.Buy }, why: "one combination"},
		{name: "beside a buy-back", edit: func(p *rpc.OrderPreviewParams) { p.BuyBackOf = "canary-any" }, why: "buys back no staged sale"},
		{name: "option to sell not held", setup: func(r *rollRig) { r.pos = map[int]float64{} }, why: "the book holds 0"},
		{name: "option to sell held short", setup: func(r *rollRig) { r.pos[rollNear] = -4 }, why: "the book holds 0"},
		{name: "option to buy held short", setup: func(r *rollRig) { r.pos[rollFar] = -1 }, why: "held short"},
		{name: "a sale of the held option works", setup: func(r *rollRig) { r.working = append(r.working, outside(rollNear, "SELL")) }, why: "2030-01-18 100 C is working"},
		{name: "a buy of the held option works", setup: func(r *rollRig) { r.working = append(r.working, outside(rollNear, "BUY")) }, why: "2030-01-18 100 C is working"},
		{name: "a buy of the later option works", setup: func(r *rollRig) { r.working = append(r.working, outside(rollFar, "BUY")) }, why: "2030-06-21 100 C is working"},
		{name: "an unknown combination works", setup: func(r *rollRig) {
			bag := outside(28812380, "BUY")
			bag.SecType = "BAG"
			r.working = append(r.working, bag)
		}, why: "cannot be ruled out"},
		{name: "positions report disagrees", setup: func(r *rollRig) {
			r.srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) { return nil, nil }
		}, why: "does not confirm the position"},
		{name: "open orders unreadable", setup: func(r *rollRig) {
			r.srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
				return ibkrlib.OpenOrderSnapshot{}, stateio.BrokerScope{}, context.DeadlineExceeded
			}
		}, why: "open orders cannot be read"},
		{name: "staging record unreadable", setup: func(r *rollRig) {
			r.srv.orders.orderStaging.unreadable = errTestUnreadableStaging
		}, why: "cannot read its record"},
		{name: "contract size other than 100", setup: func(r *rollRig) {
			resolve := r.srv.testSeams.orderContractResolverForTest
			r.srv.testSeams.orderContractResolverForTest = func(ctx context.Context, c rpc.ContractParams, wait time.Duration) (rpc.ContractParams, error) {
				c, err := resolve(ctx, c, wait)
				c.Multiplier = 10
				return c, err
			}
		}, why: "100 shares a contract"},
	} {
		// The refusal does not depend on the brake refusing the order.
		for _, brake := range []bool{true, false} {
			t.Run(tc.name, func(t *testing.T) {
				r := newRollRig(t, 4)
				if brake {
					r.brake()
				} else {
					r.policy.Capital.DeclaredRiskCapital = nil
				}
				r.policy.OrderLimits.MaxOptionContracts = new(10)
				p := rollParams(2, 1.5)
				if tc.edit != nil {
					tc.edit(&p)
				}
				if tc.setup != nil {
					tc.setup(r)
				}
				if _, err := r.srv.previewOrder(t.Context(), p); err == nil || !strings.Contains(err.Error(), tc.why) {
					t.Fatalf("brake %v: err = %v, want a refusal because %q", brake, err, tc.why)
				}
			})
		}
	}
}

// A server that places orders places no roll.
func TestARollIsNeverPlaced(t *testing.T) {
	srv, _ := placingStagingServer(t)
	p := rollParams(1, 1.5)
	p.Stage = false
	if _, err := srv.previewOrder(t.Context(), p); err == nil || !strings.Contains(err.Error(), "only ever staged") {
		t.Fatalf("a placed roll: %v", err)
	}
}

// Each leg of a reviewed draft is held to the roll's shape again; unequal
// counts, a short leg and another order kind cannot come from a request and
// are refused here.
func TestRollDraftShape(t *testing.T) {
	r := newRollRig(t, 4)
	r.policy.Capital.DeclaredRiskCapital = nil
	review, err := r.reviewRoll(2, 1.5)
	if err != nil {
		t.Fatal(err)
	}
	if err := validateStageOrderDraft(review.Draft); err != nil {
		t.Fatalf("the reviewed roll: %v", err)
	}
	for name, edit := range map[string]func(*rpc.OrderDraft){
		"unequal counts":           func(d *rpc.OrderDraft) { d.Roll.Buy.Quantity = 3; d.Roll.Buy.After = 3 },
		"another ratio":            func(d *rpc.OrderDraft) { d.Roll.Buy.Ratio = 2 },
		"a short leg after":        func(d *rpc.OrderDraft) { d.Roll.Sell.Before, d.Roll.Sell.After = 1, -1 },
		"both legs bought":         func(d *rpc.OrderDraft) { d.Roll.Sell.Action = "BUY" },
		"one contract twice":       func(d *rpc.OrderDraft) { d.Roll.Buy.Contract.ConID = d.Roll.Sell.Contract.ConID },
		"a strategy group as well": func(d *rpc.OrderDraft) { d.StrategyGroup = &rpc.StrategyOrderDraft{} },
		"no legs":                  func(d *rpc.OrderDraft) { d.Roll = nil },
		"unknown position":         func(d *rpc.OrderDraft) { d.Roll.Sell.Before = math.NaN() },
		"outside regular hours":    func(d *rpc.OrderDraft) { d.OutsideRTH = true },
	} {
		d := review.Draft
		roll := *d.Roll
		d.Roll = &roll
		edit(&d)
		if err := validateStageOrderDraft(d); err == nil {
			t.Errorf("a draft with %s was admitted", name)
		}
	}
}

// What the review found is read again at admission and at the wire.
func TestStagedRollIsJudgedAgainBeforeTheSend(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(*rollRig)
		why    string
	}{
		"held option sold elsewhere": {func(r *rollRig) { r.pos[rollNear] = 1 }, "changed after the review"},
		"later option sold short":    {func(r *rollRig) { r.pos[rollFar] = -1 }, "changed after the review"},
		"another order on a leg": {func(r *rollRig) {
			r.working = []ibkrlib.OrderLifecycleEvent{{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 9, PermID: 99, Account: "DU1234567", ConID: rollNear, Symbol: "SYNTHB",
				SecType: "OPT", Currency: "USD", Action: "SELL", OrderType: "LMT", TotalQuantity: 1, Remaining: 1, Status: "Submitted"}}
		}, "no longer is one: another order"},
	} {
		for _, wire := range []bool{false, true} {
			t.Run(name, func(t *testing.T) {
				r := newRollRig(t, 4)
				r.brake()
				r.policy.OrderLimits.MaxOptionContracts = new(5)
				review, err := r.reviewRoll(2, 1.5)
				if err != nil {
					t.Fatal(err)
				}
				if !wire {
					tc.change(r)
				} else {
					// The change appears once the slot is reserved: only the wire
					// guard reads after that.
					reserved := func() {
						if len(r.srv.orders.orderStaging.snapshot().Orders) == 1 {
							tc.change(r)
						}
					}
					inventory, impact := r.srv.testSeams.openOrderInventoryForTest, r.srv.testSeams.orderPreviewPositionImpact
					r.srv.testSeams.openOrderInventoryForTest = func(ctx context.Context, fresh bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
						reserved()
						return inventory(ctx, fresh)
					}
					r.srv.testSeams.orderPreviewPositionImpact = func(ctx context.Context, c rpc.ContractParams, action string, qty int) (rpc.OrderPositionImpact, error) {
						reserved()
						return impact(ctx, c, action, qty)
					}
				}
				if _, err := r.stage(review); err == nil || !strings.Contains(err.Error(), tc.why) {
					t.Fatalf("wire %v: %v, want %q", wire, err, tc.why)
				}
				if len(*r.sent) != 0 || len(r.srv.orders.orderStaging.snapshot().Orders) != 0 {
					t.Fatal("a refused roll was sent or left a record")
				}
			})
		}
	}
}

// Nothing is exempt outside staging, above the cap or with incomplete
// limits, whatever a draft carries.
func TestRollPassesTheBrakeOnlyWhenStagedWithinTheCap(t *testing.T) {
	r := newRollRig(t, 4)
	r.brake()
	r.policy.OrderLimits.MaxOptionContracts = new(5)
	review, err := r.reviewRoll(2, 1.5)
	if err != nil {
		t.Fatal(err)
	}
	limits, incomplete := r.srv.orderLimitsInForce("USD"), r.srv.orderLimitsInForce("USD")
	incomplete.Complete = false
	plain := review.Draft
	plain.Roll = nil
	for name, passes := range map[string]bool{
		"placed":            r.srv.stagedRollPasses(review.Draft, limits, 300, false),
		"above the cap":     r.srv.stagedRollPasses(review.Draft, limits, limits.CapBase+1, true),
		"unknown notional":  r.srv.stagedRollPasses(review.Draft, limits, math.NaN(), true),
		"incomplete limits": r.srv.stagedRollPasses(review.Draft, incomplete, 300, true),
		"no roll":           r.srv.stagedRollPasses(plain, limits, 300, true),
	} {
		if passes {
			t.Errorf("%s: let through", name)
		}
	}
	if !r.srv.stagedRollPasses(review.Draft, limits, 300, true) {
		t.Error("the staged roll itself does not pass")
	}
	if b, _ := r.srv.riskPolicyBrakeFor(review.Draft, review.Position, true, false); b == nil || b.Code != drawdownBrakeCode {
		t.Errorf("a roll that does not qualify under a latched brake: %+v", b)
	}
}

// A restart keeps both contracts and the net price of a waiting roll.
func TestStagedRollRecordSurvivesARestart(t *testing.T) {
	r := newRollRig(t, 4)
	r.policy.Capital.DeclaredRiskCapital = nil
	if err := r.srv.orders.orderStaging.bindCore(t.Context(), r.srv.coreStore); err != nil {
		t.Fatal(err)
	}
	r.mustStageRoll(2, 1.5)
	restarted := &orderStagingStore{}
	if err := restarted.bindCore(t.Context(), r.srv.coreStore); err != nil {
		t.Fatal(err)
	}
	got := restarted.snapshot().Orders
	if len(got) != 1 || !got[0].IsRoll() || got[0].Roll == nil || got[0].Roll.Sell.Contract.ConID != rollNear || got[0].Roll.Buy.Contract.ConID != rollFar || got[0].LimitPrice != 1.5 || got[0].Multiplier != 100 {
		t.Fatalf("records after a restart = %+v", got)
	}
	if o, ok := restarted.snapshot().waitingFor("SYNTHB", "USD", "DU1234567", r.srv.orderNow()); !ok || !o.Trades(rollNear) || !o.Trades(rollFar) || o.Trades(0) {
		t.Fatalf("the waiting roll does not hold its underlying: %+v", o)
	}
}

// A roll commits its net price paid once: from the staging record while it
// waits, from the broker's order while it works, and only for what is left
// of it. An option buy on another name is measured beside it, not refused.
func TestMandatePremiumCountsARollOnce(t *testing.T) {
	r := newRollRig(t, 4)
	r.policy.Capital.DeclaredRiskCapital = nil
	exposure := &rpc.MandateExposureView{AsOf: r.srv.orderNow().Add(-time.Minute)}
	other := rpc.OrderDraft{Action: "BUY", OrderRef: "next", Quantity: 1, OrderType: "LMT", LimitPrice: 8, Contract: rpc.ContractParams{ConID: 9009, Symbol: "SYNA", SecType: "OPT", Currency: "USD", Multiplier: 100}}
	premium := func(d rpc.OrderDraft) (float64, error) {
		got, err := r.srv.mandatePendingPremium(d, &mandate.Input{}, exposure, "USD")
		return got["SYNTHB"], err
	}
	want := func(stage string, amount float64) {
		t.Helper()
		if got, err := premium(other); err != nil || math.Abs(got-amount) > 1e-8 {
			t.Fatalf("%s: %g, %v; want %g", stage, got, err, amount)
		}
	}
	o := r.mustStageRoll(3, 1.5)
	want("waiting", 450)
	if got, err := premium(rpc.OrderDraft{OrderRef: o.OrderRef, Contract: other.Contract}); err != nil || got != 0 {
		t.Fatalf("the roll being judged counts itself: %g, %v", got, err)
	}
	r.report(rollReport(o, 0))
	r.working = []ibkrlib.OrderLifecycleEvent{rollReport(o, 0)}
	want("working", 450)
	// The broker's inventory may lag: the journal's row alone counts too.
	r.working = nil
	want("working, not in the inventory yet", 450)

	r.report(rollReport(o, 1))
	r.working = []ibkrlib.OrderLifecycleEvent{rollReport(o, 1)}
	if _, err := premium(other); err == nil || !strings.Contains(err.Error(), "filled after the premium reading") {
		t.Fatalf("a fill the reading may not hold: %v", err)
	}
	exposure.AsOf = r.srv.orderNow().Add(time.Minute)
	want("partly filled", 300)

	market := rollReport(o, 1)
	market.OrderType, market.LimitPrice = "MKT", 0
	r.working = []ibkrlib.OrderLifecycleEvent{market}
	if _, err := premium(other); err == nil {
		t.Fatal("a roll changed to a market order in TWS was measured")
	}
}

// A roll meets the mandate as a purchase of its net price: the premium limit
// for its name counts exactly that, and the maximum loss holds it.
func TestRollMeetsTheMandateAsAnOptionBuy(t *testing.T) {
	r := newRollRig(t, 4)
	r.policy.Capital.DeclaredRiskCapital = nil
	review, err := r.reviewRoll(3, 1.5)
	if err != nil {
		t.Fatal(err)
	}
	if !mandateOptionAddition(review.Draft) {
		t.Fatal("a roll is not judged by the premium limits")
	}
	capPct := r.srv.rulebookPolicy().OptionNameActPct
	gate := func(nlv, held float64) *rpc.TradingBlocker {
		result := &rpc.MandateRiskResult{Exposure: &rpc.MandateExposureView{AsOf: r.srv.orderNow(), NLVBase: &nlv,
			Names: []rpc.MandateExposureRow{{Underlying: "SYNTHB", PremiumAtRiskBase: &held}}}}
		result.Exposure.Book.PremiumAtRiskBase = &held
		return r.srv.mandatePremiumGate(review.Draft, result, &mandate.Input{}, "USD", "")
	}
	const nlv = 100000.0
	room := capPct / 100 * nlv
	if b := gate(nlv, room-449); b == nil || b.Code != rpc.MandatePremiumBlockerCode {
		t.Fatalf("449 of room for a roll that pays 450: %+v", b)
	}
	if b := gate(nlv, room-451); b != nil && strings.Contains(b.Message, "limit for one name") {
		t.Fatalf("451 of room for a roll that pays 450: %+v", b)
	}
}

// At the mandate's maximum loss a roll is refused as every addition is, brake
// exemption or not.
func TestRollIsHeldAtTheMaximumLoss(t *testing.T) {
	c := testCoreConstitution()
	srv := coreTestServer(t, c, mandateTestPositions(100), 0.25)
	srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
		return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow()}, srv.currentBrokerStateScope(), nil
	}
	leg := func(id int, expiry, action string, ratio int, before float64) rpc.StrategyOrderLeg {
		return rpc.StrategyOrderLeg{Action: action, Ratio: ratio, Quantity: 1, Before: before, After: before + float64(ratio), Mark: 5,
			Contract: rpc.ContractParams{ConID: id, Symbol: "SYNA", SecType: "OPT", Currency: "USD", Exchange: "SMART", Expiry: expiry, Strike: 100, Right: "C", Multiplier: 100}}
	}
	roll := rpc.OrderDraft{Action: rpc.OrderActionBuy, OrderRef: "roll", Quantity: 1, LimitPrice: 1, OrderType: "LMT", TIF: "DAY",
		Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "BAG", Currency: "USD", Exchange: "SMART", Multiplier: 100},
		Roll:     &rpc.OptionRoll{Sell: leg(9101, "20300118", "SELL", -1, 1), Buy: leg(9102, "20300621", "BUY", 1, 0)}}
	if err := optionroll.ValidateDraft(roll); err != nil {
		t.Fatalf("fixture: %v", err)
	}
	srv.evaluateMandate(t.Context(), false)
	if blocker := srv.mandateBudgetGate(roll, optionroll.Impact(*roll.Roll)); blocker != nil {
		t.Fatalf("with room left: %+v", blocker)
	}
	observeWithPnL(srv.policies.riskCapital, c, 300000, 0, mandateTestNow.Add(-90*time.Second))
	observeWithPnL(srv.policies.riskCapital, c, 220000, -80000, mandateTestNow.Add(-time.Minute))
	srv.evaluateMandate(t.Context(), false)
	if blocker := srv.mandateBudgetGate(roll, optionroll.Impact(*roll.Roll)); blocker == nil || !strings.Contains(blocker.Message, "at the maximum loss no sleeve adds") {
		t.Fatalf("at the maximum loss: %+v", blocker)
	}
}

// A roll keeps the cover of a sold option as the cover rule counts it: the
// later option covers whatever the earlier one did, one for one.
func TestRollKeepsTheCoverOfASoldCall(t *testing.T) {
	row := func(id int, expiry string, strike, quantity float64) rpc.PositionView {
		return rpc.PositionView{Symbol: "SYNTHB", SecType: rpc.SecTypeOption, ConID: id, Right: "C", Expiry: expiry, Strike: strike, Multiplier: 100, Quantity: quantity}
	}
	sold := row(901110, "20300118", 110, -1)
	for name, held := range map[string]rpc.PositionView{"before": row(rollNear, "20300118", 100, 1), "after": row(rollFar, "20300621", 100, 1)} {
		if calls, _ := bookdelta.UnderlyingCover(&rpc.PositionsResult{Options: []rpc.PositionView{sold, held}}, "SYNTHB").Uncovered(nil); calls != 0 {
			t.Fatalf("%s the roll %g sold calls are uncovered", name, calls)
		}
	}
}
