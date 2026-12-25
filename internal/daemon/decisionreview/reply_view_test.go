// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestEdgeHeadlineUsesMostObservedActionAndExplainsEmptyEvidence(t *testing.T) {
	t.Parallel()
	totalOpen, medianOpen := 50.0, 5.0
	totalAdds, medianAdds := -300.0, -100.0
	result := &rpc.EdgeResult{
		Window: "365d", HorizonSessions: 20, Account: &rpc.EdgeAccountResult{BaseCurrency: "USD", StartingEquityBase: 100_000},
		HorizonSelection: rpc.EdgeHorizonSelection{Mode: "automatic", Reason: "longest_adequately_covered", EligibleChanges: 8, ScoredChanges: 8, CoveragePct: 100, LargestActionSample: 5, MinimumSample: 3, MinimumCoveragePct: 25, Adequate: true},
		AutomaticHorizon: true,
		Findings:         []rpc.EdgeFinding{{ChangeID: "change_one"}},
		ActionRollups: []rpc.EdgeActionRollup{
			{Action: edgecore.ActionOpen, Horizons: []rpc.EdgeHorizonRollup{{Sessions: 20, SampleCount: 5, TotalBase: &totalOpen, MedianBase: &medianOpen}}},
			{Action: edgecore.ActionAdd, Horizons: []rpc.EdgeHorizonRollup{{Sessions: 20, SampleCount: 3, TotalBase: &totalAdds, MedianBase: &medianAdds}}},
		},
	}
	result.Patterns = []rpc.EdgeDecisionPattern{{Action: "add", Direction: "long", EligibleChanges: 3, Horizons: []rpc.EdgePatternHorizon{{Sessions: 20, SampleCount: 3, TotalBase: &totalAdds, MedianBase: &medianAdds}}}}
	if got := edgeHeadline(result); !strings.Contains(got, "Long adds: -300.00 USD price impact across 3 of 3 changes") || !strings.Contains(got, "-300.00 USD") || !strings.Contains(got, "median -100.00 USD") {
		t.Fatalf("headline=%q", got)
	}
	totalAdds, medianAdds = 300, 100
	if got := edgeHeadline(result); !strings.HasPrefix(got, "Long adds: +300.00 USD") {
		t.Fatalf("positive pattern headline=%q", got)
	}
	medianAdds = -100
	if got := edgeHeadline(result); !strings.HasPrefix(got, "Long adds: +300.00 USD") {
		t.Fatalf("mixed pattern headline=%q", got)
	}
	result.Findings = nil
	result.ActionRollups = nil
	result.Patterns = nil
	result.Coverage.MissingSections = []string{"trades"}
	if got := edgeHeadline(result); !strings.Contains(got, "completed one-year broker report returned no Trades section") || !strings.Contains(got, "verify Trades at execution detail") || strings.Contains(got, "waiting") {
		t.Fatalf("unproved headline=%q", got)
	}
	result.Coverage.MissingSections = nil
	if got := edgeHeadline(result); !strings.Contains(got, "No position changes") || !strings.Contains(got, "account P/L remains separate") {
		t.Fatalf("zero-trade headline=%q", got)
	}
}

func TestAutomaticEdgeHorizonChoosesLongestAdequatelyCoveredLens(t *testing.T) {
	t.Parallel()
	total, median := 100.0, 25.0
	result := edgecore.Result{
		Coverage: edgecore.Coverage{EligibleChanges: 10, ScoredByHorizon: map[int]int{1: 8, 5: 4, 20: 2}},
		Rollups: []edgecore.ActionRollup{{Action: edgecore.ActionAdd, Horizons: []edgecore.HorizonRollup{
			{Sessions: 1, SampleCount: 4, TotalBase: &total, MedianBase: &median},
			{Sessions: 5, SampleCount: 3, TotalBase: &total, MedianBase: &median},
			{Sessions: 20, SampleCount: 2, TotalBase: &total, MedianBase: &median},
		}}},
	}
	if got := SelectEdgeHorizon(result); got != 5 {
		t.Fatalf("automatic horizon=%d want 5", got)
	}
	selection := edgeHorizonSelection(result, 5, true)
	if !selection.Adequate || selection.CoveragePct != 40 || selection.LargestActionSample != 3 {
		t.Fatalf("selection=%+v", selection)
	}

	result.Coverage.ScoredByHorizon = map[int]int{1: 3, 5: 2, 20: 1}
	result.Rollups[0].Horizons[0].SampleCount = 2
	result.Rollups[0].Horizons[1].SampleCount = 2
	result.Rollups[0].Horizons[2].SampleCount = 1
	if got := SelectEdgeHorizon(result); got != 1 {
		t.Fatalf("best available horizon=%d want 1", got)
	}
}

func TestEdgeHeadlineRefusesTinyOrUnderSampledPatterns(t *testing.T) {
	t.Parallel()
	total, median := 1_000.0, 1_000.0
	result := &rpc.EdgeResult{
		Window: "365d", HorizonSessions: 20, AutomaticHorizon: true,
		Account:          &rpc.EdgeAccountResult{BaseCurrency: "USD", StartingEquityBase: 100_000},
		HorizonSelection: rpc.EdgeHorizonSelection{Mode: "automatic", Reason: "best_available", EligibleChanges: 1, ScoredChanges: 1, CoveragePct: 100, LargestActionSample: 1, MinimumSample: 3, MinimumCoveragePct: 25},
		ActionRollups:    []rpc.EdgeActionRollup{{Action: edgecore.ActionAdd, Horizons: []rpc.EdgeHorizonRollup{{Sessions: 20, SampleCount: 1, TotalBase: &total, MedianBase: &median}}}},
		Coverage:         rpc.EdgeCoverage{TradeChanges: 1, EligibleChanges: 1, ScoredByHorizon: map[int]int{20: 1}},
	}
	if got := edgeHeadline(result); strings.Contains(got, "Observed strength") || !strings.Contains(got, "at least 3 is required") {
		t.Fatalf("under-sampled headline=%q", got)
	}

	total, median = 50, 10
	result.HorizonSelection = rpc.EdgeHorizonSelection{Mode: "automatic", Reason: "longest_adequately_covered", EligibleChanges: 3, ScoredChanges: 3, CoveragePct: 100, LargestActionSample: 3, MinimumSample: 3, MinimumCoveragePct: 25, Adequate: true}
	result.ActionRollups[0].Horizons[0] = rpc.EdgeHorizonRollup{Sessions: 20, SampleCount: 3, TotalBase: &total, MedianBase: &median}
	if got := edgeHeadline(result); strings.Contains(got, "Observed strength") || !strings.Contains(got, "account-materiality gates") {
		t.Fatalf("immaterial headline=%q", got)
	}
}

func TestPopulateEdgeResultDisclosesOptionTruncation(t *testing.T) {
	t.Parallel()
	in := edgecore.Result{Coverage: edgecore.Coverage{ScoredByHorizon: map[int]int{}}, Method: edgecore.Method{}}
	known := 0.0
	for i := range rpc.MaxEdgeOptionResults + 5 {
		value := float64(i)
		known += value
		in.Options.Realized.Episodes = append(in.Options.Realized.Episodes, edgecore.OptionEpisode{
			ID: fmt.Sprintf("option_%02d", i), Grouping: edgecore.OptionGroupingUnlinkedExecution, Lifecycle: edgecore.OptionLifecycleClosing,
			ActivityFrom: time.Date(2026, 1, 1+i, 12, 0, 0, 0, time.UTC), ActivityTo: time.Date(2026, 1, 1+i, 12, 0, 0, 0, time.UTC),
			RealizedPNLBase: &value, PNLStatus: edgecore.OptionPNLComplete,
			Legs: []edgecore.OptionEpisodeLeg{{ID: fmt.Sprintf("option-leg_%02d", i), Symbol: "SYN", Expiry: "2026-09-18", Strike: new(float64(100)), PutCall: "call", Side: "sell", OpenClose: "closing"}},
		})
		in.Options.Realized.CompleteCount++
		if value == 0 {
			in.Options.Realized.FlatCount++
		} else {
			in.Options.Realized.PositiveCount++
		}
	}
	in.Options.Realized.KnownPNLBase = &known
	out := EdgeStateOnly(rpc.EdgeStateCurrent, "", "365d", 20, true)
	PopulateEdge(out, in, 20, 3, 0, rpc.MaxEdgeOptionResults, true)
	if len(out.Options.Realized.Episodes) != rpc.MaxEdgeOptionResults || out.Options.Realized.TotalCount != rpc.MaxEdgeOptionResults+5 || !out.Options.Realized.Truncated {
		t.Fatalf("option disclosure=%d/%d truncated=%v", len(out.Options.Realized.Episodes), out.Options.Realized.TotalCount, out.Options.Realized.Truncated)
	}
}

func TestOptionRankingSeatsBothGainsAndLossesBeforeMagnitude(t *testing.T) {
	t.Parallel()
	episodes := make([]edgecore.OptionEpisode, 0, rpc.MaxEdgeOptionResults+1)
	positions := make([]edgecore.OptionOpenPosition, 0, rpc.MaxEdgeOptionResults+1)
	for i := range rpc.MaxEdgeOptionResults {
		value := float64(1_000 - i)
		episodes = append(episodes, edgecore.OptionEpisode{ID: fmt.Sprintf("option_gain_%02d", i), RealizedPNLBase: &value})
		positions = append(positions, edgecore.OptionOpenPosition{ID: fmt.Sprintf("option_open_gain_%02d", i), OpenPNLBase: &value})
	}
	loss := -1.0
	episodes = append(episodes, edgecore.OptionEpisode{ID: "option_loss", RealizedPNLBase: &loss})
	positions = append(positions, edgecore.OptionOpenPosition{ID: "option_open_loss", OpenPNLBase: &loss})

	selectedEpisodes := selectEdgeOptionEpisodes(episodes, rpc.MaxEdgeOptionResults)
	selectedPositions := selectEdgeOptionOpenPositions(positions, rpc.MaxEdgeOptionResults)
	if len(selectedEpisodes) != rpc.MaxEdgeOptionResults || len(selectedPositions) != rpc.MaxEdgeOptionResults {
		t.Fatalf("ranked option sizes=%d/%d", len(selectedEpisodes), len(selectedPositions))
	}
	episodeLoss, positionLoss := false, false
	for _, episode := range selectedEpisodes {
		episodeLoss = episodeLoss || episode.ID == "option_loss"
	}
	for _, position := range selectedPositions {
		positionLoss = positionLoss || position.ID == "option_open_loss"
	}
	if !episodeLoss || !positionLoss {
		t.Fatalf("opposite-sign option evidence was displaced: realized=%v open=%v", episodeLoss, positionLoss)
	}
}

func TestPopulateEdgeResultNamesEveryUnavailableMarketBenchmark(t *testing.T) {
	t.Parallel()
	total, median := 200.0, 50.0
	in := edgecore.Result{
		Account:  &edgecore.AccountResult{StartingEquityBase: 100_000},
		Coverage: edgecore.Coverage{EligibleChanges: 3, ScoredByHorizon: map[int]int{20: 3}},
		Patterns: []edgecore.DecisionPattern{{Action: "add", Direction: "long", EligibleChanges: 3, Horizons: []edgecore.PatternHorizon{{Sessions: 20, SampleCount: 3, TotalBase: &total, MedianBase: &median}}}},
		Rollups:  []edgecore.ActionRollup{{Action: edgecore.ActionAdd, Horizons: []edgecore.HorizonRollup{{Sessions: 20, SampleCount: 3, TotalBase: &total, MedianBase: &median}}}},
	}
	out := EdgeStateOnly(rpc.EdgeStateDegraded, "context_test", "365d", 20, true)
	PopulateEdge(out, in, 20, 3, 0, rpc.MaxEdgeOptionResults, true)
	if !slices.Equal(out.MarketContextMissing, []string{"spy", "qqq", "dia", "vix"}) || len(out.MarketContext) != 0 {
		t.Fatalf("market context disclosure=%+v missing=%v", out.MarketContext, out.MarketContextMissing)
	}
}

func TestUnprovedTradeHistoryCarriesSetupWithoutHidingAccountEvidence(t *testing.T) {
	t.Parallel()
	result := EdgeStateOnly(rpc.EdgeStateInsufficient, "trade_history_unproved", "365d", 20, true)
	if result.Setup == nil || len(result.Setup.Steps) != 3 || len(result.Setup.Sections) == 0 {
		t.Fatalf("unproved trade setup=%+v", result.Setup)
	}
	if err := rpc.ValidateEdgeResult(*result); err != nil {
		t.Fatalf("unproved trade setup rejected: %v", err)
	}
}

func TestEdgeHeadlineDoesNotPoolOpposingDirections(t *testing.T) {
	r := &rpc.EdgeResult{Account: &rpc.EdgeAccountResult{StartingEquityBase: 100000}, HorizonSessions: 20, HorizonSelection: rpc.EdgeHorizonSelection{Adequate: true, ScoredChanges: 4, EligibleChanges: 4, MinimumSample: 3}, Coverage: rpc.EdgeCoverage{TradeChanges: 4}}
	for _, direction := range []string{"long", "short"} {
		r.Patterns = append(r.Patterns, rpc.EdgeDecisionPattern{Action: "open", Direction: direction, EligibleChanges: 2, Horizons: []rpc.EdgePatternHorizon{{Sessions: 20, SampleCount: 2, TotalBase: new(float64(200)), MedianBase: new(float64(100))}}})
	}
	r.ActionRollups = []rpc.EdgeActionRollup{{Action: "open", Horizons: []rpc.EdgeHorizonRollup{{Sessions: 20, SampleCount: 4, TotalBase: new(float64(400)), MedianBase: new(float64(100))}}}}
	if got := edgeHeadline(r); r.ReviewAction != "" || !strings.Contains(got, "No repeated") || !strings.Contains(got, "largest action and direction group has 2 observations; at least 3 is required") {
		t.Fatalf("directions pooled: %s", got)
	}
}

func TestEdgeHeadlineKeepsEmptyContextArraysForSPA(t *testing.T) {
	for _, qualified := range []bool{false, true} {
		t.Run(fmt.Sprint(qualified), func(t *testing.T) {
			r := &rpc.EdgeResult{Account: &rpc.EdgeAccountResult{StartingEquityBase: 100000}, HorizonSessions: 20, HorizonSelection: rpc.EdgeHorizonSelection{Adequate: qualified}, Coverage: rpc.EdgeCoverage{TradeChanges: 3}}
			h := rpc.EdgePatternHorizon{Sessions: 20, SampleCount: 3, TotalBase: new(float64(300)), MedianBase: new(float64(100))}
			for _, b := range edgecore.MarketBenchmarks() {
				h.MarketContext = append(h.MarketContext, rpc.EdgeMarketContextRollup{Key: b.Key})
			}
			r.Patterns = []rpc.EdgeDecisionPattern{{Action: "add", Direction: "long", EligibleChanges: 3, Horizons: []rpc.EdgePatternHorizon{h}}}
			edgeHeadline(r)
			raw, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			var body map[string]json.RawMessage
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Fatal(err)
			}
			for _, key := range []string{"market_context", "market_context_missing"} {
				if len(body[key]) == 0 || body[key][0] != '[' {
					t.Fatalf("%s must remain a JSON array for the SPA", key)
				}
			}
		})
	}
}

// The recent list is newest first and bounded, and a publication written
// before verdicts existed reads as no verdict instead of failing validation.
func TestEdgeVerdictsListNewestFirst(t *testing.T) {
	impact := 12.0
	in := edgecore.Result{Verdicts: []edgecore.VerdictCount{{AssetClass: "OPT", Helped: 1, None: 1}}}
	for i := range rpc.MaxEdgeRecentVerdicts + 5 {
		change := edgecore.Change{ID: "change_" + time.Duration(i).String(), Action: edgecore.ActionAdd, Direction: edgecore.DirectionLong, AssetClass: "OPT", ExecutedAt: time.Date(2026, 1, 1+i, 0, 0, 0, 0, time.UTC)}
		if i%2 == 0 {
			change.Verdict = edgecore.Verdict{Label: edgecore.VerdictHelped, Basis: edgecore.VerdictBasisHorizon, Sessions: 5, ImpactBase: &impact}
		}
		in.Changes = append(in.Changes, change)
	}
	out := rpcEdgeVerdicts(in)
	if len(out.Recent) != rpc.MaxEdgeRecentVerdicts || !out.Recent[0].ExecutedAt.After(out.Recent[1].ExecutedAt) || out.Recent[0].Verdict.Label != edgecore.VerdictHelped || out.Recent[1].Verdict.Label != edgecore.VerdictNone {
		t.Fatalf("recent=%+v", out.Recent[:2])
	}
	if len(out.Counts) != 1 || out.Counts[0].Helped != 1 {
		t.Fatalf("counts=%+v", out.Counts)
	}
}

// A result that carries only a state serves empty lists, never null, for the
// verdicts and the option decisions, as it does for every other list.
func TestEdgeStateOnlyResultServesEmptyVerdictLists(t *testing.T) {
	raw, err := json.Marshal(EdgeStateOnly(rpc.EdgeStateBackfilling, "", "365d", 20, true))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"verdicts":{"counts":[],"recent":[]}`, `"decisions":{"changes":0,"with_outcome":0,"reasons":{},"actions":[]}`} {
		if !strings.Contains(string(raw), want) {
			t.Fatalf("missing %s in %s", want, raw)
		}
	}
}

func selectEdgeOptionEpisodes(in []edgecore.OptionEpisode, limit int) []edgecore.OptionEpisode {
	ranked := rankEdgeOptionEpisodes(in, limit)
	return ranked[:min(len(ranked), max(limit, 0))]
}

func selectEdgeOptionOpenPositions(in []edgecore.OptionOpenPosition, limit int) []edgecore.OptionOpenPosition {
	ranked := rankEdgeOptionOpenPositions(in, limit)
	return ranked[:min(len(ranked), max(limit, 0))]
}
