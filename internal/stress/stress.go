// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stress

import (
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

var stressPolicy = risk.DefaultPolicy()

const heldStressLimit = 5

// StressInput is the shared typed input contract defined by package rpc.
type StressInput = rpc.StressInput

// StressResult is the shared typed result contract defined by package rpc.
type StressResult = rpc.StressResult

// StressSourceAsOf carries the source timestamps used by an assessment.
type StressSourceAsOf = rpc.StressSourceAsOf

// StressSourceFingerprints carries semantic identities for source snapshots.
type StressSourceFingerprints = rpc.StressSourceFingerprints

// StressRow is one classified row in the assessment.
type StressRow = rpc.StressRow

// StressMarketIndicator is one market indicator exposed with its provenance.
type StressMarketIndicator = rpc.StressMarketIndicator

// StressPortfolioSummary is the redacted portfolio context used by Stress.
type StressPortfolioSummary = rpc.StressPortfolioSummary

// StressMarketSummary is the classified market context used by Stress.
type StressMarketSummary = rpc.StressMarketSummary

// ComputeStress evaluates one typed snapshot. A zero input clock uses the
// current time. Missing, stale, or incomplete sources remain explicit and do
// not become healthy zero values. The result is advisory and performs no broker
// writes.
func ComputeStress(in StressInput) StressResult {
	now := in.Now
	if now.IsZero() {
		now = time.Now()
	}
	return computeStress(in, now, stressSourceIssues(in, now))
}

// computeStress owns the one Stress decision implementation.
func computeStress(in StressInput, now time.Time, sourceIssues []stressSourceIssue) StressResult {
	accountFingerprint := rpc.BuildAccountFingerprint(&in.Account)
	positionsFingerprint := rpc.BuildPositionsFingerprint(&in.Positions, in.Account.NetLiquidation)
	regimeFingerprint := in.Regime.Fingerprint
	if regimeFingerprint.Key == "" {
		regimeFingerprint = rpc.BuildRegimeFingerprint(&in.Regime)
	}
	marketEventsFingerprint := stressRelevantMarketEventsFingerprint(in.Positions, in.MarketEvents)
	sourceAsOf := StressSourceAsOf{Account: in.Account.AsOf, Positions: in.Positions.AsOf, Regime: in.Regime.AsOf, MarketEvents: in.MarketEvents.AsOf}
	sourceFingerprints := StressSourceFingerprints{Account: &accountFingerprint, Positions: &positionsFingerprint, Regime: &regimeFingerprint}
	if marketEventsFingerprint.Key != "" {
		sourceFingerprints.MarketEvents = &marketEventsFingerprint
	}
	res := StressResult{
		AccountScope:       stressAccountScope(in.Account, in.Positions),
		AsOf:               now,
		SourceAsOf:         sourceAsOf,
		SourceFingerprints: sourceFingerprints,
		Policy:             stressPolicy.PolicyProfile(),
		PolicyProfile:      stressPolicy.PolicyProfile(),
		PolicyVersion:      stressPolicy.PolicyVersion(),
		PolicyFingerprint:  rpc.Fingerprint{Version: risk.StressPolicyFingerprintVersion, Key: stressPolicy.FingerprintKey()},
		Portfolio:          summarizeStressPortfolioWith(in, now),
		Market:             summarizeStressMarket(in.Regime, now),
		MarketIndicators:   stressMarketIndicators(in.Regime, now),
		NotExecution:       "Read-only stress snapshot; no orders are placed by Canary.",
	}
	rows := []StressRow{
		stressMarginRow(res.Portfolio),
		stressPnLShockRow(res.Portfolio),
		stressTapeShockRow(res.Portfolio, res.Market),
		stressMarketRow(res.Market),
		stressExposureRow(res.Portfolio, res.Market),
		stressConcentrationRow(res.Portfolio, res.Market),
		stressProtectionCoverageRow(res.Portfolio),
		heldStressRow(res.Portfolio, res.Market),
		stressOptionsRow(res.Portfolio, in.Positions, res.Market),
		stressDataQualityRow(res.Market, in.Regime),
	}
	if row, ok := stressRatesCreditRow(res.Portfolio); ok {
		rows = append(rows, row)
	}
	res.Signals = stressSignals(res.Portfolio, in.Positions, res.Market, in.Regime)
	res.Signals = stressApplySourceBlocks(res.Signals, sourceIssues)
	res.Signals = append(res.Signals, stressSourceDataQualitySignals(sourceIssues)...)
	res.MarketConfirmation = stressMarketConfirmation(res.Market)
	res.PortfolioFit = stressPortfolioFit(res.Portfolio, res.Signals)
	res.PortfolioAlertRelevant = new(stressPortfolioAlertRelevant(&res))
	res.InputHealth = stressInputHealth(in, res.Market, sourceIssues, now)
	res.Direction, res.Severity = stressDecisionState(res.MarketConfirmation, res.PortfolioFit, res.InputHealth, res.Market, res.Signals)
	res.Action = stressAction(res.Direction, res.Severity, res.MarketConfirmation, res.PortfolioFit, res.InputHealth)
	res.PlannerModeHint = stressPlannerModeFromAction(res.Action)
	res.PlannerReadiness = stressPlannerReadinessFromAction(res.Action, res.Severity, res.InputHealth)
	res.PrimaryDrivers = stressPrimaryDrivers(res.Signals)
	res.Summary = stressDecisionSummary(res)
	overall := stressOverallRow(res.Direction, res.Severity, res.Summary, res.Market, res.Portfolio)
	res.Rows = append([]StressRow{overall}, rows...)
	res.Warnings = stressWarnings(res.Market, in.Regime, now)
	res.Warnings = append(res.Warnings, stressMarketEventWarnings(sourceIssues)...)
	res.SourceHealth = stressSourceHealth(in, now, accountFingerprint, positionsFingerprint, regimeFingerprint, marketEventsFingerprint, res.InputHealth, res.Market)
	res.Fingerprint = rpc.BuildStressFingerprint(&res)
	return res
}

// stressAccountScope requires both observed sources to agree. Retained rows,
// legacy payload IDs, and configured accounts cannot establish this binding.
func stressAccountScope(account rpc.AccountResult, positions rpc.PositionsResult) *rpc.AccountDataScope {
	a, p := account.Authority, positions.Authority
	if a == nil || p == nil || a.Scope != p.Scope {
		return nil
	}
	for _, authority := range []*rpc.AccountDataAuthority{a, p} {
		if authority.Availability != rpc.AccountDataAvailable || authority.Freshness != rpc.AccountDataFreshnessCurrent || authority.Reason != "" || authority.AsOf.IsZero() {
			return nil
		}
	}
	if (a.Source != rpc.AccountDataSourceAccountSummaryRequest && a.Source != rpc.AccountDataSourceAccountUpdatesCache) || p.Source != rpc.AccountDataSourcePortfolioStream {
		return nil
	}
	scope := a.Scope
	if scope.AccountID == "" || strings.TrimSpace(scope.AccountID) != scope.AccountID || strings.EqualFold(scope.AccountID, "All") || strings.ContainsAny(scope.AccountID, ", \t\r\n") {
		return nil
	}
	if scope.AccountMode != rpc.AccountModePaper && scope.AccountMode != rpc.AccountModeLive {
		return nil
	}
	if account.AccountID != scope.AccountID || positions.AccountID != scope.AccountID || account.AsOf.IsZero() || positions.AsOf.IsZero() {
		return nil
	}
	return &scope
}

// stressRelevantMarketEventsFingerprint applies the same exposure boundary as
// stressMarketEventSourceIssues before market-event health enters alert
// identity. The diagnostic snapshot remains portfolio-neutral, while a borrow
// outage on an all-long book cannot churn Stress or established delivery
// fingerprints. Active flags are retained: only irrelevant borrow source
// health is removed.
func stressRelevantMarketEventsFingerprint(pos rpc.PositionsResult, events rpc.MarketEventsResult) rpc.Fingerprint {
	if !stressHasMarketEventsInput(events) {
		return rpc.Fingerprint{}
	}
	if stressHasShortStockExposure(pos) {
		if events.Fingerprint.Key != "" {
			return events.Fingerprint
		}
		return rpc.BuildMarketEventsFingerprint(&events)
	}
	filtered := stressRelevantMarketEvents(pos, events)
	filtered.Fingerprint = rpc.Fingerprint{}
	return rpc.BuildMarketEventsFingerprint(&filtered)
}

func stressRelevantMarketEvents(pos rpc.PositionsResult, events rpc.MarketEventsResult) rpc.MarketEventsResult {
	if stressHasShortStockExposure(pos) {
		return events
	}
	filtered := events
	filtered.BorrowFeeCoverage = nil
	filtered.SourceHealth = slices.DeleteFunc(slices.Clone(events.SourceHealth), func(health rpc.SourceHealth) bool {
		return stressMarketEventBorrowSource(stressMarketEventSourceName(health.Source))
	})
	filtered.WarningDetails = slices.DeleteFunc(slices.Clone(events.WarningDetails), func(warning rpc.DataWarning) bool {
		return stressMarketEventBorrowSource(stressMarketEventSourceName(warning.Scope + " " + warning.Code))
	})
	return filtered
}

// summarizeStressPortfolioWith summarizes the book and attaches the
// Rulebook's readings the stress read uses: rule 1 and rule 16 for the
// concentration row, rule 15 for net exposure and rule 19 for margin
// headroom. The net figure is rule 15's measure (amendment 16) and the
// cushion figure rule 19's (amendment 19); the stress read computes neither.
