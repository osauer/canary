// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stress

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
)

func stressWarningLine(w rpc.RegimeWarning) string {
	scope := strings.TrimSpace(w.Scope)
	if scope == "" {
		scope = strings.TrimSpace(w.Code)
	}
	if scope == "" {
		return ""
	}
	msg := strings.TrimSpace(w.Message)
	if msg == "" {
		msg = strings.TrimSpace(w.Impact)
	}
	noisy := strings.Contains(msg, "http://") || strings.Contains(msg, "https://") ||
		strings.Contains(msg, "context deadline exceeded") || strings.Contains(msg, "HTTP ")
	if noisy {
		switch {
		case strings.TrimSpace(w.Impact) != "":
			msg = strings.TrimSpace(w.Impact)
		case strings.TrimSpace(w.Action) != "":
			msg = strings.TrimSpace(w.Action)
		case strings.TrimSpace(w.Code) != "":
			msg = strings.TrimSpace(w.Code)
		default:
			msg = "source unavailable"
		}
	}
	if msg == "" {
		return ""
	}
	if !strings.Contains(msg, " row is unranked;") {
		msg = strings.Replace(msg, " is unranked;", " row is unranked;", 1)
	}
	return fmt.Sprintf("%s: %s", scope, msg)
}

// stressMarketEvidence renders only the cluster facts that carry information:
// zero-count buckets never render, and the reporting fraction appears only
// while coverage is incomplete.
func stressMarketEvidence(m StressMarketSummary) string {
	parts := []string{}
	if m.RedClusters > 0 {
		parts = append(parts, fmt.Sprintf("%d red (%s)", m.RedClusters, stressClusterList(m.RedClusterNames)))
	}
	if m.YellowClusters > 0 {
		parts = append(parts, fmt.Sprintf("%d yellow (%s)", m.YellowClusters, stressClusterList(m.YellowClusterNames)))
	}
	if len(parts) == 0 {
		parts = append(parts, "no stressed clusters")
	}
	if waiting := stressUnconfirmed(m, stressSignalCluster, rpc.StressSignalWitness, rpc.StressSignalWaiting); len(waiting) > 0 {
		// Cluster keys in their sorted order, as this clause always read.
		slices.Sort(waiting)
		parts = append(parts, "red but unconfirmed: "+stressClusterList(waiting))
	}
	parts = append(parts, stressUnconfirmed(m, stressSignalName, rpc.StressSignalWidening)...)
	if context := stressUnconfirmed(m, stressSignalName, rpc.StressSignalContext); len(context) > 0 {
		parts = append(parts, stressContextClause()+": "+stressClusterList(context))
	}
	total := m.RankedClusters + m.UnrankedClusters
	if m.RankedClusters < total {
		parts = append(parts, fmt.Sprintf("%d of %d clusters reporting", m.RankedClusters, total))
	}
	return strings.Join(parts, "; ")
}

// Trigger levels render next to the observed numbers so a reading can be
// judged as near-miss or comfortable without opening the policy.
func stressTapeEvidence(m StressMarketSummary) string {
	parts := []string{}
	if m.SPYChangePct != nil {
		spy := fmt.Sprintf("SPY %+.2f%% (drop trigger %.1f%%)", *m.SPYChangePct, stressPolicy.SPYDropPct)
		if m.SPYChangeNotCurrent {
			spy += ", print not current"
		}
		parts = append(parts, spy)
	} else {
		parts = append(parts, "SPY change unavailable")
	}
	if m.VIXChangePct != nil {
		parts = append(parts, fmt.Sprintf("VIX %+.2f%% (spike trigger %+.0f%%)", *m.VIXChangePct, stressPolicy.VIXSpikePct))
	} else {
		parts = append(parts, "VIX change unavailable")
	}
	if m.TapeSessionState == rpc.TapeSessionClosedDate {
		closed := "market closed"
		if m.TapeSessionReason != "" {
			closed += " (" + m.TapeSessionReason + ")"
		}
		parts = append(parts, closed+" — frozen last-session prints")
	}
	return strings.Join(parts, "; ")
}

// stressTapeSession delegates to the shared rpc.TapeSessionFor policy copy —
// the regime lifecycle keys its closed-date tape gating on the same
// classification, and two hand-maintained calendars would drift.
func stressTapeSession(now time.Time) (state, reason string, nextOpen *time.Time) {
	return rpc.TapeSessionFor(now)
}

// stressTapeConfirmable reports whether direct SPY/VIX day-change prints may
// carry severity or confirm stress right now.
func stressTapeConfirmable(m StressMarketSummary) bool {
	return m.TapeSessionState != rpc.TapeSessionClosedDate
}

func stressTapeDemotedGuidance(m StressMarketSummary) string {
	msg := "Frozen last-session tape shock on a closed market date"
	if m.TapeSessionReason != "" {
		msg += " (" + m.TapeSessionReason + ")"
	}
	msg += "; confirm at next open"
	if m.TapeNextOpen != nil {
		msg += " " + m.TapeNextOpen.Format("Mon 15:04 MST")
	}
	return msg + "."
}

func confirmedTapeStress(m StressMarketSummary) bool {
	if !stressTapeConfirmable(m) {
		// Frozen prints cannot confirm; only the cluster-side carry-unwind
		// arm (fx red + breadth) may still fire.
		return stressFastCarryUnwind(m)
	}
	spyDrop := pctAtMost(stressSPYMove(m), stressPolicy.SPYDropPct)
	spyHardDrop := pctAtMost(stressSPYMove(m), stressPolicy.SPYHardDropPct)
	vixSpike := pctAtLeast(m.VIXChangePct, stressPolicy.VIXSpikePct)
	vixHardSpike := pctAtLeast(m.VIXChangePct, stressPolicy.VIXHardSpikePct)
	return (spyHardDrop && (vixSpike || m.EligibleRedClusters >= 1)) ||
		(vixHardSpike && (spyDrop || m.EligibleRedClusters >= 1)) ||
		(spyDrop && vixSpike && m.EligibleRedClusters >= 1) ||
		stressFastCarryUnwind(m)
}

func stressFastCarryUnwind(m StressMarketSummary) bool {
	// The confirmed FX band: the yen is a co-sign, red there only while a
	// stress witness stands.
	if !slices.Contains(m.RedClusterNames, "fx") {
		return false
	}
	tapeConfirms := stressTapeConfirmable(m) &&
		(pctAtMost(stressSPYMove(m), stressPolicy.SPYDropPct) ||
			pctAtLeast(m.VIXChangePct, stressPolicy.VIXSpikePct))
	return tapeConfirms ||
		slices.Contains(m.YellowClusterNames, "breadth") ||
		slices.Contains(m.RedClusterNames, "breadth")
}

func pctAtMost(v *float64, threshold float64) bool {
	return v != nil && *v <= threshold
}

func pctAtLeast(v *float64, threshold float64) bool {
	return v != nil && *v >= threshold
}

func stressAmbiguityEvidence(m StressMarketSummary) string {
	parts := []string{stressMarketEvidence(m)}
	if len(m.StaleClusters) > 0 {
		parts = append(parts, "stale "+stressClusterList(m.StaleClusters))
	}
	if len(m.AmbiguousClusters) > 0 {
		parts = append(parts, "ambiguous "+stressClusterList(m.AmbiguousClusters))
	}
	if len(m.PartialClusters) > 0 {
		parts = append(parts, "partial "+stressClusterList(m.PartialClusters))
	}
	if len(m.DegradedClusters) > 0 {
		parts = append(parts, "degraded "+stressClusterList(m.DegradedClusters))
	}
	if len(m.ComputingClusters) > 0 {
		parts = append(parts, "computing "+stressClusterList(m.ComputingClusters))
	}
	return strings.Join(parts, "; ")
}

func stressPortfolioEvidence(p StressPortfolioSummary) string {
	net := "net exposure unavailable"
	if stressNetExposureMeasured(p.NetExposure) {
		net = stressNetExposureReading(p.NetExposure)
	}
	out := fmt.Sprintf("%s, gross %.0f%% NLV, %s, gross delta %.0f%% NLV",
		stressMarginHeadroomSummary(p.MarginHeadroom), derefPct(p.GrossExposurePctNLV), net, derefPct(p.GrossDeltaPctNLV))
	if p.ProtectionCoverage != nil {
		out += ", protection " + formatProtectionCoverageEvidence(p.ProtectionCoverage)
	}
	if len(p.HeldStress) > 0 {
		out += ", held stress " + heldStressNames(p.HeldStress, 2)
	}
	return out
}

func formatProtectionCoverageEvidence(c *rpc.ProtectionCoverageSummary) string {
	if c == nil {
		return "coverage unavailable"
	}
	parts := []string{nonEmpty(c.Status, "unknown")}
	if c.UnprotectedNotionalBase != nil && *c.UnprotectedNotionalBase != 0 {
		parts = append(parts, "unprotected "+formatMoneyCcy(*c.UnprotectedNotionalBase, c.UnprotectedNotionalBaseCurrency))
	}
	if c.Counts.Unprotected > 0 {
		parts = append(parts, fmt.Sprintf("%d unprotected", c.Counts.Unprotected))
	}
	if c.Counts.Partial > 0 {
		parts = append(parts, fmt.Sprintf("%d partial", c.Counts.Partial))
	}
	if c.Counts.OrphanedOrder > 0 {
		parts = append(parts, fmt.Sprintf("%d orphaned", c.Counts.OrphanedOrder))
	}
	if c.Counts.ReconcileRequired > 0 {
		parts = append(parts, fmt.Sprintf("%d reconcile-required", c.Counts.ReconcileRequired))
	}
	if len(c.LargestUnprotected) > 0 {
		names := make([]string, 0, min(len(c.LargestUnprotected), 3))
		for _, row := range c.LargestUnprotected {
			if row.Underlying != "" {
				names = append(names, row.Underlying)
			}
			if len(names) == 3 {
				break
			}
		}
		if len(names) > 0 {
			parts = append(parts, "largest "+strings.Join(names, ","))
		}
	}
	return strings.Join(parts, "; ")
}

// FormatProtectionCoverageEvidence formats the current protection coverage
// for the CLI without exporting Stress's internal evaluation machinery.
func FormatProtectionCoverageEvidence(c *rpc.ProtectionCoverageSummary) string {
	return formatProtectionCoverageEvidence(c)
}

// largestUnprotectedPhrase names the single largest unprotected position and
// its uncovered amount ("MSFT € 12,345.67") for row guidance. The daemon
// orders LargestUnprotected by uncovered notional; a row without a valued
// notional still contributes its name. Empty when the daemon filled nothing.
func largestUnprotectedPhrase(c *rpc.ProtectionCoverageSummary) string {
	if c == nil {
		return ""
	}
	for _, row := range c.LargestUnprotected {
		if row.Underlying == "" {
			continue
		}
		if row.UnprotectedNotionalBase != nil && *row.UnprotectedNotionalBase != 0 {
			ccy := row.UnprotectedNotionalBaseCurrency
			if ccy == "" {
				ccy = c.UnprotectedNotionalBaseCurrency
			}
			return row.Underlying + " " + formatMoneyCcy(*row.UnprotectedNotionalBase, ccy)
		}
		return row.Underlying
	}
	return ""
}

// stressClusterStaleNotDue reports whether every stale row in a cluster
// declares typed freshness class not_due: the source's publication window is
// closed, so no newer observation can exist and the staleness is a schedule
// gap, not broken market data. The row status itself stays stale and remains
// confirmation-ineligible (the prior-evening-gamma protection);
// this only keeps a closed publication window from paging the desk as a data
// issue. A stale row without the typed class keeps the cluster stale.
func stressClusterStaleNotDue(statuses []string, meta []rpc.RegimeIndicatorMeta) bool {
	if len(statuses) != len(meta) {
		return false
	}
	sawStale := false
	for i, status := range statuses {
		if status != rpc.RegimeStatusStale {
			continue
		}
		sawStale = true
		if meta[i].Freshness == nil || meta[i].Freshness.Class != rpc.RegimeFreshnessNotDue {
			return false
		}
	}
	return sawStale
}

func stressHasMarketDataIssue(m StressMarketSummary) bool {
	return len(m.AmbiguousClusters) > 0 ||
		len(m.PartialClusters) > 0 ||
		len(m.DegradedClusters) > 0 ||
		len(m.ComputingClusters) > 0 ||
		len(m.StaleClusters) > 0
}

// stressMarginHeadroomSummary is the overall row's short margin clause: rule
// 19's figure when it measured one.
func stressMarginHeadroomSummary(h *rpc.StressMarginHeadroom) string {
	if !stressMarginHeadroomMeasured(h) {
		return "margin headroom unavailable"
	}
	return fmt.Sprintf("margin headroom %.0f%% NLV", *h.PctNLV)
}

func stressConcentrationEvidence(p StressPortfolioSummary) string {
	c := p.Concentration
	if c == nil {
		return "Rulebook concentration unavailable"
	}
	parts := []string{}
	if c.LossPctNLV != nil {
		bound := ""
		if c.LossIsLowerBound {
			bound = "≥ "
		}
		parts = append(parts, fmt.Sprintf("%s worst-case loss %s%.1f%% NLV (Rulebook watch %s%%, cap %s%%)", nonEmptyStressText(c.Issuer, "largest issuer"), bound, *c.LossPctNLV, stressLimitText(c.WatchPct), stressLimitText(c.ActPct)))
	}
	if c.DeltaPctNLV != nil {
		parts = append(parts, fmt.Sprintf("%s delta %.1f%% NLV (Rulebook delta-swing watch %s%%)", nonEmptyStressText(c.DeltaIssuer, "largest issuer"), *c.DeltaPctNLV, stressLimitText(c.DeltaWatchPct)))
	}
	if len(parts) == 0 {
		return "Rulebook concentration: " + nonEmptyStressText(c.Status, "unknown")
	}
	return strings.Join(parts, "; ")
}

func heldStressEvidence(stresses []rpc.HeldStress) string {
	if len(stresses) == 0 {
		return "no material held-name stress"
	}
	parts := []string{}
	for _, stress := range stresses {
		items := []string{}
		if stress.DailyPnLPctNLV != nil && *stress.DailyPnLPctNLV <= -stressPolicy.HeldUnderlyingPnLWatchPct {
			items = append(items, fmt.Sprintf("daily P&L %+.1f%% NLV", *stress.DailyPnLPctNLV))
		}
		if stress.NearExpiryDeltaPctNLV != nil && *stress.NearExpiryDeltaPctNLV >= stressPolicy.HeldOptionDeltaWatchPct {
			text := fmt.Sprintf("near-expiry delta %.0f%% NLV", *stress.NearExpiryDeltaPctNLV)
			if stress.NearExpiryMinDTE != nil {
				text += fmt.Sprintf(" at %d DTE", *stress.NearExpiryMinDTE)
			}
			items = append(items, text)
		}
		if len(stress.LiquidityFlags) > 0 {
			items = append(items, "liquidity "+strings.Join(stress.LiquidityFlags, ","))
		}
		if len(items) == 0 {
			items = append(items, strings.Join(stress.MaterialReasons, ","))
		}
		parts = append(parts, stress.Underlying+" "+strings.Join(items, "; "))
		if len(parts) == 3 {
			break
		}
	}
	if len(stresses) > len(parts) {
		parts = append(parts, fmt.Sprintf("+%d more", len(stresses)-len(parts)))
	}
	return strings.Join(parts, "; ")
}

func heldStressNames(stresses []rpc.HeldStress, limit int) string {
	if limit <= 0 {
		limit = len(stresses)
	}
	names := []string{}
	for _, stress := range stresses {
		if stress.Underlying == "" {
			continue
		}
		names = append(names, stress.Underlying)
		if len(names) == limit {
			break
		}
	}
	if len(names) == 0 {
		return "none"
	}
	out := strings.Join(names, ",")
	if len(stresses) > len(names) {
		out += fmt.Sprintf("+%d", len(stresses)-len(names))
	}
	return out
}

func derefPct(v *float64) float64 {
	if v == nil {
		return 0
	}
	return *v
}

func humanList(value string) string {
	clean := []string{}
	for part := range strings.SplitSeq(value, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		clean = append(clean, stressClusterDisplayName(part))
	}
	if len(clean) == 0 {
		return strings.TrimSpace(value)
	}
	if len(clean) == 1 {
		return clean[0]
	}
	if len(clean) == 2 {
		return clean[0] + " and " + clean[1]
	}
	return strings.Join(clean[:len(clean)-1], ", ") + ", and " + clean[len(clean)-1]
}

func stressClusterList(clusters []string) string {
	return humanList(strings.Join(clusters, ","))
}

func stressClusterDisplayName(cluster string) string {
	switch strings.ToLower(strings.TrimSpace(cluster)) {
	case "fx":
		return "FX"
	default:
		return strings.TrimSpace(cluster)
	}
}

func nonEmpty(s, fallback string) string {
	if strings.TrimSpace(s) == "" {
		return fallback
	}
	return s
}

func formatMoneyCcy(v float64, ccy string) string {
	prefix := MoneyPrefix(ccy)
	if v == 0 {
		return prefix + "        —"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	s := strconv.FormatFloat(v, 'f', rpc.CurrencyDecimals(ccy), 64)
	intPart, frac, _ := strings.Cut(s, ".")
	if frac != "" {
		frac = "." + frac
	}
	out := prefix + groupThousands(intPart) + frac
	if neg {
		return "-" + out
	}
	return out
}

// MoneyPrefix returns what stands before an amount in currency ccy: the symbol
// for the handful that have a common one, the ISO code for the rest, the
// dollar sign when ccy is empty. It always ends in a space.
func MoneyPrefix(ccy string) string {
	switch strings.ToUpper(strings.TrimSpace(ccy)) {
	case "", "USD":
		return "$ "
	case "EUR":
		return "€ "
	case "GBP":
		return "£ "
	case "JPY":
		return "¥ "
	default:
		return strings.ToUpper(strings.TrimSpace(ccy)) + " "
	}
}

func groupThousands(s string) string {
	n := len(s)
	if n <= 3 {
		return s
	}
	var out strings.Builder
	for i, r := range s {
		if i > 0 && (n-i)%3 == 0 {
			out.WriteString(",")
		}
		out.WriteRune(r)
	}
	return out.String()
}

// stressRatesCreditRow states the held bonds' rate and issuer risk
// (internal-docs/design/bond-orders.md, phase 1): the loss if yields rise one
// point, the non-government share and the largest issuer. Measurement only:
// it always observes, because no bond limit is set yet. Absent without bonds.
