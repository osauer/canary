// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A policy file written before routes had defaults, or by a fresh install,
// carries no settlement lines: its bill rows take Canary's route and no
// calendar blocker; an exchange the route does not name, or an owner end date
// that has passed, still holds.
func TestCashSweepRowsWithoutSettlementLinesUseTheDefaultRoute(t *testing.T) {
	now := cashSweepTestNow()
	row := func(mutate func(*policyfiles.SweepCurrency)) rpc.TradeProposal {
		policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
		usd := policy.Cash.Sweep.Currency["USD"]
		usd.SettlementDays, usd.SettlementExchange, usd.SettlementValidThrough = nil, "", ""
		if mutate != nil {
			mutate(&usd)
		}
		policy.Cash.Sweep.Currency["USD"] = usd
		plan := cashplan.PlanFor(policy, cashSweepTestInput(map[string]float64{"USD": 60000}), now)
		cashplan.ResolveBills(context.Background(), usBillSource(now), policy.Cash.Sweep, &plan, now)
		return cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, cashSweepCurrencyOf(t, plan, "USD"))
	}
	got := row(nil)
	s := got.CashSweep
	if s == nil || s.SettlementExchange != "SMART" || s.SettlementDays == nil || *s.SettlementDays != 1 || s.SettlementSource != rpc.CashSweepSettlementSourceDefault || s.SettlementValidThrough != "" {
		t.Fatalf("row route = %+v", s)
	}
	if got.Contract.Exchange != "SMART" || hasTradingBlocker(got.Blockers, "cash_sweep_settlement_calendar_unknown") ||
		hasTradingBlocker(cashSweepCurrentEvidenceBlockers(got, now), "cash_sweep_settlement_calendar_unknown") {
		t.Fatalf("the default route held the row: %+v / %+v", got.Contract, got.Blockers)
	}
	if b := cashSweepCurrentEvidenceBlockers(row(func(c *policyfiles.SweepCurrency) { c.SettlementExchange = "IBIS" }), now); !hasTradingBlocker(b, "cash_sweep_settlement_calendar_unknown") {
		t.Fatalf("an override naming another exchange was accepted: %v", b)
	}
	if b := cashSweepCurrentEvidenceBlockers(row(func(c *policyfiles.SweepCurrency) { c.SettlementValidThrough = "2026-09-29" }), now); !hasTradingBlocker(b, "cash_sweep_settlement_calendar_unknown") {
		t.Fatalf("a passed owner end date was ignored: %v", b)
	}
}
