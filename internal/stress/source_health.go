// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stress

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

type stressSourceIssue struct {
	Source string
	Status string
	Reason string
}

func stressSourceIssues(in StressInput, now time.Time) []stressSourceIssue {
	issues := []stressSourceIssue{}
	switch {
	case in.Account.AsOf.IsZero() && in.Account.NetLiquidation > 0:
		issues = append(issues, stressSourceIssue{Source: "account", Status: rpc.RegimeStatusUnavailable, Reason: "account snapshot timestamp missing"})
	case stressSourceStale(in.Account.AsOf, now):
		issues = append(issues, stressSourceIssue{Source: "account", Status: rpc.RegimeStatusStale, Reason: "account snapshot stale"})
	}
	switch {
	case in.Positions.AsOf.IsZero() && in.Account.NetLiquidation > 0:
		// A never-fetched positions snapshot against a real account is a
		// positions source problem, not a clean empty book: exposure built
		// from it is blind, so dependent signals must block and portfolio
		// fit must derive unknown instead of defaulting to low.
		issues = append(issues, stressSourceIssue{Source: "positions", Status: rpc.RegimeStatusUnavailable, Reason: "positions snapshot never fetched"})
	case stressSourceStale(in.Positions.AsOf, now):
		issues = append(issues, stressSourceIssue{Source: "positions", Status: rpc.RegimeStatusStale, Reason: "positions snapshot stale"})
	}
	if issue, ok := stressRegimeAuthorityIssue(in.Regime); ok {
		issues = append(issues, issue)
	}
	issues = append(issues, stressMarketEventSourceIssues(in.Positions, in.MarketEvents, now)...)
	return issues
}

func stressRegimeAuthorityIssue(regime rpc.RegimeSnapshotResult) (stressSourceIssue, bool) {
	if regime.AuthorityHealth == nil {
		return stressSourceIssue{}, false
	}
	health := regime.AuthorityHealth
	reason := "regime last-good authority " + string(health.Status)
	if health.FailureCode != rpc.RegimeAuthorityFailureNone {
		reason += " (" + string(health.FailureCode) + ")"
	}
	switch health.Status {
	case rpc.RegimeAuthorityFresh:
		return stressSourceIssue{}, false
	case rpc.RegimeAuthorityStale:
		return stressSourceIssue{Source: "regime", Status: rpc.RegimeStatusStale, Reason: reason}, true
	case rpc.RegimeAuthorityUnavailable:
		return stressSourceIssue{Source: "regime", Status: rpc.RegimeStatusUnavailable, Reason: reason}, true
	default:
		return stressSourceIssue{Source: "regime", Status: rpc.RegimeStatusUnavailable, Reason: "regime authority status invalid"}, true
	}
}

func stressMarketEventSourceIssues(pos rpc.PositionsResult, events rpc.MarketEventsResult, now time.Time) []stressSourceIssue {
	// The daemon requests market-event context only for held underlyings. A
	// clean empty book therefore needs no market-event source, but a held book
	// must never turn a missing snapshot into an implicit "no flags" answer.
	if symbols, _ := rpc.MarketEventScope(&pos); len(symbols) == 0 {
		return nil
	}
	if !stressHasMarketEventsInput(events) {
		return []stressSourceIssue{{
			Source: "market_events",
			Status: rpc.SourceStatusUnknown,
			Reason: "market-event snapshot missing for held underlyings",
		}}
	}

	shortStock := stressHasShortStockExposure(pos)
	issues := []stressSourceIssue{}
	issueBySource := map[string]int{}
	seen := map[string]bool{}
	umbrellaSeen := false
	addIssue := func(source, status, reason string) {
		source = stressMarketEventSourceName(source)
		if source == "" {
			source = "market_events"
		}
		if stressMarketEventBorrowSource(source) && !shortStock {
			return
		}
		status = stressMarketEventHealthStatus(status)
		if existing, ok := issueBySource[source]; ok {
			if stressMarketEventHealthRank(status) > stressMarketEventHealthRank(issues[existing].Status) {
				issues[existing].Status = status
				issues[existing].Reason = reason
			}
			return
		}
		issueBySource[source] = len(issues)
		issues = append(issues, stressSourceIssue{Source: source, Status: status, Reason: reason})
	}
	// The result timestamp is part of the decision contract. Child rows that
	// say OK cannot make a never-dated or stale aggregate current.
	switch {
	case events.AsOf.IsZero():
		addIssue("market_events", rpc.SourceStatusUnknown, "market-event snapshot timestamp missing")
	case stressSourceStale(events.AsOf, now):
		addIssue("market_events", rpc.SourceStatusStale, "market-event snapshot stale")
	}

	for _, health := range events.SourceHealth {
		source := stressMarketEventSourceName(health.Source)
		if source == "" {
			source = strings.ToLower(strings.TrimSpace(health.Source))
		}
		if source == "" {
			source = "market_events"
		}
		if stressMarketEventBorrowSource(source) && !shortStock {
			continue
		}
		seen[source] = true
		if source == "market_events" {
			umbrellaSeen = true
		}
		status := stressMarketEventHealthStatus(health.Status)
		if status == rpc.SourceStatusOK {
			switch {
			case health.AsOf.IsZero():
				status = rpc.SourceStatusUnknown
			case stressMarketEventHealthStale(health, now):
				status = rpc.SourceStatusStale
			}
		}
		if status != rpc.SourceStatusOK {
			addIssue(source, status, source+" source "+status)
		}
	}

	// Structured warnings are part of the source contract too. Do not trust an
	// apparently OK health row when the same result says that source failed.
	for _, warning := range events.WarningDetails {
		source := stressMarketEventSourceName(warning.Scope + " " + warning.Code)
		if source == "" {
			source = "market_events"
		}
		if stressMarketEventBorrowSource(source) && !shortStock {
			continue
		}
		status := rpc.SourceStatusDegraded
		if strings.Contains(strings.ToLower(warning.Code), "unavailable") {
			status = rpc.SourceStatusUnknown
		}
		addIssue(source, status, source+" source "+status)
	}

	// A detailed market-event result is expected to cover both official
	// sources. Borrow data becomes required only when short stock makes cover
	// friction relevant. An umbrella failure already represents all of them.
	if !umbrellaSeen {
		required := []string{"reg_sho_threshold", "trading_halts"}
		if shortStock {
			required = append(required, "borrow_inventory", "borrow_fee")
		}
		for _, source := range required {
			if !seen[source] {
				addIssue(source, rpc.SourceStatusUnknown, source+" source missing")
			}
		}
	}

	slices.SortStableFunc(issues, func(a, b stressSourceIssue) int {
		return strings.Compare(a.Source, b.Source)
	})
	return issues
}

func stressHasShortStockExposure(pos rpc.PositionsResult) bool {
	for _, stock := range pos.Stocks {
		if stock.IsStock() && stock.Quantity < 0 {
			return true
		}
	}
	for _, group := range pos.ByUnderlying {
		if group.Stock != nil && group.Stock.IsStock() && group.Stock.Quantity < 0 {
			return true
		}
	}
	return false
}

func stressMarketEventBorrowSource(source string) bool {
	source = strings.ToLower(strings.TrimSpace(source))
	return strings.Contains(source, "borrow_inventory") || strings.Contains(source, "borrow_fee")
}

func stressMarketEventSourceName(source string) string {
	source = strings.ToLower(strings.TrimSpace(source))
	switch {
	case strings.Contains(source, "borrow_inventory"):
		return "borrow_inventory"
	case strings.Contains(source, "borrow_fee"):
		return "borrow_fee"
	case strings.Contains(source, "reg_sho"):
		return "reg_sho_threshold"
	case strings.Contains(source, "halt"), strings.Contains(source, "luld"):
		return "trading_halts"
	case strings.Contains(source, "market_events"):
		return "market_events"
	default:
		return ""
	}
}

func stressMarketEventHealthStatus(status string) string {
	status = strings.ToLower(strings.TrimSpace(status))
	switch status {
	case rpc.SourceStatusOK,
		rpc.SourceStatusPartial,
		rpc.SourceStatusStale,
		rpc.SourceStatusUnknown,
		rpc.SourceStatusDegraded,
		rpc.RegimeStatusError,
		rpc.RegimeStatusUnavailable:
		return status
	case "":
		return rpc.SourceStatusUnknown
	default:
		return rpc.SourceStatusDegraded
	}
}

func stressMarketEventHealthRank(status string) int {
	switch stressMarketEventHealthStatus(status) {
	case rpc.RegimeStatusError:
		return 7
	case rpc.RegimeStatusUnavailable:
		return 6
	case rpc.SourceStatusUnknown:
		return 5
	case rpc.SourceStatusDegraded:
		return 4
	case rpc.SourceStatusPartial:
		return 3
	case rpc.SourceStatusStale:
		return 2
	case rpc.SourceStatusOK:
		return 0
	default:
		return 1
	}
}

func stressSourceStale(asOf, now time.Time) bool {
	return !asOf.IsZero() && rpc.SourceAgeSeconds(now, asOf) > stressSourceMaxAgeSeconds(now)
}

// stressMarketEventHealthStale honors the producer-authored per-source age
// contract. Daily official files must not be re-staled by Stress's generic
// 10/90-minute polling budget, while a due source at or beyond its own limit
// fails closed. AgeSeconds is authoritative because some fallbacks age the
// fetch attempt rather than the observation date. A typed not_due cadence
// takes precedence over wall-clock age, but never over an explicit non-OK
// status or a future timestamp.
func stressMarketEventHealthStale(health rpc.SourceHealth, now time.Time) bool {
	if health.AsOf.IsZero() || now.IsZero() {
		return false
	}
	if health.AsOf.After(now.Add(time.Minute)) || health.AgeSeconds < 0 {
		return true
	}
	if health.RefreshState == rpc.SourceRefreshNotDue {
		return false
	}
	if health.MaxAgeSeconds <= 0 {
		return stressSourceStale(health.AsOf, now)
	}
	return health.AgeSeconds >= health.MaxAgeSeconds
}

func stressApplySourceBlocks(signals []risk.Signal, issues []stressSourceIssue) []risk.Signal {
	if len(issues) == 0 {
		return signals
	}
	accountBlocked := stressSourceIssuePresent(issues, "account")
	positionsBlocked := stressSourceIssuePresent(issues, "positions")
	for i := range signals {
		if accountBlocked && stressSignalDependsOnAccount(signals[i].ID) {
			stressBlockSignal(&signals[i], "account", "requires fresh account snapshot")
		}
		if positionsBlocked && stressSignalDependsOnPositions(signals[i].ID) {
			stressBlockSignal(&signals[i], "positions", "requires fresh positions snapshot")
		}
	}
	return signals
}

func stressSourceIssuePresent(issues []stressSourceIssue, source string) bool {
	for _, issue := range issues {
		if issue.Source == source {
			return true
		}
	}
	return false
}

func stressSignalDependsOnAccount(id risk.SignalID) bool {
	switch id {
	case risk.SignalMarginCushionLow,
		risk.SignalLookAheadCushionLow,
		risk.SignalPortfolioPnLShock,
		risk.SignalGrossExposureHigh:
		return true
	default:
		return false
	}
}

func stressSignalDependsOnPositions(id risk.SignalID) bool {
	switch id {
	case risk.SignalNetDeltaHigh,
		risk.SignalGrossDeltaHigh,
		risk.SignalSingleNameExposureHigh,
		risk.SignalSingleNameDeltaHigh,
		risk.SignalHeldUnderlyingPnLShock,
		risk.SignalHeldOptionExpiryConcentration,
		risk.SignalHeldLiquidityDegraded,
		risk.SignalOptionGreeksDegraded,
		risk.SignalShortConvexityHigh:
		return true
	default:
		return false
	}
}

func stressBlockSignal(sig *risk.Signal, source, impact string) {
	if sig == nil {
		return
	}
	sig.BlockedBy = appendUniqueString(sig.BlockedBy, source)
	sig.Confidence = "medium-low"
	sig.ConfidenceImpact = impact
}

func appendUniqueString(values []string, value string) []string {
	value = strings.TrimSpace(value)
	if value == "" || slices.Contains(values, value) {
		return values
	}
	values = append(values, value)
	slices.Sort(values)
	return values
}

func stressSourceDataQualitySignals(issues []stressSourceIssue) []risk.Signal {
	if len(issues) == 0 {
		return nil
	}
	blockedBy := []string{}
	for _, issue := range issues {
		blockedBy = appendUniqueString(blockedBy, issue.Source)
	}
	observed := float64(len(blockedBy))
	return []risk.Signal{{
		ID:               risk.SignalRiskDataDegraded,
		Direction:        risk.DirectionDataQuality,
		Severity:         risk.SeverityWatch,
		Metric:           "degraded_sources",
		Observed:         &observed,
		Evidence:         "degraded sources: " + strings.Join(blockedBy, ","),
		Confidence:       "medium-low",
		ConfidenceImpact: "requires healthy decision sources before acting on dependent signals",
		BlockedBy:        blockedBy,
	}}
}

func signalSeverityRank(s risk.SignalSeverity) int {
	switch s {
	case risk.SeverityUrgent:
		return 3
	case risk.SeverityAct:
		return 2
	case risk.SeverityWatch:
		return 1
	default:
		return 0
	}
}

func severityRankAtLeast(got, want risk.SignalSeverity) bool {
	return signalSeverityRank(got) >= signalSeverityRank(want)
}

func stressPrimaryDrivers(signals []risk.Signal) []risk.SignalID {
	type rankedSignal struct {
		id   risk.SignalID
		rank int
	}
	ranked := []rankedSignal{}
	for _, s := range signals {
		if s.Direction == risk.DirectionDataQuality {
			continue
		}
		ranked = append(ranked, rankedSignal{id: s.ID, rank: signalSeverityRank(s.Severity)})
	}
	if len(ranked) == 0 {
		for _, s := range signals {
			ranked = append(ranked, rankedSignal{id: s.ID, rank: signalSeverityRank(s.Severity)})
		}
	}
	slices.SortStableFunc(ranked, func(a, b rankedSignal) int {
		return cmp.Compare(b.rank, a.rank)
	})
	out := []risk.SignalID{}
	seen := map[risk.SignalID]bool{}
	for _, s := range ranked {
		if seen[s.id] {
			continue
		}
		seen[s.id] = true
		out = append(out, s.id)
		if len(out) == 5 {
			break
		}
	}
	return out
}

func stressWarnings(m StressMarketSummary, r rpc.RegimeSnapshotResult, now time.Time) []string {
	var warnings []string
	detailWarnings, detailedClusters := stressRegimeWarningDetails(r.WarningDetails, stressMarketContextClusters(r, now))
	ambiguousClusters := stressClustersWithoutDetailedWarning(m.AmbiguousClusters, detailedClusters)
	partialClusters := stressClustersWithoutDetailedWarning(m.PartialClusters, detailedClusters)
	degradedClusters := stressClustersWithoutDetailedWarning(m.DegradedClusters, detailedClusters)
	staleClusters := stressClustersWithoutDetailedWarning(m.StaleClusters, detailedClusters)

	if len(ambiguousClusters) > 0 {
		warnings = append(warnings, "ambiguous clusters: "+stressClusterList(ambiguousClusters))
	}
	if len(partialClusters) > 0 {
		warnings = append(warnings, "partial clusters: "+stressClusterList(partialClusters))
	}
	if len(degradedClusters) > 0 {
		warnings = append(warnings, "degraded clusters: "+stressClusterList(degradedClusters))
	}
	if len(staleClusters) > 0 {
		warnings = append(warnings, "stale clusters: "+stressClusterList(staleClusters))
	}
	warnings = append(warnings, detailWarnings...)
	return warnings
}

func stressMarketEventWarnings(issues []stressSourceIssue) []string {
	warnings := []string{}
	for _, issue := range issues {
		if issue.Source == "account" || issue.Source == "positions" {
			continue
		}
		warnings = append(warnings, fmt.Sprintf("market-event source %s: %s", issue.Source, issue.Status))
	}
	return warnings
}

func stressRegimeWarningDetails(details []rpc.RegimeWarning, contextClusters map[string]bool) ([]string, map[string]bool) {
	lines := []string{}
	clusters := map[string]bool{}
	for _, w := range details {
		if stressRegimeWarningIsContext(w, contextClusters) {
			continue
		}
		line := stressWarningLine(w)
		if line == "" {
			continue
		}
		lines = append(lines, line)
		if cluster := stressRegimeWarningCluster(w); cluster != "" {
			clusters[cluster] = true
		}
	}
	return lines, clusters
}

func stressRegimeWarningIsContext(w rpc.RegimeWarning, contextClusters map[string]bool) bool {
	lower := strings.ToLower(strings.Join([]string{w.Code, w.Scope, w.Severity, w.Message, w.Impact, w.Action}, " "))
	if contextClusters["gamma"] && strings.Contains(lower, "gamma") &&
		(strings.Contains(lower, "context_only") || strings.Contains(lower, "context only") || strings.Contains(lower, "displayed as context")) {
		return true
	}
	if contextClusters["vol"] && strings.Contains(lower, "vix_term_structure") &&
		(strings.Contains(lower, "stale") || strings.Contains(lower, "no spot tick") || strings.Contains(lower, "calculation hours")) {
		return true
	}
	return false
}

func stressClustersWithoutDetailedWarning(clusters []string, detailed map[string]bool) []string {
	if len(clusters) == 0 || len(detailed) == 0 {
		return clusters
	}
	out := []string{}
	for _, cluster := range clusters {
		if detailed[cluster] {
			continue
		}
		out = append(out, cluster)
	}
	return out
}

func stressRegimeWarningCluster(w rpc.RegimeWarning) string {
	text := strings.ToLower(strings.TrimSpace(w.Scope + " " + w.Code))
	switch {
	case strings.Contains(text, "gamma"):
		return "gamma"
	case strings.Contains(text, "funding"):
		return "funding"
	case strings.Contains(text, "vix") || strings.Contains(text, "vvix") || strings.Contains(text, "vol_of_vol"):
		return "vol"
	case strings.Contains(text, "hyg") || strings.Contains(text, "credit") || strings.Contains(text, "oas"):
		return "credit"
	case strings.Contains(text, "usd") || strings.Contains(text, "jpy") || strings.Contains(text, "fx"):
		return "fx"
	case strings.Contains(text, "breadth"):
		return "breadth"
	default:
		return ""
	}
}

func stressSourceHealth(in StressInput, now time.Time, accountFP, positionsFP, regimeFP, marketEventsFP rpc.Fingerprint, inputHealth string, m StressMarketSummary) []rpc.SourceHealth {
	out := []rpc.SourceHealth{
		stressAccountSourceHealth(in.Account, now, accountFP),
		stressTimedSourceHealth("positions", in.Positions.AsOf, now, positionsFP, stressPositionsSourceStatus(in.Positions, now), stressPositionsSourceConfidence(in.Positions)),
		stressRegimeSourceHealth(in.Regime, now, regimeFP, stressInputHealthConfidence(inputHealth), m),
	}
	if symbols, _ := rpc.MarketEventScope(&in.Positions); stressHasMarketEventsInput(in.MarketEvents) || len(symbols) > 0 {
		out = append(out, stressMarketEventsSourceHealth(in.Positions, in.MarketEvents, now, marketEventsFP))
	}
	return out
}

func stressHasMarketEventsInput(events rpc.MarketEventsResult) bool {
	return events.Kind != "" ||
		!events.AsOf.IsZero() ||
		len(events.Symbols) > 0 ||
		len(events.Flags) > 0 ||
		len(events.BorrowFeeCoverage) > 0 ||
		len(events.SourceHealth) > 0 ||
		len(events.WarningDetails) > 0
}

func stressMarketEventsSourceHealth(pos rpc.PositionsResult, events rpc.MarketEventsResult, now time.Time, fp rpc.Fingerprint) rpc.SourceHealth {
	status := rpc.SourceStatusOK
	confidence := "medium"
	notes := []string{}
	if len(events.Flags) > 0 {
		notes = append(notes, fmt.Sprintf("%d active/recent market-event flags", len(events.Flags)))
	}
	issues := stressMarketEventSourceIssues(pos, events, now)
	for _, issue := range issues {
		if stressMarketEventHealthRank(issue.Status) > stressMarketEventHealthRank(status) {
			status = issue.Status
		}
		notes = append(notes, issue.Source+" "+issue.Status)
	}
	if len(issues) > 0 {
		confidence = "medium-low"
	}
	health := stressTimedSourceHealth("market_events", events.AsOf, now, fp, status, confidence)
	health.Notes = notes
	return health
}

func stressInputHealthConfidence(inputHealth string) string {
	switch inputHealth {
	case stressInputOK:
		return "high"
	case stressInputFailed:
		return "low"
	default:
		return "medium-low"
	}
}

func stressTimedSourceHealth(source string, asOf, now time.Time, fp rpc.Fingerprint, status, confidence string) rpc.SourceHealth {
	maxAge := stressSourceMaxAgeSeconds(now)
	age := rpc.SourceAgeSeconds(now, asOf)
	if !asOf.IsZero() && age > maxAge && status == rpc.RegimeStatusOK {
		status = rpc.RegimeStatusStale
	}
	if status == rpc.RegimeStatusStale && confidence == "high" {
		confidence = "medium"
	}
	return rpc.SourceHealth{
		Source:               source,
		Status:               status,
		AsOf:                 asOf,
		AgeSeconds:           age,
		MaxAgeSeconds:        maxAge,
		Confidence:           confidence,
		Fingerprint:          &fp,
		FingerprintStability: rpc.FingerprintStabilitySemanticBuckets,
	}
}

func stressRegimeSourceHealth(regime rpc.RegimeSnapshotResult, now time.Time, fp rpc.Fingerprint, dataConfidence string, m StressMarketSummary) rpc.SourceHealth {
	status := rpc.RegimeStatusOK
	notes := []string{}
	if len(m.StaleClusters) > 0 {
		notes = append(notes, "stale clusters: "+strings.Join(m.StaleClusters, ","))
	}
	if len(m.DegradedClusters) > 0 {
		notes = append(notes, "degraded clusters: "+strings.Join(m.DegradedClusters, ","))
	}
	if len(m.PartialClusters) > 0 || len(m.AmbiguousClusters) > 0 {
		notes = append(notes, stressAmbiguityEvidence(m))
	}
	switch {
	case len(m.PartialClusters) > 0 || len(m.AmbiguousClusters) > 0:
		status = "partial"
	case len(m.DegradedClusters) > 0:
		status = "degraded"
	case len(m.StaleClusters) > 0:
		status = rpc.RegimeStatusStale
	}
	if issue, ok := stressRegimeAuthorityIssue(regime); ok {
		if stressMarketEventHealthRank(issue.Status) > stressMarketEventHealthRank(status) {
			status = issue.Status
		}
		notes = append(notes, issue.Reason)
	}
	health := stressTimedSourceHealth("regime", regime.AsOf, now, fp, status, dataConfidence)
	health.Notes = notes
	// The cluster-inherited portion of this row's status is typed, not just
	// prose: consumers must not count this aggregate as an independent
	// failure next to the leaf clusters it names.
	health.DerivedFrom = stressUniqueClusters(m.StaleClusters, m.DegradedClusters, m.PartialClusters, m.AmbiguousClusters)
	return health
}

func stressAccountSourceHealth(acct rpc.AccountResult, now time.Time, fp rpc.Fingerprint) rpc.SourceHealth {
	health := stressTimedSourceHealth("account", acct.AsOf, now, fp, stressAccountSourceStatus(acct, now), stressAccountSourceConfidence(acct, now))
	failed, notDue := stressAccountDailyPnLState(acct, now)
	if notDue && health.Status == rpc.SourceStatusOK {
		health.RefreshState = rpc.SourceRefreshNotDue
		health.Notes = []string{"daily P&L is not due outside the US equity regular session"}
	} else if failed {
		note := "daily P&L feed has not recovered"
		if acct.DailyPnLObservation != nil && acct.DailyPnLObservation.SessionKey != "" {
			note += " for session " + acct.DailyPnLObservation.SessionKey
		}
		health.Notes = append(health.Notes, note)
	}
	return health
}

func stressAccountSourceStatus(acct rpc.AccountResult, now time.Time) string {
	if acct.NetLiquidation <= 0 {
		return "partial"
	}
	if acct.AsOf.IsZero() {
		return "partial"
	}
	if failed, _ := stressAccountDailyPnLState(acct, now); failed {
		if acct.DailyPnLObservation == nil {
			return "partial"
		}
		return rpc.SourceStatusDegraded
	}
	if rpc.SourceAgeSeconds(now, acct.AsOf) > stressSourceMaxAgeSeconds(now) {
		return rpc.RegimeStatusStale
	}
	return rpc.RegimeStatusOK
}

func stressAccountSourceConfidence(acct rpc.AccountResult, now time.Time) string {
	failed, _ := stressAccountDailyPnLState(acct, now)
	if acct.NetLiquidation <= 0 || acct.AsOf.IsZero() || failed {
		return "medium-low"
	}
	return "high"
}

func stressAccountDailyPnLFailed(acct rpc.AccountResult, now time.Time) bool {
	failed, _ := stressAccountDailyPnLState(acct, now)
	return failed
}

func stressAccountDailyPnLState(acct rpc.AccountResult, now time.Time) (failed, notDue bool) {
	if observation := acct.DailyPnLObservation; observation != nil {
		switch observation.Status {
		case rpc.DailyPnLObservationNotDue:
			return false, true
		case rpc.DailyPnLObservationMissing, rpc.DailyPnLObservationInvalid, rpc.DailyPnLObservationStale:
			return true, false
		case rpc.DailyPnLObservationOK:
			if acct.DailyPnL == nil || math.IsNaN(*acct.DailyPnL) || math.IsInf(*acct.DailyPnL, 0) {
				return true, false
			}
			return false, false
		default:
			return true, false
		}
	}
	if acct.DailyPnL == nil || math.IsNaN(*acct.DailyPnL) || math.IsInf(*acct.DailyPnL, 0) {
		if stressDailyPnLDue(now) {
			return true, false
		}
		return false, true
	}
	return false, false
}

// stressDailyPnLDue follows the same official US-equity session authority as
// the daemon's subscription repair. Calendar failures and dates outside the
// embedded coverage fail closed: a missing P&L remains required.
func stressDailyPnLDue(now time.Time) bool {
	session, err := marketcal.New().SessionAt(marketcal.MarketUSEquity, now)
	if err != nil || session.State == marketcal.StateUnknown {
		return true
	}
	return session.IsOpen
}

func stressPositionsSourceStatus(pos rpc.PositionsResult, now time.Time) string {
	if pos.AsOf.IsZero() {
		return "partial"
	}
	if rpc.SourceAgeSeconds(now, pos.AsOf) > stressSourceMaxAgeSeconds(now) {
		return rpc.RegimeStatusStale
	}
	return rpc.RegimeStatusOK
}

func stressPositionsSourceConfidence(pos rpc.PositionsResult) string {
	if pos.AsOf.IsZero() {
		return "medium-low"
	}
	return "high"
}

func stressSourceMaxAgeSeconds(now time.Time) int64 {
	switch rpc.ClassifySession(now) {
	case rpc.SessionPre, rpc.SessionRTH:
		return int64((10 * time.Minute).Seconds())
	default:
		return int64((90 * time.Minute).Seconds())
	}
}
