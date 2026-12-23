// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stress

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func stressSignals(p StressPortfolioSummary, pos rpc.PositionsResult, m StressMarketSummary, r rpc.RegimeSnapshotResult) []risk.Signal {
	signals := []risk.Signal{}
	signals = append(signals, stressMarginSignals(p)...)
	signals = append(signals, stressPnLSignals(p)...)
	signals = append(signals, stressTapeSignals(p, m)...)
	signals = append(signals, stressRegimeSignals(m)...)
	signals = append(signals, stressExposureSignals(p, m)...)
	signals = append(signals, stressConcentrationSignals(p, m)...)
	signals = append(signals, heldStressSignals(p.HeldStress, m)...)
	signals = append(signals, stressOptionSignals(pos, m)...)
	signals = append(signals, stressDataQualitySignals(m, r)...)
	for i := range signals {
		if signals[i].Posture == "" {
			signals[i].Posture = stressSignalPosture(signals[i].Direction)
		}
	}
	return signals
}

// stressMarginSignals raises margin_cushion_low from Rulebook rule 19's
// verdict and bands (amendment 19): a watch at the watch band, an act at the
// act band whose target is the watch band. A rule 19 reading that is
// unavailable, unknown or off raises nothing here; the margin row carries
// that gap and never reads it as a pass. Rule 19 itself judges the broker's
// look-ahead figure (amendment 19 R3), so lookahead_cushion_low is no longer
// raised.
func stressMarginSignals(p StressPortfolioSummary) []risk.Signal {
	h := p.MarginHeadroom
	severity, threshold, hit := stressMarginHeadroomLevel(h)
	if !hit {
		return nil
	}
	sig := risk.Signal{
		ID:         risk.SignalMarginCushionLow,
		Direction:  risk.DirectionDefensive,
		Severity:   severity,
		Metric:     "cushion",
		Observed:   cloneStressFloat(h.PctNLV),
		Threshold:  cloneStressFloat(threshold),
		Unit:       "pct_nlv",
		Evidence:   stressMarginHeadroomReading(h),
		Confidence: "high",
	}
	if severity == risk.SeverityAct {
		sig.Target = cloneStressFloat(h.WatchPct)
	}
	return []risk.Signal{sig}
}

func stressPnLSignals(p StressPortfolioSummary) []risk.Signal {
	if p.DailyPnLPct == nil {
		return []risk.Signal{{
			ID:               risk.SignalRiskDataDegraded,
			Direction:        risk.DirectionDataQuality,
			Severity:         risk.SeverityWatch,
			Subject:          "account.daily_pnl",
			Metric:           "daily_pnl_pct_nlv",
			Evidence:         "daily P&L unavailable",
			Confidence:       "medium-low",
			ConfidenceImpact: "P&L shock indicator unavailable",
			BlockedBy:        []string{"account.daily_pnl"},
		}}
	}
	pct := *p.DailyPnLPct
	absPct := math.Abs(pct)
	if absPct < stressPolicy.DailyPnLWatchPct {
		return nil
	}
	direction := risk.DirectionDefensive
	severity := risk.SeverityWatch
	threshold := stressPolicy.DailyPnLWatchPct
	confidenceImpact := ""
	if pct < 0 && absPct >= stressPolicy.DailyPnLActPct {
		severity = risk.SeverityAct
		threshold = stressPolicy.DailyPnLActPct
	} else if pct > 0 && absPct >= stressPolicy.DailyPnLActPct {
		threshold = stressPolicy.DailyPnLActPct
		confidenceImpact = "protect gains; not deployable without clean risk budget"
	}
	return []risk.Signal{{
		ID:               risk.SignalPortfolioPnLShock,
		Direction:        direction,
		Severity:         severity,
		Metric:           "daily_pnl_pct_nlv",
		Observed:         new(pct),
		Threshold:        new(threshold),
		Unit:             "pct_nlv",
		Evidence:         fmt.Sprintf("daily P&L %+.1f%% NLV", pct),
		Confidence:       "high",
		ConfidenceImpact: confidenceImpact,
	}}
}

func stressTapeSignals(p StressPortfolioSummary, m StressMarketSummary) []risk.Signal {
	out := []risk.Signal{}
	if !stressTapeConfirmable(m) {
		// Closed market date: the frozen day-change prints stay visible as
		// evidence on the tape row, but emit no defensive or constructive
		// tape signals until live prints return at the next open.
		return out
	}
	spyDrop := pctAtMost(stressSPYMove(m), stressPolicy.SPYDropPct)
	vixSpike := pctAtLeast(m.VIXChangePct, stressPolicy.VIXSpikePct)
	confirmedDrop := (spyDrop && vixSpike) || m.EligibleRedClusters >= 1
	confirmedVIXSpike := spyDrop || m.EligibleRedClusters >= 1
	if spy := stressSPYMove(m); spy != nil {
		switch {
		case *spy <= stressPolicy.SPYCrashPct:
			severity, blockedBy := confirmedSignalSeverity(confirmedDrop)
			out = append(out, tapeSignal(risk.SignalMarketSelloffViolent, risk.DirectionDefensive, severity, "spy_change_pct", *spy, stressPolicy.SPYCrashPct, blockedBy...))
		case *spy <= stressPolicy.SPYHardDropPct:
			severity, blockedBy := confirmedSignalSeverity(confirmedDrop)
			out = append(out, tapeSignal(risk.SignalMarketSelloffViolent, risk.DirectionDefensive, severity, "spy_change_pct", *spy, stressPolicy.SPYHardDropPct, blockedBy...))
		case *spy <= stressPolicy.SPYDropPct:
			out = append(out, tapeSignal(risk.SignalMarketSelloffViolent, risk.DirectionDefensive, risk.SeverityWatch, "spy_change_pct", *spy, stressPolicy.SPYDropPct))
		case *spy >= stressPolicy.SPYHardRallyPct:
			out = append(out, tapeSignal(risk.SignalMarketRallyViolent, risk.DirectionConstructive, risk.SeverityAct, "spy_change_pct", *spy, stressPolicy.SPYHardRallyPct))
		case *spy >= stressPolicy.SPYRallyPct:
			out = append(out, tapeSignal(risk.SignalMarketRallyViolent, risk.DirectionConstructive, risk.SeverityWatch, "spy_change_pct", *spy, stressPolicy.SPYRallyPct))
		}
	}
	if m.VIXChangePct != nil {
		switch {
		case *m.VIXChangePct >= stressPolicy.VIXHardSpikePct:
			severity, blockedBy := confirmedSignalSeverity(confirmedVIXSpike)
			out = append(out, tapeSignal(risk.SignalVolSpikeConfirmed, risk.DirectionDefensive, severity, "vix_change_pct", *m.VIXChangePct, stressPolicy.VIXHardSpikePct, blockedBy...))
		case *m.VIXChangePct >= stressPolicy.VIXSpikePct:
			out = append(out, tapeSignal(risk.SignalVolSpikeConfirmed, risk.DirectionDefensive, risk.SeverityWatch, "vix_change_pct", *m.VIXChangePct, stressPolicy.VIXSpikePct))
		case *m.VIXChangePct <= stressPolicy.VIXHardCrushPct:
			out = append(out, tapeSignal(risk.SignalVolCrushConfirmed, risk.DirectionConstructive, risk.SeverityAct, "vix_change_pct", *m.VIXChangePct, stressPolicy.VIXHardCrushPct))
		case *m.VIXChangePct <= stressPolicy.VIXCrushPct:
			out = append(out, tapeSignal(risk.SignalVolCrushConfirmed, risk.DirectionConstructive, risk.SeverityWatch, "vix_change_pct", *m.VIXChangePct, stressPolicy.VIXCrushPct))
		}
	}
	return out
}

func confirmedSignalSeverity(confirmed bool) (risk.SignalSeverity, []string) {
	if confirmed {
		return risk.SeverityAct, nil
	}
	return risk.SeverityWatch, []string{"confirmation"}
}

func tapeSignal(id risk.SignalID, direction risk.SignalDirection, severity risk.SignalSeverity, metric string, observed, threshold float64, blockedBy ...string) risk.Signal {
	sig := risk.Signal{
		ID:         id,
		Direction:  direction,
		Severity:   severity,
		Metric:     metric,
		Observed:   new(observed),
		Threshold:  new(threshold),
		Unit:       "pct",
		Evidence:   fmt.Sprintf("%s %+.2f%%", metric, observed),
		Confidence: "medium",
	}
	if len(blockedBy) > 0 {
		sig.BlockedBy = append([]string(nil), blockedBy...)
		sig.ConfidenceImpact = "requires independent confirmation before action"
	}
	return sig
}

func stressRegimeSignals(m StressMarketSummary) []risk.Signal {
	out := []risk.Signal{}
	switch {
	case m.EligibleRedClusters >= 2 && m.RankedClusters >= 3:
		// Confirmation-grade: only ELIGIBLE reds (depth + persistence +
		// freshness) may put the act-severity stress signal on the wire.
		observed := float64(m.EligibleRedClusters)
		threshold := 2.0
		sig := risk.Signal{ID: risk.SignalRegimeStressConfirmed, Direction: risk.DirectionDefensive, Severity: risk.SeverityAct, Metric: "eligible_red_clusters", Observed: &observed, Threshold: &threshold, Evidence: stressMarketEvidence(m), Confidence: "medium"}
		if !stressGovernedSeverityAllows(m, risk.SeverityAct) {
			sig.Severity = risk.SeverityWatch
			sig.ConfidenceImpact = "regime governor holds confirmed-stage severity at watch; not act-grade until validated or tape co-signs"
		}
		if unhealthy := unhealthyConfirmingClusters(m); len(unhealthy) > 0 {
			sig.BlockedBy = unhealthy
			sig.ConfidenceImpact = "confirmed stress includes unhealthy cluster input; verify before severe market-only action"
		}
		out = append(out, sig)
	case stressFastCarryUnwind(m):
		observed := 1.0
		threshold := 1.0
		out = append(out, risk.Signal{ID: risk.SignalFXCarryUnwind, Direction: risk.DirectionDefensive, Severity: risk.SeverityAct, Subject: "fx", Metric: "red_fx_cluster_with_tape_confirmation", Observed: &observed, Threshold: &threshold, Evidence: stressMarketEvidence(m), Confidence: "medium"})
	case m.RedClusters >= 2 || (m.RedClusters == 1 && m.YellowClusters >= 1):
		// Visible reds without confirmation eligibility warn, never act.
		observed := float64(m.RedClusters)
		threshold := 1.0
		out = append(out, risk.Signal{ID: risk.SignalRegimeStressEarly, Direction: risk.DirectionDefensive, Severity: risk.SeverityWatch, Metric: "red_clusters", Observed: &observed, Threshold: &threshold, Evidence: stressMarketEvidence(m), Confidence: "medium"})
	}
	if slices.Contains(m.RedClusterNames, "gamma") {
		observed := 1.0
		out = append(out, risk.Signal{ID: risk.SignalGammaRed, Direction: risk.DirectionDefensive, Severity: risk.SeverityWatch, Subject: "gamma", Metric: "red_cluster", Observed: &observed, Evidence: "gamma cluster red", Confidence: "medium", ConfidenceImpact: "lower when gamma is degraded"})
	}
	return out
}

func unhealthyConfirmingClusters(m StressMarketSummary) []string {
	out := []string{}
	for _, cluster := range stressUniqueClusters(m.DegradedClusters, m.StaleClusters, m.PartialClusters, m.ComputingClusters) {
		if slices.Contains(m.RedClusterNames, cluster) {
			out = append(out, cluster)
		}
	}
	slices.Sort(out)
	return out
}

func stressExposureSignals(p StressPortfolioSummary, m StressMarketSummary) []risk.Signal {
	stressed := stressClusterStressed(m)
	out := []risk.Signal{}
	out = appendExposureSignal(out, risk.SignalGrossExposureHigh, "gross_exposure_pct_nlv", p.GrossExposurePctNLV, stressPolicy.GrossExposureWatchPct, stressPolicy.GrossExposureStressActPct, stressPolicy.GrossExposureStressUrgentPct, stressed)
	out = appendNetExposureSignal(out, p.NetExposure, stressed)
	out = appendExposureSignal(out, risk.SignalGrossDeltaHigh, "gross_delta_pct_nlv", p.GrossDeltaPctNLV, stressPolicy.GrossDeltaWatchPct, stressPolicy.GrossDeltaStressActPct, stressPolicy.GrossDeltaStressUrgentPct, stressed)
	// Every reading above is a subtotal when a held name went unmeasured, so the
	// overall verdict must not read healthy off them alone.
	if len(p.ExposureUnmeasured) > 0 {
		observed := float64(len(p.ExposureUnmeasured))
		out = append(out, risk.Signal{
			ID: risk.SignalRiskDataDegraded, Direction: risk.DirectionDataQuality, Severity: risk.SeverityWatch,
			Subject: "exposure_base", Metric: "exposure_unmeasured_names", Observed: &observed,
			Evidence: stressUnmeasuredNames(p.ExposureUnmeasured), Confidence: "medium-low",
			ConfidenceImpact: "exposure and concentration readings are subtotals", BlockedBy: []string{"exposure_base"},
		})
	}
	return out
}

// appendNetExposureSignal raises net_delta_high from Rulebook rule 15's
// verdict and bands (amendment 17: its own regime set, urgent at act under
// the confirmed set). A rule 15 reading that is unavailable, unknown or off
// raises nothing here; the exposure row carries that gap and never reads it
// as a pass.
func appendNetExposureSignal(out []risk.Signal, n *rpc.StressNetExposure, stressed bool) []risk.Signal {
	severity, threshold, hit := stressNetExposureLevel(n)
	if !hit {
		return out
	}
	// The direction matches the exposure row: urgent, or an act under
	// confirmed market stress, is defensive; the rest rebalances.
	direction := risk.DirectionRebalance
	if severity == risk.SeverityUrgent || (stressed && severity == risk.SeverityAct) {
		direction = risk.DirectionDefensive
	}
	confidence := "high"
	if n.IsLowerBound {
		confidence = "medium"
	}
	return append(out, risk.Signal{
		ID:         risk.SignalNetDeltaHigh,
		Direction:  direction,
		Severity:   severity,
		Metric:     "net_delta_pct_nlv",
		Observed:   cloneStressFloat(n.PctNLV),
		Threshold:  cloneStressFloat(threshold),
		Unit:       "pct_nlv",
		Evidence:   stressNetExposureEvidence(n),
		Confidence: confidence,
	})
}

func appendExposureSignal(out []risk.Signal, id risk.SignalID, metric string, observed *float64, watchThreshold, stressActThreshold, stressUrgentThreshold float64, stressed bool) []risk.Signal {
	if observed == nil {
		return out
	}
	threshold := watchThreshold
	severity := risk.SeverityWatch
	direction := risk.DirectionRebalance
	if stressed {
		direction = risk.DirectionDefensive
		switch {
		case *observed >= stressUrgentThreshold:
			severity = risk.SeverityUrgent
			threshold = stressUrgentThreshold
		case *observed >= stressActThreshold:
			severity = risk.SeverityAct
			threshold = stressActThreshold
		case *observed >= watchThreshold:
			severity = risk.SeverityWatch
		default:
			return out
		}
	} else if *observed < watchThreshold {
		return out
	}
	return append(out, risk.Signal{
		ID:         id,
		Direction:  direction,
		Severity:   severity,
		Metric:     metric,
		Observed:   observed,
		Threshold:  new(threshold),
		Unit:       "pct_nlv",
		Evidence:   fmt.Sprintf("%s %.0f%% NLV", metric, *observed),
		Confidence: "high",
	})
}

func stressConcentrationSignals(p StressPortfolioSummary, m StressMarketSummary) []risk.Signal {
	c := p.Concentration
	capHit, deltaHit, _ := stressConcentrationHits(c)
	if !capHit && !deltaHit {
		return []risk.Signal{}
	}
	stressed := stressClusterStressed(m)
	severity := risk.SeverityWatch
	direction := risk.DirectionRebalance
	if stressed {
		severity = risk.SeverityAct
		direction = risk.DirectionDefensive
	}
	out := []risk.Signal{}
	if capHit && c.LossPctNLV != nil {
		confidence := "high"
		if c.LossIsLowerBound {
			confidence = "medium"
		}
		out = append(out, risk.Signal{ID: risk.SignalSingleNameExposureHigh, Direction: direction, Severity: severity, Subject: c.Issuer, Metric: "worst_case_loss_pct_nlv", Observed: new(*c.LossPctNLV), Threshold: cloneStressFloat(c.WatchPct), Target: cloneStressFloat(c.WatchPct), Unit: "pct_nlv", Evidence: fmt.Sprintf("%s worst-case loss %.0f%% NLV", nonEmptyStressText(c.Issuer, "largest issuer"), *c.LossPctNLV), Confidence: confidence})
	}
	if deltaHit && c.DeltaPctNLV != nil {
		out = append(out, risk.Signal{ID: risk.SignalSingleNameDeltaHigh, Direction: direction, Severity: severity, Subject: c.DeltaIssuer, Metric: "delta_pct_nlv", Observed: new(*c.DeltaPctNLV), Threshold: cloneStressFloat(c.DeltaWatchPct), Target: cloneStressFloat(c.DeltaWatchPct), Unit: "pct_nlv", Evidence: fmt.Sprintf("%s delta %.0f%% NLV", nonEmptyStressText(c.DeltaIssuer, "largest issuer"), *c.DeltaPctNLV), Confidence: "high"})
	}
	return out
}

func cloneStressFloat(v *float64) *float64 {
	if v == nil {
		return nil
	}
	return new(*v)
}

func nonEmptyStressText(v, fallback string) string {
	if strings.TrimSpace(v) == "" {
		return fallback
	}
	return v
}

func heldStressSignals(stresses []rpc.HeldStress, m StressMarketSummary) []risk.Signal {
	out := []risk.Signal{}
	stressed := confirmedMarketStress(m)
	for _, stress := range stresses {
		subject := strings.ToUpper(strings.TrimSpace(stress.Underlying))
		if subject == "" {
			subject = "held_underlying"
		}
		direction := risk.DirectionRebalance
		if stressed {
			direction = risk.DirectionDefensive
		}
		if stress.DailyPnLPctNLV != nil && *stress.DailyPnLPctNLV <= -stressPolicy.HeldUnderlyingPnLWatchPct {
			observed := *stress.DailyPnLPctNLV
			severity := risk.SeverityWatch
			threshold := -stressPolicy.HeldUnderlyingPnLWatchPct
			if observed <= -stressPolicy.HeldUnderlyingPnLActPct {
				severity = risk.SeverityAct
				threshold = -stressPolicy.HeldUnderlyingPnLActPct
			}
			out = append(out, risk.Signal{
				ID:         risk.SignalHeldUnderlyingPnLShock,
				Direction:  direction,
				Severity:   severity,
				Subject:    subject,
				Metric:     "held_daily_pnl_pct_nlv",
				Observed:   &observed,
				Threshold:  &threshold,
				Unit:       "pct_nlv",
				Evidence:   fmt.Sprintf("%s daily P&L %+.1f%% NLV", subject, observed),
				Confidence: "medium",
			})
		}
		if stress.NearExpiryDeltaPctNLV != nil && *stress.NearExpiryDeltaPctNLV >= stressPolicy.HeldOptionDeltaWatchPct {
			observed := *stress.NearExpiryDeltaPctNLV
			severity := risk.SeverityWatch
			threshold := stressPolicy.HeldOptionDeltaWatchPct
			confidenceImpact := ""
			if observed >= stressPolicy.HeldOptionDeltaActPct {
				severity = risk.SeverityAct
				threshold = stressPolicy.HeldOptionDeltaActPct
			}
			if stressed && stress.NearExpiryGamma != nil && *stress.NearExpiryGamma < 0 {
				severity = risk.SeverityAct
				confidenceImpact = "near-expiry negative gamma can accelerate hedging needs under confirmed stress"
			}
			evidence := fmt.Sprintf("%s near-expiry option delta %.0f%% NLV", subject, observed)
			if stress.NearExpiryMinDTE != nil {
				evidence += fmt.Sprintf(" (%d DTE)", *stress.NearExpiryMinDTE)
			}
			out = append(out, risk.Signal{
				ID:               risk.SignalHeldOptionExpiryConcentration,
				Direction:        direction,
				Severity:         severity,
				Subject:          subject,
				Metric:           "near_expiry_option_delta_pct_nlv",
				Observed:         &observed,
				Threshold:        &threshold,
				Unit:             "pct_nlv",
				Evidence:         evidence,
				Confidence:       "medium",
				ConfidenceImpact: confidenceImpact,
			})
		}
		if len(stress.LiquidityFlags) > 0 {
			observed := float64(len(stress.LiquidityFlags))
			threshold := 1.0
			out = append(out, risk.Signal{
				ID:               risk.SignalHeldLiquidityDegraded,
				Direction:        risk.DirectionDataQuality,
				Severity:         risk.SeverityWatch,
				Subject:          subject,
				Metric:           "held_liquidity_flags",
				Observed:         &observed,
				Threshold:        &threshold,
				Evidence:         fmt.Sprintf("%s liquidity %s", subject, strings.Join(stress.LiquidityFlags, ",")),
				Confidence:       "medium-low",
				ConfidenceImpact: "verify held-name quote and option bid/ask context before acting on the affected name",
			})
		}
	}
	return out
}

func stressOptionSignals(pos rpc.PositionsResult, m StressMarketSummary) []risk.Signal {
	if pos.Portfolio == nil || pos.Portfolio.GreeksTotal == 0 {
		if len(pos.Options) > 0 {
			return []risk.Signal{{
				ID:               risk.SignalOptionGreeksDegraded,
				Direction:        risk.DirectionDataQuality,
				Severity:         risk.SeverityWatch,
				Metric:           "option_greeks_coverage_pct",
				Evidence:         "option greeks unavailable",
				Confidence:       "medium-low",
				ConfidenceImpact: "blocks option-specific planning",
				BlockedBy:        []string{"option_greeks"},
			}}
		}
		return nil
	}
	out := []risk.Signal{}
	coverage := float64(pos.Portfolio.GreeksCoverage) / float64(pos.Portfolio.GreeksTotal) * 100
	if coverage < stressPolicy.OptionGreeksMinCoveragePct {
		out = append(out, risk.Signal{ID: risk.SignalOptionGreeksDegraded, Direction: risk.DirectionDataQuality, Severity: risk.SeverityWatch, Metric: "option_greeks_coverage_pct", Observed: new(coverage), Threshold: new(stressPolicy.OptionGreeksMinCoveragePct), Unit: "pct", Evidence: fmt.Sprintf("greeks %.0f%% covered", coverage), Confidence: "medium-low", ConfidenceImpact: "blocks option-specific planning"})
	}
	if pos.Portfolio.Gamma != nil && *pos.Portfolio.Gamma < 0 && m.EligibleRedClusters >= 2 && stressGovernedSeverityAllows(m, risk.SeverityAct) {
		out = append(out, risk.Signal{ID: risk.SignalShortConvexityHigh, Direction: risk.DirectionDefensive, Severity: risk.SeverityAct, Metric: "portfolio_gamma", Observed: pos.Portfolio.Gamma, Evidence: "negative portfolio gamma in confirmed market stress", Confidence: "medium"})
	}
	return out
}

func stressDataQualitySignals(m StressMarketSummary, r rpc.RegimeSnapshotResult) []risk.Signal {
	out := []risk.Signal{}
	blockedBy := stressUniqueClusters(m.AmbiguousClusters, m.PartialClusters, m.DegradedClusters, m.ComputingClusters)
	if len(blockedBy) > 0 {
		observed := float64(len(blockedBy))
		out = append(out, risk.Signal{ID: risk.SignalRiskDataDegraded, Direction: risk.DirectionDataQuality, Severity: risk.SeverityWatch, Metric: "degraded_inputs", Observed: &observed, Evidence: stressAmbiguityEvidence(m), Confidence: "medium-low", ConfidenceImpact: "requires verification before severe action", BlockedBy: blockedBy})
	}
	if len(m.StaleClusters) > 0 {
		observed := float64(len(m.StaleClusters))
		out = append(out, risk.Signal{ID: risk.SignalMarketDataStale, Direction: risk.DirectionDataQuality, Severity: risk.SeverityWatch, Metric: "stale_clusters", Observed: &observed, Evidence: "stale " + strings.Join(m.StaleClusters, ","), Confidence: "medium-low", ConfidenceImpact: "requires fresh data", BlockedBy: m.StaleClusters})
	}
	for _, w := range r.WarningDetails {
		if strings.TrimSpace(w.Scope) != "" && strings.Contains(strings.ToLower(w.Severity), "data") {
			out = append(out, risk.Signal{ID: risk.SignalRiskDataDegraded, Direction: risk.DirectionDataQuality, Severity: risk.SeverityWatch, Subject: w.Scope, Evidence: stressWarningLine(w), Confidence: "medium-low", ConfidenceImpact: "source warning"})
		}
	}
	return out
}

func stressUniqueClusters(groups ...[]string) []string {
	seen := map[string]bool{}
	out := []string{}
	for _, group := range groups {
		for _, cluster := range group {
			cluster = strings.TrimSpace(cluster)
			if cluster == "" || seen[cluster] {
				continue
			}
			seen[cluster] = true
			out = append(out, cluster)
		}
	}
	slices.Sort(out)
	return out
}

func stressSignalPosture(direction risk.SignalDirection) risk.PortfolioPosture {
	switch direction {
	case risk.DirectionDefensive:
		return risk.PortfolioPostureThreat
	case risk.DirectionConstructive:
		return risk.PortfolioPostureOpportunity
	case risk.DirectionRebalance:
		return risk.PortfolioPostureRebalance
	case risk.DirectionMixed:
		return risk.PortfolioPostureThreatOpportunity
	case risk.DirectionDataQuality:
		return risk.PortfolioPostureConfirmData
	default:
		return risk.PortfolioPostureNeutral
	}
}
