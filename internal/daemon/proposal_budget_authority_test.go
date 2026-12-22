// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"testing"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/rpc"
)

// The rulebook basis measures shares of NLV, so it needs an observed,
// authority-bound NLV. Since amendment 17 it no longer reads available funds:
// missing or odd funds change nothing, and only the premium budget's act
// level starts the total pass.
func TestBudgetGovernorRequiresObservedNLV(t *testing.T) {
	for _, tc := range []struct {
		name  string
		edit  func(*rpc.AccountResult)
		state string
		rows  int
	}{
		{"missing_funds", func(a *rpc.AccountResult) { a.Authority.Fields.AvailableFunds = false }, rpc.BudgetStateWithinBudget, 0},
		{"missing_nlv", func(a *rpc.AccountResult) { a.Authority.Fields.NetLiquidation = false }, rpc.BudgetStateAccountUnavailable, 0},
		{"missing_currency", func(a *rpc.AccountResult) { a.Authority.Fields.BaseCurrency = false }, rpc.BudgetStateAccountUnavailable, 0},
		{"missing_authority", func(a *rpc.AccountResult) { a.Authority = nil }, rpc.BudgetStateAccountUnavailable, 0},
		{"missing_fields", func(a *rpc.AccountResult) { a.Authority.Fields = nil }, rpc.BudgetStateAccountUnavailable, 0},
		{"unavailable", func(a *rpc.AccountResult) { a.Authority.Availability = rpc.AccountDataUnavailable }, rpc.BudgetStateAccountUnavailable, 0},
		{"stale", func(a *rpc.AccountResult) { a.Authority.Freshness = rpc.AccountDataFreshnessStale }, rpc.BudgetStateAccountUnavailable, 0},
		{"unstamped_cache", func(a *rpc.AccountResult) { a.Authority.Freshness = rpc.AccountDataFreshnessUnknown }, rpc.BudgetStateAccountUnavailable, 0},
		{"wrong_account", func(a *rpc.AccountResult) { a.AccountID = "DU0000000" }, rpc.BudgetStateAccountUnavailable, 0},
		{"unknown_mode", func(a *rpc.AccountResult) { a.Authority.Scope.AccountMode = "" }, rpc.BudgetStateAccountUnavailable, 0},
		{"invalid_funds", func(a *rpc.AccountResult) { a.AvailableFunds = math.NaN() }, rpc.BudgetStateWithinBudget, 0},
		{"invalid_nlv", func(a *rpc.AccountResult) { a.NetLiquidation = math.Inf(1) }, rpc.BudgetStateAccountUnavailable, 0},
		{"funds_zero_premium_small", func(*rpc.AccountResult) {}, rpc.BudgetStateWithinBudget, 0},
		{"funds_negative_premium_small", func(a *rpc.AccountResult) { a.AvailableFunds = -100 }, rpc.BudgetStateWithinBudget, 0},
		// 2,000 of premium on a 5,000 NLV is 40%, over the calm 35% act level.
		{"premium_over_act", func(a *rpc.AccountResult) { a.NetLiquidation = 5000 }, rpc.BudgetStateOverBudget, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			now := optionExitTestTime()
			account := &rpc.AccountResult{AccountID: "DU1234567", BaseCurrency: "USD", NetLiquidation: 100000, AsOf: now,
				Authority: &rpc.AccountDataAuthority{
					Scope: rpc.AccountDataScope{AccountID: "DU1234567", AccountMode: rpc.AccountModePaper}, AsOf: now,
					Availability: rpc.AccountDataAvailable, Freshness: rpc.AccountDataFreshnessCurrent,
					Fields: &rpc.AccountFieldAvailability{NetLiquidation: true, BaseCurrency: true, AvailableFunds: true},
				},
			}
			tc.edit(account)
			engine := &proposalEngine{}
			policy := budgetTestPolicy(rpc.BudgetReductionModeActive, 40, 15)
			policy.Buckets.BudgetReduction.Basis = rpc.BudgetBasisRulebook
			pos := &rpc.PositionsResult{Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "USD"}, Options: []rpc.PositionView{budgetOptionLeg("EXAMPLE", 1, "C", 2, 1000, -50)}}
			input := engine.budgetGovernorInput(account, now)
			input.RulebookStatus = reviewedRulebookStatus() // the owner's reviewed file
			rows, status := engine.budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, input, account, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
			if status.State != tc.state || len(rows) != tc.rows {
				t.Fatalf("state=%s rows=%d, want state=%s rows=%d", status.State, len(rows), tc.state, tc.rows)
			}
			if tc.rows > 0 && (rows[0].Quantity != 2 || !rows[0].AutomaticEligible()) {
				t.Fatalf("an observed premium over the act level must retain the reduction: %+v", rows[0])
			}
			if tc.name == "missing_funds" && input.AvailableFundsBase != nil {
				t.Fatal("missing funds became a numeric value")
			}
		})
	}
}
