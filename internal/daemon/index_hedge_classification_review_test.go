// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The latched drawdown brake leaves a hedge to neutral open, though it spends
// loss room, and still refuses one past neutral.
func TestIndexHedgeToNeutralPassesTheDrawdownBrakeAndPastItDoesNot(t *testing.T) {
	s, st, _, _ := brakeTestServer(t)
	keepMandateEvaluationAt(t, s, mandateReductionBook(mandateReductionStock("SPY", 9101, 3000, 50)), 0.5)
	st.SetNow(s.now)
	c := s.policies.riskPolicies.snapshot().policy
	reconcileNow(t, st)
	st.Observe(260000, mandateTestNow.Add(-3*time.Minute), c, testLiveObserveScope, true)
	st.Observe(240000, mandateTestNow.Add(-2*time.Minute), c, testLiveObserveScope, true)
	if !st.Report(c, nil, stateio.BrokerScope{}).BlockLatched {
		t.Fatal("fixture brake not latched")
	}
	draft := hedgeSale(5)
	impact := rpc.OrderPositionImpact{Before: 0, After: -5, Effect: rpc.OrderPositionEffectOpenShort}
	in, _, why := s.mandateCurrentInput()
	if in == nil {
		t.Fatal(why)
	}
	leg, ok := mandatebook.OrderLeg(draft, in)
	if !ok {
		t.Fatal("fixture hedge unpriced")
	}
	before := mandate.Evaluate(*in)
	after := mandate.Evaluate(mandatebook.WithLegs(*in, []mandate.Leg{leg}))
	if after.Loss.TotalBase <= before.Loss.TotalBase || after.Loss.TotalBase > after.Loss.RoomBase {
		t.Fatal("fixture must add loss within room")
	}
	if blocker, _ := s.riskPolicyBrake(draft, impact); blocker != nil {
		t.Fatalf("the brake refused a hedge to neutral (loss %g -> %g): %+v", before.Loss.TotalBase, after.Loss.TotalBase, blocker)
	}
	past := hedgeSale(6)
	if blocker, _ := s.riskPolicyBrake(past, rpc.OrderPositionImpact{Before: 0, After: -6, Effect: rpc.OrderPositionEffectOpenShort}); blocker == nil || blocker.Code != drawdownBrakeCode {
		t.Fatalf("a hedge past neutral bypassed the active brake: %+v", blocker)
	}
	draft.Action = rpc.OrderActionBuy
	if blocker, _ := s.riskPolicyBrake(draft, rpc.OrderPositionImpact{Before: -5, After: 0, Effect: rpc.OrderPositionEffectClose}); blocker != nil {
		t.Fatalf("actual hedge close blocked: %+v", blocker)
	}
}
