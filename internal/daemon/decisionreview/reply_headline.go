// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"fmt"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/rpc"
)

// SelectEdgeHorizon picks the longest horizon with an adequate sample, else the
// one with the most scored changes.
func SelectEdgeHorizon(in edgecore.Result) int {
	bestHorizon, bestScored, bestLargest := 20, -1, -1
	for _, horizon := range []int{20, 5, 1} {
		selection := edgeHorizonSelection(in, horizon, true)
		if selection.Adequate {
			return horizon
		}
		if selection.ScoredChanges > bestScored || selection.ScoredChanges == bestScored && selection.LargestActionSample > bestLargest {
			bestHorizon, bestScored, bestLargest = horizon, selection.ScoredChanges, selection.LargestActionSample
		}
	}
	return bestHorizon
}

func edgeHorizonSelection(in edgecore.Result, horizon int, automatic bool) rpc.EdgeHorizonSelection {
	mode, reason := "explicit", "explicit_override"
	if automatic {
		mode, reason = "automatic", "best_available"
	}
	eligible, scored := in.Coverage.EligibleChanges, in.Coverage.ScoredByHorizon[horizon]
	coveragePct := 0.0
	if eligible > 0 {
		coveragePct = float64(scored) / float64(eligible) * 100
	}
	largest := 0
	for _, rollup := range in.Rollups {
		for _, item := range rollup.Horizons {
			if item.Sessions == horizon && item.SampleCount > largest {
				largest = item.SampleCount
			}
		}
	}
	adequate := scored >= edgecore.MinimumPatternSample && largest >= edgecore.MinimumPatternSample && coveragePct >= edgecore.MinimumAutomaticCoveragePct
	if automatic && adequate {
		reason = "longest_adequately_covered"
	}
	return rpc.EdgeHorizonSelection{Mode: mode, Reason: reason, EligibleChanges: eligible, ScoredChanges: scored, CoveragePct: coveragePct, LargestActionSample: largest, MinimumSample: edgecore.MinimumPatternSample, MinimumCoveragePct: edgecore.MinimumAutomaticCoveragePct, Adequate: adequate}
}

func edgeHeadline(result *rpc.EdgeResult) string {
	result.ReviewAction, result.ReviewDirection, result.ReviewNote = "", "", ""
	result.MarketContext = []rpc.EdgeMarketContextRollup{}
	result.MarketContextMissing = []string{}
	result.Headline = edgeUnselectedHeadline(result)
	populateEdgeLearningSummary(result)
	return result.Headline
}

func edgeUnselectedHeadline(result *rpc.EdgeResult) string {
	if slices.Contains(result.Coverage.MissingSections, "trades") {
		return "The completed one-year broker report returned no Trades section, so Canary cannot reconstruct past decisions. If this account traded during the period, verify Trades at execution detail in the saved Activity Flex Query; otherwise there is no trade history to score."
	}
	if result.Coverage.TradeChanges == 0 {
		return fmt.Sprintf("No position changes were observed in returned IBKR evidence for this %s window; account P/L remains separate when proven.", result.Window)
	}
	selection := result.HorizonSelection
	if result.Account == nil || result.Account.StartingEquityBase <= 0 {
		return fmt.Sprintf("No repeated %d-session pattern can clear the account-relative materiality gate because starting equity is unavailable; %d of %d eligible changes were scored.", result.HorizonSessions, selection.ScoredChanges, selection.EligibleChanges)
	}
	scored := fmt.Sprintf("%d of %d eligible changes were scored", selection.ScoredChanges, selection.EligibleChanges)
	if !selection.Adequate {
		// Name every evidence gate that failed. A reader must be able to tell
		// a coverage shortfall from a thin action sample without the JSON.
		parts := []string{scored}
		if selection.ScoredChanges < edgecore.MinimumPatternSample {
			parts = append(parts, fmt.Sprintf("at least %d scored changes are required", edgecore.MinimumPatternSample))
		}
		if selection.LargestActionSample < edgecore.MinimumPatternSample {
			parts = append(parts, fmt.Sprintf("the largest action sample is %d; at least %d is required within one action and direction", selection.LargestActionSample, edgecore.MinimumPatternSample))
		}
		if selection.CoveragePct < edgecore.MinimumAutomaticCoveragePct {
			parts = append(parts, fmt.Sprintf("coverage is %.1f%%; at least %.0f%% is required", selection.CoveragePct, edgecore.MinimumAutomaticCoveragePct))
		}
		return fmt.Sprintf("No repeated %d-session pattern clears the evidence gates: %s.", result.HorizonSessions, strings.Join(parts, "; "))
	}
	// Patterns split each action by direction, so the largest group can be
	// smaller than the pooled action sample the selection reports. A result
	// without typed patterns falls back to that pooled sample.
	largest, split := 0, false
	for _, p := range result.Patterns {
		for _, h := range p.Horizons {
			if h.Sessions == result.HorizonSessions {
				largest, split = max(largest, h.SampleCount), true
			}
		}
	}
	if !split {
		largest = selection.LargestActionSample
	}
	if largest < edgecore.MinimumPatternSample {
		return fmt.Sprintf("No repeated %d-session pattern clears the evidence gates: %s, but the largest action and direction group has %d %s; at least %d is required.", result.HorizonSessions, scored, largest, briefview.PluralNoun(largest, "observation"), edgecore.MinimumPatternSample)
	}
	return fmt.Sprintf("No repeated %d-session pattern clears the account-materiality gates: %s and the largest action and direction group has %d observations, but no group reaches %.2f%% of starting equity in total impact and %.2f%% in median impact.", result.HorizonSessions, scored, largest, edgecore.MinimumPatternTotalImpactEquityPct, edgecore.MinimumFindingImpactEquityPct)
}

func edgeActionPlural(action string) string {
	switch action {
	case edgecore.ActionOpen:
		return "opens"
	case edgecore.ActionAdd:
		return "adds"
	case edgecore.ActionTrim:
		return "trims"
	case edgecore.ActionExit:
		return "exits"
	default:
		return "changes"
	}
}
