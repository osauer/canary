// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/premiumbudget"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// budgetTestPolicy enables the governor with the product manager's caps
// (40% total, 15% per line) unless a test overrides them. The option-exit
// bucket stays at the embedded default (disabled, no standing
// classification), which is the state a desk that never enabled option exits
// runs in — the governor must still find protection legs.
func budgetTestPolicy(mode string, totalPct, perLinePct float64) policyfiles.Protection {
	p := policyfiles.DefaultProtection()
	p.PolicyVersion = 9
	p.Buckets.ThetaHygiene.Enabled, p.Buckets.RiskReduction.Enabled, p.Buckets.TrailingStop.Enabled = false, false, false
	p.Buckets.BudgetReduction = &policyfiles.BudgetReduction{Enabled: true, Mode: mode, PremiumAtRiskPctOfRiskCapital: totalPct, PerLinePctOfRiskCapital: perLinePct, MaxOrderNotional: 1e9}
	return p
}

// budgetLatchedInput is an approved constitution (50,000 EUR declared) with the
// drawdown block tier latched.
func budgetLatchedInput() premiumbudget.Input {
	return premiumbudget.Input{
		Constitution: approvedTestConstitution(),
		Capital:      rpc.CapitalStateReport{Tier: risk.CapitalTierBlock, BlockLatched: true, Enforcement: risk.EnforcementHard, BaseCurrency: "EUR"},
	}
}

func budgetOptionLeg(symbol string, conID int, right string, qty float64, unitBase, unrealized float64) rpc.PositionView {
	mv := unitBase * qty
	pnl := unrealized
	return rpc.PositionView{
		Symbol: symbol, SecType: "OPTION", ConID: conID, Exchange: "SMART", Currency: "USD", Quantity: qty, Multiplier: 100,
		LocalSymbol: symbol + "  261218" + right + "00100000", TradingClass: symbol, Expiry: "20261218", Strike: 100, Right: right,
		Mark: unitBase / 100, MarketValue: mv, MarketValueBase: &mv, UnrealizedPnL: unrealized, UnrealizedPnLBase: &pnl,
		DataType: rpc.MarketDataLive, PriceAt: optionExitTestTime(),
	}
}

// budgetTestBook: two protection legs the governor may never touch (a
// hedge-listed SPY put and a put covering the long TEST stock) and three
// discretionary lines over a 50,000 EUR declared risk capital:
//
//	AAA  6 ct × 2,000 = 12,000 (24%)  loss 1,000
//	BBB  4 ct × 2,500 = 10,000 (20%)  loss 4,000
//	CCC  2 ct × 3,000 =  6,000 (12%)  gain   500
func budgetTestBook() *rpc.PositionsResult {
	pos := &rpc.PositionsResult{
		Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"},
		Stocks:    []rpc.PositionView{{Symbol: "TEST", SecType: "STK", ConID: 7, Quantity: 100, Multiplier: 1, Currency: "EUR", Mark: 1000}},
		Options: []rpc.PositionView{
			budgetOptionLeg("SPY", 501, "P", 3, 2000, -300),
			budgetOptionLeg("TEST", 502, "P", 1, 1000, -100),
			budgetOptionLeg("AAA", 601, "C", 6, 2000, -1000),
			budgetOptionLeg("BBB", 602, "C", 4, 2500, -4000),
			budgetOptionLeg("CCC", 603, "C", 2, 3000, 500),
		},
	}
	// These are measured hedges, not exemptions based on their symbol.
	pos.Options[0].Delta, pos.Options[0].Underlying = new(-0.5), new(100.0)
	pos.Options[1].Delta, pos.Options[1].Underlying = new(0.0), new(100.0)
	for i := range pos.Options {
		pos.Options[i].FXRate = new(1.0)
	}
	return pos
}

func budgetRowsByConID(rows []rpc.TradeProposal) map[int]rpc.TradeProposal {
	out := map[int]rpc.TradeProposal{}
	for _, row := range rows {
		out[row.Contract.ConID] = row
	}
	return out
}

func assertBudgetRowsReduceOnly(t *testing.T, rows []rpc.TradeProposal, pos *rpc.PositionsResult) {
	t.Helper()
	held := map[int]float64{}
	for _, row := range pos.Options {
		held[row.ConID] = row.Quantity
	}
	for _, row := range rows {
		if row.Bucket != rpc.TradeProposalBucketBudgetReduction || row.Action != rpc.OrderActionSell || !proposalrow.CloseReduceEffect(row.PositionEffect) ||
			row.Quantity < 1 || float64(row.Quantity) > held[row.Contract.ConID] || row.SecType != "OPT" || !row.NeverSkipVeto {
			t.Fatalf("row would not reduce risk within the position: %+v", row)
		}
		if (row.PositionEffect == rpc.OrderPositionEffectClose) != (float64(row.Quantity) == held[row.Contract.ConID]) {
			t.Fatalf("position effect %s disagrees with quantity %d of %g: %s", row.PositionEffect, row.Quantity, held[row.Contract.ConID], row.Key)
		}
	}
}

func TestBudgetReductionPerLineThenTotalLargestLossFirst(t *testing.T) {
	// Total cap 20% = 10,000. Per line first: AAA keeps 3 (7,500/2,000) and
	// sells 3; BBB keeps 3 (7,500/2,500) and sells 1; CCC is within its cap.
	// The three projected lines together still exceed the total cap:
	// BBB (largest loss) sells its remaining 3 (7,500), then AAA sells 1
	// (2,000) and the excess is covered; CCC (a gain) is never reached.
	policy := budgetTestPolicy(rpc.BudgetReductionModeShadow, 20, 15)
	pos := budgetTestBook()
	engine := &proposalEngine{}
	rows, st := engine.budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, optionExitTestTime())
	if st == nil || st.State != rpc.BudgetStateOverBudget || st.ProtectionLegs != 2 || st.IncludedLegs != 3 || st.ExcludedLegs != 0 || st.Rows != 2 ||
		st.DeclaredRiskCapitalBase == nil || *st.DeclaredRiskCapitalBase != 50000 || st.MeasuredPremiumBase == nil || *st.MeasuredPremiumBase != 28000 ||
		st.MeasuredPctOfRiskCapital == nil || math.Abs(*st.MeasuredPctOfRiskCapital-56) > 1e-9 || st.TotalExcessBase == nil || *st.TotalExcessBase != 18000 ||
		!st.Shadow || st.Mode != rpc.BudgetReductionModeShadow || st.BaseCurrency != "EUR" {
		t.Fatalf("status = %+v", st)
	}
	assertBudgetRowsReduceOnly(t, rows, pos)
	byID := budgetRowsByConID(rows)
	if _, ok := byID[501]; ok {
		t.Fatal("the hedge-listed SPY put was selected")
	}
	if _, ok := byID[502]; ok {
		t.Fatal("the put covering TEST stock was selected")
	}
	if _, ok := byID[603]; ok {
		t.Fatal("CCC (within its cap, a gain) was selected")
	}
	bbb, aaa := byID[602], byID[601]
	if bbb.Budget == nil || bbb.Budget.Cap != "per_line+total" || bbb.Budget.ContractsPerLine != 1 || bbb.Budget.ContractsTotal != 3 || bbb.Budget.Order != 1 ||
		bbb.Quantity != 4 || bbb.PositionEffect != rpc.OrderPositionEffectClose {
		t.Fatalf("BBB row = qty %d effect %s budget %+v", bbb.Quantity, bbb.PositionEffect, bbb.Budget)
	}
	if aaa.Budget == nil || aaa.Budget.Cap != "per_line+total" || aaa.Budget.ContractsPerLine != 3 || aaa.Budget.ContractsTotal != 1 || aaa.Budget.Order != 2 ||
		aaa.Quantity != 4 || aaa.PositionEffect != rpc.OrderPositionEffectReduce {
		t.Fatalf("AAA row = qty %d effect %s budget %+v", aaa.Quantity, aaa.PositionEffect, aaa.Budget)
	}
	// Every row names the cap, the measured values, the excess and its order.
	if aaa.Budget.LineMarketValueBase != 12000 || math.Abs(aaa.Budget.LinePctOfRiskCapital-24) > 1e-9 || aaa.Budget.LineExcessBase == nil || *aaa.Budget.LineExcessBase != 4500 ||
		aaa.Budget.TotalMeasuredBase != 28000 || aaa.Budget.TotalExcessBase == nil || *aaa.Budget.TotalExcessBase != 18000 || aaa.Budget.DeclaredRiskCapitalBase != 50000 ||
		aaa.Budget.UnrealizedPnLBase == nil || *aaa.Budget.UnrealizedPnLBase != -1000 || aaa.Reason == "" || len(aaa.Details) < 3 {
		t.Fatalf("AAA arithmetic = %+v reason %q details %q", aaa.Budget, aaa.Reason, aaa.Details)
	}
	// Shadow: every row is flagged, blocked with shadow_mode in front, and
	// never automatically eligible; the counts keep them out of actionable.
	for _, row := range rows {
		if !row.Shadow || row.State != rpc.TradeProposalStateBlocked || len(row.Blockers) == 0 || row.Blockers[0].Code != "shadow_mode" || row.AutomaticEligible() {
			t.Fatalf("shadow row not marked: %+v", row)
		}
	}
	counts := proposalCounts(rows, "EUR")
	if counts.Total != 2 || counts.Actionable != 0 || counts.BudgetReduction != 2 || counts.BudgetReductionShadow != 2 {
		t.Fatalf("counts = %+v", counts)
	}

	// Active: the same rows, no blockers, automatically eligible, still never
	// skipping the veto window.
	active := budgetTestPolicy(rpc.BudgetReductionModeActive, 20, 15)
	rows, st = engine.budgetReductionProposals(active, rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, optionExitTestTime())
	if st.Shadow || st.Mode != rpc.BudgetReductionModeActive || len(rows) != 2 {
		t.Fatalf("active status = %+v rows %d", st, len(rows))
	}
	for _, row := range rows {
		if row.Shadow || len(row.Blockers) != 0 || row.State != rpc.TradeProposalStateGenerated || !row.AutomaticEligible() || !row.NeverSkipVeto || row.Budget.Mode != rpc.BudgetReductionModeActive {
			t.Fatalf("active row = %+v", row)
		}
	}
	counts = proposalCounts(rows, "EUR")
	if counts.Actionable != 2 || counts.BudgetReduction != 2 || counts.BudgetReductionShadow != 0 {
		t.Fatalf("active counts = %+v", counts)
	}
}

func TestBudgetReductionCapArithmeticInWholeContracts(t *testing.T) {
	engine := &proposalEngine{}
	now := optionExitTestTime()
	// A single line worth more per contract than the per-line cap: the cap
	// rounds to zero contracts to keep, so the row is a full close.
	pos := &rpc.PositionsResult{Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"},
		Options: []rpc.PositionView{budgetOptionLeg("DDD", 604, "C", 1, 9000, 0)}}
	rows, st := engine.budgetReductionProposals(budgetTestPolicy(rpc.BudgetReductionModeActive, 40, 15), rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if len(rows) != 1 || rows[0].Quantity != 1 || rows[0].PositionEffect != rpc.OrderPositionEffectClose || rows[0].Budget.Cap != "per_line" || rows[0].Budget.ContractsPerLine != 1 || st.State != rpc.BudgetStateOverBudget {
		t.Fatalf("zero-contract cap did not close: rows %+v status %+v", rows, st)
	}
	// The total cap alone, with one contract too many: the loss line sells
	// exactly one whole contract even though the excess is a fraction of it.
	pos = &rpc.PositionsResult{Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"},
		Options: []rpc.PositionView{
			budgetOptionLeg("EEE", 605, "C", 3, 2000, -50),
			budgetOptionLeg("FFF", 606, "C", 3, 2000, 10),
		}}
	// 12,000 measured against a 22% cap (11,000): 1,000 over, one contract of EEE.
	rows, st = engine.budgetReductionProposals(budgetTestPolicy(rpc.BudgetReductionModeActive, 22, 15), rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if len(rows) != 1 || rows[0].Contract.ConID != 605 || rows[0].Quantity != 1 || rows[0].PositionEffect != rpc.OrderPositionEffectReduce ||
		rows[0].Budget.Cap != "total" || rows[0].Budget.ContractsTotal != 1 || rows[0].Budget.Order != 1 || rows[0].Budget.LineExcessBase != nil || st.TotalExcessBase == nil || *st.TotalExcessBase != 1000 {
		t.Fatalf("fractional excess rows %+v status %+v", rows, st)
	}
	// Within both caps: measured, no rows, within_budget.
	rows, st = engine.budgetReductionProposals(budgetTestPolicy(rpc.BudgetReductionModeActive, 40, 15), rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if len(rows) != 0 || st.State != rpc.BudgetStateWithinBudget || st.MeasuredPremiumBase == nil || *st.MeasuredPremiumBase != 12000 || st.TotalExcessBase != nil {
		t.Fatalf("within budget: rows %d status %+v", len(rows), st)
	}
	// The order notional cap bounds one order like risk_reduction: DDD's one
	// contract is 9,000 USD at mark 90 × 100; a 2,500 cap still allows one.
	// AAA at 20 × 100 = 2,000 per contract: a 2,500 cap holds a 3-contract
	// cut to 1 and the row says so.
	pol := budgetTestPolicy(rpc.BudgetReductionModeActive, 40, 15)
	pol.Buckets.BudgetReduction.MaxOrderNotional = 2500
	pos = &rpc.PositionsResult{Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"}, Options: []rpc.PositionView{budgetOptionLeg("AAA", 601, "C", 6, 2000, -1000)}}
	rows, _ = engine.budgetReductionProposals(pol, rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if len(rows) != 1 || rows[0].Quantity != 1 || rows[0].PositionEffect != rpc.OrderPositionEffectReduce || rows[0].Budget.ContractsPerLine != 3 {
		t.Fatalf("notional cap rows %+v", rows)
	}
}

func TestBudgetReductionGatesNameWhyNothingIsGenerated(t *testing.T) {
	engine := &proposalEngine{}
	pos := budgetTestBook()
	policy := budgetTestPolicy(rpc.BudgetReductionModeActive, 20, 15)
	now := optionExitTestTime()
	for name, tc := range map[string]struct {
		input func() premiumbudget.Input
		want  string
	}{
		"no constitution": {func() premiumbudget.Input { return premiumbudget.Input{} }, rpc.BudgetStateConstitutionUnapproved},
		"unapproved key": {func() premiumbudget.Input {
			in := budgetLatchedInput()
			in.Constitution.Capital.DeclaredRiskCapital = nil
			in.Unapproved = in.Constitution.UnapprovedKeys()
			return in
		}, rpc.BudgetStateConstitutionUnapproved},
		"unapproved tier": {func() premiumbudget.Input {
			in := budgetLatchedInput()
			in.Capital.Tier, in.Capital.BlockLatched = risk.CapitalTierUnapproved, false
			return in
		}, rpc.BudgetStateConstitutionUnapproved},
		"not latched": {func() premiumbudget.Input {
			in := budgetLatchedInput()
			in.Capital.Tier, in.Capital.BlockLatched = risk.CapitalTierWarn, false
			return in
		}, rpc.BudgetStateNotLatched},
		"currency mismatch": {func() premiumbudget.Input {
			in := budgetLatchedInput()
			in.Constitution.Capital.BaseCurrency = "USD"
			return in
		}, rpc.BudgetStateCurrencyMismatch},
	} {
		t.Run(name, func(t *testing.T) {
			rows, st := engine.budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, tc.input(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
			if len(rows) != 0 || st == nil || st.State != tc.want || st.Reason == "" || st.MeasuredPremiumBase != nil {
				t.Fatalf("rows %d status %+v, want state %s", len(rows), st, tc.want)
			}
		})
	}
	// A breached tier without a latch opens the gate too.
	breached := budgetLatchedInput()
	breached.Capital.BlockLatched = false
	if rows, st := engine.budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, breached, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now); len(rows) == 0 || st.State != rpc.BudgetStateOverBudget {
		t.Fatalf("breached block tier generated nothing: %+v", st)
	}
	// A disabled or absent bucket is silent: no rows, no status.
	for _, disabled := range []*policyfiles.BudgetReduction{nil, {PremiumAtRiskPctOfRiskCapital: 40, PerLinePctOfRiskCapital: 15}} {
		off := budgetTestPolicy(rpc.BudgetReductionModeActive, 20, 15)
		off.Buckets.BudgetReduction = disabled
		if rows, st := engine.budgetReductionProposals(off, rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now); rows != nil || st != nil {
			t.Fatalf("disabled bucket produced rows %v status %v", rows, st)
		}
	}
	// Legs without a base value are excluded and counted; a book of only such
	// legs is unmeasurable.
	blind := budgetTestBook()
	for i := range blind.Options {
		blind.Options[i].MarketValueBase = nil
	}
	if rows, st := engine.budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, blind, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now); len(rows) != 0 || st.State != rpc.BudgetStateUnmeasurable || st.ExcludedLegs != 4 || st.ProtectionLegs != 1 {
		t.Fatalf("blind book: rows %d status %+v", len(rows), st)
	}
}

func TestBudgetReductionBlockersAndBookIntegration(t *testing.T) {
	now := optionExitTestTime()
	policy := budgetTestPolicy(rpc.BudgetReductionModeActive, 20, 15)
	pos := budgetTestBook()
	// A stale mark blocks the order; a strategy leg routes to the strategy
	// workflow but is still measured.
	pos.Options[2].Stale = true
	pos.Strategies = []rpc.PositionStrategy{{Source: rpc.PositionStrategySourceCanary, Legs: []rpc.PositionStrategyLeg{{Contract: rpc.ContractParams{ConID: 602}, Quantity: 4}}}}
	engine := &proposalEngine{}
	rows, st := engine.budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if st.IncludedLegs != 3 || len(rows) != 2 {
		t.Fatalf("rows %d status %+v", len(rows), st)
	}
	byID := budgetRowsByConID(rows)
	if b := byID[601].Blockers; len(b) != 1 || b[0].Code != "fresh_option_quote_required" || b[0].Action == "" {
		t.Fatalf("stale line blockers = %+v", b)
	}
	if b := byID[602].Blockers; len(b) != 1 || b[0].Code != "strategy_workflow_required" || b[0].Action == "" {
		t.Fatalf("strategy leg blockers = %+v", b)
	}
	// Through the book: the governor's rows sit beside the other buckets'
	// output, the status reaches the caller, and a snapshot copy owns them.
	pos = budgetTestBook()
	engine.budgetInput = func(*rpc.AccountResult, time.Time) premiumbudget.Input { return budgetLatchedInput() }
	proposals, _, hedges, status, _, _ := engine.generateBook(context.Background(), policy, rpc.ProtectionPolicyStatus{}, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
	if len(proposals) != 2 || status == nil || status.Rows != 2 || len(hedges) != 0 {
		t.Fatalf("book: %d proposals, %d hedges, status %+v", len(proposals), len(hedges), status)
	}
	snap := rpc.TradeProposalSnapshot{Proposals: proposals, BudgetReduction: status}
	copied := proposalrow.CloneSnapshot(snap)
	*copied.BudgetReduction.MeasuredPremiumBase = 0
	*copied.Proposals[0].Budget.TotalExcessBase = 0
	if *snap.BudgetReduction.MeasuredPremiumBase != 28000 || *snap.Proposals[0].Budget.TotalExcessBase != 18000 {
		t.Fatal("snapshot copy shared governor pointers with the original")
	}
	// An engine without the risk-policy manager reads as no constitution.
	if in := (&proposalEngine{server: &Server{}}).budgetGovernorInput(nil, now); in.Constitution != nil {
		t.Fatal("bare server produced a constitution")
	}
	// The journal records the shadow flag on generated events.
	shadow := proposals[0]
	shadow.Shadow = true
	if ev := proposallog.EventFor("generated", shadow, now, "", "", ""); !ev.Shadow || ev.Bucket != rpc.TradeProposalBucketBudgetReduction {
		t.Fatalf("event = %+v", ev)
	}
}

func TestBudgetReductionReevaluatesFromTheCurrentPosition(t *testing.T) {
	// AAA alone: 6 contracts at 2,000 against a 7,500 per-line cap sells 3.
	// After a partial fill leaves 4, the next cycle measures 8,000 and sells
	// 1; at 3 the line is within its cap and no row follows.
	engine := &proposalEngine{}
	now := optionExitTestTime()
	policy := budgetTestPolicy(rpc.BudgetReductionModeActive, 40, 15)
	for held, want := range map[float64]int{6: 3, 4: 1, 3: 0} {
		pos := &rpc.PositionsResult{Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"}, Options: []rpc.PositionView{budgetOptionLeg("AAA", 601, "C", held, 2000, -1000)}}
		rows, _ := engine.budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, now)
		got := 0
		if len(rows) == 1 {
			got = rows[0].Quantity
		}
		if got != want || len(rows) > 1 {
			t.Fatalf("held %g: rows %+v, want quantity %d", held, rows, want)
		}
		assertBudgetRowsReduceOnly(t, rows, pos)
	}
	// The key is stable across cycles, so an ignore or a journal line follows
	// the line, not the quantity.
	first := budgetOptionLeg("AAA", 601, "C", 6, 2000, -1000)
	second := first
	second.Quantity = 4
	if proposalrow.Key(rpc.TradeProposalBucketBudgetReduction, orderbook.HeldContract(first, "OPT"), rpc.OrderActionSell) !=
		proposalrow.Key(rpc.TradeProposalBucketBudgetReduction, orderbook.HeldContract(second, "OPT"), rpc.OrderActionSell) {
		t.Fatal("proposal key moved with the quantity")
	}
}

// The row's reason states the quantity the row carries. When max_order_notional
// holds one order below the plan's cut, the sentence names the held quantity,
// the plan's number and the limit; it never asks to sell more than the order
// does. Both bases, every pass.
func TestBudgetReductionReasonStatesTheHeldQuantity(t *testing.T) {
	// One discretionary loser, 10 ct × 2,500 = 25,000, is 35.7% of a 70,000
	// NLV: over the premium budget's 35% cap, under the confirmed-stress set
	// (budget 15%). The line limit is raised to 40% so only the total pass
	// acts: back to 15% (10,500) is 14,500 at risk, 6 contracts.
	book := func() *rpc.PositionsResult {
		return &rpc.PositionsResult{
			Portfolio: &rpc.PositionsPortfolio{BaseCurrency: "EUR"},
			Options:   []rpc.PositionView{budgetOptionLeg("ZZZ", 701, "C", 10, 2500, -5000)},
		}
	}
	rb := risk.DefaultRulebookPolicy()
	rb.OptionLineActPct = 40
	input := premiumbudget.Input{Rulebook: rb, RulebookStatus: reviewedRulebookStatus(), NLVBase: new(70000.0), AvailableFundsBase: new(45000.0), AccountBaseCurrency: "EUR", RegimeStage: risk.RegimeBucketConfirmed}
	policy := budgetTestPolicy(rpc.BudgetReductionModeActive, 0, 0)
	policy.Buckets.BudgetReduction.Basis = rpc.BudgetBasisRulebook

	generate := func(notional float64) rpc.TradeProposal {
		t.Helper()
		policy.Buckets.BudgetReduction.MaxOrderNotional = notional
		pos := book()
		rows, _ := (&proposalEngine{}).budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, input, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, optionExitTestTime())
		assertBudgetRowsReduceOnly(t, rows, pos)
		if len(rows) != 1 || rows[0].Budget == nil || rows[0].Budget.Cap != "total" || rows[0].Budget.ContractsTotal != 6 {
			t.Fatalf("rows = %+v", rows)
		}
		return rows[0]
	}

	// 7,500 at 2,500 a contract holds one order to 3 of the plan's 6.
	held := generate(7500)
	if held.Quantity != 3 || !strings.Contains(held.Reason, "option premium at risk is 35.7% of NLV") ||
		!strings.Contains(held.Reason, "sell 3 of 10 contracts now (the plan calls for 6; max_order_notional 7500 holds one order to 3") ||
		strings.Contains(held.Reason, "sell 6 of 10") {
		t.Fatalf("held row: quantity %d, reason %q", held.Quantity, held.Reason)
	}
	// Unheld, the reason and the quantity are the plan's 6 and name no limit.
	whole := generate(1e9)
	if whole.Quantity != 6 || !strings.HasSuffix(whole.Reason, "sell 6 of 10 contracts") || strings.Contains(whole.Reason, "max_order_notional") {
		t.Fatalf("unheld row: quantity %d, reason %q", whole.Quantity, whole.Reason)
	}

	// Every pass on both bases: a small notional holds each row to one
	// contract, and each reason asks to sell exactly the row's quantity.
	for _, basis := range []string{rpc.BudgetBasisDeclaredRiskCapital, rpc.BudgetBasisRulebook} {
		p := budgetTestPolicy(rpc.BudgetReductionModeActive, 40, 15)
		in := budgetLatchedInput()
		if basis == rpc.BudgetBasisRulebook {
			p = budgetTestPolicy(rpc.BudgetReductionModeActive, 0, 0)
			p.Buckets.BudgetReduction.Basis = basis
			in = premiumbudget.Input{Rulebook: risk.DefaultRulebookPolicy(), RulebookStatus: reviewedRulebookStatus(), NLVBase: new(80000.0), AccountBaseCurrency: "EUR"}
		}
		p.Buckets.BudgetReduction.MaxOrderNotional = 100
		rows, _ := (&proposalEngine{}).budgetReductionProposals(p, rpc.ProtectionPolicyStatus{}, in, nil, budgetTestBook(), rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, optionExitTestTime())
		if len(rows) == 0 {
			t.Fatalf("%s: no rows", basis)
		}
		for _, row := range rows {
			want := fmt.Sprintf("sell %d of ", row.Quantity)
			if row.Quantity != 1 || !strings.Contains(row.Reason, want) || strings.Count(row.Reason, "sell ") != 1 {
				t.Fatalf("%s %s (%s): quantity %d, reason %q", basis, row.Symbol, row.Budget.Cap, row.Quantity, row.Reason)
			}
		}
	}
}

// The owner's governor fragment, appended verbatim to the protection policy
// Canary writes, loads through the file loader without a validation error and
// resolves to an enabled, active, Rulebook-basis governor sized at 10000 per
// order, with no number still missing.
func TestBudgetReductionOwnerRulebookFragmentLoadsActive(t *testing.T) {
	const fragment = `
[buckets.budget_reduction]
enabled = true
mode = "active"
basis = "rulebook"
max_order_notional = 10000.0
`
	template, err := policyfiles.DefaultTOML("protection", "")
	if err != nil {
		t.Fatal(err)
	}
	m := writePreAuthPolicy(t, string(template)+fragment)
	read, err := policyfiles.LoadProtection(m.path)
	if err != nil {
		t.Fatalf("owner fragment failed to load: %v", err)
	}
	m.reload()
	policy, status := m.Active()
	if status.Status != rpc.ProtectionPolicyStatusActive || read.Source != "file" {
		t.Fatalf("policy status %q from %q, want active from file: %+v", status.Status, read.Source, status)
	}
	bucket := policy.Buckets.BudgetReduction
	if bucket == nil || !bucket.On() || bucket.EffectiveMode() != rpc.BudgetReductionModeActive || bucket.EffectiveBasis() != rpc.BudgetBasisRulebook ||
		bucket.MaxOrderNotional != 10000 || len(bucket.MissingNumbers()) != 0 {
		t.Fatalf("governor = %+v (mode %q, basis %q, missing %v)", bucket, bucket.EffectiveMode(), bucket.EffectiveBasis(), bucket.MissingNumbers())
	}
}

// A number only the owner can choose that is not written yet switches the
// governor off with "needs your number"; it no longer fails the whole
// protection file (which would freeze every other bucket).
func TestBudgetReductionWithoutTheOwnersNumbersSwitchesItselfOff(t *testing.T) {
	p := policyfiles.DefaultProtection()
	p.Buckets.BudgetReduction = &policyfiles.BudgetReduction{Enabled: true}
	if err := policyfiles.ValidateProtection(p); err != nil {
		t.Fatalf("an enabled governor without its caps failed the whole file: %v", err)
	}
	rowsFor := func() ([]rpc.TradeProposal, rpc.TradeProposalBudgetStatus) {
		return premiumbudget.Rows(proposalrow.Inputs{Policy: p, Pos: budgetTestBook(), Now: optionExitTestTime()}, budgetLatchedInput(), budgetOrderGate)
	}
	rows, st := rowsFor()
	if st.State != rpc.BudgetStateNeedsYourNumber || !strings.Contains(st.Reason, "premium_at_risk_pct_of_risk_capital") ||
		!strings.Contains(st.Reason, "per_line_pct_of_risk_capital") || !strings.Contains(st.Reason, "max_order_notional") || len(rows) != 0 || st.IncludedLegs != 0 || st.MeasuredPremiumBase != nil {
		t.Fatalf("governor without caps = %+v", st)
	}
	p.Buckets.BudgetReduction = &policyfiles.BudgetReduction{Enabled: true, Basis: rpc.BudgetBasisRulebook}
	if _, st := rowsFor(); st.State != rpc.BudgetStateNeedsYourNumber ||
		!strings.Contains(st.Reason, "max_order_notional") || strings.Contains(st.Reason, "premium_at_risk") {
		t.Fatalf("rulebook basis without an order size = %+v", st)
	}
}
