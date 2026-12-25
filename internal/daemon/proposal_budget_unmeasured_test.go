// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A budget that could not be measured carries no figure at all. A zero would
// read as nothing used, and a book over its budget as one with room.
func TestAnUnmeasuredBudgetIsNeverZero(t *testing.T) {
	now := time.Date(2026, time.September, 30, 15, 0, 0, 0, time.UTC)
	leg := func(conID int, valueBase *float64) rpc.PositionView {
		return rpc.PositionView{ConID: conID, Symbol: "SYNA", SecType: "OPT", Right: "C", Strike: 100, Expiry: "20261218", Currency: "USD",
			Quantity: 2, Multiplier: 100, AvgCost: 900, Mark: 10, MarketValueBase: valueBase, PriceAt: now}
	}
	book := func(legs ...rpc.PositionView) *rpc.PositionsResult {
		return &rpc.PositionsResult{Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "USD"}, Options: legs}
	}
	policy := func(basis string) policyfiles.Protection {
		p := policyfiles.DefaultProtection()
		p.Buckets.BudgetReduction = &policyfiles.BudgetReduction{Enabled: true, Mode: rpc.BudgetReductionModeActive, Basis: basis,
			PremiumAtRiskPctOfRiskCapital: 20, PerLinePctOfRiskCapital: 15, MaxOrderNotional: 100000}
		return p
	}
	constitution := &risk.Constitution{Kind: risk.ConstitutionKind, SchemaVersion: 1, PolicyID: "risk-constitution", PolicyVersion: 1,
		Capital:  risk.ConstitutionCapital{BaseCurrency: "USD", ProtectedFloor: new(80000.0), DeclaredRiskCapital: new(50000.0), MaxEquityAgeMinutes: new(240), MaxUnreconciledDays: new(45)},
		Drawdown: risk.ConstitutionDrawdown{WarnConsumedPct: new(10.0), BlockConsumedPct: new(20.0), BlockEnforcement: risk.EnforcementHard},
		Override: risk.ConstitutionOverride{MaxDurationHours: new(72)},
		Recon:    risk.ConstitutionRecon{AmountTolerancePct: new(1.0), AmountToleranceMin: new(25.0), DateWindowBusinessDays: new(3), MaxReportAgeDays: new(7)},
	}
	unbounded := func(budgetGovernorInput, *rpc.PositionsResult) budgetOrderSize {
		return func(rpc.PositionView, int, float64) (int, string) { return 0, "" }
	}
	for _, c := range []struct {
		name  string
		basis string
		input budgetGovernorInput
		pos   *rpc.PositionsResult
		state string
	}{
		{"rulebook, no leg has a value", rpc.BudgetBasisRulebook, budgetGovernorInput{NLVBase: new(100000.0)}, book(leg(1, nil), leg(2, nil)), rpc.BudgetStateUnmeasurable},
		{"rulebook, no net liquidation", rpc.BudgetBasisRulebook, budgetGovernorInput{}, book(leg(1, new(2000.0))), rpc.BudgetStateAccountUnavailable},
		{"declared capital, no leg has a value", rpc.BudgetBasisDeclaredRiskCapital, budgetGovernorInput{Constitution: constitution, Capital: rpc.CapitalStateReport{BlockLatched: true, Tier: risk.CapitalTierBlock}},
			book(leg(1, nil), leg(2, nil)), rpc.BudgetStateUnmeasurable},
		{"declared capital, nobody declared it", rpc.BudgetBasisDeclaredRiskCapital, budgetGovernorInput{}, book(leg(1, new(2000.0))), rpc.BudgetStateConstitutionUnapproved},
	} {
		rows, st := budgetRows(proposalrow.Inputs{Policy: policy(c.basis), Pos: c.pos, Now: now}, c.input, unbounded)
		if len(rows) != 0 || st.State != c.state || st.Reason == "" {
			t.Errorf("%s: %d rows, status %+v; want no row and %s", c.name, len(rows), st, c.state)
		}
		if st.MeasuredPremiumBase != nil || st.MeasuredPctOfRiskCapital != nil || st.TotalExcessBase != nil || st.PremiumExcessBase != nil || len(st.Plan) != 0 {
			t.Errorf("%s: an unmeasured budget carries a figure: %+v", c.name, st)
		}
	}

	// One leg without a value leaves a measured budget that says what it leaves out.
	_, st := budgetRows(proposalrow.Inputs{Policy: policy(rpc.BudgetBasisRulebook), Pos: book(leg(1, new(2000.0)), leg(2, nil)), Now: now},
		budgetGovernorInput{NLVBase: new(100000.0)}, unbounded)
	if st.MeasuredPremiumBase == nil || *st.MeasuredPremiumBase != 2000 || st.IncludedLegs != 1 || st.ExcludedLegs != 1 || !strings.Contains(st.Reason, "1 long option leg excluded") {
		t.Errorf("a partly measured budget = %+v", st)
	}
}
