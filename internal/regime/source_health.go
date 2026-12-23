// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regime

import (
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// BuildSourceHealth derives per-cluster freshness and confidence. It
// returns nil for a nil snapshot; nil therefore means unavailable, not healthy.
func BuildSourceHealth(r *rpc.RegimeSnapshotResult, now time.Time) []rpc.SourceHealth {
	if r == nil {
		return nil
	}
	if now.IsZero() {
		now = r.AsOf
	}
	currencyView := *r
	currencyView.AsOf = now
	bands := BuildClusterBands(r).Confirmed
	volPartial := regimeSourceMissingRequiredFields(r.VIXTermStructure.Status, r.VIXTermStructure.Band, r.VIXTermStructure.FieldsMissing)
	creditPartial := regimeSourceMissingRequiredFields(r.HYGSPYDivergence.Status, r.HYGSPYDivergence.Band, r.HYGSPYDivergence.FieldsMissing) ||
		regimeSourceMissingRequiredFields(r.CreditSpreads.Status, r.CreditSpreads.Band, r.CreditSpreads.FieldsMissing)
	rows := []struct {
		name          string
		band          string
		statuses      []string
		asOf          []rpc.RegimeAsOfSummary
		qualityStatus string
		partial       bool
	}{
		{"vol", bands[0], []string{r.VIXTermStructure.Status, r.VolOfVol.Status}, []rpc.RegimeAsOfSummary{metaAsOf(r.VIXTermStructure.RegimeIndicatorMeta), metaAsOf(r.VolOfVol.RegimeIndicatorMeta)}, "", volPartial},
		{"credit", bands[1], []string{r.HYGSPYDivergence.Status, r.CreditSpreads.Status}, []rpc.RegimeAsOfSummary{metaAsOf(r.HYGSPYDivergence.RegimeIndicatorMeta), metaAsOf(r.CreditSpreads.RegimeIndicatorMeta)}, "", creditPartial},
		{"funding", bands[2], []string{r.FundingStress.Status}, []rpc.RegimeAsOfSummary{metaAsOf(r.FundingStress.RegimeIndicatorMeta)}, "", regimeSourceMissingRequiredFields(r.FundingStress.Status, r.FundingStress.Band, r.FundingStress.FieldsMissing)},
		{"fx", bands[3], []string{r.USDJPY.Status}, []rpc.RegimeAsOfSummary{metaAsOf(r.USDJPY.RegimeIndicatorMeta)}, "", regimeSourceMissingRequiredFields(r.USDJPY.Status, r.USDJPY.Band, r.USDJPY.FieldsMissing)},
		{"gamma", bands[4], []string{r.GammaZero.Status}, []rpc.RegimeAsOfSummary{metaAsOf(r.GammaZero.RegimeIndicatorMeta)}, regimeSourceQualityStatus(r.DataQuality, "gamma"), regimeSourceMissingRequiredFields(r.GammaZero.Status, r.GammaZero.Band, r.GammaZero.FieldsMissing)},
		{"breadth", bands[5], []string{r.Breadth.Status}, []rpc.RegimeAsOfSummary{metaAsOf(r.Breadth.RegimeIndicatorMeta)}, regimeSourceQualityStatus(r.DataQuality, "breadth"), regimeSourceMissingRequiredFields(r.Breadth.Status, r.Breadth.Band, r.Breadth.FieldsMissing)},
	}
	out := make([]rpc.SourceHealth, 0, len(rows))
	for _, row := range rows {
		asOf := weakestRegimeAsOf(row.asOf)
		status := regimeSourceStatus(row.statuses, row.band, row.qualityStatus, row.partial)
		if row.name == "vol" && status == rpc.SourceStatusOK && r.VolOfVol.Freshness != nil &&
			r.VolOfVol.Freshness.Class == rpc.RegimeFreshnessNotDue && r.VolOfVol.Freshness.NextDueAt != nil &&
			!now.Before(*r.VolOfVol.Freshness.NextDueAt) {
			status = rpc.SourceStatusStale
		}
		refreshState := ""
		if class, scheduled := ClusterScheduledContext(currencyView, row.name); scheduled {
			// Keep the raw row stale for evidence honesty, but normalize the
			// aggregate source state: no newer observation is being served
			// because the window is closed (not_due) or its refresh is in
			// flight inside a bounded window (pending).
			status = rpc.SourceStatusOK
			refreshState = rpc.SourceRefreshNotDue
			if class == rpc.RegimeFreshnessPending {
				refreshState = rpc.SourceRefreshPending
			}
		}
		out = append(out, rpc.SourceHealth{
			Source:               row.name,
			Status:               status,
			AsOf:                 asOf,
			AgeSeconds:           rpc.SourceAgeSeconds(now, asOf),
			MaxAgeSeconds:        rpc.RegimeSourceMaxAgeSeconds(row.name),
			Confidence:           regimeSourceConfidence(status),
			FingerprintStability: rpc.FingerprintStabilitySemanticBuckets,
			RefreshState:         refreshState,
		})
	}
	return out
}

// ClusterCurrency rolls a cluster's rows up to their worst currency. A cluster
// with no known rows is overdue.
func ClusterCurrency(r rpc.RegimeSnapshotResult, name string) string {
	rows := regimeLifecycleClusterRows(r, name)
	if len(rows) == 0 {
		return rpc.RegimeFreshnessOverdue
	}
	class := rpc.RegimeFreshnessFresh
	for _, row := range rows {
		class = worseRegimeCurrency(class, rpc.RegimeRowCurrency(row.status, row.freshness))
	}
	switch class {
	case rpc.RegimeFreshnessNotDue, rpc.RegimeFreshnessPending:
		if !regimeClusterWithinMaxAge(r, name) {
			return rpc.RegimeFreshnessOverdue
		}
	}
	return class
}

func worseRegimeCurrency(a, b string) string {
	if regimeCurrencyRank(b) > regimeCurrencyRank(a) {
		return b
	}
	return a
}

func regimeCurrencyRank(class string) int {
	switch regimeCurrencyClass(class) {
	case rpc.RegimeFreshnessFresh:
		return 0
	case rpc.RegimeFreshnessNotDue:
		return 1
	case rpc.RegimeFreshnessPending:
		return 2
	case rpc.RegimeFreshnessStale:
		return 3
	default:
		return 4
	}
}

// ClusterCadenceOnlyDegraded reports a degraded cluster whose only
// blocker is its own publication cadence while its currency is a scheduled
// state. Gamma at the options open is the case this exists for: a
// current-session compute is in flight, so the served prior-session result is
// rankability-blocked on session mismatch alone.
// Consumers may keep the last band visible as non-confirming context, but
// must not treat it as current evidence.
func ClusterCadenceOnlyDegraded(r rpc.RegimeSnapshotResult, name string) bool {
	name = strings.ToLower(strings.TrimSpace(name))
	if _, scheduled := ClusterScheduledContext(r, name); !scheduled {
		return false
	}
	if name != "gamma" {
		return false
	}
	return gammaBlockedOnSessionCadenceOnly(r.GammaZero.Envelope.Result)
}

// regimeLifecycleStageEvidenceCurrent reports whether the stage stands on its
// own current evidence. This generalizes the confirmed-stress escape hatch to
// every stage: a defect elsewhere degrades the read, a defect in what the stage
// is claiming blanks it.
func regimeLifecycleStageEvidenceCurrent(state rpc.LifecycleState, r rpc.RegimeSnapshotResult, cb ClusterBands, inputs regimeLifecycleInputs) bool {
	switch state.Stage {
	case rpc.LifecyclePanic:
		panicCurrent, _ := regimeLifecycleIndependentCurrentStress(r, cb)
		return panicCurrent
	case rpc.LifecycleConfirmedStress:
		_, confirmedCurrent := regimeLifecycleIndependentCurrentStress(r, cb)
		return confirmedCurrent
	case rpc.LifecycleEarlyWarning:
		// A warning needs at least one non-defective cluster whose evidence
		// opens it, a witness red on its own readable row, a dark witness
		// beside a weak co-sign, or a current tape arm. An overdue red is
		// not a market warning: it is missing evidence.
		t := tallyRegimeClusters(cb)
		if cb.darkWitnessWarns() {
			// The dark witness is the reason for this warning; its own
			// cluster's defect cannot blank it.
			return true
		}
		for i, name := range rpc.RegimeClusterNames {
			// The widening is the cash row's own and opens only while that
			// row is current, whatever the proxy row beside it can serve. A
			// witness red is judged by its own row the same way.
			arm := regimeWarningArm(cb, t, i)
			if arm == rpc.RegimeWarningCashWidening ||
				(arm != "" && (!inputs.clusterDefective(name) || (i < len(cb.witnessRedLit) && cb.witnessRedLit[i]))) {
				return true
			}
		}
		return (regimeLifecycleSPYTapeCurrent(r) && pctAtMost(r.HYGSPYDivergence.SPYChangePct, -1.5)) ||
			(regimeLifecycleVIXTapeCurrent(r) && pctAtLeast(r.VIXTermStructure.VIXChangePct, 10.0))
	default:
		// quiet, opportunity, and stabilization claim an absence. There is no
		// single witness to check; the tolerated-defect count is what sizes
		// how much darkness an absence claim survives.
		return true
	}
}

type regimeLifecycleRequiredRow struct {
	status    string
	freshness *rpc.RegimeFreshness
}

func regimeLifecycleClusterRows(r rpc.RegimeSnapshotResult, name string) []regimeLifecycleRequiredRow {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "vol":
		return []regimeLifecycleRequiredRow{
			{r.VIXTermStructure.Status, r.VIXTermStructure.Freshness},
			{r.VolOfVol.Status, r.VolOfVol.Freshness},
		}
	case "credit":
		return []regimeLifecycleRequiredRow{
			{r.HYGSPYDivergence.Status, r.HYGSPYDivergence.Freshness},
			{r.CreditSpreads.Status, r.CreditSpreads.Freshness},
		}
	case "funding":
		return []regimeLifecycleRequiredRow{{r.FundingStress.Status, r.FundingStress.Freshness}}
	case "fx":
		return []regimeLifecycleRequiredRow{{r.USDJPY.Status, r.USDJPY.Freshness}}
	case "gamma":
		return []regimeLifecycleRequiredRow{{r.GammaZero.Status, r.GammaZero.Freshness}}
	case "breadth":
		return []regimeLifecycleRequiredRow{{r.Breadth.Status, r.Breadth.Freshness}}
	default:
		return nil
	}
}

// ClusterScheduledContext reports a cluster whose non-fresh currency is
// a scheduled publication state rather than a defect, and which state it is:
//
//   - not_due — the source's publication window is closed, so no newer
//     observation can exist yet.
//   - pending — the current period's refresh is in flight, evidenced by a
//     typed marker, inside a bounded window anchored to the period start.
//
// It is the single exact-cluster exemption used by source health, data-quality
// projection, warnings, and lifecycle readiness. Every caller must consult the
// pair through this function rather than one class alone: the two states carry
// identical authority (visible context, never confirmation) and differ only in
// why no newer observation is being served. Malformed, partial, stale, and
// overdue clusters still fail closed, and the currency roll-up has already
// applied the served max-age bound, so a dead subscription cannot hold a
// scheduled state open indefinitely.
func ClusterScheduledContext(r rpc.RegimeSnapshotResult, name string) (string, bool) {
	name = strings.ToLower(strings.TrimSpace(name))
	class := ClusterCurrency(r, name)
	switch class {
	case rpc.RegimeFreshnessNotDue, rpc.RegimeFreshnessPending:
	default:
		return "", false
	}
	rows := regimeLifecycleClusterRows(r, name)
	ok := false
	switch name {
	case "vol":
		ok = len(rows) == 2 &&
			(regimeLifecycleRowCurrent(rows[1]) ||
				(rows[1].status == rpc.RegimeStatusOK && rows[1].freshness != nil && rows[1].freshness.Class == rpc.RegimeFreshnessNotDue &&
					r.VolOfVol.Last != nil && *r.VolOfVol.Last > 0 && !math.IsNaN(*r.VolOfVol.Last) && !math.IsInf(*r.VolOfVol.Last, 0))) &&
			!regimeSourceMissingRequiredFields(r.VIXTermStructure.Status, r.VIXTermStructure.Band, r.VIXTermStructure.FieldsMissing)
	case "fx":
		ok = len(rows) == 1 &&
			r.USDJPY.Last != nil &&
			!regimeSourceMissingRequiredFields(r.USDJPY.Status, r.USDJPY.Band, r.USDJPY.FieldsMissing)
	case "gamma":
		ok = len(rows) == 1 &&
			r.GammaZero.Envelope.Result != nil &&
			!regimeSourceMissingRequiredFields(r.GammaZero.Status, r.GammaZero.Band, r.GammaZero.FieldsMissing) &&
			(class == rpc.RegimeFreshnessNotDue || r.GammaZero.Envelope.Refreshing)
	case "breadth":
		ok = len(rows) == 1 &&
			r.Breadth.Envelope.State == rpc.BreadthStateReady &&
			r.Breadth.Envelope.SessionKey != "" &&
			!regimeSourceMissingRequiredFields(r.Breadth.Status, r.Breadth.Band, r.Breadth.FieldsMissing) &&
			(class == rpc.RegimeFreshnessNotDue || r.Breadth.Envelope.Refreshing)
	}
	if !ok {
		return "", false
	}
	return class, true
}

func regimeLifecycleRowCurrent(row regimeLifecycleRequiredRow) bool {
	return strings.EqualFold(strings.TrimSpace(row.status), rpc.RegimeStatusOK) &&
		row.freshness != nil && row.freshness.Class == rpc.RegimeFreshnessFresh
}

func regimeLifecycleSourceHealth(r rpc.RegimeSnapshotResult, name string) (rpc.SourceHealth, bool) {
	for _, source := range r.SourceHealth {
		if strings.EqualFold(strings.TrimSpace(source.Source), strings.TrimSpace(name)) {
			return source, true
		}
	}
	return rpc.SourceHealth{}, false
}

func regimeLifecycleClusterInDataQuality(r rpc.RegimeSnapshotResult, name string) bool {
	for _, item := range r.DataQuality {
		if sourceInDataQualityClusters(item.PartialClusters, name) ||
			sourceInDataQualityClusters(item.DegradedClusters, name) ||
			sourceInDataQualityClusters(item.StaleClusters, name) {
			return true
		}
	}
	return false
}

// regimeLifecycleClusterCurrent is the strict, cluster-scoped currency test:
// every row fresh, no typed data-quality row against the cluster, and source
// health agreeing. Used where a widened test would widen authority — the
// clean-red tally, the SPY tape arms, and the severity cap on an impaired
// confirming cluster.
func regimeLifecycleClusterCurrent(r rpc.RegimeSnapshotResult, name string) bool {
	if !rpc.RegimeCurrencyMayConfirm(ClusterCurrency(r, name)) {
		return false
	}
	if regimeLifecycleClusterInDataQuality(r, name) {
		return false
	}
	health, ok := regimeLifecycleSourceHealth(r, name)
	if !ok || !strings.EqualFold(strings.TrimSpace(health.Status), rpc.SourceStatusOK) {
		return false
	}
	if health.MaxAgeSeconds > 0 && health.AgeSeconds >= health.MaxAgeSeconds {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(health.RefreshState)) {
	case "", rpc.SourceRefreshCurrent:
		return true
	default:
		return false
	}
}

// regimeSPYMove is the SPY day change the stage vote reads: none while the
// SPY print is not current (RegimeSPYTapeCurrency), the test the survival
// gate and the stress read apply too. The session test stays the callers'.
func regimeSPYMove(r rpc.RegimeSnapshotResult) *float64 {
	if !rpc.RegimeCurrencyMayConfirm(rpc.RegimeSPYTapeCurrency(r)) {
		return nil
	}
	return r.HYGSPYDivergence.SPYChangePct
}

// regimeLifecycleSPYTapeCurrent gates the arms that read the SPY print, on
// the print's own currency (RegimeSPYTapeCurrency).
func regimeLifecycleSPYTapeCurrent(r rpc.RegimeSnapshotResult) bool {
	return regimeTapeConfirmable(r) && rpc.RegimeCurrencyMayConfirm(rpc.RegimeSPYTapeCurrency(r))
}

// regimeLifecycleVIXTapeCurrent gates the arms that read only the VIX
// day-change print. Scoped to that leg, not to the vol cluster: VIX3M is a thin
// index that misses polls and is not due pre-open, and neither event says
// anything about a live VIX print. The ratio arm keeps cluster scope below.
func regimeLifecycleVIXTapeCurrent(r rpc.RegimeSnapshotResult) bool {
	return regimeTapeConfirmable(r) &&
		rpc.RegimeCurrencyMayConfirm(rpc.RegimeVIXTapeCurrency(r)) &&
		r.VIXTermStructure.VIXChangePct != nil
}

// regimeLifecycleVIXTermCurrent gates the term-inversion co-sign, which reads
// the ratio and therefore depends on both legs. Deliberately cluster-scoped:
// narrowing it to the VIX-term row alone would widen a severity co-signature
// with no observed defect asking for it.
func regimeLifecycleVIXTermCurrent(r rpc.RegimeSnapshotResult) bool {
	return regimeTapeConfirmable(r) && regimeLifecycleClusterCurrent(r, "vol") &&
		r.VIXTermStructure.Ratio != nil
}

func capLifecycleConfidence(confidence string) string {
	switch strings.ToLower(strings.TrimSpace(confidence)) {
	case "", "high":
		return "medium"
	default:
		return confidence
	}
}

func rankableLifecycleGammaBand(g rpc.RegimeGammaZero) string {
	if g.Envelope.Result == nil || g.Envelope.Result.Quality == nil ||
		g.Envelope.Result.Quality.Rankability != rpc.GammaRankabilityRankable {
		return ""
	}
	return g.Band
}

func regimeLifecycleEvidence(cb ClusterBands, r rpc.RegimeSnapshotResult) []rpc.LifecycleEvidence {
	out := make([]rpc.LifecycleEvidence, 0, len(rpc.RegimeClusterNames)+2)
	for i, name := range rpc.RegimeClusterNames {
		if i >= len(cb.Raw) || cb.Raw[i] == "" {
			continue
		}
		band := cb.Raw[i]
		// Timing honesty: only an ELIGIBLE confirmed red is contemporaneous
		// act-grade evidence. Provisional measurements stay visible but are
		// never confirmation; if one is overdue, the required-input gate
		// makes the top-level state data_quality rather than a market warning.
		confirmedSignal := band == "red" &&
			i < len(cb.Confirmed) && cb.Confirmed[i] == "red" &&
			i < len(cb.Eligible) && cb.Eligible[i]
		timing := rpc.LifecycleTimingForwardWarning
		severity := "watch"
		if confirmedSignal {
			timing = rpc.LifecycleTimingContemporary
			severity = "act"
		}
		out = append(out, rpc.LifecycleEvidence{
			Source:    name,
			Signal:    "cluster",
			Bucket:    band,
			Timing:    timing,
			Severity:  severity,
			Confirmed: confirmedSignal,
		})
	}
	confirmable := regimeTapeConfirmable(r)
	if r.HYGSPYDivergence.SPYChangePct != nil {
		out = append(out, tapeLifecycleEvidence("spy", *r.HYGSPYDivergence.SPYChangePct, -1.5, -2.5, confirmable))
	}
	if r.VIXTermStructure.VIXChangePct != nil {
		out = append(out, tapeLifecycleEvidence("vix", *r.VIXTermStructure.VIXChangePct, 10, 20, confirmable))
	}
	return out
}

func tapeLifecycleEvidence(source string, observed, watch, act float64, confirmable bool) rpc.LifecycleEvidence {
	ev := rpc.LifecycleEvidence{Source: source, Signal: "tape", Timing: "current"}
	switch source {
	case "spy":
		switch {
		case observed <= act:
			ev.Bucket = "red"
			ev.Timing = rpc.LifecycleTimingContemporary
			ev.Severity = "act"
			ev.Confirmed = true
		case observed <= watch:
			ev.Bucket = "yellow"
			ev.Timing = rpc.LifecycleTimingForwardWarning
			ev.Severity = "watch"
		default:
			ev.Bucket = "green"
			ev.Severity = "observe"
		}
	default:
		switch {
		case observed >= act:
			ev.Bucket = "red"
			ev.Timing = rpc.LifecycleTimingContemporary
			ev.Severity = "act"
			ev.Confirmed = true
		case observed >= watch:
			ev.Bucket = "yellow"
			ev.Timing = rpc.LifecycleTimingForwardWarning
			ev.Severity = "watch"
		default:
			ev.Bucket = "green"
			ev.Severity = "observe"
		}
	}
	// Closed-date demotion mirrors the Stress tape row: the bucket keeps the
	// frozen print's factual magnitude, but a print that cannot confirm is
	// never contemporaneous act-grade evidence — it reads as a forward
	// warning to re-check at the next open, severity observe, unconfirmed.
	if !confirmable && ev.Bucket != "green" {
		ev.Timing = rpc.LifecycleTimingForwardWarning
		ev.Severity = "observe"
		ev.Confirmed = false
	}
	return ev
}

func strongestLifecycleBand(bands ...string) string {
	seenYellow, seenGreen := false, false
	for _, band := range bands {
		switch strings.ToLower(strings.TrimSpace(band)) {
		case "red":
			return "red"
		case "yellow":
			seenYellow = true
		case "green":
			seenGreen = true
		}
	}
	if seenYellow {
		return "yellow"
	}
	if seenGreen {
		return "green"
	}
	return ""
}

func pctAtMost(v *float64, threshold float64) bool {
	return v != nil && *v <= threshold
}

func pctAtLeast(v *float64, threshold float64) bool {
	return v != nil && *v >= threshold
}

func metaAsOf(meta rpc.RegimeIndicatorMeta) rpc.RegimeAsOfSummary {
	if meta.AsOf == nil {
		return rpc.RegimeAsOfSummary{}
	}
	return *meta.AsOf
}

func latestRegimeAsOf(values []rpc.RegimeAsOfSummary) time.Time {
	var latest time.Time
	for _, v := range values {
		if !v.Time.IsZero() && v.Time.After(latest) {
			latest = v.Time
		}
	}
	return latest
}

func weakestRegimeAsOf(values []rpc.RegimeAsOfSummary) time.Time {
	var oldest time.Time
	for _, v := range values {
		if v.Time.IsZero() {
			continue
		}
		if oldest.IsZero() || v.Time.Before(oldest) {
			oldest = v.Time
		}
	}
	if oldest.IsZero() {
		return latestRegimeAsOf(values)
	}
	return oldest
}

func regimeSourceStatus(statuses []string, band string, qualityStatus string, partial bool) string {
	switch qualityStatus {
	case "degraded":
		return "degraded"
	case "partial":
		return "partial"
	case rpc.RegimeStatusStale:
		return rpc.RegimeStatusStale
	}
	if partial {
		return "partial"
	}
	sawBad, sawStale, sawComputing, sawError, sawUnavailable := false, false, false, false, false
	for _, status := range statuses {
		switch strings.ToLower(strings.TrimSpace(status)) {
		case rpc.RegimeStatusStale:
			sawStale = true
		case rpc.RegimeStatusComputing:
			sawBad = true
			sawComputing = true
		case rpc.RegimeStatusError:
			sawBad = true
			sawError = true
		case rpc.RegimeStatusUnavailable:
			sawBad = true
			sawUnavailable = true
		case "", rpc.RegimeStatusOK:
		default:
			sawBad = true
		}
	}
	if band != "" && sawBad {
		return "partial"
	}
	if sawError {
		return rpc.RegimeStatusError
	}
	if sawUnavailable {
		return rpc.RegimeStatusUnavailable
	}
	if sawComputing {
		return rpc.RegimeStatusComputing
	}
	if sawStale {
		return rpc.RegimeStatusStale
	}
	return rpc.RegimeStatusOK
}

func regimeSourceMissingRequiredFields(status string, band string, fields []string) bool {
	if len(fields) == 0 {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(status)) {
	case rpc.RegimeStatusOK, rpc.RegimeStatusStale:
	default:
		return false
	}
	switch strings.ToLower(strings.TrimSpace(band)) {
	case "", "unranked":
		return true
	default:
		return false
	}
}

func regimeSourceConfidence(status string) string {
	switch status {
	case rpc.RegimeStatusOK:
		return "high"
	case rpc.RegimeStatusStale, "partial", "degraded":
		return "medium"
	default:
		return "low"
	}
}

func regimeSourceQualityStatus(items []rpc.DataQualityHealth, source string) string {
	out := ""
	for _, item := range items {
		status := strings.ToLower(strings.TrimSpace(item.Status))
		if sourceInDataQualityClusters(item.DegradedClusters, source) || sourceInDataQualityClusters(item.PartialClusters, source) || sourceInDataQualityClusters(item.StaleClusters, source) {
			switch status {
			case "degraded":
				return "degraded"
			case "partial":
				if out != "degraded" {
					out = "partial"
				}
			case rpc.RegimeStatusStale:
				if out == "" {
					out = rpc.RegimeStatusStale
				}
			}
		}
	}
	return out
}

func sourceInDataQualityClusters(clusters []string, source string) bool {
	for _, cluster := range clusters {
		if strings.EqualFold(cluster, source) {
			return true
		}
	}
	return false
}
