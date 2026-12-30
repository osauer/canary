// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func (s *Server) riskPolicyBrake(draft rpc.OrderDraft, position rpc.OrderPositionImpact) (*rpc.TradingBlocker, []rpc.DataWarning) {
	return s.riskPolicyBrakeFor(draft, position, false, false)
}

// brakeTestServer is a preview server whose risk policy is an approved
// constitution with order limits, and whose capital store the test latches
// or leaves within the limit (an engaged brake is a block).
func brakeTestServer(t *testing.T) (*Server, *riskcapital.Store, *risk.Constitution, time.Time) {
	t.Helper()
	now := time.Date(2026, 10, 9, 15, 0, 0, 0, time.UTC)
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	srv.now = func() time.Time { return now }
	srv.testSeams.orderPreviewQuote = fixedPreviewQuote(2.4, 2.6)
	c := testConstitutionV3()
	c.OrderLimits = testOrderLimitsTable(10000)
	m := newRiskPolicyManager("", time.Minute, nil)
	m.active, m.status, m.source = c, rpc.RiskPolicyStatusActive, "file"
	srv.policies.riskPolicies = m
	st := newTestRiskCapitalStore(t)
	st.SetNow(func() time.Time { return now })
	srv.policies.riskCapital = st
	reconcileNow(t, st)
	return srv, st, c, now
}

func brakeStockBuy() rpc.OrderPreviewParams {
	limit := 2.5
	return rpc.OrderPreviewParams{Action: "buy", Quantity: 100, LimitPrice: &limit,
		Contract: rpc.ContractParams{ConID: 9001, Symbol: "SYN", SecType: "STK", Currency: "EUR"}}
}

// A latched brake refuses a risk-adding preview with the drawdown_brake
// blocker, lets a reduction and a close through, and the same refusal stands
// at admission and the wire guard.
func TestDrawdownBrakeRefusesRiskAddingOrders(t *testing.T) {
	srv, st, c, now := brakeTestServer(t)
	st.Observe(260000, now.Add(-3*time.Minute), c, testLiveObserveScope, true)
	st.Observe(240000, now.Add(-2*time.Minute), c, testLiveObserveScope, true)
	if rep := st.Report(c, nil, stateio.BrokerScope{}); !rep.BlockLatched {
		t.Fatalf("fixture did not latch: %+v", rep)
	}

	srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(0, 100, rpc.OrderPositionEffectOpen)
	_, err := srv.previewOrder(t.Context(), brakeStockBuy())
	blockers := previewFailureBlockers(err)
	if err == nil || len(blockers) != 1 || blockers[0].Code != drawdownBrakeCode ||
		!strings.Contains(blockers[0].Message, "Drawdown brake on") || !strings.Contains(blockers[0].Message, "Reductions, closes, cancels and hedges stay open") {
		t.Fatalf("buy under a latched brake: err %v blockers %+v, want drawdown_brake", err, blockers)
	}

	// Admission and the wire guard read the same brake.
	draft := rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: 100, Contract: rpc.ContractParams{Symbol: "SYN", SecType: "STK", Currency: "EUR"}}
	if err := srv.riskPolicyBrakeError(draft, rpc.OrderPositionImpact{Before: 0, After: 100, Effect: rpc.OrderPositionEffectOpen}); err == nil || !errors.Is(err, ErrTradingDisabled) || !strings.Contains(err.Error(), "Drawdown brake on") {
		t.Fatalf("admission under a latched brake: %v, want a trading-disabled refusal", err)
	}
	// A bill purchase passes: it moves cash into a cash-like line, and the
	// sweep that proposes it must be sendable under the brake. A bond stays
	// refused, as at the mandate gate.
	bill := rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: 10000, Contract: rpc.ContractParams{ConID: 9003, Symbol: "SYNT", SecType: "BILL", Currency: "EUR"}}
	if err := srv.riskPolicyBrakeError(bill, rpc.OrderPositionImpact{Before: 0, After: 10000, Effect: rpc.OrderPositionEffectOpen}); err != nil {
		t.Fatalf("bill buy under a latched brake: %v, want allowed", err)
	}
	bond := bill
	bond.Contract.SecType = "BOND"
	if err := srv.riskPolicyBrakeError(bond, rpc.OrderPositionImpact{Before: 0, After: 10000, Effect: rpc.OrderPositionEffectOpen}); err == nil || !errors.Is(err, ErrTradingDisabled) {
		t.Fatalf("bond buy under a latched brake: %v, want a trading-disabled refusal", err)
	}

	// A reduction and a close pass the brake.
	for _, effect := range []string{rpc.OrderPositionEffectReduce, rpc.OrderPositionEffectClose} {
		sell := rpc.OrderDraft{Action: rpc.OrderActionSell, Quantity: 50, Contract: rpc.ContractParams{Symbol: "SYN", SecType: "STK", Currency: "EUR"}}
		if err := srv.riskPolicyBrakeError(sell, rpc.OrderPositionImpact{Before: 100, After: 50, Effect: effect}); err != nil {
			t.Fatalf("%s under a latched brake: %v, want allowed", effect, err)
		}
	}
	// A policy-classified hedge entry passes too.
	hedge := rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: 1, Contract: rpc.ContractParams{Symbol: srv.rulebookPolicy().HedgeSymbols[0], SecType: "OPT", Right: "P", Currency: "USD"}}
	if err := srv.riskPolicyBrakeError(hedge, rpc.OrderPositionImpact{Before: 0, After: 1, Effect: rpc.OrderPositionEffectOpen}); err != nil {
		t.Fatalf("hedge put under a latched brake: %v, want allowed", err)
	}
}

// Within the limit the brake refuses nothing and adds no cause; a breached
// warn tier keeps its advisory cause on the preview.
func TestDrawdownBrakeWithinTheLimitRefusesNothing(t *testing.T) {
	srv, st, c, now := brakeTestServer(t)
	st.Observe(260000, now.Add(-2*time.Minute), c, testLiveObserveScope, true)
	srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(0, 100, rpc.OrderPositionEffectOpen)
	res, err := srv.previewOrder(t.Context(), brakeStockBuy())
	if err != nil {
		t.Fatalf("buy within the limit: %v", err)
	}
	for _, w := range res.Warnings {
		if w.Code == "capital_drawdown" {
			t.Fatalf("within the limit the preview carried a capital cause: %+v", w)
		}
	}
	draft := rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: 100, Contract: rpc.ContractParams{Symbol: "SYN", SecType: "STK", Currency: "EUR"}}
	if err := srv.riskPolicyBrakeError(draft, rpc.OrderPositionImpact{Before: 0, After: 100, Effect: rpc.OrderPositionEffectOpen}); err != nil {
		t.Fatalf("admission within the limit: %v", err)
	}
}

// Stale capital evidence refuses a risk-adding order: the brake cannot be
// shown released, so hard enforcement fails closed (decision 7).
func TestDrawdownBrakeFailsClosedOnStaleEvidence(t *testing.T) {
	srv, st, c, now := brakeTestServer(t)
	st.Observe(260000, now.Add(-2*time.Minute), c, testLiveObserveScope, true)
	later := now.Add(time.Duration(*c.Capital.MaxEquityAgeMinutes+1) * time.Minute)
	srv.now = func() time.Time { return later }
	st.SetNow(func() time.Time { return later })
	draft := rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: 100, Contract: rpc.ContractParams{Symbol: "SYN", SecType: "STK", Currency: "EUR"}}
	blocker, _ := srv.riskPolicyBrake(draft, rpc.OrderPositionImpact{Before: 0, After: 100, Effect: rpc.OrderPositionEffectOpen})
	if blocker == nil || blocker.Code != drawdownBrakeCode || !strings.Contains(blocker.Message, "stale") {
		t.Fatalf("buy on stale equity: %+v, want drawdown_brake naming the stale evidence", blocker)
	}
	if err := srv.riskPolicyBrakeError(draft, rpc.OrderPositionImpact{Before: 100, After: 0, Effect: rpc.OrderPositionEffectClose}); err != nil {
		t.Fatalf("close on stale equity: %v, want allowed", err)
	}
}

// Missing capital evidence refuses a risk-adding order too: with no usable
// equity reading the tier is unknown, never ok, and the brake cannot be shown
// released (stale or missing evidence counts as engaged).
func TestDrawdownBrakeFailsClosedOnMissingEvidence(t *testing.T) {
	srv, _, _, _ := brakeTestServer(t)
	draft := rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: 100, Contract: rpc.ContractParams{Symbol: "SYN", SecType: "STK", Currency: "EUR"}}
	blocker, _ := srv.riskPolicyBrake(draft, rpc.OrderPositionImpact{Before: 0, After: 100, Effect: rpc.OrderPositionEffectOpen})
	if blocker == nil || blocker.Code != drawdownBrakeCode || !strings.Contains(blocker.Message, "missing") {
		t.Fatalf("buy without an equity reading: %+v, want drawdown_brake naming the missing evidence", blocker)
	}
	if err := srv.riskPolicyBrakeError(draft, rpc.OrderPositionImpact{Before: 100, After: 50, Effect: rpc.OrderPositionEffectReduce}); err != nil {
		t.Fatalf("reduction without an equity reading: %v, want allowed", err)
	}
}

// The constitution accepts hard, and only hard, as the block tier's class.
func TestConstitutionRejectsRetiredEnforcementClasses(t *testing.T) {
	for _, class := range []string{risk.EnforcementShadow, risk.EnforcementAdvisory} {
		c := testConstitutionV3()
		c.Drawdown.BlockEnforcement = class
		if err := c.Validate(); err == nil || !strings.Contains(err.Error(), "is retired:") {
			t.Fatalf("%s: %v, want the retired-class refusal", class, err)
		}
	}
	for _, class := range []string{"", risk.EnforcementHard} {
		c := testConstitutionV3()
		c.Drawdown.BlockEnforcement = class
		if err := c.Validate(); err != nil {
			t.Fatalf("%q: %v", class, err)
		}
		if c.EffectiveBlockEnforcement() != risk.EnforcementHard {
			t.Fatalf("%q resolves to %s, want hard", class, c.EffectiveBlockEnforcement())
		}
	}
}

// A staged buy on a policy that never declared risk capital is warned, not
// refused: the order waits in TWS for a person's Transmit, and a new install
// has no capital to measure against. A placed order stays refused, and so
// does a staged one once capital is declared and the brake is latched or its
// evidence is stale or missing.
func TestStagedBuyWithoutDeclaredCapitalIsWarnedNotRefused(t *testing.T) {
	draft := rpc.OrderDraft{Action: rpc.OrderActionBuy, Quantity: 100, Contract: rpc.ContractParams{Symbol: "SYN", SecType: "STK", Currency: "EUR"}}
	open := rpc.OrderPositionImpact{Before: 0, After: 100, Effect: rpc.OrderPositionEffectOpen}

	srv, _, c, _ := brakeTestServer(t)
	c.Capital.DeclaredRiskCapital = nil
	if blocker, _ := srv.riskPolicyBrakeFor(draft, open, false, false); blocker == nil || blocker.Code != drawdownBrakeCode {
		t.Fatalf("a placed buy without declared capital: %+v, want drawdown_brake", blocker)
	}
	blocker, warnings := srv.riskPolicyBrakeFor(draft, open, true, false)
	if blocker != nil || len(warnings) != 1 || warnings[0].Code != capitalNotDeclaredCode {
		t.Fatalf("a staged buy without declared capital: blocker %+v warnings %+v, want one capital_not_declared warning", blocker, warnings)
	}
	if err := srv.riskPolicyBrakeErrorFor(draft, open, true, false); err != nil {
		t.Fatalf("the staged send without declared capital: %v, want allowed", err)
	}

	// Declared capital: missing evidence, stale evidence and a latch all
	// refuse a staged buy as they refuse a placed one.
	srv, st, c, now := brakeTestServer(t)
	if blocker, _ := srv.riskPolicyBrakeFor(draft, open, true, false); blocker == nil || !strings.Contains(blocker.Message, "missing") {
		t.Fatalf("a staged buy on declared capital without an equity reading: %+v, want refused", blocker)
	}
	st.Observe(260000, now.Add(-2*time.Minute), c, testLiveObserveScope, true)
	later := now.Add(time.Duration(*c.Capital.MaxEquityAgeMinutes+1) * time.Minute)
	srv.now = func() time.Time { return later }
	st.SetNow(func() time.Time { return later })
	if blocker, _ := srv.riskPolicyBrakeFor(draft, open, true, false); blocker == nil || !strings.Contains(blocker.Message, "stale") {
		t.Fatalf("a staged buy on stale evidence: %+v, want refused", blocker)
	}
	srv, st, c, now = brakeTestServer(t)
	st.Observe(260000, now.Add(-3*time.Minute), c, testLiveObserveScope, true)
	st.Observe(240000, now.Add(-2*time.Minute), c, testLiveObserveScope, true)
	if blocker, _ := srv.riskPolicyBrakeFor(draft, open, true, false); blocker == nil || !strings.Contains(blocker.Message, "Drawdown brake on") {
		t.Fatalf("a staged buy under a latched brake: %+v, want refused", blocker)
	}
	// A latch outlives a capital number taken out of the policy.
	c.Capital.DeclaredRiskCapital = nil
	if blocker, _ := srv.riskPolicyBrakeFor(draft, open, true, false); blocker == nil || blocker.Code != drawdownBrakeCode {
		t.Fatalf("a staged buy under a latch with the capital number removed: %+v, want refused", blocker)
	}
}
