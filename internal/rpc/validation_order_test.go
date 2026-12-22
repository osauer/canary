// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rpc

import (
	"errors"
	"math"
	"strings"
	"testing"
	"time"
)

// validationDefect breaks one rule of a valid envelope and names the error a
// consumer then reads.
type validationDefect[T any] struct {
	name  string
	spoil func(*T)
	want  string
}

// assertValidationOrder checks each defect alone and every pair of them: the
// defects are listed in the order the contract is checked, so of two the
// earlier one is always the error reported.
func assertValidationOrder[T any](t *testing.T, fixture func() T, validate func(T) error, defects []validationDefect[T]) {
	t.Helper()
	if err := validate(fixture()); err != nil {
		t.Fatalf("valid envelope rejected: %v", err)
	}
	for i, first := range defects {
		v := fixture()
		first.spoil(&v)
		if err := validate(v); err == nil || err.Error() != first.want {
			t.Errorf("%s: error = %v, want %q", first.name, err, first.want)
		}
		for _, second := range defects[i+1:] {
			v := fixture()
			first.spoil(&v)
			second.spoil(&v)
			if err := validate(v); err == nil || err.Error() != first.want {
				t.Errorf("%s with %s: error = %v, want %q", first.name, second.name, err, first.want)
			}
		}
	}
}

func edgeOrderFixture() EdgeResult {
	now := time.Date(2026, time.August, 24, 12, 0, 0, 0, time.UTC)
	from := now.AddDate(0, 0, -89)
	horizons := make([]EdgePatternHorizon, 0, 3)
	for _, sessions := range []int{1, 5, 20} {
		horizons = append(horizons, EdgePatternHorizon{Sessions: sessions, SampleCount: 4, PositiveCount: 3, NegativeCount: 1,
			TotalBase: new(10.0), MedianBase: new(2.0), DistinctDates: 2, DistinctContracts: 1, NotionalCoveragePct: new(100.0),
			Months: []EdgePatternMonth{{Month: "2026-07", SampleCount: 4, TotalBase: 10, MedianBase: 2}}, Exclusions: map[string]int{}})
	}
	options := edgeTestOptionReview(now)
	options.Cycles = EdgeOptionCycles{CompletedCount: 1, CompletePNLCount: 1, MadeMoney: 1, KnownPNLBase: new(90.0), Cycles: []EdgeOptionCycle{{
		ID: "option-cycle_safe", Symbol: "SYN CALL", Direction: "long", OpenedAt: from, ClosedAt: now, ClosedBy: "trade", ExecutionCount: 2,
		RealizedPNLBase: new(90.0), PNLStatus: "complete", Grade: "made_money"}}}
	return EdgeResult{
		SchemaVersion: "canary-edge-v3", State: EdgeStateCurrent, AsOf: now, Window: "90d", HorizonSessions: 20,
		HorizonSelection: edgeTestSelection(false, 4, 4, 4),
		Account:          &EdgeAccountResult{BaseCurrency: "USD", RequestedFrom: from, ActualFrom: from, ActualTo: now, Definition: "defined"},
		ActionRollups: []EdgeActionRollup{{Action: "open", Horizons: []EdgeHorizonRollup{{Sessions: 20, SampleCount: 4, TotalBase: new(10.0), MedianBase: new(2.0),
			MarketContext: []EdgeMarketContextRollup{{Key: "spy", Label: "S&P 500 proxy (SPY)", Kind: "market_proxy", SampleCount: 4, MedianChangePct: new(1.0)}}}}}},
		MarketContext:        []EdgeMarketContextRollup{{Key: "spy", Label: "S&P 500 proxy (SPY)", Kind: "market_proxy", SampleCount: 4, MedianChangePct: new(1.0)}},
		MarketContextMissing: []string{"qqq", "dia", "vix"},
		Findings:             []EdgeFinding{{ChangeID: "change_a", Action: "open", Direction: "long", ExecutedAt: now, HorizonSessions: 20, DecisionNotionalBase: 1000, DecisionImpactBase: 10, DecisionImpactPct: 1}},
		Patterns: []EdgeDecisionPattern{{Action: "open", Direction: "long", EligibleChanges: 4, NotionalKnownCount: 4, KnownNotionalBase: new(4000.0), Horizons: horizons,
			Comparisons: []EdgeHorizonComparison{
				{EarlierSessions: 1, LaterSessions: 5, SampleCount: 4, EarlierTotalBase: new(10.0), LaterTotalBase: new(12.0), DifferenceBase: new(2.0), MedianDifferenceBase: new(1.0)},
				{EarlierSessions: 1, LaterSessions: 20}}}},
		ReviewAction: "open", ReviewDirection: "long", ReviewNote: "review the opening trades",
		ForwardTests: []EdgeForwardTest{{ID: "test-1", Title: "Title", Rule: "Rule", RuleHash: "rule_a"}},
		Options:      options,
		Coverage:     EdgeCoverage{TradeChanges: 5, EligibleChanges: 4, ScoredByHorizon: map[int]int{1: 4, 5: 4, 20: 4}, ReasonCounts: map[string]int{"no price": 1}},
		Change: &EdgeChangeDetail{ID: "change_a", Action: "open", Direction: "long", ExecutedAt: now, PositionAfter: 1, ForwardTests: []string{"test-1"},
			Scores: []EdgeHorizonScore{{Sessions: 20, HorizonClose: new(101.0), CloseSource: "daily_bar", DecisionNotionalBase: new(1000.0), DecisionImpactBase: new(10.0), DecisionImpactPct: new(1.0)}}},
		Method:      EdgeMethod{Metric: "Decision price impact", HeadlineSelection: "disclosed", FindingRanking: "disclosed", MaterialityGate: "disclosed", AutomaticHorizon: "disclosed", MarketContext: "disclosed", NoCausalClaim: true, NoPredictiveClaim: true, NotInvestmentAdvice: true},
		Fingerprint: "edge_safe", NotExecution: true,
	}
}

func TestEdgeResultReportsTheFirstBrokenRule(t *testing.T) {
	nan := math.NaN()
	type r = EdgeResult
	assertValidationOrder(t, edgeOrderFixture, ValidateEdgeResult, []validationDefect[r]{
		{"schema", func(v *r) { v.SchemaVersion = "v0" }, `invalid Edge schema version "v0"`},
		{"state", func(v *r) { v.State = "ready" }, `invalid Edge state "ready"`},
		{"window", func(v *r) { v.Window = "all" }, `invalid Edge window "all"`},
		{"horizon", func(v *r) { v.HorizonSessions = 10 }, "invalid Edge horizon 10"},
		{"selection", func(v *r) { v.HorizonSelection.Mode = "" }, "invalid Edge horizon selection mode"},
		{"execution", func(v *r) { v.NotExecution = false }, "edge result must be marked not_execution"},
		{"fingerprint", func(v *r) { v.Fingerprint = "raw" }, "invalid Edge fingerprint"},
		{"method", func(v *r) { v.Method.MarketContext = " " }, "published Edge result has an invalid method contract"},
		{"financing", func(v *r) { v.Account.Financing = &FinancingSummary{} }, "invalid financing summary"},
		{"account amount", func(v *r) { v.Account.ProfitLossBase = nan }, "invalid Edge account amount"},
		{"account period", func(v *r) { v.Account.Definition = "" }, "invalid Edge account period"},
		{"rollup action", func(v *r) { v.ActionRollups[0].Action = "hold" }, "invalid Edge action rollup"},
		{"rollup horizon", func(v *r) { v.ActionRollups[0].Horizons[0].Sessions = 2 }, "invalid Edge horizon rollup"},
		{"rollup presence", func(v *r) { v.ActionRollups[0].Horizons[0].MedianBase = nil }, "invalid Edge rollup amount presence"},
		{"rollup amount", func(v *r) { v.ActionRollups[0].Horizons[0].TotalBase = &nan }, "invalid Edge rollup amount"},
		{"rollup context", func(v *r) { v.ActionRollups[0].Horizons[0].MarketContext[0].Key = "dax" }, "invalid Edge market context rollup"},
		{"rollup context sample", func(v *r) { v.ActionRollups[0].Horizons[0].MarketContext[0].SampleCount = 5 }, "invalid Edge market context sample"},
		{"context", func(v *r) { v.MarketContext[0].MedianChangePoints = new(1.0) }, "invalid Edge proxy context rollup"},
		{"context sample", func(v *r) { v.MarketContext[0].SampleCount = 5 }, "invalid selected Edge market context sample"},
		{"context both present and missing", func(v *r) { v.MarketContextMissing[0] = "spy" }, "invalid missing Edge market context"},
		{"context undisclosed", func(v *r) { v.MarketContextMissing = v.MarketContextMissing[:1] }, "incomplete Edge market context disclosure"},
		{"finding", func(v *r) { v.Findings[0].DecisionNotionalBase = 0 }, "invalid Edge finding"},
		{"finding context", func(v *r) { v.Findings[0].MarketContext = make([]EdgeMarketContext, 1) }, "invalid Edge market context"},
		{"learning", func(v *r) { v.ProtectionState = "fresh" }, "invalid Edge protection state"},
		{"forward availability", func(v *r) { v.ForwardTestsUnavailable = "registry_unreadable" }, "invalid Edge forward-test availability"},
		{"forward test", func(v *r) { v.ForwardTests[0].RuleHash = "raw" }, "invalid Edge forward test"},
		{"forward state", func(v *r) { v.ForwardTests[0].State = "ready" }, "invalid Edge forward-test state"},
		{"change forward test", func(v *r) { v.Change.ForwardTests = []string{"test-2"} }, "unregistered forward test named on an Edge change"},
		{"session stamp", func(v *r) { v.Change.PriorSession = &EdgeSessionStamp{} }, "invalid Edge session stamp"},
		{"verdicts", func(v *r) { v.Verdicts.Recent = make([]EdgeTradeVerdict, MaxEdgeRecentVerdicts+1) }, "too many Edge recent verdicts"},
		{"change verdict", func(v *r) { v.Change.Verdict.Label = "helped" }, "invalid Edge change verdict"},
		{"change position", func(v *r) { v.Change.Position = &EdgeChangePosition{State: "flat"} }, "invalid Edge change position"},
		{"options", func(v *r) { v.Options.Coverage.EventEpisodes = -1 }, "invalid Edge option coverage"},
		{"coverage", func(v *r) { v.Coverage.TradeChanges = 3 }, "invalid Edge coverage counts"},
		{"scored coverage", func(v *r) { v.Coverage.ScoredByHorizon[1] = 6 }, "invalid Edge scored coverage"},
		{"reason coverage", func(v *r) { v.Coverage.ReasonCounts[""] = 1 }, "invalid Edge reason coverage"},
		{"setup", func(v *r) { v.Setup = &EdgeSetup{} }, "invalid Edge setup contract"},
		{"change", func(v *r) { v.Change.DeltaQuantity = nan }, "invalid Edge change detail"},
		{"change amount", func(v *r) { v.Change.Multiplier = &nan }, "invalid Edge change amount"},
		{"score", func(v *r) { v.Change.Scores[0].Sessions = 2 }, "invalid Edge change score"},
		{"score inputs", func(v *r) { v.Change.Scores[0].DecisionNotionalBase = new(0.0) }, "invalid Edge score ranking inputs"},
		{"close source", func(v *r) { v.Change.Scores[0].CloseSource = "guess" }, "invalid Edge score close source"},
		{"score amount", func(v *r) { v.Change.Scores[0].HorizonFX = &nan }, "invalid Edge score amount"},
		{"score context", func(v *r) { v.Change.Scores[0].MarketContext = make([]EdgeMarketContext, 1) }, "invalid Edge market context"},
		{"two details", func(v *r) { v.Option = &EdgeOptionDetail{} }, "edge result cannot carry change and option detail together"},
	})
	for want, spoil := range map[string]func(*r){
		"edge findings exceed contract maximum":      func(v *r) { v.Findings = make([]EdgeFinding, MaxEdgeFindings+1) },
		"current Edge result requires a fingerprint": func(v *r) { v.Fingerprint = "" },
		"unscored Edge change carries market context": func(v *r) {
			v.Change.Scores[0].DecisionImpactBase, v.Change.Scores[0].MarketContext = nil, make([]EdgeMarketContext, 1)
		},
		"financing attribution does not match Edge account period": func(v *r) {
			v.Account.Financing = &FinancingSummary{SchemaVersion: FinancingSchemaVersion, State: FinancingUnavailable, From: v.AsOf.AddDate(0, 0, -2), To: v.AsOf, ExpectedDays: 2,
				Fingerprint: "finance_" + strings.Repeat("a", 32), PNLReconciliation: "unproved", PaymentLinkage: "unavailable"}
		},
	} {
		v := edgeOrderFixture()
		spoil(&v)
		if err := ValidateEdgeResult(v); err == nil || err.Error() != want {
			t.Errorf("error = %v, want %q", err, want)
		}
	}
}

func TestEdgeSetupReportsTheFirstBrokenRule(t *testing.T) {
	type r = EdgeResult
	fixture := func() r {
		v := edgeOrderFixture()
		v.State = EdgeStateActionRequired
		v.Setup = &EdgeSetup{ManifestVersion: "v1", Steps: []string{"one", "two", "three"}, Sections: []EdgeSectionRequirement{{Key: "trades", Label: "Trades", Fields: []string{"price"}}}, MissingRequirements: []string{"trades", "trades.price"}}
		return v
	}
	assertValidationOrder(t, fixture, ValidateEdgeResult, []validationDefect[r]{
		{"steps", func(v *r) { v.Setup.Steps = nil }, "invalid Edge setup contract"},
		{"section", func(v *r) { v.Setup.Sections[0].Label = "" }, "invalid Edge setup section"},
		{"field", func(v *r) { v.Setup.Sections[0].Fields = []string{"price", "price"} }, "invalid Edge setup field"},
		{"requirement", func(v *r) { v.Setup.MissingRequirements = []string{"trades", "trades"} }, "invalid Edge missing query requirement"},
		{"change", func(v *r) { v.Change.ID = "raw" }, "invalid Edge change detail"},
	})
}

func TestEdgeLearningReportsTheFirstBrokenRule(t *testing.T) {
	nan := math.NaN()
	type r = EdgeResult
	defectSuffix := Defect(errors.New("")).Error()
	horizon := func(v *r) *EdgePatternHorizon { return &v.Patterns[0].Horizons[0] }
	cycle := func(v *r) *EdgeOptionCycle { return &v.Options.Cycles.Cycles[0] }
	assertValidationOrder(t, edgeOrderFixture, validateEdgeLearning, []validationDefect[r]{
		{"protection state", func(v *r) { v.ProtectionState = "fresh" }, "invalid Edge protection state"},
		{"protection context", func(v *r) { v.Change.ProtectionContext.ExecutionCount = -1 }, "invalid Edge protection counts"},
		{"pattern", func(v *r) { v.Patterns[0].NotionalKnownCount = 5 }, "invalid Edge decision pattern"},
		{"notional", func(v *r) { v.Patterns[0].KnownNotionalBase = &nan }, "invalid Edge notional evidence"},
		{"horizon", func(v *r) { horizon(v).Sessions = 2 }, "invalid Edge pattern horizon"},
		{"context", func(v *r) { horizon(v).MarketContext = make([]EdgeMarketContextRollup, 1) }, "invalid Edge market context rollup"},
		{"counts", func(v *r) { horizon(v).FlatCount = 1 }, "invalid Edge pattern counts"},
		{"amount presence", func(v *r) { horizon(v).TotalBase = nil }, "invalid Edge pattern amount presence"},
		{"amount", func(v *r) { horizon(v).MedianBase = &nan }, "invalid Edge pattern amount"},
		{"percentage", func(v *r) { horizon(v).LargestDateSharePct = new(101.0) }, "invalid Edge pattern percentage"},
		{"concentration", func(v *r) { horizon(v).DistinctDates = 5 }, "invalid Edge pattern concentration"},
		{"exclusion", func(v *r) { horizon(v).Exclusions["no price"] = -1 }, "invalid Edge exclusion count"},
		{"coverage", func(v *r) { horizon(v).Exclusions["not eligible"] = 1 }, "inconsistent Edge pattern coverage" + defectSuffix},
		{"month", func(v *r) { horizon(v).Months[0].Month = "July" }, "invalid Edge month"},
		{"month counts", func(v *r) { horizon(v).Months[0].SampleCount = 3 }, "inconsistent Edge month counts" + defectSuffix},
		{"comparison set", func(v *r) { v.Patterns[0].Horizons = v.Patterns[0].Horizons[:2] }, "incomplete Edge comparison set"},
		{"comparison", func(v *r) { v.Patterns[0].Comparisons[0].EarlierSessions = 5 }, "invalid Edge matched comparison"},
		{"comparison amount", func(v *r) { v.Patterns[0].Comparisons[0].MedianDifferenceBase = nil }, "invalid Edge matched amount"},
		{"paired difference", func(v *r) { v.Patterns[0].Comparisons[0].DifferenceBase = new(3.0) }, "inconsistent Edge paired difference" + defectSuffix},
		{"population", func(v *r) { v.Coverage.EligibleChanges = 3 }, "inconsistent Edge pattern population" + defectSuffix},
		{"review", func(v *r) { v.ReviewDirection = "short" }, "unknown Edge review pattern"},
		{"cycles", func(v *r) { v.Options.Cycles.CompletePNLCount = 2 }, "invalid Edge option cycles"},
		{"grades", func(v *r) { v.Options.Cycles.Flat = 1 }, "invalid Edge option cycle grades"},
		{"cycle grade", func(v *r) { cycle(v).GradeReason = "result_incomplete" }, "invalid Edge option cycle grade"},
		{"cycle", func(v *r) { cycle(v).ClosedBy = "guess" }, "invalid Edge option cycle"},
	})
	for _, tc := range []validationDefect[r]{
		{"protection date", func(v *r) { v.ProtectionState = "current" }, "missing Edge protection evidence date"},
		{"pattern bound", func(v *r) { v.Patterns = make([]EdgeDecisionPattern, 9) }, "too many Edge decision patterns"},
		{"notional coverage", func(v *r) { v.Patterns[0].NotionalKnownCount = 3 }, "incomplete notional reported as coverage"},
		{"loss graded as gain", func(v *r) { cycle(v).RealizedPNLBase = new(-1.0) }, "invalid Edge option cycle grade"},
		{"cycle state", func(v *r) {
			cycle(v).Grade, cycle(v).GradeReason, cycle(v).PNLStatus = "none", "result_incomplete", "guess"
		}, "invalid Edge cycle P/L state"},
		{"cycle presence", func(v *r) {
			cycle(v).Grade, cycle(v).GradeReason, cycle(v).PNLStatus = "none", "result_incomplete", "unavailable"
		}, "invalid Edge cycle P/L presence"},
	} {
		v := edgeOrderFixture()
		tc.spoil(&v)
		if err := validateEdgeLearning(v); err == nil || err.Error() != tc.want {
			t.Errorf("%s: error = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func fxOrderFixture() FXResult {
	r := FXResult{SchemaVersion: FXSchemaVersion, AsOf: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), BaseCurrency: "EUR", Through: "2026-01-02", State: "available", Method: "closing_native_book_v1",
		Days: []FXDay{
			{Day: "2026-01-01", PreviousDay: "2025-12-31", Contribution: new(0.0), ReconciliationResidual: new(0.0)},
			{Day: "2026-01-02", PreviousDay: "2026-01-01", Contribution: new(0.0), ReconciliationResidual: new(0.0)}}}
	for _, key := range []string{"day", "week", "month", "ytd"} {
		r.Periods = append(r.Periods, FXPeriod{Key: key, From: "2026-01-01", Through: r.Through, State: "no_exposure", Contribution: new(0.0), ExpectedDays: 2, ObservedDays: 2, MissingDays: []string{}})
	}
	return r
}

// spoilFXGap turns a certified period into one that discloses a missing day.
func spoilFXGap(p *FXPeriod) {
	p.State, p.Contribution, p.ObservedDays, p.MissingDays = "partial", nil, 1, []string{"2026-01-01"}
}

func TestFXResultReportsTheFirstBrokenRule(t *testing.T) {
	nan := math.NaN()
	type r = FXResult
	assertValidationOrder(t, fxOrderFixture, ValidateFXResult, []validationDefect[r]{
		{"envelope", func(v *r) { v.Method = "guess" }, "invalid FX envelope"},
		{"state", func(v *r) { v.State = "fresh" }, "invalid FX result state"},
		{"backfill", func(v *r) { v.Backfill.SnapshotDays = 1 }, "invalid FX backfill coverage"},
		{"cutoff", func(v *r) { v.Through = "today" }, "invalid FX cutoff"},
		{"day", func(v *r) { v.Days[0].Day = "someday" }, "invalid FX reporting days"},
		{"day amount", func(v *r) { v.Days[0].ReconciliationResidual = &nan }, "non-finite FX evidence"},
		{"day reason", func(v *r) { v.Days[0].Contribution = nil }, "missing FX evidence reason"},
		{"day opening", func(v *r) { v.Days[0].PreviousDay = "2026-01-01" }, "uncertified daily FX evidence"},
		{"selection", func(v *r) { v.Periods = v.Periods[:3] }, "invalid FX period selection"},
		{"key", func(v *r) { v.Periods[0].Key = "year" }, "invalid FX period key"},
		{"boundaries", func(v *r) { v.Periods[0].From = "2026-01-03" }, "invalid FX period boundaries"},
		{"coverage", func(v *r) { v.Periods[0].MissingDays = nil }, "invalid FX period coverage"},
		{"period state", func(v *r) { v.Periods[0].State = "fresh" }, "invalid FX period state"},
		{"period total", func(v *r) { v.Periods[0].Contribution = new(1.0) }, "FX total differs from daily evidence"},
		{"foreign", func(v *r) { v.Days[1].Foreign = true }, "foreign FX without exposure"},
		{"second period", func(v *r) { v.Periods[1].Key = "day" }, "invalid FX period key"},
	})
	for _, tc := range []validationDefect[r]{
		{"certified gap", func(v *r) { spoilFXGap(&v.Periods[0]); v.Periods[0].State = "available" }, "uncertified FX total"},
		{"partial total", func(v *r) { v.Periods[0].State = "partial" }, "incomplete FX total"},
		{"period amount", func(v *r) { v.Periods[0].Contribution = &nan }, "invalid FX total"},
		{"daily coverage", func(v *r) { spoilFXGap(&v.Periods[0]) }, "FX coverage differs from daily evidence"},
		{"nonzero", func(v *r) { v.Periods[0].Contribution = new(1e-9) }, "nonzero FX without exposure"},
		{"no periods", func(v *r) { v.Periods = []FXPeriod{} }, "FX state without periods"},
	} {
		v := fxOrderFixture()
		tc.spoil(&v)
		if err := ValidateFXResult(v); err == nil || err.Error() != tc.want {
			t.Errorf("%s: error = %v, want %q", tc.name, err, tc.want)
		}
	}
	v := fxOrderFixture()
	v.Days[0].Contribution, v.Days[0].Reason = nil, "no rates"
	for i := range v.Periods {
		spoilFXGap(&v.Periods[i])
	}
	if err := ValidateFXResult(v); err != nil {
		t.Fatalf("disclosed gap rejected: %v", err)
	}
	v.Periods[0].MissingDays = []string{"2026-01-02"}
	if err := ValidateFXResult(v); err == nil || err.Error() != "FX gaps differ from daily evidence" {
		t.Fatalf("misnamed gap: %v", err)
	}
}

func costsOrderFixture() ReportingCostsResult {
	at := time.Date(2026, 7, 1, 15, 0, 0, 0, time.UTC)
	total := func() []CostTotal {
		return []CostTotal{{Key: "2026-07", Fills: 2, Measured: 1, Unknown: 1, HalfSpreadBase: new(1.5), ByCurrency: []CostCurrencyAmount{{Currency: "USD", HalfSpreadBase: 1.5}}}}
	}
	return ReportingCostsResult{SchemaVersion: ReportingCostsSchemaVersion, AsOf: at, Month: "2026-07", BaseCurrency: "USD",
		Coverage: CostCoverage{Fills: 2, Quoted: 1, Unknown: 1, Ratio: new(.5)}, Observation: ExecutionObservation{Visibility: ExecutionVisibilityUnproven},
		ByMonth: total(), BySource: total(), ByClass: total(),
		Fills: []CostFill{
			{ExecID: "a", Source: FillQuoteSourceCanary, At: at, Status: CostFillMeasured, BaseCurrency: "USD", HalfSpread: new(1.5), HalfSpreadBase: new(1.5), FXRate: new(1.0), Quote: FillQuote{Status: FillQuoteQuoted, DataType: MarketDataLive, Mid: new(10.0)}},
			{ExecID: "b", Source: FillQuoteSourceBroker, At: at.Add(time.Minute), Status: CostFillUnknown, Reason: "no quote", Quote: FillQuote{Status: FillQuoteUnavailable}},
		}}
}

func TestReportingCostsResultReportsTheFirstBrokenRule(t *testing.T) {
	nan := math.NaN()
	type r = ReportingCostsResult
	assertValidationOrder(t, costsOrderFixture, ValidateReportingCostsResult, []validationDefect[r]{
		{"schema", func(v *r) { v.SchemaVersion = "" }, "invalid reporting costs schema contract"},
		{"month", func(v *r) { v.Month = "2026-13" }, "invalid reporting costs month"},
		{"lists", func(v *r) { v.BySource = nil }, "reporting costs lists must be present, possibly empty"},
		{"exec id", func(v *r) { v.Fills[0].ExecID = "" }, "reporting costs fill lacks an execution id"},
		{"source", func(v *r) { v.Fills[0].Source = "guess" }, "invalid reporting costs fill source"},
		{"fill money", func(v *r) { v.Fills[0].Quote.Last = &nan }, "reporting costs money must be finite"},
		{"live quote", func(v *r) { v.Fills[0].Quote.DataType = "delayed" }, "measured costs require an explicitly live quote"},
		{"fill base currency", func(v *r) { v.Fills[0].BaseCurrency = "" }, "converted cost lacks its base currency"},
		{"half-spread", func(v *r) { v.Fills[0].HalfSpread = nil }, "measured reporting costs fill lacks its mid or half-spread"},
		{"fx rate", func(v *r) { v.Fills[0].FXRate = nil }, "reporting costs base half-spread and FX rate disagree"},
		{"fill order", func(v *r) { v.Fills[1].At = v.Fills[0].At.Add(-time.Minute) }, "reporting costs fills must be ascending"},
		{"unknown reason", func(v *r) { v.Fills[1].Reason = "" }, "unknown reporting costs fill must carry a reason and no half-spread"},
		{"unavailable mid", func(v *r) { v.Fills[1].Quote.Mid = new(1.0) }, "unavailable reporting costs quote carries a mid"},
		{"coverage", func(v *r) { v.Coverage.Quoted = 2 }, "reporting costs coverage disagrees with its fills"},
		{"ratio", func(v *r) { v.Coverage.Ratio = nil }, "reporting costs coverage ratio must exist exactly when there are fills"},
		{"base currency", func(v *r) { v.BaseCurrency = "" }, "scalar cost total lacks an unambiguous base currency"},
		{"currency total", func(v *r) { v.ByMonth[0].ByCurrency[0].Currency = "" }, "invalid currency cost total"},
		{"scalar total", func(v *r) { v.ByMonth[0].HalfSpreadBase = new(2.0) }, "scalar cost total disagrees with currency totals"},
		{"total", func(v *r) { v.ByMonth[0].Unconverted = 2 }, "invalid reporting costs total"},
		{"later list", func(v *r) { v.ByClass[0].Key = "" }, "invalid reporting costs total"},
		{"visibility", func(v *r) { v.Observation.Visibility = "" }, "invalid reporting costs execution visibility"},
	})
	for _, tc := range []validationDefect[r]{
		{"fill status", func(v *r) { v.Fills[0].Status = "guess" }, "invalid reporting costs fill status"},
		{"quoted without mid", func(v *r) { v.Fills[1].Quote = FillQuote{Status: FillQuoteQuoted} }, "quoted reporting costs fill lacks a mid"},
		{"quote status", func(v *r) { v.Fills[1].Quote.Status = "guess" }, "invalid reporting costs quote status"},
		{"total money", func(v *r) { v.ByMonth[0].HalfSpreadBase, v.ByMonth[0].ByCurrency = &nan, nil }, "reporting costs total must be finite"},
	} {
		v := costsOrderFixture()
		tc.spoil(&v)
		if err := ValidateReportingCostsResult(v); err == nil || err.Error() != tc.want {
			t.Errorf("%s: error = %v, want %q", tc.name, err, tc.want)
		}
	}
}

func screenMarketRow(symbol string, checked time.Time) *LendingMarketRow {
	return &LendingMarketRow{Symbol: symbol, Status: "available", CheckedAt: checked, ValidUntil: checked.Add(time.Minute), Price: new(20.0), PriceAt: checked, PriceKind: "close",
		AvgDollarVolume20D: new(5e6), LiquidityAsOf: "2026-10-02", Contract: ContractParams{Symbol: symbol, ConID: 7, Currency: "USD", SecType: "STK"}}
}

func TestShortInterestScreenRejectsEachBrokenRule(t *testing.T) {
	type r = ShortInterestScreenResult
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	p, err := NormalizeShortInterestScreenParams(ShortInterestScreenParams{ListedOnly: true, MinPrice: 5, MinAvgDollarVolume20D: 1e6, MinDaysToCover: 2, MinAverageVolume: 5, Exclude: []string{"ZZZ"}})
	if err != nil {
		t.Fatal(err)
	}
	fixture := func() r {
		return r{Kind: "short_interest_screen", Status: "available", Source: "FINRA equity short interest", SourceURL: "https://cdn.finra.org/equity/otcmarket/biweekly/shrt20260915.csv", SettlementDate: "2026-09-15", FetchedAt: now, CheckedAt: now, Params: p, Total: 2, Matching: 1,
			Coverage: ShortInterestCoverage{Candidates: 1, Covered: 1, Complete: true},
			Rows:     []ShortInterestRow{{Symbol: "AAA", ShortInterestShares: 100, AverageDailyVolume: 10, DaysToCover: new(10.0), SettlementDate: "2026-09-15", FeeRate: new(3.0), FeeAsOf: now, MarketContext: screenMarketRow("AAA", now)}}}
	}
	if err := ValidateShortInterestScreenResult(fixture(), p); err != nil {
		t.Fatalf("valid screen rejected: %v", err)
	}
	for name, spoil := range map[string]func(*r){
		"kind":                  func(v *r) { v.Kind = "" },
		"url":                   func(v *r) { v.SourceURL = "https://example.test/short.csv" },
		"unavailable with rows": func(v *r) { v.Status = "unavailable" },
		"status":                func(v *r) { v.Status = "fresh" },
		"coverage":              func(v *r) { v.Coverage.Pending = 1 },
		"clocks":                func(v *r) { v.FetchedAt = now.Add(time.Minute) },
		"other settlement file": func(v *r) { v.SettlementDate = "2026-09-14"; v.Rows[0].SettlementDate = "2026-09-14" },
		"old fetch":             func(v *r) { v.FetchedAt = now.Add(-49 * time.Hour) },
		"symbol":                func(v *r) { v.Rows[0].Symbol = "$BAD"; v.Rows[0].MarketContext.Symbol = "$BAD" },
		"excluded":              func(v *r) { v.Rows[0].Symbol = "ZZZ"; v.Rows[0].MarketContext = screenMarketRow("ZZZ", now) },
		"unlisted":              func(v *r) { v.Rows[0].Market = "OTC" },
		"change":                func(v *r) { v.Rows[0].ChangePct = new(math.Inf(1)) },
		"fee clock":             func(v *r) { v.Rows[0].FeeAsOf = now.Add(-97 * time.Hour) },
		"days to cover filter":  func(v *r) { v.Rows[0].DaysToCover = nil },
		"market symbol":         func(v *r) { v.Rows[0].MarketContext = screenMarketRow("BBB", now) },
		"market expiry":         func(v *r) { v.Rows[0].MarketContext = screenMarketRow("AAA", now.Add(-time.Minute)) },
		"market row":            func(v *r) { v.Rows[0].MarketContext.PriceKind = "" },
		"price filter":          func(v *r) { v.Rows[0].MarketContext.Price = new(4.0) },
		"turnover filter":       func(v *r) { v.Rows[0].MarketContext.AvgDollarVolume20D = nil },
	} {
		v := fixture()
		spoil(&v)
		if err := ValidateShortInterestScreenResult(v, p); err == nil || err.Error() != "invalid short-interest evidence or scope" {
			t.Errorf("%s: %v", name, err)
		}
	}
	unfiltered, err := NormalizeShortInterestScreenParams(ShortInterestScreenParams{})
	if err != nil {
		t.Fatal(err)
	}
	implausible := fixture()
	implausible.Params, implausible.Rows[0].DaysToCover = unfiltered, new(.5)
	if ValidateShortInterestScreenResult(implausible, unfiltered) == nil {
		t.Fatal("days to cover below the source's floor accepted")
	}
	stale := fixture()
	stale.Status, stale.FetchedAt = "stale", now.Add(-49*time.Hour)
	if err := ValidateShortInterestScreenResult(stale, p); err != nil {
		t.Fatalf("disclosed stale file rejected: %v", err)
	}
	pending := r{Kind: "short_interest_screen", Status: "pending", Source: stale.Source, SourceURL: "https://www.finra.org/finra-data/browse-catalog/equity-short-interest/files", Params: p, Coverage: ShortInterestCoverage{Complete: true}}
	if err := ValidateShortInterestScreenResult(pending, p); err != nil {
		t.Fatalf("pending screen rejected: %v", err)
	}
}

func TestLendingScreenRejectsEachBrokenRule(t *testing.T) {
	type r = LendingScreenResult
	now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
	p, err := NormalizeLendingScreenParams(LendingScreenParams{MinRate: 10, MinPrice: 5, MinHighDates: 1, Exclude: []string{"ZZZ"}})
	if err != nil {
		t.Fatal(err)
	}
	fixture := func() r {
		v := r{Kind: "lending_screen", Status: "observed", Universe: "us_short_stock", Params: p, AsOf: now, ObservedAt: now, Total: 3, Usable: 2, Matching: 2,
			SourceHealth: SourceHealth{Status: SourceStatusOK, RefreshState: SourceRefreshCurrent}, Coverage: LendingScreenCoverage{Candidates: 2, Covered: 2, Complete: true}}
		for i, symbol := range []string{"AAA", "BBB"} {
			v.Rows = append(v.Rows, LendingScreenRow{Symbol: symbol, Currency: "USD", Status: BorrowFeeCoverageObserved, Source: BorrowFeeSourceBulkShortStock, DataType: BorrowFeeDataTypeBulkFeeRate, CoverageScope: BorrowFeeCoverageGlobal, ScaleStatus: BorrowFeeScalePercentAnnualized,
				PolicyEligible: true, AsOf: now, ObservedAt: now, FeeRate: new(30.0 - float64(i)), HighDates: 2, Market: screenMarketRow(symbol, now),
				History: []LendingFeeSample{{AsOf: now.AddDate(0, 0, -1), FeeRate: 20}, {AsOf: now, FeeRate: 30}}})
		}
		return v
	}
	if err := ValidateLendingScreenResult(fixture(), p); err != nil {
		t.Fatalf("valid screen rejected: %v", err)
	}
	for name, spoil := range map[string]func(*r){
		"scope":                 func(v *r) { v.Params.MinRate = 9 },
		"unavailable with rows": func(v *r) { v.Status = "unavailable" },
		"status":                func(v *r) { v.Status, v.Rows, v.Matching, v.Usable = "fresh", nil, 0, 0 },
		"clocks":                func(v *r) { v.ObservedAt = time.Time{} },
		"source health":         func(v *r) { v.SourceHealth.RefreshState = "" },
		"coverage":              func(v *r) { v.Coverage.Complete = false },
		"symbol":                func(v *r) { v.Rows[0].Symbol = "$BAD"; v.Rows[0].Market = screenMarketRow("$BAD", now) },
		"row identity":          func(v *r) { v.Rows[0].PolicyEligible = false },
		"rate below minimum":    func(v *r) { v.Rows[1].FeeRate = new(9.0) },
		"high dates":            func(v *r) { v.Rows[0].HighDates = 0 },
		"history bound":         func(v *r) { v.Rows[0].History = make([]LendingFeeSample, 8) },
		"history order":         func(v *r) { v.Rows[0].History[0].AsOf = now },
		"market symbol":         func(v *r) { v.Rows[0].Market = screenMarketRow("CCC", now) },
		"price filter":          func(v *r) { v.Rows[0].Market = nil },
		"order":                 func(v *r) { v.Rows[0], v.Rows[1] = v.Rows[1], v.Rows[0] },
	} {
		v := fixture()
		spoil(&v)
		if err := ValidateLendingScreenResult(v, p); err == nil || err.Error() != "invalid lending screen evidence or scope" {
			t.Errorf("%s: %v", name, err)
		}
	}
}
