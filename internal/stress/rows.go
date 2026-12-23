// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stress

import (
	"fmt"
	"math"
	"strconv"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func stressRow(title string, direction risk.SignalDirection, severity risk.SignalSeverity, guidance, evidence string) StressRow {
	return StressRow{
		Title:     title,
		Direction: direction,
		Severity:  severity,
		Guidance:  guidance,
		Evidence:  evidence,
	}
}

// stressMarginRow reads Rulebook rule 19 (amendment 19): its measure, its
// verdict and its bands. Rule 19 at watch is a stress watch and at act a
// stress act, both defensive, and an act cuts back to rule 19's watch level.
// The stress read keeps no cushion level of its own, so the retired urgent
// tier (10%) has no replacement. Without a rule 19 measurement (unavailable,
// unknown, or the rule off) the row is a data-quality watch, never a pass.
func stressMarginRow(p StressPortfolioSummary) StressRow {
	const title = "Immediate margin safety"
	h := p.MarginHeadroom
	evidence := stressMarginHeadroomEvidence(p)
	severity, _, hit := stressMarginHeadroomLevel(h)
	switch {
	case hit && severity == risk.SeverityAct:
		return stressRow(title, risk.DirectionDefensive, risk.SeverityAct, fmt.Sprintf("Cut gross and net exposure until margin headroom is back at the Rulebook's %s%% watch level.", stressLimitText(h.WatchPct)), evidence)
	case hit:
		return stressRow(title, risk.DirectionDefensive, risk.SeverityWatch, fmt.Sprintf("Do not add risk; prepare a reduction plan before margin headroom falls below the Rulebook's %s%% act level.", stressLimitText(h.ActPct)), evidence)
	case !stressMarginHeadroomMeasured(h):
		return stressRow(title, risk.DirectionDataQuality, risk.SeverityWatch, "Margin headroom is not measured: the Rulebook's rule 19 reading is unavailable, unknown or off, so this is not a clean margin pass; confirm the account's excess liquidity before sizing new risk.", evidence)
	default:
		return stressRow(title, "", risk.SeverityObserve, "No forced margin action.", evidence)
	}
}

// stressMarginHeadroomMeasured reports whether Rulebook rule 19 measured the
// headroom: a pass, watch or act verdict carrying its observed share of NLV.
func stressMarginHeadroomMeasured(h *rpc.StressMarginHeadroom) bool {
	if h == nil || h.Reason != "" || h.PctNLV == nil {
		return false
	}
	switch h.Status {
	case risk.RuleStatusPass, risk.RuleStatusWatch, risk.RuleStatusAct:
		return true
	default:
		return false
	}
}

// stressMarginHeadroomLevel maps rule 19's verdict onto the stress read's
// tiers: watch is a watch, act an act. threshold is the band the tier rests
// on, as rule 19's own row reports it.
func stressMarginHeadroomLevel(h *rpc.StressMarginHeadroom) (severity risk.SignalSeverity, threshold *float64, hit bool) {
	if !stressMarginHeadroomMeasured(h) {
		return "", nil, false
	}
	switch h.Status {
	case risk.RuleStatusAct:
		return risk.SeverityAct, h.ActPct, true
	case risk.RuleStatusWatch:
		return risk.SeverityWatch, h.WatchPct, true
	default:
		return "", nil, false
	}
}

// stressMarginHeadroomReading quotes rule 19's reading beside its bands, or
// says why there is none.
func stressMarginHeadroomReading(h *rpc.StressMarginHeadroom) string {
	switch {
	case h == nil:
		return "margin headroom unavailable (no Rulebook reading)"
	case h.Reason != "":
		return "margin headroom unavailable (" + h.Reason + ")"
	case h.Status == risk.RuleStatusNotEvaluated:
		return "margin headroom not assessed (Rulebook rule 19 is off)"
	case !stressMarginHeadroomMeasured(h):
		return "margin headroom unknown (Rulebook rule 19: " + nonEmptyStressText(h.RuleReason, "not measured") + ")"
	}
	return fmt.Sprintf("margin headroom %.1f%% NLV (Rulebook watch below %s%%, act below %s%%)", *h.PctNLV, stressLimitText(h.WatchPct), stressLimitText(h.ActPct))
}

// stressMarginHeadroomEvidence is rule 19's reading. A measured reading
// already judges the broker's look-ahead excess liquidity (amendment 19 R3),
// and rule 19's evidence names which figure governed, so the stress read adds
// its own look-ahead figure only beside a missing reading, as context no
// verdict rests on.
func stressMarginHeadroomEvidence(p StressPortfolioSummary) string {
	out := stressMarginHeadroomReading(p.MarginHeadroom)
	if p.LookAheadCushionPct != nil && !stressMarginHeadroomMeasured(p.MarginHeadroom) {
		out += fmt.Sprintf("; look-ahead %.1f%% NLV (context)", *p.LookAheadCushionPct)
	}
	return out
}

func stressPnLShockRow(p StressPortfolioSummary) StressRow {
	if p.DailyPnLPct == nil {
		return stressRow("Portfolio P&L shock", risk.DirectionDataQuality, risk.SeverityWatch, "Daily P&L is unavailable; this indicator cannot confirm or reject a P&L shock.", "daily P&L unavailable")
	}
	pct := *p.DailyPnLPct
	absPct := math.Abs(pct)
	evidence := fmt.Sprintf("daily P&L %+.1f%% NLV (watch at ±%.0f%%)", pct, stressPolicy.DailyPnLWatchPct)
	if absPct >= stressPolicy.DailyPnLActPct {
		if pct < 0 {
			return stressRow("Portfolio P&L shock", risk.DirectionDefensive, risk.SeverityAct, "Large daily loss; review defensive actions and protect liquidity.", evidence)
		}
		return stressRow("Portfolio P&L shock", risk.DirectionDefensive, risk.SeverityWatch, "Large daily gain; protect gains and avoid accidental chase-risk.", evidence)
	}
	if absPct >= stressPolicy.DailyPnLWatchPct {
		if pct < 0 {
			return stressRow("Portfolio P&L shock", risk.DirectionDefensive, risk.SeverityWatch, "Daily loss is large enough to review risk before adding exposure.", evidence)
		}
		return stressRow("Portfolio P&L shock", risk.DirectionDefensive, risk.SeverityWatch, "Daily gain is large enough to review sizing and opportunity deliberately.", evidence)
	}
	return stressRow("Portfolio P&L shock", "", risk.SeverityObserve, "No daily P&L shock signal.", evidence)
}

func stressMarketRow(m StressMarketSummary) StressRow {
	evidence := stressMarketEvidence(m)
	actConfirmable := stressGovernedSeverityAllows(m, risk.SeverityAct)
	switch {
	case m.EligibleRedClusters >= 3 && m.RankedClusters >= 4 && actConfirmable:
		return stressRow("Confirmed market stress", risk.DirectionDefensive, risk.SeverityAct, "Reduce equity beta materially; reserve urgent action for margin or exposure rows.", evidence)
	case m.EligibleRedClusters >= 2 && m.RankedClusters >= 3 && actConfirmable:
		return stressRow("Confirmed market stress", risk.DirectionDefensive, risk.SeverityAct, "Cut marginal longs and short-convexity exposure; keep only intentional hedged risk.", evidence)
	case m.EligibleRedClusters >= 2 && m.RankedClusters >= 3:
		return stressRow("Confirmed stress held at watch", risk.DirectionDefensive, risk.SeverityWatch, "Regime policy holds this confirmed stage at watch; freeze new risk and stage reductions — no act-grade de-risking from this signal alone.", evidence)
	case stressFastCarryUnwind(m):
		return stressRow("Fast carry unwind", risk.DirectionDefensive, risk.SeverityAct, "Reduce fragile beta and short-vol exposure; FX stress is confirmed by tape or breadth.", evidence)
	case m.RedClusters >= 2:
		return stressRow("Stress pending confirmation", risk.DirectionDefensive, risk.SeverityWatch, "Stress clusters are visible but not confirmed yet (need more depth, persistence, or fresh data); hold de-risking at watch.", evidence)
	case m.RedClusters == 1 && m.YellowClusters >= 1:
		return stressRow("Early stress filtered", risk.DirectionDefensive, risk.SeverityWatch, "Wait for a second independent red cluster before major de-risking.", evidence)
	case m.YellowClusters >= 3 && stressClusterWarning(m):
		return stressRow("Deteriorating tape", risk.DirectionDefensive, risk.SeverityWatch, "Freeze new risk and review hedges; no urgent action without red confirmation.", evidence)
	default:
		if cause := stressProvisionalCause(m); cause != "" {
			// The overall summary calls this warning out; the check still
			// passes, and saying why here keeps the two from contradicting.
			return stressRow("Market stress", "", risk.SeverityObserve, "An early warning is flashing ("+cause+", not confirmed); below the de-risking trigger.", evidence)
		}
		return stressRow("Market stress", "", risk.SeverityObserve, "No market-regime de-risking trigger.", evidence)
	}
}

func stressTapeShockRow(p StressPortfolioSummary, m StressMarketSummary) StressRow {
	evidence := stressTapeEvidence(m)
	if m.SPYChangePct == nil && m.VIXChangePct == nil {
		return stressRow("Index tape shock", risk.DirectionDataQuality, risk.SeverityWatch, "Direct SPY/VIX tape is unavailable; do not treat quiet regime clusters as complete overnight coverage.", evidence)
	}
	spyDrop := pctAtMost(stressSPYMove(m), stressPolicy.SPYDropPct)
	spyHardDrop := pctAtMost(stressSPYMove(m), stressPolicy.SPYHardDropPct)
	spyCrash := pctAtMost(stressSPYMove(m), stressPolicy.SPYCrashPct)
	vixSpike := pctAtLeast(m.VIXChangePct, stressPolicy.VIXSpikePct)
	vixHardSpike := pctAtLeast(m.VIXChangePct, stressPolicy.VIXHardSpikePct)
	if !stressTapeConfirmable(m) {
		if spyDrop || vixSpike {
			return stressRow("Index tape shock", "", risk.SeverityObserve, stressTapeDemotedGuidance(m), evidence)
		}
		return stressRow("Index tape shock", "", risk.SeverityObserve, stressTapeQuiet(m), evidence)
	}
	confirmed := (spyDrop && vixSpike) || m.EligibleRedClusters >= 1
	switch {
	case spyCrash && confirmed:
		return stressRow("Index tape shock", risk.DirectionDefensive, risk.SeverityAct, "Cut broad equity beta now; SPY is in a severe direct tape drawdown with confirmation.", evidence)
	case spyHardDrop && confirmed:
		return stressRow("Index tape shock", risk.DirectionDefensive, risk.SeverityAct, "Cut marginal longs and pre-hedge remaining beta; direct SPY stress is confirmed.", evidence)
	case vixHardSpike && (spyDrop || m.EligibleRedClusters >= 1):
		return stressRow("Index tape shock", risk.DirectionDefensive, risk.SeverityAct, "Reduce short-vol and high-beta exposure; direct VIX stress is confirmed.", evidence)
	case spyHardDrop || vixHardSpike || (spyDrop && vixSpike):
		return stressRow("Index tape shock", risk.DirectionDefensive, risk.SeverityWatch, "Freeze new risk and run a second pass; direct overnight tape stress needs confirmation before urgent action.", evidence)
	case spyDrop || vixSpike:
		return stressRow("Index tape shock", risk.DirectionDefensive, risk.SeverityWatch, "Freeze new risk; direct SPY/VIX tape is flashing early stress but not enough for defensive action alone.", evidence)
	default:
		if m.SPYChangeNotCurrent && pctAtMost(m.SPYChangePct, stressPolicy.SPYDropPct) {
			return stressRow("Index tape shock", "", risk.SeverityObserve, "The SPY print is not current, so its move cannot confirm stress; confirm on a live print.", evidence)
		}
		return stressRow("Index tape shock", "", risk.SeverityObserve, stressTapeQuiet(m), evidence)
	}
}

// stressSPYMove is the SPY day change a decision may read: none while the
// SPY print is not current (rpc.RegimeSPYTapeCurrency), the same test the
// regime vote applies. The evidence still shows the move.
func stressSPYMove(m StressMarketSummary) *float64 {
	if m.SPYChangeNotCurrent {
		return nil
	}
	return m.SPYChangePct
}

// stressTapeQuiet is the quiet row's guidance, naming only the tape that was
// read: on a broker that quotes no VIX (OpenD) the row said the VIX tape was
// quiet.
func stressTapeQuiet(m StressMarketSummary) string {
	switch {
	case m.VIXChangePct == nil:
		return "No direct SPY overnight tape shock; VIX was not read, so a volatility spike cannot confirm or rule out stress."
	case m.SPYChangePct == nil:
		return "No direct VIX overnight tape shock; SPY was not read."
	}
	return "No direct SPY/VIX overnight tape shock."
}

func stressExposureRow(p StressPortfolioSummary, m StressMarketSummary) StressRow {
	gross := derefPct(p.GrossExposurePctNLV)
	grossDelta := derefPct(p.GrossDeltaPctNLV)
	evidence := fmt.Sprintf("gross %.0f%% NLV (watch %.0f%%); %s; gross delta %.0f%% NLV (watch %.0f%%)",
		gross, stressPolicy.GrossExposureWatchPct, stressNetExposureEvidence(p.NetExposure), grossDelta, stressPolicy.GrossDeltaWatchPct)
	if p.GrossExcludingBondsPctNLV != nil {
		// Shown only: the gross figure above includes held bonds, and whether
		// they count toward it is an open owner decision (bond-orders.md,
		// "Awaiting owner decisions").
		evidence += fmt.Sprintf("; gross without bonds %.0f%% NLV", *p.GrossExcludingBondsPctNLV)
	}
	// Disclosure is unconditional; only the pass verdict below is conditional.
	// A breach earned by the measured names is still a breach.
	gap := stressUnmeasuredNames(p.ExposureUnmeasured)
	if gap != "" {
		evidence += "; " + gap
	}
	stressed := stressClusterStressed(m)
	// Net exposure carries rule 15's own tier (amendment 17); gross exposure
	// and gross delta keep the stress read's levels.
	net, _, netHit := stressNetExposureLevel(p.NetExposure)
	switch {
	case (stressed && (gross >= stressPolicy.GrossExposureStressUrgentPct || grossDelta >= stressPolicy.GrossDeltaStressUrgentPct)) || net == risk.SeverityUrgent:
		return stressRow("US equity/options exposure", risk.DirectionDefensive, risk.SeverityUrgent, "Go near-flat on broad equity beta; close or hedge option delta first.", evidence)
	case stressed && (gross >= stressPolicy.GrossExposureStressActPct || grossDelta >= stressPolicy.GrossDeltaStressActPct || net == risk.SeverityAct):
		return stressRow("US equity/options exposure", risk.DirectionDefensive, risk.SeverityAct, "Cut 30-50% of net equity delta and avoid adding long gamma-dollar exposure.", evidence)
	case net == risk.SeverityAct:
		return stressRow("US equity/options exposure", risk.DirectionRebalance, risk.SeverityAct, "Net exposure is at the Rulebook's act level; sell back toward its watch level before adding risk.", evidence)
	case gross >= stressPolicy.GrossExposureWatchPct || grossDelta >= stressPolicy.GrossDeltaWatchPct || netHit:
		return stressRow("US equity/options exposure", risk.DirectionRebalance, risk.SeverityWatch, "Exposure is high; rebalance toward risk limits without treating this as confirmed market stress.", evidence)
	case stressNetExposureGap(p.NetExposure):
		return stressRow("US equity/options exposure", risk.DirectionDataQuality, risk.SeverityWatch, "Net exposure is not measured: the Rulebook's rule 15 reading is unavailable or unknown, so this is not a clean exposure pass.", evidence)
	case gap != "":
		return stressRow("US equity/options exposure", risk.DirectionDataQuality, risk.SeverityWatch, "These readings are a subtotal over the names that could be measured; measure the rest before treating the book as within exposure limits.", evidence)
	default:
		return stressRow("US equity/options exposure", "", risk.SeverityObserve, "No exposure-based de-risking trigger.", evidence)
	}
}

// stressNetExposureMeasured reports whether Rulebook rule 15 measured the
// book: a pass, watch or act verdict carrying its observed share of NLV.
func stressNetExposureMeasured(n *rpc.StressNetExposure) bool {
	if n == nil || n.Reason != "" || n.PctNLV == nil {
		return false
	}
	switch n.Status {
	case risk.RuleStatusPass, risk.RuleStatusWatch, risk.RuleStatusAct:
		return true
	default:
		return false
	}
}

// stressNetExposureLevel maps rule 15's verdict onto the stress read's tiers
// (amendment 17). The stress read keeps no net
// level and no shift of its own: rule 15's regime-banded verdict is the one
// definition. Rule 15 at watch is a stress watch, at act a stress act, and an
// act under the confirmed regime set is urgent. It replaced amendment 16's
// "one band up under confirmed stress", now that rule 15's bands tighten
// with the regime themselves. threshold is the band the tier rests on.
func stressNetExposureLevel(n *rpc.StressNetExposure) (severity risk.SignalSeverity, threshold *float64, hit bool) {
	if !stressNetExposureMeasured(n) {
		return "", nil, false
	}
	switch n.Status {
	case risk.RuleStatusAct:
		if n.RegimeSet == risk.RegimeBucketConfirmed {
			return risk.SeverityUrgent, n.ActPct, true
		}
		return risk.SeverityAct, n.ActPct, true
	case risk.RuleStatusWatch:
		return risk.SeverityWatch, n.WatchPct, true
	default:
		return "", nil, false
	}
}

// stressNetExposureGap reports a rule 15 reading that cannot support a clean
// pass: unavailable, or unknown. A rule the owner turned off reads as not
// assessed, not as a data gap.
func stressNetExposureGap(n *rpc.StressNetExposure) bool {
	if n == nil || n.Reason != "" {
		return true
	}
	return n.Status != risk.RuleStatusNotEvaluated && !stressNetExposureMeasured(n)
}

// stressNetExposureEvidence quotes rule 15's reading beside its bands.
func stressNetExposureEvidence(n *rpc.StressNetExposure) string {
	switch {
	case n == nil:
		return "net exposure unavailable (no Rulebook reading)"
	case n.Reason != "":
		return "net exposure unavailable (" + n.Reason + ")"
	case n.Status == risk.RuleStatusNotEvaluated:
		return "net exposure not assessed (Rulebook rule 15 is off)"
	case !stressNetExposureMeasured(n):
		return "net exposure unknown (Rulebook rule 15: " + nonEmptyStressText(n.RuleReason, "not measured") + ")"
	}
	return fmt.Sprintf("%s (Rulebook watch %s%%, act %s%%)", stressNetExposureReading(n), stressLimitText(n.WatchPct), stressLimitText(n.ActPct))
}

// stressNetExposureReading renders a measured rule 15 reading: the side when
// rule 15 names one, and "≥" on a proven lower bound.
func stressNetExposureReading(n *rpc.StressNetExposure) string {
	side, bound := "", ""
	if n.Direction != "" {
		side = n.Direction + " "
	}
	if n.IsLowerBound {
		bound = "≥ "
	}
	return fmt.Sprintf("net exposure %s%s%.1f%% NLV", side, bound, *n.PctNLV)
}

// stressConcentrationHits reads the Rulebook's concentration verdicts: rule
// 1's issuer cap (watch or act) and rule 16's delta-swing watch. The stress
// read measures neither; it only escalates them when stress is confirmed.
func stressConcentrationHits(c *rpc.StressConcentration) (capHit, deltaHit, unknown bool) {
	if c == nil || c.Reason != "" {
		return false, false, true
	}
	capHit = c.Status == risk.RuleStatusWatch || c.Status == risk.RuleStatusAct
	deltaHit = c.DeltaStatus == risk.RuleStatusWatch
	unknown = c.Status == risk.RuleStatusUnknown || c.DeltaStatus == risk.RuleStatusUnknown
	return capHit, deltaHit, unknown
}

// stressLimitText renders a Rulebook limit exactly as configured.
func stressLimitText(v *float64) string {
	if v == nil {
		return "?"
	}
	return strconv.FormatFloat(*v, 'f', -1, 64)
}

func stressConcentrationRow(p StressPortfolioSummary, m StressMarketSummary) StressRow {
	c := p.Concentration
	if c == nil || c.Reason != "" {
		reason := "no Rulebook reading"
		if c != nil {
			reason = c.Reason
		}
		evidence := "Rulebook concentration unavailable"
		if gap := stressUnmeasuredNames(p.ExposureUnmeasured); gap != "" {
			evidence += "; " + gap
		}
		return stressRow("Largest concentration", risk.DirectionDataQuality, risk.SeverityWatch, "The Rulebook's concentration reading is unavailable ("+reason+"); this is not a clean concentration pass.", evidence)
	}
	evidence := stressConcentrationEvidence(p)
	if gap := stressUnmeasuredNames(p.ExposureUnmeasured); gap != "" {
		evidence += "; " + gap
	}
	capHit, deltaHit, unknown := stressConcentrationHits(c)
	if (capHit || deltaHit) && stressClusterStressed(m) {
		return stressRow("Largest concentration", risk.DirectionDefensive, risk.SeverityAct, fmt.Sprintf("Trim this concentration before smaller positions; cap it below %s%% NLV in stress.", stressLimitText(c.WatchPct)), evidence)
	}
	if capHit || deltaHit {
		return stressRow("Largest concentration", risk.DirectionRebalance, risk.SeverityWatch, "Concentration is at or above the Rulebook's levels; rebalance this position without treating it as confirmed market stress.", evidence)
	}
	if unknown {
		return stressRow("Largest concentration", risk.DirectionDataQuality, risk.SeverityWatch, "The Rulebook could not measure every issuer; this is not a clean concentration pass.", evidence)
	}
	return stressRow("Largest concentration", "", risk.SeverityObserve, "No concentration trim required by the Rulebook's levels.", evidence)
}

func stressProtectionCoverageRow(p StressPortfolioSummary) StressRow {
	coverage := p.ProtectionCoverage
	if coverage == nil {
		return stressRow("Protection coverage", risk.DirectionDataQuality, risk.SeverityWatch, "Protection coverage is unavailable; use positions risk and open orders before relying on stop coverage.", "coverage unavailable")
	}
	evidence := formatProtectionCoverageEvidence(coverage)
	if coverage.Counts.OrphanedOrder > 0 || coverage.Counts.ReconcileRequired > 0 {
		return stressRow("Protection coverage", risk.DirectionRebalance, risk.SeverityWatch, "Reconcile stale protective orders before counting them as coverage.", evidence)
	}
	if coverage.Counts.Unprotected > 0 || coverage.Counts.Partial > 0 {
		guidance := "Review largest unprotected stock/ETF exposures before adding risk."
		// Naming the position turns "go look somewhere" into a decision the
		// row itself supports; the phrase shape mirrors the Monitor protection
		// panel ("largest unprotected SYM amount").
		if largest := largestUnprotectedPhrase(coverage); largest != "" {
			guidance = "Review largest unprotected stock/ETF exposures before adding risk; largest unprotected " + largest + "."
		}
		return stressRow("Protection coverage", risk.DirectionRebalance, risk.SeverityWatch, guidance, evidence)
	}
	if coverage.Counts.Unknown > 0 || coverage.Status == rpc.ProtectionCoverageStateUnknown {
		return stressRow("Protection coverage", risk.DirectionDataQuality, risk.SeverityWatch, "Open-order coverage is unknown; confirm open orders before relying on stop coverage.", evidence)
	}
	return stressRow("Protection coverage", "", risk.SeverityObserve, "No stock/ETF protection coverage issue in the current open-order ledger.", evidence)
}

func heldStressRow(p StressPortfolioSummary, m StressMarketSummary) StressRow {
	if len(p.HeldStress) == 0 {
		return stressRow("Held-name stress", "", risk.SeverityObserve, "No material held-name stress from existing positions data.", "no material held-name stress")
	}
	signals := heldStressSignals(p.HeldStress, m)
	direction, severity := heldStressRowState(signals)
	evidence := heldStressEvidence(p.HeldStress)
	switch direction {
	case risk.DirectionDefensive:
		return stressRow("Held-name stress", direction, severity, "Held-name stress aligns with confirmed market pressure; review material underlyings before smaller positions.", evidence)
	case risk.DirectionRebalance:
		return stressRow("Held-name stress", direction, severity, "Review material held names before adding risk; rebalance stressed names without treating this as market-confirmed defense.", evidence)
	case risk.DirectionDataQuality:
		return stressRow("Held-name stress", direction, severity, "Confirm held-name quotes and option bid/ask context before acting on those names.", evidence)
	default:
		return stressRow("Held-name stress", "", risk.SeverityObserve, "No material held-name stress from existing positions data.", evidence)
	}
}

func heldStressRowState(signals []risk.Signal) (risk.SignalDirection, risk.SignalSeverity) {
	var best *risk.Signal
	for i := range signals {
		if signals[i].Direction == risk.DirectionDataQuality {
			continue
		}
		if best == nil || signalSeverityRank(signals[i].Severity) > signalSeverityRank(best.Severity) {
			best = &signals[i]
		}
	}
	if best == nil {
		for i := range signals {
			if best == nil || signalSeverityRank(signals[i].Severity) > signalSeverityRank(best.Severity) {
				best = &signals[i]
			}
		}
	}
	if best == nil {
		return "", risk.SeverityObserve
	}
	return best.Direction, best.Severity
}

func stressOptionsRow(p StressPortfolioSummary, pos rpc.PositionsResult, m StressMarketSummary) StressRow {
	if pos.Portfolio == nil || pos.Portfolio.GreeksTotal == 0 {
		if len(pos.Options) > 0 {
			return stressRow("Options convexity", risk.DirectionDataQuality, risk.SeverityWatch, "Option positions are present but greeks coverage is unavailable; do not escalate options-specific actions from this snapshot.", "option greeks unavailable")
		}
		return stressRow("Options convexity", "", risk.SeverityObserve, "No option-greeks action from the current portfolio snapshot.", "no option greeks required")
	}
	coverage := float64(pos.Portfolio.GreeksCoverage) / float64(pos.Portfolio.GreeksTotal) * 100
	evidence := fmt.Sprintf("greeks %.0f%% covered (%s)", coverage, p.OptionGreeks)
	if coverage < stressPolicy.OptionGreeksMinCoveragePct {
		return stressRow("Options convexity", risk.DirectionDataQuality, risk.SeverityWatch, fmt.Sprintf("Do not escalate options-specific actions until greeks coverage is at least %.0f%%.", stressPolicy.OptionGreeksMinCoveragePct), evidence)
	}
	if pos.Portfolio.Gamma != nil && *pos.Portfolio.Gamma < 0 && m.EligibleRedClusters >= 2 && stressGovernedSeverityAllows(m, risk.SeverityAct) {
		return stressRow("Options convexity", risk.DirectionDefensive, risk.SeverityAct, "Reduce negative-gamma structures first; prefer defined-risk or hedged residuals.", evidence)
	}
	return stressRow("Options convexity", "", risk.SeverityObserve, "No option-convexity de-risking trigger.", evidence)
}

func stressDataQualityRow(m StressMarketSummary, r rpc.RegimeSnapshotResult) StressRow {
	if stressHasMarketDataIssue(m) && (m.RedClusters > 0 || m.YellowClusters > 0) {
		return stressRow("Ambiguity filter", risk.DirectionDataQuality, risk.SeverityWatch, "Some market inputs cannot be confirmed right now; treat the stress readings as tentative until those inputs report.", stressAmbiguityEvidence(m))
	}
	if stressHasMarketDataIssue(m) {
		return stressRow("Ambiguity filter", risk.DirectionDataQuality, risk.SeverityWatch, "Some market inputs are incomplete; treat this snapshot as partial until coverage and freshness recover.", stressAmbiguityEvidence(m))
	}
	if m.RankedClusters < 4 {
		return stressRow("Data quality gate", risk.DirectionDataQuality, risk.SeverityWatch, "Verify market coverage before action; fewer than four of six market clusters are reporting.", stressMarketEvidence(m))
	}
	if r.GammaZero.Status == rpc.RegimeStatusComputing || r.Breadth.Status == rpc.RegimeStatusComputing {
		return stressRow("Data quality gate", risk.DirectionDataQuality, risk.SeverityWatch, "Do not escalate on gamma/breadth while their data is still computing.", stressMarketEvidence(m))
	}
	return stressRow("Data quality gate", "", risk.SeverityObserve, "Market data coverage is sufficient for the stress policy.", stressMarketEvidence(m))
}

func stressOverallRow(direction risk.SignalDirection, severity risk.SignalSeverity, summary string, m StressMarketSummary, p StressPortfolioSummary) StressRow {
	return stressRow("Portfolio stress", direction, severity, summary, fmt.Sprintf("%s; %s", stressMarketEvidence(m), stressPortfolioEvidence(p)))
}

const (
	stressMarketNone      = "none"
	stressMarketPartial   = "partial"
	stressMarketConfirmed = "confirmed"
	stressMarketBlocked   = "blocked"

	stressPortfolioFitUnknown = "unknown"
	stressPortfolioFitLow     = "low"
	stressPortfolioFitMedium  = "medium"
	stressPortfolioFitHigh    = "high"

	stressInputOK       = "ok"
	stressInputWarming  = "warming"
	stressInputDegraded = "degraded"
	stressInputFailed   = "failed"

	stressActionStandDown     = "stand_down"
	stressActionWatch         = "watch"
	stressActionDefend        = "defend"
	stressActionRebalance     = "rebalance"
	stressActionDeploy        = "deploy"
	stressActionConfirmInputs = "confirm_inputs"
)

func stressRatesCreditRow(p StressPortfolioSummary) (StressRow, bool) {
	b := p.BondRisk
	if b == nil {
		return StressRow{}, false
	}
	pct := func(v *float64) string {
		if v == nil {
			return "of an unknown NLV"
		}
		return fmt.Sprintf("%.1f%% NLV", *v)
	}
	evidence := fmt.Sprintf("bonds %s; a one-point rise in yields costs %s; non-government %s",
		pct(b.PctNLV), pct(b.RateShockLossPctNLV), pct(b.NonGovernmentPctNLV))
	if len(b.Issuers) > 0 {
		evidence += fmt.Sprintf("; largest issuer %s %s", b.Issuers[0].Issuer, pct(b.Issuers[0].PctNLV))
	}
	if n := len(b.Unmeasured); n > 0 {
		evidence += fmt.Sprintf("; %d bond line(s) not in the sums", n)
	}
	return stressRow("Rates and credit", "", risk.SeverityObserve, "Measurement only: no bond limit is set yet.", evidence), true
}
