// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stress

import (
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/regime"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
)

func stressMarketConfirmation(m StressMarketSummary) string {
	if m.RankedClusters < 4 {
		return stressMarketBlocked
	}
	if confirmedMarketStress(m) || confirmedConstructiveTape(m) {
		return stressMarketConfirmed
	}
	if partialMarketPressure(m) || partialConstructiveTape(m) {
		return stressMarketPartial
	}
	return stressMarketNone
}

// stressGovernedSeverityAllows reports whether cluster-count evidence may
// carry want-grade weight given the regime lifecycle's governed severity.
// The lifecycle is the authority on heuristic cluster severity: its governor
// holds confirmed_stress at watch (and panic at act) while confirming
// thresholds are pending backtest with no tape co-sign, or while confirming
// clusters are quality-impaired. Consuming that governed grade here keeps the
// desk from re-deriving act/urgent off raw eligible counts — the last policy
// copy left once cluster bands moved onto the shared rpc combination.
// Tape-driven arms never route through this gate: the tape is its own
// co-signature, mirroring the governor's own exemption. Snapshots
// without a ranked stress lifecycle stage fail open to the raw counts.
func stressGovernedSeverityAllows(m StressMarketSummary, want risk.SignalSeverity) bool {
	switch m.RegimePosture.Stage {
	case rpc.LifecycleConfirmedStress, rpc.LifecyclePanic:
		severity := risk.SignalSeverity(strings.ToLower(strings.TrimSpace(m.RegimePosture.Severity)))
		return severityRankAtLeast(severity, want)
	}
	return true
}

// stressClusterStressed is the act-grade market-stress context used by
// portfolio-side escalation: governed-confirmable eligible reds, or tape
// confirmation.
func stressClusterStressed(m StressMarketSummary) bool {
	return (m.EligibleRedClusters >= 2 && stressGovernedSeverityAllows(m, risk.SeverityAct)) || confirmedTapeStress(m)
}

func confirmedMarketStress(m StressMarketSummary) bool {
	return (m.EligibleRedClusters >= 2 && len(unhealthyConfirmingClusters(m)) == 0 && stressGovernedSeverityAllows(m, risk.SeverityAct)) || confirmedTapeStress(m)
}

// stressClusterWarning reports whether a cluster arm opens a market warning
// in the regime read: a red that confirms, a stress witness that warns
// without confirming, or three clusters at yellow or worse with a witness
// among them. The regime's tape arms are left out; Stress has its own.
func stressClusterWarning(m StressMarketSummary) bool {
	return slices.ContainsFunc(m.WarningOpeners, func(arm string) bool {
		return arm != rpc.RegimeWarningSPYTape && arm != rpc.RegimeWarningVIXTape
	})
}

// stressUnconfirmedSignals lists what a surface may name beside the confirmed
// reds, in cluster order with the cash widening last, row by row from the
// shared combination (regime.RowStandings). A stress witness the regime
// names as provisional warns without confirming. A co-sign red beside a
// standing witness waits on its own gate. A co-sign red with no witness
// standing is context, also inside a credit cluster whose cash row is the
// red that warns. Each carries the reader's name of the row that is red.
func stressUnconfirmedSignals(r rpc.RegimeSnapshotResult, m StressMarketSummary) []rpc.StressUnconfirmedSignal {
	standings := regime.RowStandings(&r)
	var out []rpc.StressUnconfirmedSignal
	for _, cluster := range rpc.RegimeClusterNames {
		if !slices.Contains(m.UnconfirmedRedClusterNames, cluster) {
			continue
		}
		var witnesses []string
		var coSigns []rpc.StressUnconfirmedSignal
		for _, row := range standings {
			if rpc.RegimeIndicatorCluster(row.Indicator) != cluster || row.Red == "" {
				continue
			}
			switch {
			case row.Role == rpc.RegimeRoleWitness:
				witnesses = append(witnesses, row.Name)
			case row.Red == rpc.RegimeRedContext:
				coSigns = append(coSigns, rpc.StressUnconfirmedSignal{Cluster: cluster, Name: row.Name, Role: rpc.StressSignalContext})
			case row.Red == rpc.RegimeRedWaiting:
				coSigns = append(coSigns, rpc.StressUnconfirmedSignal{Cluster: cluster, Name: row.Name, Role: rpc.StressSignalWaiting})
			}
		}
		if slices.Contains(m.WarningOpeners, rpc.RegimeWarningProvisionalWitness+":"+cluster) {
			name := strings.Join(witnesses, " and ")
			if name == "" {
				// A red the cluster holds with no row red: keep the cluster key.
				name = cluster
			}
			out = append(out, rpc.StressUnconfirmedSignal{Cluster: cluster, Name: name, Role: rpc.StressSignalWitness})
		}
		out = append(out, coSigns...)
	}
	if slices.Contains(m.WarningOpeners, rpc.RegimeWarningCashWidening) {
		out = append(out, rpc.StressUnconfirmedSignal{Cluster: "credit", Name: rpc.RegimeCashWideningName(), Role: rpc.StressSignalWidening})
	}
	if slices.Contains(m.WarningOpeners, rpc.RegimeWarningWitnessUnavailable) {
		// What a dark-witness warning rests on, in row order: the witness
		// nobody can read, and every co-sign at yellow or red, also one the
		// list names as context above.
		unavailable, weak := regime.DarkWitnessCause(&r)
		for _, row := range standings {
			role := ""
			switch {
			case row.Role == rpc.RegimeRoleWitness && slices.Contains(unavailable, row.Name):
				role = rpc.StressSignalUnavailable
			case row.Role == rpc.RegimeRoleCoSign && slices.Contains(weak, row.Name):
				role = rpc.StressSignalWeak
			default:
				continue
			}
			out = append(out, rpc.StressUnconfirmedSignal{Cluster: rpc.RegimeIndicatorCluster(row.Indicator), Name: row.Name, Role: role})
		}
	}
	return out
}

func stressSignalName(s rpc.StressUnconfirmedSignal) string    { return s.Name }
func stressSignalCluster(s rpc.StressUnconfirmedSignal) string { return s.Cluster }

// stressUnconfirmed returns one field of the unconfirmed signals that have
// one of the given roles, in served order.
func stressUnconfirmed(m StressMarketSummary, field func(rpc.StressUnconfirmedSignal) string, roles ...string) []string {
	var out []string
	for _, signal := range m.UnconfirmedSignals {
		if slices.Contains(roles, signal.Role) {
			out = append(out, field(signal))
		}
	}
	return out
}

// stressProvisionalCause names what warns without confirming, for the early
// warning sentences: the witness clusters that are red, then the cash
// widening, then a witness nobody can read beside the co-signs that are
// weak ("volatility term structure unavailable; ETF credit proxy and
// breadth weak"). Empty when nothing does.
func stressProvisionalCause(m StressMarketSummary) string {
	var parts []string
	if witnesses := stressUnconfirmed(m, stressSignalCluster, rpc.StressSignalWitness); len(witnesses) > 0 {
		slices.Sort(witnesses)
		parts = append(parts, stressClusterList(witnesses)+" red")
	}
	parts = append(parts, stressUnconfirmed(m, stressSignalName, rpc.StressSignalWidening)...)
	if unavailable := stressUnconfirmed(m, stressSignalName, rpc.StressSignalUnavailable); len(unavailable) > 0 {
		weak := stressUnconfirmed(m, stressSignalName, rpc.StressSignalWeak)
		parts = append(parts, humanList(strings.Join(unavailable, ","))+" unavailable; "+humanList(strings.Join(weak, ","))+" weak")
	}
	return strings.Join(parts, " and ")
}

func partialMarketPressure(m StressMarketSummary) bool {
	return m.RedClusters >= 1 ||
		stressClusterWarning(m) ||
		(stressTapeConfirmable(m) &&
			(pctAtMost(stressSPYMove(m), stressPolicy.SPYDropPct) ||
				pctAtLeast(m.VIXChangePct, stressPolicy.VIXSpikePct)))
}

func confirmedConstructiveTape(m StressMarketSummary) bool {
	return stressTapeConfirmable(m) &&
		(pctAtLeast(stressSPYMove(m), stressPolicy.SPYHardRallyPct) ||
			pctAtMost(m.VIXChangePct, stressPolicy.VIXHardCrushPct))
}

func partialConstructiveTape(m StressMarketSummary) bool {
	return stressTapeConfirmable(m) &&
		(pctAtLeast(stressSPYMove(m), stressPolicy.SPYRallyPct) ||
			pctAtMost(m.VIXChangePct, stressPolicy.VIXCrushPct))
}

func stressPortfolioFit(p StressPortfolioSummary, signals []risk.Signal) string {
	if p.NetLiquidation <= 0 {
		return stressPortfolioFitUnknown
	}
	hasMedium := false
	blindExposure := false
	for _, sig := range signals {
		if len(sig.BlockedBy) > 0 || sig.Direction == risk.DirectionDataQuality {
			// A skipped exposure-family signal means the classifier is blind
			// on that axis. "Low" must remain a measurement; when the
			// measuring signals themselves are blocked or data-quality, the
			// honest default is unknown, never low.
			switch sig.ID {
			case risk.SignalGrossExposureHigh,
				risk.SignalNetDeltaHigh,
				risk.SignalGrossDeltaHigh,
				risk.SignalSingleNameExposureHigh,
				risk.SignalSingleNameDeltaHigh,
				risk.SignalShortConvexityHigh,
				risk.SignalOptionGreeksDegraded:
				blindExposure = true
			}
			continue
		}
		switch sig.ID {
		case risk.SignalGrossExposureHigh,
			risk.SignalNetDeltaHigh,
			risk.SignalGrossDeltaHigh,
			risk.SignalSingleNameExposureHigh,
			risk.SignalSingleNameDeltaHigh,
			risk.SignalHeldUnderlyingPnLShock,
			risk.SignalHeldOptionExpiryConcentration,
			risk.SignalShortConvexityHigh:
			return stressPortfolioFitHigh
		case risk.SignalMarginCushionLow,
			risk.SignalLookAheadCushionLow,
			risk.SignalPortfolioPnLShock,
			risk.SignalOptionGreeksDegraded:
			hasMedium = true
		}
	}
	if hasMedium {
		return stressPortfolioFitMedium
	}
	if blindExposure {
		return stressPortfolioFitUnknown
	}
	return stressPortfolioFitLow
}

// stressPortfolioAlertRelevant is the single policy copy for "does this
// snapshot concern the live portfolio enough to alert on": only a low-fit,
// flat book (no held stress, every exposure print under 0.5% NLV) is market
// weather rather than a portfolio alert. Unknown fit stays relevant — an
// unmeasurable portfolio must never be silenced. The app alert gate and the
// SPA preview gate read the stamped PortfolioAlertRelevant field instead of
// re-deriving these edge cases.
func stressPortfolioAlertRelevant(r *StressResult) bool {
	if r.PortfolioFit != stressPortfolioFitLow {
		return true
	}
	p := r.Portfolio
	if len(p.HeldStress) > 0 {
		return true
	}
	for _, value := range []*float64{
		p.GrossExposurePctNLV,
		p.NetDeltaPctNLV,
		p.GrossDeltaPctNLV,
		p.LargestExposurePct,
		p.LargestDeltaPctNLV,
	} {
		if value != nil && math.Abs(*value) >= 0.5 {
			return true
		}
	}
	return false
}

func stressInputHealth(in StressInput, m StressMarketSummary, sourceIssues []stressSourceIssue, now time.Time) string {
	switch {
	case in.Account.NetLiquidation <= 0:
		return stressInputFailed
	case stressAccountDailyPnLFailed(in.Account, now):
		if in.Account.DailyPnLObservation != nil {
			return stressInputDegraded
		}
		return stressInputWarming
	case len(sourceIssues) > 0 || stressHasMarketDataIssue(m):
		return stressInputDegraded
	default:
		return stressInputOK
	}
}

func stressDecisionState(marketConfirmation, portfolioFit, inputHealth string, m StressMarketSummary, signals []risk.Signal) (risk.SignalDirection, risk.SignalSeverity) {
	if inputHealth == stressInputFailed || marketConfirmation == stressMarketBlocked {
		return risk.DirectionDataQuality, risk.SeverityWatch
	}
	if stressHasConfirmedConstructiveSignal(signals) && inputHealth == stressInputOK && portfolioFit == stressPortfolioFitLow {
		return risk.DirectionConstructive, risk.SeverityWatch
	}
	if marketConfirmation == stressMarketConfirmed && portfolioFit == stressPortfolioFitHigh {
		if inputHealth == stressInputOK {
			if stressHasUrgentPortfolioShape(signals) {
				return risk.DirectionDefensive, risk.SeverityUrgent
			}
			if stressPanicMarket(m) {
				return risk.DirectionDefensive, risk.SeverityUrgent
			}
			return risk.DirectionDefensive, risk.SeverityAct
		}
		return risk.DirectionDefensive, risk.SeverityWatch
	}
	if marketConfirmation == stressMarketConfirmed && portfolioFit == stressPortfolioFitMedium {
		return risk.DirectionDefensive, risk.SeverityWatch
	}
	if marketConfirmation == stressMarketConfirmed && portfolioFit == stressPortfolioFitLow {
		return risk.DirectionDefensive, risk.SeverityWatch
	}
	if marketConfirmation == stressMarketPartial && (portfolioFit == stressPortfolioFitHigh || portfolioFit == stressPortfolioFitMedium) {
		return risk.DirectionDefensive, risk.SeverityWatch
	}
	if marketConfirmation == stressMarketPartial && portfolioFit == stressPortfolioFitLow {
		return risk.DirectionDefensive, risk.SeverityWatch
	}
	// Unmeasured exposure against live market pressure keeps the defensive
	// watch frame: the market signal is real and must not be demoted to a
	// data-quality footnote just because the portfolio side is blind.
	if (marketConfirmation == stressMarketConfirmed || marketConfirmation == stressMarketPartial) && portfolioFit == stressPortfolioFitUnknown {
		return risk.DirectionDefensive, risk.SeverityWatch
	}
	if marketConfirmation == stressMarketNone && portfolioFit == stressPortfolioFitHigh {
		return risk.DirectionRebalance, risk.SeverityWatch
	}
	if inputHealth == stressInputWarming || inputHealth == stressInputDegraded {
		return risk.DirectionDataQuality, risk.SeverityWatch
	}
	return "", risk.SeverityObserve
}

func stressHasUrgentPortfolioShape(signals []risk.Signal) bool {
	for _, sig := range signals {
		if len(sig.BlockedBy) > 0 || !severityRankAtLeast(sig.Severity, risk.SeverityUrgent) {
			continue
		}
		switch sig.ID {
		case risk.SignalGrossExposureHigh,
			risk.SignalNetDeltaHigh,
			risk.SignalGrossDeltaHigh,
			risk.SignalSingleNameExposureHigh,
			risk.SignalSingleNameDeltaHigh,
			risk.SignalShortConvexityHigh:
			return true
		}
	}
	return false
}

func stressHasConfirmedConstructiveSignal(signals []risk.Signal) bool {
	for _, sig := range signals {
		if sig.Direction == risk.DirectionConstructive && severityRankAtLeast(sig.Severity, risk.SeverityWatch) && len(sig.BlockedBy) == 0 {
			return true
		}
	}
	return false
}

func stressPanicMarket(m StressMarketSummary) bool {
	return (m.EligibleRedClusters >= 3 && stressGovernedSeverityAllows(m, risk.SeverityUrgent)) ||
		(stressTapeConfirmable(m) &&
			(pctAtMost(stressSPYMove(m), stressPolicy.SPYCrashPct) ||
				(pctAtLeast(m.VIXChangePct, stressPolicy.VIXHardSpikePct) && m.EligibleRedClusters >= 1)))
}

func stressAction(direction risk.SignalDirection, severity risk.SignalSeverity, marketConfirmation, portfolioFit, inputHealth string) string {
	if inputHealth == stressInputFailed || marketConfirmation == stressMarketBlocked {
		return stressActionConfirmInputs
	}
	if direction == risk.DirectionDataQuality {
		if portfolioFit == stressPortfolioFitHigh && marketConfirmation == stressMarketPartial {
			return stressActionWatch
		}
		return stressActionConfirmInputs
	}
	if direction == risk.DirectionDefensive {
		if severityRankAtLeast(severity, risk.SeverityAct) && marketConfirmation == stressMarketConfirmed && portfolioFit == stressPortfolioFitHigh && inputHealth == stressInputOK {
			return stressActionDefend
		}
		return stressActionWatch
	}
	if direction == risk.DirectionRebalance {
		return stressActionRebalance
	}
	if direction == risk.DirectionConstructive {
		if marketConfirmation == stressMarketConfirmed && inputHealth == stressInputOK {
			return stressActionDeploy
		}
		return stressActionWatch
	}
	if severity == risk.SeverityWatch {
		return stressActionWatch
	}
	return stressActionStandDown
}

func stressPlannerModeFromAction(action string) risk.PlannerMode {
	switch action {
	case stressActionConfirmInputs:
		return risk.PlannerModeConfirmData
	case stressActionDefend:
		return risk.PlannerModeDefend
	case stressActionRebalance:
		return risk.PlannerModeRebalance
	case stressActionDeploy:
		return risk.PlannerModeDeploy
	case stressActionWatch:
		return risk.PlannerModeStage
	default:
		return risk.PlannerModeNone
	}
}

func stressPlannerReadinessFromAction(action string, severity risk.SignalSeverity, inputHealth string) risk.PlannerReadiness {
	switch action {
	case stressActionConfirmInputs:
		return risk.PlannerReadinessBlocked
	case stressActionDefend, stressActionDeploy:
		if inputHealth == stressInputOK {
			return risk.PlannerReadinessReady
		}
		return risk.PlannerReadinessPrestage
	case stressActionRebalance:
		return risk.PlannerReadinessReady
	case stressActionWatch:
		return risk.PlannerReadinessPrestage
	default:
		if severity == risk.SeverityWatch {
			return risk.PlannerReadinessWatch
		}
		return risk.PlannerReadinessNone
	}
}

func stressDecisionSummary(r StressResult) string {
	switch r.Action {
	case stressActionDefend:
		return "Market stress is confirmed against a vulnerable portfolio; review defensive actions."
	case stressActionWatch:
		if r.PortfolioFit == stressPortfolioFitLow {
			if r.MarketConfirmation == stressMarketConfirmed {
				return "Market stress is confirmed, but your exposure is low; keep watching — no reductions needed."
			}
			return stressPartialMarketSummary(r.Market) + ", but your exposure is low; keep watching — no reductions needed."
		}
		if r.PortfolioFit == stressPortfolioFitUnknown {
			head := "Market stress is confirmed"
			if r.MarketConfirmation != stressMarketConfirmed {
				head = stressPartialMarketSummary(r.Market)
			}
			return head + ", and your portfolio exposure could not be measured from this snapshot; verify exposure before relying on this reading."
		}
		if r.MarketConfirmation == stressMarketPartial {
			return stressPartialMarketSummary(r.Market) + " and the portfolio is exposed; freeze new risk and stage reductions."
		}
		return "Watch this portfolio against market weather; do not run a major action from this snapshot alone."
	case stressActionRebalance:
		return "Portfolio shape is outside risk limits, but market stress is not confirmed; rebalance through the portfolio-risk workflow."
	case stressActionDeploy:
		return "Constructive pressure is present and input health is clean; deploy only inside risk budget."
	case stressActionConfirmInputs:
		return "Confirm input health before treating this stress read as a market-context signal."
	default:
		return "No market-context stress action."
	}
}

func stressPartialMarketSummary(m StressMarketSummary) string {
	if cause := stressProvisionalCause(m); m.EligibleRedClusters == 0 && cause != "" {
		return "An early market warning is flashing (" + cause + ", not confirmed yet)"
	}
	if m.EligibleRedClusters >= 2 && !stressGovernedSeverityAllows(m, risk.SeverityAct) {
		return "Confirmed market stress is held at watch by regime policy"
	}
	return "Market pressure is building"
}
