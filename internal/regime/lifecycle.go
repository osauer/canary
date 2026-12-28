// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regime

import (
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// BuildLifecycle classifies broad-market-only regime evidence into the
// stress lifecycle used by downstream orchestration. It does not look at
// account, position, margin, or execution state.
//
// Confirmation policy (internal-docs/design/regime-calibration.md): only ELIGIBLE
// reds — deep, persistent, cadence-fresh evidence per the shared gates —
// count toward confirmed_stress and confirmed_by, and a co-sign red counts
// only beside a standing stress witness (BuildClusterBands). Panic
// needs a fall on the tape. Provisional reds stay visible and land in
// unconfirmed; only a witness's opens early_warning (regimeWarningArm), and
// only while the required input set is usable: broken or overdue evidence
// produces an explicit data_quality state instead of masquerading as a
// market warning.
// Independently current confirmed stress/panic is preserved even when an
// unrelated source is impaired. A severity governor then applies the provenance gate (heuristic
// pending_backtest evidence without a tape co-signature is capped one rung
// down) and the evidence-keyed quality cap, disclosing every downgrade in
// Governors.
func BuildLifecycle(r *rpc.RegimeSnapshotResult) rpc.LifecycleState {
	if r == nil {
		return rpc.LifecycleState{Stage: rpc.LifecycleDataQuality, Scope: "market", Severity: "watch", Readiness: "blocked", Timing: rpc.LifecycleTimingDataQuality, Confidence: "low"}
	}
	cb := BuildClusterBands(r)
	tally := tallyRegimeClusters(cb)
	confirmedNames := regimeEligibleRedNames(cb)
	yellowNames := regimeClusterNamesWithBand(cb.Confirmed, "yellow")
	unconfirmed := regimeProvisionalRedNames(cb)
	evidence := regimeLifecycleEvidence(cb, *r)
	confidence := r.Summary.Confidence
	if strings.TrimSpace(confidence) == "" {
		confidence = regimeLifecycleConfidence(tally)
	}
	state := rpc.LifecycleState{
		Scope:        "market",
		Severity:     "observe",
		Readiness:    "ready",
		Timing:       "",
		Confidence:   confidence,
		Evidence:     evidence,
		Unconfirmed:  unconfirmed,
		NotExecution: "Regime read only; no orders are placed by Canary.",
	}
	switch {
	case tally.ranked < rpc.RegimeVerdictFloor:
		state.Stage = rpc.LifecycleDataQuality
		state.Severity = "watch"
		state.Readiness = "blocked"
		state.Timing = rpc.LifecycleTimingDataQuality
	case regimeLifecyclePanic(*r, tally):
		state.Stage = rpc.LifecyclePanic
		state.Severity = "urgent"
		state.Timing = rpc.LifecycleTimingContemporary
	case regimeLifecycleConfirmedStress(*r, tally):
		state.Stage = rpc.LifecycleConfirmedStress
		state.Severity = "act"
		state.Timing = rpc.LifecycleTimingContemporary
	case len(regimeWarningOpeners(*r, cb, tally)) > 0:
		state.Stage = rpc.LifecycleEarlyWarning
		state.Severity = "watch"
		state.Timing = rpc.LifecycleTimingForwardWarning
	case regimeLifecycleOpportunity(*r, tally):
		state.Stage = rpc.LifecycleOpportunity
		state.Severity = "watch"
		state.Timing = rpc.LifecycleTimingRecovery
	case regimeLifecycleStabilization(*r, cb, tally):
		state.Stage = rpc.LifecycleStabilization
		state.Severity = "observe"
		state.Timing = rpc.LifecycleTimingRecovery
	default:
		state.Stage = rpc.LifecycleQuiet
		state.Timing = "current"
	}
	// A co-sign red with no witness standing is context in every stage; a
	// reader tells it from a red waiting to confirm by this list.
	state.Suppressed = regimeCoSignRedNames(cb)
	if len(yellowNames) > 0 && state.Stage == rpc.LifecycleQuiet {
		state.RejectedBy = append(state.RejectedBy, yellowNames...)
	}
	if state.Stage == rpc.LifecycleConfirmedStress || state.Stage == rpc.LifecyclePanic {
		state.ConfirmedBy = confirmedNames
		if len(confirmedNames) == 0 {
			// No cluster confirms: the tape arm did, with every red a
			// co-sign shown as context.
			state.ConfirmedBy = []string{rpc.RegimeConfirmedByTape}
		}
	}
	inputs := regimeLifecycleInputVerdict(*r)
	if inputs.any() {
		// A panic on a current SPY print at or below -7% is exempt from the
		// floor, as the severity governor already exempts it: the tape is
		// its own evidence.
		crash := state.Stage == rpc.LifecyclePanic && regimeLifecycleSPYTapeCurrent(*r) && pctAtMost(r.HYGSPYDivergence.SPYChangePct, -7.0)
		var hidden []string
		if !crash {
			hidden = regimeLifecycleOutageHidesConfirmation(state, *r, inputs)
		}
		floor := !crash && (inputs.global || regimeLifecycleFloorCount(cb, inputs) >= RegimeCurrencyBlankFloor || len(hidden) > 0)
		if !floor {
			regimeLifecycleFallBack(&state, *r, cb)
		}
		if floor || !regimeLifecycleStageEvidenceCurrent(state, *r, cb, inputs) {
			if len(hidden) > 0 {
				state.Governors = append(state.Governors, rpc.GovernorAction{
					Action: rpc.RegimeGovernorStageBlanked, From: state.Stage, To: rpc.LifecycleDataQuality,
					Reason: rpc.RegimeGovernorOutageHidesConfirmation, Clusters: hidden,
				})
			}
			state.Stage = rpc.LifecycleDataQuality
			state.Severity = "watch"
			state.Readiness = "blocked"
			state.Timing = rpc.LifecycleTimingDataQuality
			state.Confidence = "low"
			state.ConfirmedBy = nil
			state.Suppressed = append([]string(nil), unconfirmed...)
		} else if state.Readiness == "ready" {
			state.Readiness = "degraded"
			state.Confidence = capLifecycleConfidence(state.Confidence)
			state.Governors = append(state.Governors, rpc.GovernorAction{
				Action:   "readiness_degraded",
				From:     "ready",
				To:       "degraded",
				Reason:   "input_currency",
				Clusters: append(append([]string(nil), inputs.defects...), inputs.impaired...),
			})
		}
	}
	applyRegimeSeverityGovernor(&state, r, tally)
	state.Fingerprint = lifecycleFingerprint(state)
	return state
}

// regimeLifecycleFloorCount counts the defective or impaired clusters toward
// the blanking floor. While a dark witness warns beside a current weak
// co-sign, only witness clusters count: an outage of a co-sign row (gamma,
// breadth, the yen, or the proxy inside the credit cluster) cannot turn the
// warning into data incomplete. The credit cluster then counts only while its
// cash row is dark. Two dark witness clusters close the warning itself
// (BuildClusterBands) and still blank.
func regimeLifecycleFloorCount(cb ClusterBands, inputs regimeLifecycleInputs) int {
	n := len(inputs.defects) + len(inputs.impaired)
	if !cb.darkWitnessWarns() {
		return n
	}
	n = 0
	for i, name := range rpc.RegimeClusterNames {
		if !slices.Contains(inputs.defects, name) && !slices.Contains(inputs.impaired, name) {
			continue
		}
		switch i {
		case rpc.RegimeClusterEquityVol, rpc.RegimeClusterFunding:
			n++
		case rpc.RegimeClusterCredit:
			if cb.darkIn(i) {
				n++
			}
		}
	}
	return n
}

// regimeLifecycleOutageHidesConfirmation reports a stage below confirmed
// stress that reads calmer only because an input outage hid a confirmation.
// It re-reads a copy of the snapshot with every latched red in a defective or
// impaired cluster counted eligible, under the same witness and co-sign rules;
// when that copy reads confirmed stress, the stage cannot prove itself, so
// the required-input gate blanks it to data_quality and the rulebook's latch
// holds what it held. It returns the clusters whose latched reds it counted.
// Without it a TWS outage read early_warning beside a confirmed stress.
func regimeLifecycleOutageHidesConfirmation(state rpc.LifecycleState, r rpc.RegimeSnapshotResult, inputs regimeLifecycleInputs) []string {
	switch state.Stage {
	case rpc.LifecyclePanic, rpc.LifecycleConfirmedStress, rpc.LifecycleDataQuality:
		return nil
	}
	c := r
	rows := []struct {
		cluster int
		meta    *rpc.RegimeIndicatorMeta
	}{
		{rpc.RegimeClusterEquityVol, &c.VIXTermStructure.RegimeIndicatorMeta}, {rpc.RegimeClusterEquityVol, &c.VolOfVol.RegimeIndicatorMeta},
		{rpc.RegimeClusterCredit, &c.HYGSPYDivergence.RegimeIndicatorMeta}, {rpc.RegimeClusterCredit, &c.CreditSpreads.RegimeIndicatorMeta},
		{rpc.RegimeClusterFunding, &c.FundingStress.RegimeIndicatorMeta}, {rpc.RegimeClusterFX, &c.USDJPY.RegimeIndicatorMeta},
		{rpc.RegimeClusterGamma, &c.GammaZero.RegimeIndicatorMeta}, {rpc.RegimeClusterBreadth, &c.Breadth.RegimeIndicatorMeta},
	}
	var hidden []string
	for _, row := range rows {
		e := row.meta.Eligibility
		if row.meta.Band != "red" || e == nil || e.Eligible || !e.Latched || row.cluster >= len(rpc.RegimeClusterNames) {
			continue
		}
		name := rpc.RegimeClusterNames[row.cluster]
		if !sourceInDataQualityClusters(inputs.defects, name) && !sourceInDataQualityClusters(inputs.impaired, name) {
			continue
		}
		row.meta.Eligibility = &rpc.RegimeEligibility{Eligible: true, Latched: true}
		if !slices.Contains(hidden, name) {
			hidden = append(hidden, name)
		}
	}
	if len(hidden) == 0 || !regimeLifecycleConfirmedStress(c, tallyRegimeClusters(BuildClusterBands(&c))) {
		return nil
	}
	return hidden
}

// regimeLifecycleFallBack moves a panic that cannot survive an input defect
// to confirmed stress when its current evidence proves that, disclosed as a
// governor record. It never moves a stress stage below the confirmed bucket:
// a panic or confirmed stress that cannot prove itself is left to the
// required-input gate, which blanks it to data_quality, and the rulebook's
// latch holds what it held. Scheduled evidence counts as current here
// (regimeLifecycleIndependentCurrentStress), so the latched term inversion
// after the close and a SPY print dated today prove what they prove.
func regimeLifecycleFallBack(state *rpc.LifecycleState, r rpc.RegimeSnapshotResult, cb ClusterBands) {
	if state.Stage != rpc.LifecyclePanic {
		return
	}
	panicCurrent, confirmedCurrent := regimeLifecycleIndependentCurrentStress(r, cb)
	if !panicCurrent && confirmedCurrent {
		state.Stage, state.Severity = rpc.LifecycleConfirmedStress, "act"
		state.Governors = append(state.Governors, rpc.GovernorAction{
			Action: "stage_downgraded", From: rpc.LifecyclePanic, To: rpc.LifecycleConfirmedStress, Reason: "tape_not_current",
		})
	}
}

// regimeLifecycleIndependentCurrentStress reports whether a panic and a
// confirmed stress could each survive an impaired input on current evidence
// of their own. A cluster counts while it is current; a cluster whose
// cluster-mate is not current still counts its witness when that witness row
// is an eligible red on a current reading, because a witness is judged by
// its own row. Panic needs a current confirmable tape.
func regimeLifecycleIndependentCurrentStress(r rpc.RegimeSnapshotResult, cb ClusterBands) (panicCurrent, confirmedCurrent bool) {
	// A co-sign's red counts only beside a standing witness, so it survives
	// only beside a clean one: with every standing witness in a broken
	// cluster the co-signs have nothing current to lean on.
	cleanRed, cleanCoSignRed, cleanWitness, cleanAtLeastYellow := 0, 0, false, 0
	for i, name := range rpc.RegimeClusterNames {
		if i >= len(cb.Confirmed) {
			continue
		}
		if !regimeLifecycleClusterCurrent(r, name) {
			if cb.witnessStands(i) && i < len(cb.witnessStandsFresh) && cb.witnessStandsFresh[i] {
				cleanWitness = true
				cleanRed++
				cleanAtLeastYellow++
			}
			continue
		}
		switch cb.Confirmed[i] {
		case "red":
			cleanAtLeastYellow++
			if i < len(cb.Eligible) && cb.Eligible[i] {
				if cb.witnessStands(i) {
					cleanWitness = true
					cleanRed++
				} else {
					cleanCoSignRed++
				}
			}
		case "yellow":
			cleanAtLeastYellow++
		}
	}
	if cleanWitness {
		cleanRed += cleanCoSignRed
	}
	spyCurrent := regimeLifecycleSPYTapeCurrent(r)
	vixCurrent := regimeLifecycleVIXTapeCurrent(r)
	panicCurrent = (spyCurrent && pctAtMost(r.HYGSPYDivergence.SPYChangePct, -4.0) && cleanRed >= 1) ||
		(spyCurrent && pctAtMost(r.HYGSPYDivergence.SPYChangePct, -7.0))
	confirmedCurrent = cleanRed >= 2 ||
		(spyCurrent && cleanRed >= 1 && pctAtMost(r.HYGSPYDivergence.SPYChangePct, -2.5)) ||
		(spyCurrent && pctAtMost(r.HYGSPYDivergence.SPYChangePct, -4.0) && cleanAtLeastYellow >= 2) ||
		(vixCurrent && cleanRed >= 1 && pctAtLeast(r.VIXTermStructure.VIXChangePct, 20.0))
	return panicCurrent, confirmedCurrent
}

// regimeClusterTally is the lifecycle's working view of the combined cluster
// bands. red/yellow/green count CONFIRMED bands; eligibleRed counts the
// confirmed reds whose evidence passed the confirmation gates.
type regimeClusterTally struct {
	ranked      int
	green       int
	yellow      int
	red         int
	unranked    int
	eligibleRed int
}

func tallyRegimeClusters(cb ClusterBands) regimeClusterTally {
	t := regimeClusterTally{eligibleRed: cb.EligibleRedCount()}
	for _, band := range cb.Confirmed {
		switch band {
		case "green":
			t.green++
			t.ranked++
		case "yellow":
			t.yellow++
			t.ranked++
		case "red":
			t.red++
			t.ranked++
		default:
			t.unranked++
		}
	}
	return t
}

// atLeastYellow counts confirmed clusters at yellow or worse. Lower-bound
// corroboration counts must use it rather than yellow alone: a cluster that
// deteriorates from yellow to red would otherwise leave the yellow bucket and
// quiet the stage.
func (t regimeClusterTally) atLeastYellow() int {
	return t.yellow + t.red
}

// applyRegimeSeverityGovernor applies, in order, the provenance gate and the
// evidence-keyed quality cap. Pure-tape panic (SPY ≤ −4% / −7%) is exempt
// from both — the tape is its own co-signature and its own evidence quality.
func applyRegimeSeverityGovernor(state *rpc.LifecycleState, r *rpc.RegimeSnapshotResult, tally regimeClusterTally) {
	if state.Stage != rpc.LifecycleConfirmedStress && state.Stage != rpc.LifecyclePanic {
		return
	}
	// The exemption requires a confirmable tape: a frozen closed-date print
	// is neither its own co-signature nor its own evidence quality, so a
	// cluster-driven panic on a closed date stays governable.
	tapePanic := state.Stage == rpc.LifecyclePanic && regimeLifecycleSPYTapeCurrent(*r) && pctAtMost(r.HYGSPYDivergence.SPYChangePct, -4.0)
	// Three real stress readings red with a flat market page the owner's
	// phone. A confirmed stress on which all three
	// stress-witness clusters stand is exempt from the watch caps and reads
	// act, so the alert composer pages it as it did before the roles change.
	if state.Stage == rpc.LifecycleConfirmedStress && regimeStandingWitnessClusters(BuildClusterBands(r)) >= 3 {
		return
	}
	pending := regimePendingBacktestClusters(r, state.ConfirmedBy)
	if len(pending) > 0 && !tapePanic && !regimeTapeCosign(r) {
		from := state.Severity
		to := from
		switch state.Stage {
		case rpc.LifecycleConfirmedStress:
			to = "watch"
		case rpc.LifecyclePanic:
			to = "act"
		}
		if to != from {
			state.Severity = to
			state.Governors = append(state.Governors, rpc.GovernorAction{
				Action:   "severity_capped",
				From:     from,
				To:       to,
				Reason:   "pending_backtest_no_tape_cosign",
				Clusters: pending,
			})
		}
	}
	impaired := regimeImpairedConfirmingClusters(r, state.ConfirmedBy)
	if len(impaired) > 0 && !tapePanic && severityRank(state.Severity) > severityRank("watch") {
		from := state.Severity
		state.Severity = "watch"
		state.Governors = append(state.Governors, rpc.GovernorAction{
			Action:   "severity_capped",
			From:     from,
			To:       "watch",
			Reason:   "confirming_cluster_quality",
			Clusters: impaired,
		})
	}
}

// regimeStandingWitnessClusters counts the stress-witness clusters (equity
// volatility, cash credit, funding) whose witness stands on an eligible red
// that is current or on its valid schedule. Co-signs do not count.
func regimeStandingWitnessClusters(cb ClusterBands) int {
	n := 0
	for _, i := range []int{rpc.RegimeClusterEquityVol, rpc.RegimeClusterCredit, rpc.RegimeClusterFunding} {
		if cb.witnessStands(i) && i < len(cb.witnessStandsFresh) && cb.witnessStandsFresh[i] {
			n++
		}
	}
	return n
}

func severityRank(severity string) int {
	switch strings.ToLower(strings.TrimSpace(severity)) {
	case "urgent":
		return 3
	case "act":
		return 2
	case "watch":
		return 1
	default:
		return 0
	}
}

// regimeTapeCosign reports whether the tape itself corroborates stress in
// this snapshot: SPY down 1.5%+, VIX up 10%+, or a fresh same-session
// VIX-term inversion. While threshold sets are pending_backtest, "act"
// requires one of these as the second witness. The SPY/VIX change arms
// (arms 1-2) require a confirmable tape — a frozen closed-date print cannot
// co-sign. Arm 3 keeps its own status gate unchanged.
func regimeTapeCosign(r *rpc.RegimeSnapshotResult) bool {
	if regimeLifecycleSPYTapeCurrent(*r) && pctAtMost(r.HYGSPYDivergence.SPYChangePct, -1.5) {
		return true
	}
	if regimeLifecycleVIXTapeCurrent(*r) && pctAtLeast(r.VIXTermStructure.VIXChangePct, 10.0) {
		return true
	}
	return regimeLifecycleVIXTermCurrent(*r) && *r.VIXTermStructure.Ratio >= 1.0
}

// regimeTapeConfirmable reports whether direct SPY/VIX day-change prints may
// enter or hold tape-driven lifecycle terms for this snapshot. On an official
// closed date (weekend/holiday per TapeSessionFor) the day-change anchors are
// frozen last-session values, so tape terms evaluate as not firing; the
// cluster-driven terms are untouched. Empty state — outside embedded calendar
// coverage, or a builder that never stamped the session — fails open to full
// effect, so historical replay and older corpora behave exactly as before.
// Weekday pre/post/overnight prints are live (VIX prints overnight on
// weekdays) and keep full effect by design.
func regimeTapeConfirmable(r rpc.RegimeSnapshotResult) bool {
	return r.TapeSessionState != rpc.TapeSessionClosedDate
}

// regimePendingBacktestClusters returns the confirming clusters whose red
// rows classify on threshold sets still flagged pending_backtest. The flag
// finally becomes load-bearing here: per-set promotion with versioned
// calibration evidence relaxes the gate without policy edits.
func regimePendingBacktestClusters(r *rpc.RegimeSnapshotResult, confirmedBy []string) []string {
	var out []string
	for _, name := range confirmedBy {
		// The tape entry is not a cluster and has no threshold set.
		for _, meta := range regimeClusterRowMetas(r, name) {
			if meta.Band == "red" && meta.Thresholds != nil && meta.Thresholds.PendingBacktest {
				out = append(out, name)
				break
			}
		}
	}
	return out
}

// regimeImpairedConfirmingClusters returns confirming clusters whose rows,
// typed data-quality row or source health are not current — the input to the
// evidence-keyed severity cap. A cluster in its not-due window counts only
// when fewer than two current clusters carry the confirmation.
// Deliberately scoped to the CONFIRMING clusters: one dead unrelated feed
// must not mute a fresh multi-cluster confirmation.
func regimeImpairedConfirmingClusters(r *rpc.RegimeSnapshotResult, confirmedBy []string) []string {
	var out, notDue []string
	current := 0
	for _, name := range confirmedBy {
		switch {
		case !regimeClusterKnown(name):
		case regimeLifecycleClusterCurrent(*r, name):
			current++
		case regimeCurrencyClass(ClusterCurrency(*r, name)) == rpc.RegimeFreshnessNotDue:
			notDue = append(notDue, name)
		default:
			out = append(out, name)
		}
	}
	// A cluster that keeps its confirmation through its not-due window
	// adds to a confirmation; it must not take severity away from one that
	// two current clusters carry without it. It caps only where the
	// confirmation leans on it.
	if current < 2 {
		out = append(out, notDue...)
	}
	return out
}

// regimeClusterRowMetas maps a cluster wire name to its row metadata.
func regimeClusterRowMetas(r *rpc.RegimeSnapshotResult, cluster string) []rpc.RegimeIndicatorMeta {
	switch cluster {
	case "vol":
		return []rpc.RegimeIndicatorMeta{r.VIXTermStructure.RegimeIndicatorMeta, r.VolOfVol.RegimeIndicatorMeta}
	case "credit":
		return []rpc.RegimeIndicatorMeta{r.HYGSPYDivergence.RegimeIndicatorMeta, r.CreditSpreads.RegimeIndicatorMeta}
	case "funding":
		return []rpc.RegimeIndicatorMeta{r.FundingStress.RegimeIndicatorMeta}
	case "fx":
		return []rpc.RegimeIndicatorMeta{r.USDJPY.RegimeIndicatorMeta}
	case "gamma":
		return []rpc.RegimeIndicatorMeta{r.GammaZero.RegimeIndicatorMeta}
	case "breadth":
		return []rpc.RegimeIndicatorMeta{r.Breadth.RegimeIndicatorMeta}
	default:
		return nil
	}
}

func regimeEligibleRedNames(cb ClusterBands) []string {
	var out []string
	for i, band := range cb.Confirmed {
		if band == "red" && i < len(cb.Eligible) && cb.Eligible[i] && i < len(rpc.RegimeClusterNames) {
			out = append(out, rpc.RegimeClusterNames[i])
		}
	}
	return out
}

func regimeProvisionalRedNames(cb ClusterBands) []string {
	var out []string
	for i, band := range cb.Raw {
		if band != "red" || i >= len(rpc.RegimeClusterNames) {
			continue
		}
		if i < len(cb.Confirmed) && cb.Confirmed[i] == "red" && i < len(cb.Eligible) && cb.Eligible[i] {
			continue
		}
		out = append(out, rpc.RegimeClusterNames[i])
	}
	return out
}

// regimeCoSignRedNames lists the reds that are context: co-sign reds with no
// standing witness beside them, which the combination holds at yellow. The
// credit cluster is among them when its red is the proxy's, even while its
// cash row is widening. A co-sign red beside a standing witness is not: it
// keeps its cluster red and waits on its own gate, as a provisional witness
// waits.
func regimeCoSignRedNames(cb ClusterBands) []string {
	var out []string
	for i, band := range cb.Raw {
		if band == "red" && i < len(rpc.RegimeClusterNames) && cb.Confirmed[i] != "red" && !cb.witnessRed(i) {
			out = append(out, rpc.RegimeClusterNames[i])
		}
	}
	return out
}

func regimeClusterNamesWithBand(bands []string, want string) []string {
	var out []string
	for i, band := range bands {
		if band == want && i < len(rpc.RegimeClusterNames) {
			out = append(out, rpc.RegimeClusterNames[i])
		}
	}
	return out
}

// BuildPosture derives a stable display posture from the daemon-authored
// snapshot. A nil snapshot produces a blocked data-quality posture.
func BuildPosture(r *rpc.RegimeSnapshotResult) rpc.RegimePosture {
	if r == nil {
		return rpc.RegimePosture{
			Label:      "No usable signal yet",
			Tone:       rpc.RegimeToneDataQuality,
			Stage:      rpc.LifecycleDataQuality,
			Severity:   "watch",
			Readiness:  "blocked",
			Confidence: "low",
		}
	}
	label := Headline(r.Composite, r.Lifecycle.Stage)
	confidence := strings.TrimSpace(r.Lifecycle.Confidence)
	if confidence == "" {
		confidence = strings.TrimSpace(r.Summary.Confidence)
	}
	cb := BuildClusterBands(r)
	tone := regimePostureTone(r.Composite, r.Lifecycle, cb.witnessYellows() > 0, cb.darkWitnessWarns())
	return rpc.RegimePosture{
		Label:      label,
		Tone:       tone,
		Stage:      strings.TrimSpace(r.Lifecycle.Stage),
		Severity:   regimePostureSeverity(r.Lifecycle, tone),
		Readiness:  strings.TrimSpace(r.Lifecycle.Readiness),
		Confidence: confidence,
		Evidence:   strings.TrimSpace(r.Summary.Evidence),
	}
}

// regimePostureTone maps the unified headline + lifecycle state to the display
// tone. Stage keeps the condition label honest, while severity owns urgency:
// governed confirmed stress with severity watch remains an amber watch so red
// stays available for act-grade stress and true risk-off conditions.
func regimePostureTone(c rpc.RegimeComposite, lifecycle rpc.LifecycleState, witnessYellow, darkWitness bool) string {
	label := Headline(c, lifecycle.Stage)
	if label == "Full risk-off conditions" {
		return rpc.RegimeToneRiskOff
	}
	if c.ClusterRankedCount < rpc.RegimeVerdictFloor {
		return rpc.RegimeToneDataQuality
	}
	switch lifecycle.Stage {
	case rpc.LifecycleDataQuality:
		return rpc.RegimeToneDataQuality
	case rpc.LifecycleConfirmedStress:
		if severityRank(lifecycle.Severity) <= severityRank("watch") {
			return rpc.RegimeToneWatch
		}
		return rpc.RegimeToneStress
	case rpc.LifecyclePanic:
		if severityRank(lifecycle.Severity) <= severityRank("watch") {
			return rpc.RegimeToneWatch
		}
		return rpc.RegimeToneStress
	}
	// A warning that a dark witness opens is a warning, not a data gap: its
	// cluster's defect is the reason it flashes.
	if lifecycle.Stage == rpc.LifecycleEarlyWarning && darkWitness {
		return rpc.RegimeToneWatch
	}
	if regimeLifecycleReadinessDegraded(lifecycle.Readiness) {
		return rpc.RegimeToneDataQuality
	}
	switch lifecycle.Stage {
	case rpc.LifecycleEarlyWarning, rpc.LifecycleStabilization:
		return rpc.RegimeToneWatch
	}
	// A stress witness at yellow keeps a calm read on watch. A co-sign's
	// yellow or red is context and does not colour the read.
	if witnessYellow {
		return rpc.RegimeToneWatch
	}
	if lifecycle.Stage == rpc.LifecycleOpportunity {
		return rpc.RegimeToneNormal
	}
	switch label {
	case "Broad stress regime", "Confirmed stress regime":
		return rpc.RegimeToneStress
	case "Stress signal present", "Elevated stress watch",
		"Watch: one unconfirmed stress signal", "Watch: unconfirmed stress signals":
		return rpc.RegimeToneWatch
	case "No usable signal yet", "Insufficient signal — too few inputs ready":
		return rpc.RegimeToneDataQuality
	default:
		return rpc.RegimeToneNormal
	}
}

func regimePostureSeverity(lifecycle rpc.LifecycleState, tone string) string {
	severity := strings.TrimSpace(lifecycle.Severity)
	if severity == "" {
		severity = "observe"
	}
	if severity == "observe" {
		switch tone {
		case rpc.RegimeToneWatch, rpc.RegimeToneDataQuality:
			return "watch"
		}
	}
	return severity
}

func regimeLifecycleReadinessDegraded(readiness string) bool {
	switch strings.ToLower(strings.TrimSpace(readiness)) {
	case "blocked", "degraded", "failed", "partial", "warming":
		return true
	default:
		return false
	}
}

// BuildLifecycleFingerprint returns a semantic identity that ignores
// continuous values and wall-clock churn while retaining classified changes.
func BuildLifecycleFingerprint(state rpc.LifecycleState) rpc.Fingerprint {
	return lifecycleFingerprint(state)
}

func lifecycleFingerprint(state rpc.LifecycleState) rpc.Fingerprint {
	// Governors enter the projection as action:reason tokens only — never
	// ages, depths, or other continuous values, which would churn the
	// fingerprint (and downstream alert dedupe) without a semantic change.
	governors := make([]string, 0, len(state.Governors))
	for _, g := range state.Governors {
		governors = append(governors, strings.ToLower(strings.TrimSpace(g.Action))+":"+strings.ToLower(strings.TrimSpace(g.Reason)))
	}
	projection := struct {
		Scope       string                  `json:"scope,omitempty"`
		Stage       string                  `json:"stage,omitempty"`
		Severity    string                  `json:"severity,omitempty"`
		Readiness   string                  `json:"readiness,omitempty"`
		Timing      string                  `json:"timing,omitempty"`
		Confidence  string                  `json:"confidence,omitempty"`
		Evidence    []rpc.LifecycleEvidence `json:"evidence,omitempty"`
		ConfirmedBy []string                `json:"confirmed_by,omitempty"`
		Unconfirmed []string                `json:"unconfirmed,omitempty"`
		Suppressed  []string                `json:"suppressed,omitempty"`
		RejectedBy  []string                `json:"rejected_by,omitempty"`
		Governors   []string                `json:"governors,omitempty"`
	}{
		Scope:       strings.ToLower(strings.TrimSpace(state.Scope)),
		Stage:       strings.ToLower(strings.TrimSpace(state.Stage)),
		Severity:    strings.ToLower(strings.TrimSpace(state.Severity)),
		Readiness:   strings.ToLower(strings.TrimSpace(state.Readiness)),
		Timing:      strings.ToLower(strings.TrimSpace(state.Timing)),
		Confidence:  strings.ToLower(strings.TrimSpace(state.Confidence)),
		Evidence:    state.Evidence,
		ConfirmedBy: cleanSorted(state.ConfirmedBy),
		Unconfirmed: cleanSorted(state.Unconfirmed),
		Suppressed:  cleanSorted(state.Suppressed),
		RejectedBy:  cleanSorted(state.RejectedBy),
		Governors:   cleanSorted(governors),
	}
	// lifecycle-fp-v2: eligibility-aware evidence and governor tokens.
	// lifecycle-fp-v3: stress witnesses and co-signs. Confirmed
	// is true for a co-sign red only beside a standing witness, and
	// Suppressed names the co-sign reds that are context, in every stage. The
	// fields are the same; what they mean changed, so readers that dedupe on
	// this fingerprint re-key once.
	return semanticFingerprint("lifecycle-fp-v3", projection)
}

// regimeLifecyclePanic is a fall on the tape: SPY down 4% beside an eligible
// red, or down 7%. Reds alone, however many, are confirmed stress, never
// panic: three eligible reds once read panic with SPY flat.
func regimeLifecyclePanic(r rpc.RegimeSnapshotResult, t regimeClusterTally) bool {
	return regimeTapeConfirmable(r) &&
		((pctAtMost(regimeSPYMove(r), -4.0) && t.eligibleRed >= 1) ||
			pctAtMost(regimeSPYMove(r), -7.0))
}

func regimeLifecycleConfirmedStress(r rpc.RegimeSnapshotResult, t regimeClusterTally) bool {
	if t.eligibleRed >= 2 {
		return true
	}
	return regimeTapeConfirmable(r) &&
		((t.eligibleRed >= 1 && pctAtMost(regimeSPYMove(r), -2.5)) ||
			(pctAtMost(regimeSPYMove(r), -4.0) && t.atLeastYellow() >= 2) ||
			(t.eligibleRed >= 1 && pctAtLeast(r.VIXTermStructure.VIXChangePct, 20.0)))
}

// co-sign red confirms only beside a standing witness, so it is covered), a
// witness red that is provisional or does not stand, cash credit widening,
// or a witness at yellow when three clusters are at yellow or worse. A red
// or yellow in co-sign clusters alone opens nothing.
func regimeWarningArm(cb ClusterBands, t regimeClusterTally, i int) string {
	if i >= len(cb.Confirmed) || i >= len(cb.Eligible) || i >= len(cb.witness) {
		return ""
	}
	switch {
	case cb.confirms(i):
		return rpc.RegimeWarningEligibleRed
	case cb.witnessRed(i):
		return rpc.RegimeWarningProvisionalWitness
	case cb.widening(i):
		return rpc.RegimeWarningCashWidening
	case cb.witness[i] == "yellow" && t.atLeastYellow() >= 3:
		return rpc.RegimeWarningThreeYellows
	}
	return ""
}

// regimeWarningOpeners lists every arm that opens early_warning: the cluster
// arms above, a dark witness beside a weak co-sign, then the direct tape
// arms, which need a confirmable session. A provisional witness carries its
// cluster ("provisional_witness:vol").
func regimeWarningOpeners(r rpc.RegimeSnapshotResult, cb ClusterBands, t regimeClusterTally) []string {
	var out []string
	for i, name := range rpc.RegimeClusterNames {
		arm := regimeWarningArm(cb, t, i)
		if arm == rpc.RegimeWarningProvisionalWitness {
			arm += ":" + name
		}
		if arm != "" && !slices.Contains(out, arm) {
			out = append(out, arm)
		}
	}
	if cb.darkWitnessWarns() {
		out = append(out, rpc.RegimeWarningWitnessUnavailable)
	}
	if regimeTapeConfirmable(r) {
		if pctAtMost(regimeSPYMove(r), -1.5) {
			out = append(out, rpc.RegimeWarningSPYTape)
		}
		if pctAtLeast(r.VIXTermStructure.VIXChangePct, 10.0) {
			out = append(out, rpc.RegimeWarningVIXTape)
		}
	}
	return out
}

// WarningOpeners names the arms that open early_warning on this
// snapshot, for a reader that explains or measures a warning: "eligible_red",
// "provisional_witness:<cluster>", "cash_widening", "three_yellows",
// "witness_unavailable", "spy_tape", "vix_tape". It reads the served rows
// only, so it is the same list before and after source health is stamped.
// The stage vote reads the same list; a higher stage may still win.
func WarningOpeners(r *rpc.RegimeSnapshotResult) []string {
	if r == nil {
		return nil
	}
	cb := BuildClusterBands(r)
	return regimeWarningOpeners(*r, cb, tallyRegimeClusters(cb))
}

// Opportunity and stabilization are tape-driven recovery stages: a frozen
// closed-date print cannot enter them. Opportunity counts every cluster at
// yellow, co-signs included, and a co-sign red with no witness standing is
// one of those yellows: the rule is the old one, but such a red no longer
// blocks it as a red did. Stabilization counts the stress witnesses only: a
// day whose only yellows are co-signs has nothing to stabilize from and is
// quiet.
func regimeLifecycleOpportunity(r rpc.RegimeSnapshotResult, t regimeClusterTally) bool {
	return t.red == 0 &&
		t.yellow <= 1 &&
		t.ranked >= 3 &&
		regimeTapeConfirmable(r) &&
		pctAtLeast(regimeSPYMove(r), 1.5) &&
		pctAtMost(r.VIXTermStructure.VIXChangePct, -10.0)
}

func regimeLifecycleStabilization(r rpc.RegimeSnapshotResult, cb ClusterBands, t regimeClusterTally) bool {
	yellow := cb.witnessYellows()
	return t.red == 0 &&
		yellow > 0 &&
		yellow <= 2 &&
		regimeTapeConfirmable(r) &&
		(pctAtLeast(regimeSPYMove(r), 1.0) || pctAtMost(r.VIXTermStructure.VIXChangePct, -10.0))
}

func regimeLifecycleConfidence(t regimeClusterTally) string {
	switch {
	case t.ranked < rpc.RegimeVerdictFloor:
		return "low"
	case t.unranked > 0:
		return "medium"
	default:
		return "high"
	}
}

// RegimeCurrencyBlankFloor is how many clusters may be defective or impaired
// before the whole market state blanks to data_quality instead of standing with
// degraded readiness. One dead or stale feed degrades and is named; two
// independent ones mean the read no longer describes the market. The
// tolerance was set for defects, and applies to the impaired grade too
// because two clusters that cannot supply current evidence leave the same
// hole whichever grade got them there.
const RegimeCurrencyBlankFloor = 2

// regimeLifecycleInputVerdict classifies every input defect once, by cluster,
// so the lifecycle can ask whether the defect touches what it is claiming
// rather than blanking on any defect anywhere.
//
// Defects are fatal-grade: an overdue or untyped unit, or a typed data-quality
// row that is not an exempt scheduled state. Impairments are degrade-grade: a
// stale unit, or a cluster whose evidence is stale but present. A defect that
// cannot be attributed to one of the six clusters — authority health, a
// surface-wide degradation — is global and always blanks: it describes the
// publication itself, not one input.
type regimeLifecycleInputs struct {
	defects  []string
	impaired []string
	global   bool
}

func (in regimeLifecycleInputs) clusterDefective(name string) bool {
	return sourceInDataQualityClusters(in.defects, name)
}

func (in regimeLifecycleInputs) any() bool {
	return in.global || len(in.defects) > 0 || len(in.impaired) > 0
}

func regimeLifecycleInputVerdict(r rpc.RegimeSnapshotResult) regimeLifecycleInputs {
	defects := map[string]bool{}
	impaired := map[string]bool{}
	global := false
	mark := func(into map[string]bool, name string) {
		name = strings.ToLower(strings.TrimSpace(name))
		if regimeClusterKnown(name) {
			into[name] = true
			return
		}
		// An unattributed defect is not one input's problem.
		global = true
	}
	for _, item := range r.DataQuality {
		attributed := len(item.PartialClusters) + len(item.DegradedClusters) + len(item.StaleClusters)
		for _, name := range item.PartialClusters {
			mark(defects, name)
		}
		for _, name := range item.DegradedClusters {
			// A cluster degraded only by its own publication cadence, while its
			// currency is a scheduled state, is not an input defect: it is the
			// schedule. Anything else — coverage, model, OI, entitlement — still
			// fails closed.
			if ClusterCadenceOnlyDegraded(r, name) {
				continue
			}
			mark(defects, name)
		}
		for _, name := range item.StaleClusters {
			if _, scheduled := ClusterScheduledContext(r, name); scheduled {
				continue
			}
			mark(impaired, name)
		}
		switch strings.ToLower(strings.TrimSpace(item.Status)) {
		case "degraded", "partial", rpc.RegimeStatusStale:
			if attributed == 0 {
				global = true
			}
		}
	}
	for _, name := range rpc.RegimeClusterNames {
		switch rpc.RegimeCurrencyGrade(ClusterCurrency(r, name)) {
		case rpc.RegimeCurrencyGradeFatal:
			defects[name] = true
		case rpc.RegimeCurrencyGradeDegrade:
			impaired[name] = true
		}
		switch grade := regimeSourceHealthGrade(r, name); grade {
		case rpc.RegimeCurrencyGradeFatal:
			defects[name] = true
		case rpc.RegimeCurrencyGradeDegrade:
			impaired[name] = true
		}
	}
	out := regimeLifecycleInputs{global: global}
	for _, name := range rpc.RegimeClusterNames {
		switch {
		case defects[name]:
			out.defects = append(out.defects, name)
		case impaired[name]:
			out.impaired = append(out.impaired, name)
		}
	}
	return out
}

// regimeSourceHealthGrade grades the cluster's aggregate source contract, which
// the row currency does not cover: a missing health row is untyped evidence and
// fails closed, an age past the served policy is overdue however the rows read
// (except a vol cluster whose VVIX row is on a typed not-due calendar close,
// and gamma, which its due time bounds instead), and a failed or unknown
// refresh state is a gap.
func regimeSourceHealthGrade(r rpc.RegimeSnapshotResult, name string) string {
	health, ok := regimeLifecycleSourceHealth(r, name)
	if !ok {
		return rpc.RegimeCurrencyGradeFatal
	}
	scheduled, isScheduled := ClusterScheduledContext(r, name)
	calendarClose := isScheduled && name == "vol" && r.VolOfVol.Freshness != nil &&
		r.VolOfVol.Freshness.Class == rpc.RegimeFreshnessNotDue && r.VolOfVol.Freshness.NextDueAt != nil
	overAge := health.MaxAgeSeconds > 0 && health.AgeSeconds >= health.MaxAgeSeconds && !calendarClose
	if due, ok := rpc.RegimeScheduledUntil(rpc.RegimeIndicatorGammaZero, r.GammaZero.Freshness); ok && isScheduled && name == "gamma" {
		// The age dates the read, which can be later than the snapshot: a
		// retained snapshot's schedule ends with the session, not with r.AsOf.
		overAge = !health.AsOf.Add(time.Duration(health.AgeSeconds) * time.Second).Before(due)
	}
	if overAge {
		return rpc.RegimeCurrencyGradeFatal
	}
	switch strings.ToLower(strings.TrimSpace(health.Status)) {
	case rpc.SourceStatusOK:
	case rpc.SourceStatusStale:
		// A scheduled cluster serves its last publication on purpose; the
		// aggregate reading stale is the schedule, not a gap.
		if !isScheduled {
			return rpc.RegimeCurrencyGradeDegrade
		}
	default:
		return rpc.RegimeCurrencyGradeFatal
	}
	refresh := strings.ToLower(strings.TrimSpace(health.RefreshState))
	if isScheduled {
		// The typed contract must agree with itself: a cluster whose currency
		// is a scheduled state and whose scheduler says otherwise is not
		// evidence anyone can reason about.
		if (scheduled == rpc.RegimeFreshnessNotDue && refresh == rpc.SourceRefreshNotDue) ||
			(scheduled == rpc.RegimeFreshnessPending && refresh == rpc.SourceRefreshPending) {
			return rpc.RegimeCurrencyGradeNone
		}
		return rpc.RegimeCurrencyGradeFatal
	}
	switch refresh {
	case "", rpc.SourceRefreshCurrent:
		return rpc.RegimeCurrencyGradeNone
	case rpc.SourceRefreshFetchFailed, rpc.SourceRefreshFetchFailedBackoff:
		return rpc.RegimeCurrencyGradeDegrade
	default:
		return rpc.RegimeCurrencyGradeFatal
	}
}

func regimeClusterKnown(name string) bool {
	return slices.Contains(rpc.RegimeClusterNames, name)
}
