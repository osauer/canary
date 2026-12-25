// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package proposalrow

import (
	"slices"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/rpc"
)

// cloneBudgetCandidates deep-copies the status candidates for a snapshot copy.
func cloneBudgetCandidates(in []rpc.TradeProposalBudgetCandidate) []rpc.TradeProposalBudgetCandidate {
	out := slices.Clone(in)
	for i := range out {
		out[i].Relief = slices.Clone(in[i].Relief)
		out[i].TimeValuePct = cloneFloat64Ptr(in[i].TimeValuePct)
		out[i].UnrealizedPnLBase = cloneFloat64Ptr(in[i].UnrealizedPnLBase)
	}
	return out
}

// CloneOptionExit copies a row's option exit.
func CloneOptionExit(in *rpc.TradeProposalOptionExit) *rpc.TradeProposalOptionExit {
	if in == nil {
		return nil
	}
	out := *in
	if in.EconomicEvidence != nil {
		out.EconomicEvidence = new(*in.EconomicEvidence)
	}
	out.CostBasisPremium = cloneFloat64Ptr(in.CostBasisPremium)
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	out.ReturnPct = cloneFloat64Ptr(in.ReturnPct)
	out.InitialLockedGainPct = cloneFloat64Ptr(in.InitialLockedGainPct)
	out.UnderlyingPrice = cloneFloat64Ptr(in.UnderlyingPrice)
	out.HighWaterPerShare = cloneFloat64Ptr(in.HighWaterPerShare)
	return &out
}

// CloneExecutionSemantics copies how a row's order triggers and fills.
func CloneExecutionSemantics(in *rpc.TradeProposalExecutionSemantics) *rpc.TradeProposalExecutionSemantics {
	if in == nil {
		return nil
	}
	out := *in
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	return &out
}

func cloneBudget(in *rpc.TradeProposalBudget) *rpc.TradeProposalBudget {
	if in == nil {
		return nil
	}
	out := *in
	out.LineExcessBase = cloneFloat64Ptr(in.LineExcessBase)
	out.TotalExcessBase = cloneFloat64Ptr(in.TotalExcessBase)
	out.PremiumExcessBase = cloneFloat64Ptr(in.PremiumExcessBase)
	out.UnrealizedPnLBase = cloneFloat64Ptr(in.UnrealizedPnLBase)
	return &out
}

// CloneBudgetStatus copies the premium budget's status.
func CloneBudgetStatus(in *rpc.TradeProposalBudgetStatus) *rpc.TradeProposalBudgetStatus {
	if in == nil {
		return nil
	}
	out := *in
	out.DeclaredRiskCapitalBase = cloneFloat64Ptr(in.DeclaredRiskCapitalBase)
	out.MeasuredPremiumBase = cloneFloat64Ptr(in.MeasuredPremiumBase)
	out.MeasuredPctOfRiskCapital = cloneFloat64Ptr(in.MeasuredPctOfRiskCapital)
	out.TotalExcessBase = cloneFloat64Ptr(in.TotalExcessBase)
	out.PremiumPctOfNLV = cloneFloat64Ptr(in.PremiumPctOfNLV)
	out.NLVBase = cloneFloat64Ptr(in.NLVBase)
	out.AvailableFundsBase = cloneFloat64Ptr(in.AvailableFundsBase)
	out.PremiumExcessBase = cloneFloat64Ptr(in.PremiumExcessBase)
	out.Candidates, out.Plan = cloneBudgetCandidates(in.Candidates), slices.Clone(in.Plan)
	return &out
}

// CloneStopRisk copies what a row's stop risks.
func CloneStopRisk(in *rpc.TradeProposalStopRisk) *rpc.TradeProposalStopRisk {
	if in == nil {
		return nil
	}
	out := *in
	out.ReferencePrice = cloneFloat64Ptr(in.ReferencePrice)
	out.StopPrice = cloneFloat64Ptr(in.StopPrice)
	out.Distance = cloneFloat64Ptr(in.Distance)
	out.DistancePct = cloneFloat64Ptr(in.DistancePct)
	out.EstimatedLoss = cloneFloat64Ptr(in.EstimatedLoss)
	out.EstimatedLossBase = cloneFloat64Ptr(in.EstimatedLossBase)
	out.EstimatedLossPctNLV = cloneFloat64Ptr(in.EstimatedLossPctNLV)
	out.WarningCodes = append([]string(nil), in.WarningCodes...)
	if in.GapScenario != nil {
		gap := *in.GapScenario
		gap.AssumedExecutionPrice = cloneFloat64Ptr(in.GapScenario.AssumedExecutionPrice)
		gap.EstimatedLoss = cloneFloat64Ptr(in.GapScenario.EstimatedLoss)
		gap.EstimatedLossBase = cloneFloat64Ptr(in.GapScenario.EstimatedLossBase)
		gap.EstimatedLossPctNLV = cloneFloat64Ptr(in.GapScenario.EstimatedLossPctNLV)
		out.GapScenario = &gap
	}
	return &out
}

func cloneStopLadder(in []rpc.TradeProposalStopLadderStep) []rpc.TradeProposalStopLadderStep {
	out := append([]rpc.TradeProposalStopLadderStep(nil), in...)
	for i := range out {
		out[i].Percent = cloneFloat64Ptr(in[i].Percent)
		out[i].StopPrice = cloneFloat64Ptr(in[i].StopPrice)
		out[i].EstimatedLoss = cloneFloat64Ptr(in[i].EstimatedLoss)
		out[i].EstimatedLossBase = cloneFloat64Ptr(in[i].EstimatedLossBase)
		out[i].EstimatedLossPctNLV = cloneFloat64Ptr(in[i].EstimatedLossPctNLV)
		out[i].ReferencePrice = cloneFloat64Ptr(in[i].ReferencePrice)
	}
	return out
}

// CloneSnapshot copies a snapshot, so that a reader and the engine never share
// a row.
func CloneSnapshot(in rpc.TradeProposalSnapshot) rpc.TradeProposalSnapshot {
	out := in
	if in.PlanningAuthority != nil {
		a := *in.PlanningAuthority
		if a.Fields != nil {
			fields := *a.Fields
			a.Fields = &fields
		}
		out.PlanningAuthority = &a
	}
	out.Proposals = append([]rpc.TradeProposal(nil), in.Proposals...)
	if in.OptionHedges != nil {
		out.OptionHedges = append([]rpc.OptionHedge(nil), in.OptionHedges...)
		for i := range out.OptionHedges {
			out.OptionHedges[i].MarketValueBase = cloneFloat64Ptr(in.OptionHedges[i].MarketValueBase)
			out.OptionHedges[i].MarketValuePctNLV = cloneFloat64Ptr(in.OptionHedges[i].MarketValuePctNLV)
		}
	}
	for i := range out.Proposals {
		out.Proposals[i].Trail = orderbook.CloneTrailSpec(in.Proposals[i].Trail)
		out.Proposals[i].TrailSizing = orderprice.CloneSizing(in.Proposals[i].TrailSizing)
		out.Proposals[i].OptionExit = CloneOptionExit(in.Proposals[i].OptionExit)
		out.Proposals[i].ExecutionSemantics = CloneExecutionSemantics(in.Proposals[i].ExecutionSemantics)
		out.Proposals[i].StopRisk = CloneStopRisk(in.Proposals[i].StopRisk)
		out.Proposals[i].StopLadder = cloneStopLadder(in.Proposals[i].StopLadder)
		out.Proposals[i].Details = append([]string(nil), in.Proposals[i].Details...)
		out.Proposals[i].MarketFlags = append([]rpc.MarketEventFlag(nil), in.Proposals[i].MarketFlags...)
		out.Proposals[i].Blockers = append([]rpc.TradingBlocker(nil), in.Proposals[i].Blockers...)
		out.Proposals[i].Budget = cloneBudget(in.Proposals[i].Budget)
		out.Proposals[i].Mandate = rpc.CloneProposalMandate(in.Proposals[i].Mandate)
		out.Proposals[i].Covers = append([]rpc.TradeProposalCoverage(nil), in.Proposals[i].Covers...)
		out.Proposals[i].CashSweep = rpc.CloneProposalCashSweep(in.Proposals[i].CashSweep)
		out.Proposals[i].CurrencyLeveling = rpc.CloneProposalCurrencyLeveling(in.Proposals[i].CurrencyLeveling)
	}
	out.BudgetReduction = CloneBudgetStatus(in.BudgetReduction)
	out.MandateReduction = rpc.CloneMandateStatus(in.MandateReduction)
	if in.StrategyRebalance != nil {
		out.StrategyRebalance = append([]rpc.TradeProposalCoreStatus(nil), in.StrategyRebalance...)
	}
	out.CashSweep = rpc.CloneCashSweepStatus(in.CashSweep)
	out.CurrencyLeveling = rpc.CloneCurrencyLevelingStatus(in.CurrencyLeveling)
	out.Blockers = append([]rpc.TradingBlocker(nil), in.Blockers...)
	if in.MarketEvents != nil {
		events := *in.MarketEvents
		events.Flags = append([]rpc.MarketEventFlag(nil), in.MarketEvents.Flags...)
		events.SourceHealth = append([]rpc.SourceHealth(nil), in.MarketEvents.SourceHealth...)
		events.BorrowFeeCoverage = append([]rpc.MarketEventBorrowFeeCoverage(nil), in.MarketEvents.BorrowFeeCoverage...)
		for i := range events.BorrowFeeCoverage {
			if feeRate := in.MarketEvents.BorrowFeeCoverage[i].FeeRate; feeRate != nil {
				value := *feeRate
				events.BorrowFeeCoverage[i].FeeRate = &value
			}
			if failure := in.MarketEvents.BorrowFeeCoverage[i].LastFailure; failure != nil {
				copy := *failure
				events.BorrowFeeCoverage[i].LastFailure = &copy
			}
		}
		events.WarningDetails = append([]rpc.DataWarning(nil), in.MarketEvents.WarningDetails...)
		if in.MarketEvents.BySymbol != nil {
			events.BySymbol = make(map[string][]rpc.MarketEventFlag, len(in.MarketEvents.BySymbol))
			for sym, flags := range in.MarketEvents.BySymbol {
				events.BySymbol[sym] = append([]rpc.MarketEventFlag(nil), flags...)
			}
		}
		out.MarketEvents = &events
	}
	return out
}
