// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"maps"
	"slices"

	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// EdgeStateOnly is a reply that carries a state and its reason but no analysis.
func EdgeStateOnly(state, reason, window string, horizon int, automatic bool) *rpc.EdgeResult {
	mode := "explicit"
	if automatic {
		mode = "automatic"
	}
	result := &rpc.EdgeResult{
		SchemaVersion: edgecore.SchemaVersion, State: state, Reason: reason, Window: window,
		HorizonSessions: horizon, AutomaticHorizon: automatic,
		HorizonSelection: rpc.EdgeHorizonSelection{Mode: mode, Reason: "snapshot_unavailable", MinimumSample: edgecore.MinimumPatternSample, MinimumCoveragePct: edgecore.MinimumAutomaticCoveragePct},
		MarketContext:    []rpc.EdgeMarketContextRollup{}, MarketContextMissing: []string{},
		ActionRollups: []rpc.EdgeActionRollup{}, Findings: []rpc.EdgeFinding{},
		Verdicts: rpc.EdgeVerdicts{Counts: []rpc.EdgeVerdictCount{}, Recent: []rpc.EdgeTradeVerdict{}}, ForwardTests: []rpc.EdgeForwardTest{},
		Options: rpc.EdgeOptionReview{Realized: rpc.EdgeOptionRealizedReview{Episodes: []rpc.EdgeOptionEpisodeSummary{}}, Open: rpc.EdgeOptionOpenReview{Positions: []rpc.EdgeOptionOpenPositionSummary{}},
			Decisions: rpc.EdgeOptionDecisions{Reasons: map[string]int{}, Actions: []rpc.EdgeOptionDecisionRoll{}}},
		Coverage: rpc.EdgeCoverage{ScoredByHorizon: map[int]int{}, ReasonCounts: map[string]int{}}, NotExecution: true,
	}
	if state == rpc.EdgeStateActionRequired || state == rpc.EdgeStateInsufficient && reason == "trade_history_unproved" {
		result.Setup = edgeSetup(reason)
	}
	return result
}

func edgeSetup(reason string) *rpc.EdgeSetup {
	steps := flexstmt.SetupSteps()
	if reason == "trade_history_unproved" {
		steps = []string{
			"Open the saved Activity Flex Query in IBKR Client Portal.",
			"Under Trades choose Executions, choose Select All fields, and save the query.",
			"Canary detects the corrected report and rebuilds the 365-day database automatically; use canary reporting status to follow it. Edge needs no parameters or debug export.",
		}
	}
	setup := &rpc.EdgeSetup{ManifestVersion: flexstmt.ManifestVersion, Steps: steps}
	for _, section := range flexstmt.CanonicalQueryManifest() {
		setup.Sections = append(setup.Sections, rpc.EdgeSectionRequirement{Key: section.Key, Label: section.Label, LevelOfDetail: section.LevelOfDetail, Fields: append([]string(nil), section.RequiredFields...)})
	}
	return setup
}

// PopulateEdge fills the reply with the analysis of one window.
func PopulateEdge(out *rpc.EdgeResult, in edgecore.Result, horizon, limit, optionOffset, optionLimit int, automatic bool) {
	out.AsOf, out.Account, out.Fingerprint = in.AsOf, rpcEdgeAccount(in.Account), in.Fingerprint
	out.HorizonSessions, out.AutomaticHorizon = horizon, automatic
	out.HorizonSelection = edgeHorizonSelection(in, horizon, automatic)
	out.Coverage = rpc.EdgeCoverage{TradeChanges: in.Coverage.TradeChanges, EligibleChanges: in.Coverage.EligibleChanges, ScoredByHorizon: cloneIntMap(in.Coverage.ScoredByHorizon), ReasonCounts: cloneStringIntMap(in.Coverage.ReasonCounts), PresentSections: append([]string(nil), in.Coverage.PresentSections...), MissingSections: append([]string(nil), in.Coverage.MissingSections...)}
	out.Method = rpc.EdgeMethod{Metric: in.Method.Metric, Counterfactual: in.Method.Counterfactual, HorizonDefinition: in.Method.HorizonDefinition, HeadlineSelection: in.Method.HeadlineSelection, FindingRanking: in.Method.FindingRanking, MaterialityGate: in.Method.MaterialityGate, AutomaticHorizon: in.Method.AutomaticHorizon, MarketContext: in.Method.MarketContext, AccountDefinition: in.Method.AccountDefinition, Exclusions: in.Method.Exclusions, OptionsMethod: in.Method.OptionsMethod, NoCausalClaim: in.Method.NoCausalClaim, NoPredictiveClaim: in.Method.NoPredictiveClaim, NotInvestmentAdvice: in.Method.NotInvestmentAdvice}
	for _, rollup := range in.Rollups {
		row := rpc.EdgeActionRollup{Action: rollup.Action}
		for _, item := range rollup.Horizons {
			row.Horizons = append(row.Horizons, rpc.EdgeHorizonRollup{Sessions: item.Sessions, SampleCount: item.SampleCount, TotalBase: cloneAmount(item.TotalBase), MedianBase: cloneAmount(item.MedianBase), MarketContext: rpcEdgeMarketContextRollups(item.MarketContext)})
		}
		out.ActionRollups = append(out.ActionRollups, row)
	}
	for _, finding := range in.Findings {
		if finding.HorizonSessions != horizon || len(out.Findings) >= limit {
			continue
		}
		out.Findings = append(out.Findings, rpc.EdgeFinding{ChangeID: finding.ChangeID, Symbol: finding.Symbol, Action: finding.Action, Direction: finding.Direction, ExecutedAt: finding.ExecutedAt, HorizonSessions: finding.HorizonSessions, DecisionNotionalBase: finding.DecisionNotionalBase, DecisionImpactBase: finding.DecisionImpactBase, DecisionImpactPct: finding.DecisionImpactPct, MarketContext: rpcEdgeMarketContext(finding.MarketContext)})
	}
	out.Patterns = make([]rpc.EdgeDecisionPattern, 0, len(in.Patterns))
	for _, pattern := range in.Patterns {
		out.Patterns = append(out.Patterns, rpcEdgeDecisionPattern(pattern))
	}
	out.Options = rpcEdgeOptionReview(in.Options, optionOffset, optionLimit)
	out.Verdicts = rpcEdgeVerdicts(in)
	out.Headline = edgeHeadline(out)
}

func rpcEdgeAccount(in *edgecore.AccountResult) *rpc.EdgeAccountResult {
	if in == nil {
		return nil
	}
	return &rpc.EdgeAccountResult{BaseCurrency: in.BaseCurrency, RequestedFrom: in.RequestedFrom, ActualFrom: in.ActualFrom, ActualTo: in.ActualTo, StartingEquityBase: in.StartingEquityBase, EndingEquityBase: in.EndingEquityBase, ExternalFlowsBase: in.ExternalFlowsBase, ProfitLossBase: in.ProfitLossBase, Definition: in.Definition}
}

// EdgeChange is the full detail of one position change.
func EdgeChange(in edgecore.Change) *rpc.EdgeChangeDetail {
	out := &rpc.EdgeChangeDetail{ProtectionContext: rpcEdgeProtectionContext(in.ProtectionContext), ID: in.ID, Symbol: in.Symbol, AssetClass: in.AssetClass, Currency: in.Currency, Action: in.Action, Direction: in.Direction, ExecutedAt: in.ExecutedAt, DeltaQuantity: in.DeltaQuantity, PositionBefore: in.PositionBefore, PositionAfter: in.PositionAfter, ExecutionVWAP: cloneAmount(in.ExecutionVWAP), Multiplier: cloneAmount(in.Multiplier), ExecutionNotionalBase: cloneAmount(in.ExecutionNotionalBase), DirectCostsBase: cloneAmount(in.DirectCostsBase)}
	for _, score := range in.Scores {
		row := rpc.EdgeHorizonScore{Sessions: score.Sessions, HorizonClose: cloneAmount(score.HorizonClose), CloseSource: score.CloseSource, HorizonFX: cloneAmount(score.HorizonFX), DecisionNotionalBase: cloneAmount(score.DecisionNotionalBase), DecisionImpactBase: cloneAmount(score.DecisionImpactBase), DecisionImpactPct: cloneAmount(score.DecisionImpactPct), MarketContext: rpcEdgeMarketContext(score.MarketContext), Reason: score.Reason}
		if score.HorizonDay != nil {
			day := *score.HorizonDay
			row.HorizonDay = &day
		}
		out.Scores = append(out.Scores, row)
	}
	out.Verdict = rpcEdgeVerdict(in.Verdict)
	out.Position = rpcEdgeChangePosition(in.Position)
	return out
}

// rpcEdgeChangePosition serves what an option decision's position says
// about it. The price the kept contracts fetched later stays out: the price
// after a sale is collected for sell-or-hold rules, read in aggregate
// (options.decisions), and is not said row by row.
func rpcEdgeChangePosition(in *edgecore.PositionOutcome) *rpc.EdgeChangePosition {
	if in == nil {
		return nil
	}
	return &rpc.EdgeChangePosition{State: in.State, Reason: in.Reason, PositionID: in.PositionID, ClosedBy: in.ClosedBy, PositionGrade: in.PositionGrade,
		PositionPNLBase: cloneAmount(in.PositionPNLBase), ReferenceKind: in.ReferenceKind, ResultPct: cloneAmount(in.ResultPct)}
}

func rpcEdgeVerdict(in edgecore.Verdict) rpc.EdgeVerdict {
	if in.Label == "" {
		// A publication written before verdicts existed.
		return rpc.EdgeVerdict{Label: edgecore.VerdictNone}
	}
	return rpc.EdgeVerdict{Label: in.Label, Basis: in.Basis, Sessions: in.Sessions, ImpactBase: cloneAmount(in.ImpactBase), Reason: in.Reason}
}

// rpcEdgeVerdicts lists the newest decisions first; in.Changes is in
// execution order.
func rpcEdgeVerdicts(in edgecore.Result) rpc.EdgeVerdicts {
	out := rpc.EdgeVerdicts{Counts: []rpc.EdgeVerdictCount{}, Recent: []rpc.EdgeTradeVerdict{}}
	for _, row := range in.Verdicts {
		out.Counts = append(out.Counts, rpc.EdgeVerdictCount{AssetClass: row.AssetClass, Helped: row.Helped, Hurt: row.Hurt, NoDifference: row.NoDifference, None: row.None})
	}
	for _, change := range slices.Backward(in.Changes) {
		if len(out.Recent) == rpc.MaxEdgeRecentVerdicts {
			break
		}
		out.Recent = append(out.Recent, rpc.EdgeTradeVerdict{ChangeID: change.ID, Symbol: change.Symbol, AssetClass: change.AssetClass, Action: change.Action, Direction: change.Direction, ExecutedAt: change.ExecutedAt, Verdict: rpcEdgeVerdict(change.Verdict), Position: rpcEdgeChangePosition(change.Position)})
	}
	return out
}

func rpcEdgeMarketContext(in []edgecore.MarketContext) []rpc.EdgeMarketContext {
	out := make([]rpc.EdgeMarketContext, 0, len(in))
	for _, row := range in {
		out = append(out, rpc.EdgeMarketContext{Key: row.Key, Label: row.Label, Kind: row.Kind, StartDay: row.StartDay, EndDay: row.EndDay, StartClose: row.StartClose, EndClose: row.EndClose, ChangePct: row.ChangePct, ChangePoints: cloneAmount(row.ChangePoints)})
	}
	return out
}

func rpcEdgeMarketContextRollups(in []edgecore.MarketContextRollup) []rpc.EdgeMarketContextRollup {
	out := make([]rpc.EdgeMarketContextRollup, 0, len(in))
	for _, row := range in {
		out = append(out, rpc.EdgeMarketContextRollup{Key: row.Key, Label: row.Label, Kind: row.Kind, SampleCount: row.SampleCount, MedianChangePct: cloneAmount(row.MedianChangePct), MedianChangePoints: cloneAmount(row.MedianChangePoints)})
	}
	return out
}

func cloneAmount(value *float64) *float64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func cloneIntMap(in map[int]int) map[int]int {
	out := make(map[int]int, len(in))
	maps.Copy(out, in)
	return out
}

func cloneStringIntMap(in map[string]int) map[string]int {
	out := make(map[string]int, len(in))
	maps.Copy(out, in)
	return out
}
