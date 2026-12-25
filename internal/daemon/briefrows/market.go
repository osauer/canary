// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefrows

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/gammazero"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/stress"
	"github.com/osauer/canary/v5/internal/wording"
)

// Market stays pure: it also returns the computed stress
// result so composeBrief (the method) can journal it as stress evidence
// without this function taking on daemon state.
func Market(now time.Time, acct *rpc.AccountResult, pos *rpc.PositionsResult,
	regime *rpc.RegimeSnapshotResult, breadth *rpc.BreadthSPXResult, gamma *rpc.GammaZeroSPXResult,
	events *rpc.MarketEventsResult, concentration *rpc.StressConcentration, netExposure *rpc.StressNetExposure, margin *rpc.StressMarginHeadroom,
	acctErr, posErr, regimeErr, breadthErr, eventsErr error, sessionOpen bool) (rpc.BriefMarketSection, rpc.StressResult) {
	out := rpc.BriefMarketSection{}
	if regimeErr != nil || regime == nil {
		out.Regime.BriefRowState = briefview.UnavailableState("regime snapshot unavailable: " + wording.ErrorText(regimeErr))
	} else {
		out.Regime.BriefRowState = briefview.OKState("daemon regime lifecycle and composite verdict")
		out.Regime.Stage = regime.Posture.Stage
		if out.Regime.Stage == "" {
			out.Regime.Stage = regime.Lifecycle.Stage
		}
		out.Regime.Verdict = regime.Composite.Verdict
		if len(regime.WarningDetails) > 0 || out.Regime.Stage == "" || out.Regime.Verdict == "" {
			out.Regime.BriefRowState = briefview.DegradedState("regime returned partial or unclassified evidence")
		}
		if health := regime.AuthorityHealth; health != nil {
			switch health.Status {
			case rpc.RegimeAuthorityUnavailable:
				out.Regime.BriefRowState = briefview.UnavailableState("daemon Regime last-good authority is unavailable")
			case rpc.RegimeAuthorityStale:
				out.Regime.BriefRowState = briefview.DegradedState("daemon Regime verdict is retained stale last-good context")
			case rpc.RegimeAuthorityFresh:
				if health.FailureCode != rpc.RegimeAuthorityFailureNone {
					out.Regime.BriefRowState = briefview.DegradedState("daemon Regime last-good is fresh but its latest authority operation failed")
				}
			default:
				out.Regime.BriefRowState = briefview.UnavailableState("daemon Regime authority health is invalid")
			}
		}
	}
	if breadthErr != nil || breadth == nil {
		out.Breadth.BriefRowState = briefview.UnavailableState("breadth snapshot unavailable: " + wording.ErrorText(breadthErr))
	} else if breadth.State != rpc.BreadthStateReady {
		out.Breadth.BriefRowState = briefview.DegradedState("breadth source is " + string(breadth.State))
	} else {
		// Name the session on every row. A reading is one trading day's close
		// and the engine keeps serving the last converged one rather than
		// publishing below its coverage threshold, so an undated row shows a
		// stalled lane's numbers as if they were today's.
		detail := "S&P 500 constituent breadth · " + breadth.SessionKey + " session"
		switch {
		case !breadth.Stale:
			out.Breadth.BriefRowState = briefview.OKState(detail)
		case spx.PublicationPending(breadth.SessionKey, breadth.Refreshing, now):
			// The ordinary post-close window: the newer session's fan-out is
			// running and still inside its bounded deadline. Degrading here
			// would light the row for ~90 min after every close.
			out.Breadth.BriefRowState = briefview.OKState(detail + "; the newer session is still computing")
		default:
			out.Breadth.BriefRowState = briefview.DegradedState(detail + "; a newer session is overdue")
		}
		out.Breadth.PctAbove50DMA = new(breadth.PctAbove50DMA)
		out.Breadth.PctAbove200DMA = breadth.PctAbove200DMA
		out.Breadth.NetNewHighsPct = breadth.NetNewHighsPct
		out.Breadth.MemberCount, out.Breadth.Coverage50 = breadth.MemberCount, breadth.Coverage50
		out.Breadth.Coverage200, out.Breadth.CoverageHighsLows = breadth.Coverage200, breadth.CoverageHighsLows
	}
	if breadth != nil {
		out.Breadth.AsOf, out.Breadth.DataType = breadth.AsOf, breadth.DataType
	}
	out.Gamma = composeBriefGamma(gamma, sessionOpen, now)
	stressInput := rpc.StressInput{Now: now}
	if acct != nil {
		stressInput.Account = *acct
	}
	if pos != nil {
		stressInput.Positions = *pos
	}
	if regime != nil {
		stressInput.Regime = *regime
	}
	if events != nil {
		stressInput.MarketEvents = *events
	}
	stressInput.Concentration = concentration
	stressInput.NetExposure = netExposure
	stressInput.MarginHeadroom = margin
	can := stress.ComputeStress(stressInput)
	out.Stress = rpc.BriefStressRow{
		BriefRowState: briefview.OKState("pure stress composition over daemon snapshots"),
		Action:        can.Action, Severity: string(can.Severity), Summary: can.Summary,
	}
	if acctErr != nil || posErr != nil || regimeErr != nil || eventsErr != nil || can.InputHealth != "ok" {
		out.Stress.BriefRowState = briefview.DegradedState("stress inputs are partial; unavailable sources remain explicit")
	}
	out.BriefRowState = SectionState("market", out.Regime.BriefRowState, out.Breadth.BriefRowState, out.Gamma.BriefRowState, out.Stress.BriefRowState)
	return out, can
}

func composeBriefGamma(env *rpc.GammaZeroSPXResult, sessionOpen bool, now time.Time) rpc.BriefGammaRow {
	row := rpc.BriefGammaRow{BriefRowState: briefview.UnavailableState("dealer gamma cache is unavailable")}
	if env == nil {
		return row
	}
	if env.Status != rpc.GammaZeroStatusReady || env.Result == nil {
		cadence := regimecore.GammaOperationalCadence(env, now)
		row.BriefRowState = briefview.DegradedState("dealer gamma source is " + env.Status + " (" + cadence + ")")
		return row
	}
	computed := env.Result
	if spx := computed.PerIndex["SPX"]; spx != nil {
		computed = spx
	}
	row.Underlying = gammazero.UnderlyingLabel(computed)
	row.Regime = rpc.GammaComputedRegime(computed)
	row.Insight = gammazero.BuildInsight(computed)
	row.Quality = computed.Quality
	row.WarningDetails = append([]rpc.GammaWarningDetail(nil), computed.WarningDetails...)
	row.ProfileMetrics = computed.ProfileMetrics
	row.BriefRowState = briefview.OKState(row.Underlying + " modeled gamma versus spot")
	if computed.SpotUnderlying > 0 {
		row.Spot = new(computed.SpotUnderlying)
	}
	row.ZeroGamma, row.GapPct, row.GammaSign, row.AsOf = computed.ZeroGamma, computed.GapPct, computed.GammaSign, computed.AsOf
	cadence := regimecore.GammaOperationalCadence(env, now)
	if !sessionOpen && cadence == rpc.DataCadenceNotDue {
		row.BriefRowState = briefview.OKState("dealer gamma is last-completed-session context; no newer regular-session compute is due")
	} else if cadence == rpc.DataCadenceMissedSession || cadence == rpc.DataCadenceUnknown {
		row.BriefRowState = briefview.DegradedState("dealer gamma process health is " + cadence)
	}
	if row.Spot == nil || (row.ZeroGamma == nil && row.GammaSign == "") {
		row.BriefRowState = briefview.DegradedState("gamma result lacks a complete spot/zero-crossing classification")
	}
	if computed.Quality != nil && computed.Quality.Rankability != rpc.GammaRankabilityRankable &&
		!(cadence == rpc.DataCadenceNotDue && !sessionOpen && gammaRankabilityCadenceOnly(computed.Quality)) {
		row.BriefRowState = briefview.DegradedState("gamma is context-only: " + computed.Quality.RankabilityReason)
	}
	if computed.Quality == nil {
		row.BriefRowState = briefview.DegradedState("gamma quality is unavailable")
	}
	if computed.Scope == rpc.GammaZeroScopeSPY {
		row.BriefRowState = briefview.DegradedState("SPY proxy context only; canonical SPX gamma is unavailable")
	}
	return row
}

func gammaRankabilityCadenceOnly(quality *rpc.GammaSignalQuality) bool {
	if quality == nil {
		return false
	}
	reason := strings.ToLower(strings.TrimSpace(quality.RankabilityReason))
	return strings.Contains(reason, "market is closed") || strings.Contains(reason, "prior session")
}
