// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package stress

import (
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/regime"
	"github.com/osauer/canary/v4/internal/regimerows"
	"github.com/osauer/canary/v4/internal/rpc"
)

func summarizeStressMarket(r rpc.RegimeSnapshotResult, now time.Time) StressMarketSummary {
	posture := r.Posture
	if posture.Label == "" && posture.Tone == "" {
		posture = regime.BuildPosture(&r)
	}
	out := StressMarketSummary{
		RegimeVerdict: r.Composite.Verdict,
		RegimePosture: posture,
		SPYPrice:      r.HYGSPYDivergence.SPYPrice,
		SPYChangePct:  r.HYGSPYDivergence.SPYChangePct,
		VIX:           r.VIXTermStructure.VIX,
		VIXChangePct:  r.VIXTermStructure.VIXChangePct,
	}
	out.TapeSessionState, out.TapeSessionReason, out.TapeNextOpen = stressTapeSession(now)
	out.SPYChangeNotCurrent = out.SPYChangePct != nil && stressTapeConfirmable(out) &&
		!rpc.RegimeCurrencyMayConfirm(rpc.RegimeSPYTapeCurrency(r))
	contextClusters := stressMarketContextClusters(r, now)
	// Shared rpc combination: raw worst-of bands, eligibility-keyed
	// isolated-red downgrades, and the eligible/provisional split. Stress
	// previously recomputed this from raw bands (a third policy copy) and
	// confirmed "market stress" on two marginal reds — a false positive on
	// the surface the user actually watches.
	cb := regime.BuildClusterBands(&r)
	clusterBands := map[string]string{}
	for i, name := range rpc.RegimeClusterNames {
		clusterBands[name] = cb.Confirmed[i]
		eligible := cb.Confirmed[i] == "red" && cb.Eligible[i]
		if eligible {
			out.EligibleRedClusterNames = append(out.EligibleRedClusterNames, name)
		}
		if cb.Raw[i] == "red" && !eligible {
			out.UnconfirmedRedClusterNames = append(out.UnconfirmedRedClusterNames, name)
		}
	}
	statuses := map[string][]string{
		"vol":     {r.VIXTermStructure.Status, r.VolOfVol.Status},
		"credit":  {r.HYGSPYDivergence.Status, r.CreditSpreads.Status},
		"funding": {r.FundingStress.Status},
		"fx":      {r.USDJPY.Status},
		"gamma":   {r.GammaZero.Status},
		"breadth": {r.Breadth.Status},
	}
	rowMeta := map[string][]rpc.RegimeIndicatorMeta{
		"vol":     {r.VIXTermStructure.RegimeIndicatorMeta, r.VolOfVol.RegimeIndicatorMeta},
		"credit":  {r.HYGSPYDivergence.RegimeIndicatorMeta, r.CreditSpreads.RegimeIndicatorMeta},
		"funding": {r.FundingStress.RegimeIndicatorMeta},
		"fx":      {r.USDJPY.RegimeIndicatorMeta},
		"gamma":   {r.GammaZero.RegimeIndicatorMeta},
		"breadth": {r.Breadth.RegimeIndicatorMeta},
	}
	for name, clusterBand := range clusterBands {
		switch clusterBand {
		case "red":
			out.RedClusterNames = append(out.RedClusterNames, name)
		case "yellow":
			out.YellowClusterNames = append(out.YellowClusterNames, name)
		}
		if clusterBand == "" {
			out.UnrankedClusters++
		} else {
			out.RankedClusters++
		}
		status := weakestStatus(statuses[name])
		if status == rpc.RegimeStatusComputing {
			out.ComputingClusters = append(out.ComputingClusters, name)
		}
		if status == rpc.RegimeStatusStale && !contextClusters[name] &&
			!stressClusterStaleNotDue(statuses[name], rowMeta[name]) {
			out.StaleClusters = append(out.StaleClusters, name)
		}
		if clusterBand == "" {
			if !contextClusters[name] {
				out.AmbiguousClusters = append(out.AmbiguousClusters, name)
			}
		} else if !contextClusters[name] && (status == rpc.RegimeStatusError || status == rpc.RegimeStatusUnavailable || status == rpc.RegimeStatusComputing) {
			out.PartialClusters = append(out.PartialClusters, name)
		}
	}
	if stressGammaDegraded(r) {
		out.DegradedClusters = append(out.DegradedClusters, "gamma")
	}
	slices.Sort(out.RedClusterNames)
	slices.Sort(out.YellowClusterNames)
	slices.Sort(out.EligibleRedClusterNames)
	slices.Sort(out.UnconfirmedRedClusterNames)
	// The regime's own list of what opens a market warning decides which of
	// those reds is a warning (stressUnconfirmedSignals).
	out.WarningOpeners = regime.WarningOpeners(&r)
	slices.Sort(out.AmbiguousClusters)
	slices.Sort(out.PartialClusters)
	slices.Sort(out.ComputingClusters)
	slices.Sort(out.DegradedClusters)
	slices.Sort(out.StaleClusters)
	out.UnconfirmedSignals = stressUnconfirmedSignals(r, out)
	if len(stressUnconfirmed(out, stressSignalName, rpc.StressSignalContext)) > 0 {
		out.ContextNote = rpc.RegimeContextNote
	}
	out.RedClusters = len(out.RedClusterNames)
	out.EligibleRedClusters = len(out.EligibleRedClusterNames)
	out.YellowClusters = len(out.YellowClusterNames)
	return out
}

func stressMarketContextClusters(r rpc.RegimeSnapshotResult, now time.Time) map[string]bool {
	out := map[string]bool{}
	if _, scheduled := regime.ClusterScheduledContext(r, "gamma"); scheduled || stressGammaContextOnly(r.GammaZero) {
		out["gamma"] = true
	}
	if stressVolClosedSessionContext(r, now) {
		out["vol"] = true
	}
	return out
}

func stressGammaContextOnly(g rpc.RegimeGammaZero) bool {
	return g.Envelope.Result != nil &&
		g.Envelope.Result.Quality != nil &&
		g.Envelope.Result.Quality.Rankability == rpc.GammaRankabilityContextOnly &&
		g.Freshness != nil && rpc.RegimeCurrencyScheduled(g.Freshness.Class)
}

func stressVolClosedSessionContext(r rpc.RegimeSnapshotResult, _ time.Time) bool {
	return r.VIXTermStructure.Freshness != nil &&
		r.VIXTermStructure.Freshness.Class == rpc.RegimeFreshnessNotDue
}

func stressMarketIndicators(r rpc.RegimeSnapshotResult, now time.Time) []StressMarketIndicator {
	if now.IsZero() {
		now = time.Now()
	}
	contextClusters := stressMarketContextClusters(r, now)
	// What each red row is worth, decided once by the shared combination
	// from the served bands.
	cb := regime.BuildClusterBands(&r)
	rows := []struct {
		indicator   string
		cluster     string
		row         regimerows.Row
		asOf        *rpc.RegimeAsOfSummary
		date        string
		status      string
		trip        string
		thresholds  *rpc.RegimeThresholds
		eligibility *rpc.RegimeEligibility
	}{
		{indicator: rpc.RegimeIndicatorVIXTerm, cluster: "vol", row: regimerows.VIXTerm(now, r.VIXTermStructure), asOf: r.VIXTermStructure.AsOf, status: r.VIXTermStructure.Status, trip: stressIndicatorTrip(r.VIXTermStructure.Thresholds), thresholds: r.VIXTermStructure.Thresholds, eligibility: r.VIXTermStructure.Eligibility},
		{indicator: rpc.RegimeIndicatorVolOfVol, cluster: "vol", row: regimerows.VolOfVol(now, r.VolOfVol), asOf: r.VolOfVol.AsOf, date: r.VolOfVol.AsOfDate, status: r.VolOfVol.Status, trip: stressIndicatorTrip(r.VolOfVol.Thresholds), thresholds: r.VolOfVol.Thresholds, eligibility: r.VolOfVol.Eligibility},
		{indicator: rpc.RegimeIndicatorHYGSPY, cluster: "credit", row: regimerows.HYGSPY(now, r.HYGSPYDivergence), asOf: r.HYGSPYDivergence.AsOf, status: r.HYGSPYDivergence.Status, trip: stressIndicatorTrip(r.HYGSPYDivergence.Thresholds), thresholds: r.HYGSPYDivergence.Thresholds, eligibility: r.HYGSPYDivergence.Eligibility},
		{indicator: rpc.RegimeIndicatorCredit, cluster: "credit", row: regimerows.CreditSpreads(now, r.CreditSpreads), asOf: r.CreditSpreads.AsOf, date: r.CreditSpreads.AsOfDate, status: r.CreditSpreads.Status, trip: stressIndicatorTrip(r.CreditSpreads.Thresholds), thresholds: r.CreditSpreads.Thresholds, eligibility: r.CreditSpreads.Eligibility},
		{indicator: rpc.RegimeIndicatorFunding, cluster: "funding", row: regimerows.FundingStress(now, r.FundingStress), asOf: r.FundingStress.AsOf, date: r.FundingStress.AsOfDate, status: r.FundingStress.Status, trip: stressIndicatorTrip(r.FundingStress.Thresholds), thresholds: r.FundingStress.Thresholds, eligibility: r.FundingStress.Eligibility},
		{indicator: rpc.RegimeIndicatorUSDJPY, cluster: "fx", row: regimerows.USDJPY(now, r.USDJPY), asOf: r.USDJPY.AsOf, status: r.USDJPY.Status, trip: stressIndicatorTrip(r.USDJPY.Thresholds), thresholds: r.USDJPY.Thresholds, eligibility: r.USDJPY.Eligibility},
		{indicator: rpc.RegimeIndicatorGammaZero, cluster: "gamma", row: regimerows.Gamma(now, r.GammaZero), asOf: r.GammaZero.AsOf, status: r.GammaZero.Status, trip: stressGammaTrip(r.GammaZero), thresholds: r.GammaZero.Thresholds, eligibility: r.GammaZero.Eligibility},
		{indicator: rpc.RegimeIndicatorBreadth, cluster: "breadth", row: regimerows.Breadth(now, r.Breadth), asOf: r.Breadth.AsOf, status: r.Breadth.Status, trip: stressIndicatorTrip(r.Breadth.Thresholds), thresholds: r.Breadth.Thresholds, eligibility: r.Breadth.Eligibility},
	}
	out := make([]StressMarketIndicator, 0, len(rows))
	for _, item := range rows {
		reading := item.row.Value
		if item.row.StateNote != "" && item.row.Band == regimerows.BandUnranked {
			reading = item.row.StateNote
		}
		contextOnly := contextClusters[item.cluster]
		// Keep the raw regime row's stale status available for audit truth, but
		// do not print "stale" as the trader-facing reading when typed currency
		// says this is the valid prior-session observation and no newer options
		// session compute is due. The comment below carries the fuller schedule
		// explanation; this figure names what the tile is actually showing.
		if item.cluster == "gamma" && contextOnly && strings.EqualFold(strings.TrimSpace(item.status), rpc.RegimeStatusStale) {
			reading = "Last-session read"
		}
		status := stressIndicatorStatus(item.row.Band, item.status, contextOnly, item.eligibility)
		eligibility := stressEligibilityComment(item.indicator, item.eligibility)
		switch cb.RowRed(item.indicator) {
		case rpc.RegimeRedContext:
			// Shown, but not a stress reading: amber, never the red of a
			// reading that counts.
			if status == "red" {
				status = "amber"
			}
			eligibility = stressCoSignComment(item.indicator, item.eligibility)
		case rpc.RegimeRedWeak:
			// The cause a dark-witness warning names: amber, with its sentence.
			if status == "red" {
				status = "amber"
			}
			eligibility = strings.ToLower(rpc.RegimeWeakNote[:1]) + rpc.RegimeWeakNote[1:]
		}
		out = append(out, StressMarketIndicator{
			Name:    item.row.Name,
			Status:  status,
			AsOf:    stressIndicatorAsOf(item.asOf, item.date, item.row.AsOf),
			Reading: reading,
			Comment: stressIndicatorComment(item.row, reading, contextOnly, eligibility),
			Trip:    stressBandTrip(item.row.Band, item.thresholds, item.trip),
		})
	}
	return out
}

// stressBandTrip anchors an amber row with the served amber band prose, so an
// amber face names the line it crossed instead of only the red trip it hasn't.
// Green and red rows keep the red trip alone. All prose is served threshold
// text; this layer authors no cutoff of its own.
func stressBandTrip(b regimerows.Band, t *rpc.RegimeThresholds, trip string) string {
	if b != regimerows.BandYellow || t == nil || t.Yellow == "" {
		return trip
	}
	if trip == "" {
		return t.Yellow
	}
	return t.Yellow + " · " + trip
}

// stressIndicatorTrip passes the row's served compact trip through untouched.
// A row whose producer serves no thresholds carries no trip, and the face it
// feeds stays reading-only.
func stressIndicatorTrip(t *rpc.RegimeThresholds) string {
	if t == nil {
		return ""
	}
	return t.Trip
}

// stressGammaTrip prefers the measured γ-zero/spot pair, because dealer
// gamma's red band is a crossing rather than a fixed number. Without a usable
// crossing it falls back to the row's worded trip.
func stressGammaTrip(g rpc.RegimeGammaZero) string {
	if anchor := regimerows.GammaTripAnchor(g); anchor != "" {
		return anchor
	}
	return stressIndicatorTrip(g.Thresholds)
}

func stressIndicatorStatus(b regimerows.Band, status string, contextOnly bool, eligibility *rpc.RegimeEligibility) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case rpc.RegimeStatusComputing, rpc.RegimeStatusError, rpc.RegimeStatusUnavailable:
		if b == regimerows.BandUnranked {
			return "n/a"
		}
	}
	switch b {
	case regimerows.BandGreen:
		return "green"
	case regimerows.BandYellow:
		return "amber"
	case regimerows.BandRed:
		if eligibility == nil || !eligibility.Eligible {
			return "amber"
		}
		return "red"
	default:
		if contextOnly {
			return "context"
		}
		return "n/a"
	}
}

func stressIndicatorAsOf(meta *rpc.RegimeAsOfSummary, date, fallback string) string {
	if meta != nil {
		if meta.Date != "" {
			return meta.Date
		}
		if !meta.Time.IsZero() {
			return meta.Time.Local().Format("2006-01-02")
		}
		if meta.Label != "" {
			return meta.Label
		}
	}
	if date != "" {
		return date
	}
	return regimerows.IfNonEmpty(fallback, "—")
}

func stressIndicatorComment(row regimerows.Row, reading string, contextOnly bool, eligibilityComment string) string {
	parts := []string{}
	add := func(part string) {
		part = strings.TrimSpace(part)
		if part == "" || strings.EqualFold(part, strings.TrimSpace(reading)) || slices.Contains(parts, part) {
			return
		}
		parts = append(parts, part)
	}
	// A prior-session row retains its raw stale status for audit truth, while
	// its typed publication currency says the next compute is not due or is
	// bounded-pending. Do not turn that expected schedule into a fault label.
	if !(contextOnly && row.Status == rpc.RegimeStatusStale && strings.EqualFold(strings.TrimSpace(row.Reason), "stale input")) {
		add(row.Reason)
	}
	add(eligibilityComment)
	if row.Status == rpc.RegimeStatusStale && !strings.Contains(strings.ToLower(row.Reason), "context") {
		if contextOnly {
			add("last-session context; a newer options-session compute is not due")
		} else {
			add("stale input")
		}
	}
	if row.Quality != "" {
		add(strings.TrimSpace(strings.TrimPrefix(row.Quality, "·")))
	}
	return strings.Join(parts, "; ")
}

func stressEligibilityComment(indicator string, eligibility *rpc.RegimeEligibility) string {
	if eligibility == nil || eligibility.Eligible || slices.Contains(eligibility.Reasons, rpc.RegimeEligibilityInputUnavailable) {
		return ""
	}
	if indicator == rpc.RegimeIndicatorHYGSPY {
		gate, _ := rpc.RegimeGateFor(indicator)
		if slices.Contains(eligibility.Reasons, "depth_below_min") {
			return fmt.Sprintf("Provisional: confirmation starts at %.2f%% below the 50-day average", gate.MinDepth)
		}
		for _, reason := range eligibility.Reasons {
			if strings.HasPrefix(reason, "streak_") {
				return fmt.Sprintf("Provisional: confirmation needs %d sessions", gate.MinSessions)
			}
		}
	}
	return "Provisional: waiting for confirmation"
}

// stressCoSignComment words a co-sign row that is red with no stress witness
// beside it. For the HYG row it keeps the figure its own gate still asks for.
func stressCoSignComment(indicator string, eligibility *rpc.RegimeEligibility) string {
	if indicator == rpc.RegimeIndicatorHYGSPY && eligibility != nil && !eligibility.Eligible {
		gate, _ := rpc.RegimeGateFor(indicator)
		if slices.Contains(eligibility.Reasons, "depth_below_min") {
			return fmt.Sprintf("%s; counts beside a stress witness from %.2f%% below the 50-day average", stressContextClause(), gate.MinDepth)
		}
		for _, reason := range eligibility.Reasons {
			if strings.HasPrefix(reason, "streak_") {
				return fmt.Sprintf("%s; counts beside a stress witness after %d sessions", stressContextClause(), gate.MinSessions)
			}
		}
	}
	return stressContextClause()
}

// stressContextClause is the context sentence as one clause of a semicolon
// list, where it does not start a sentence: lower case.
func stressContextClause() string {
	return strings.ToLower(rpc.RegimeContextNote[:1]) + rpc.RegimeContextNote[1:]
}

func stressGammaDegraded(r rpc.RegimeSnapshotResult) bool {
	g := r.GammaZero
	if g.Envelope.Result == nil {
		return false
	}
	if g.Envelope.Result.Quality == nil {
		return true
	}
	switch g.Envelope.Result.Quality.Rankability {
	case rpc.GammaRankabilityRankable:
		return false
	case rpc.GammaRankabilityContextOnly:
		return !stressGammaContextOnly(g)
	default:
		return !regime.ClusterCadenceOnlyDegraded(r, "gamma")
	}
}

func weakestStatus(statuses []string) string {
	var sawComputing, sawUnavailable, sawError bool
	var sawStale bool
	for _, status := range statuses {
		switch strings.ToLower(strings.TrimSpace(status)) {
		case rpc.RegimeStatusError:
			sawError = true
		case rpc.RegimeStatusUnavailable:
			sawUnavailable = true
		case rpc.RegimeStatusComputing:
			sawComputing = true
		case rpc.RegimeStatusStale:
			sawStale = true
		}
	}
	switch {
	case sawError:
		return rpc.RegimeStatusError
	case sawUnavailable:
		return rpc.RegimeStatusUnavailable
	case sawComputing:
		return rpc.RegimeStatusComputing
	case sawStale:
		return rpc.RegimeStatusStale
	default:
		return rpc.RegimeStatusOK
	}
}
