// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

func MapRulebook(scope BrokerScope, result rpc.RulesResult, observedAt time.Time) SourceBatch {
	batch := SourceBatch{
		Source: rpc.AlertSourceRulebook, Status: alertShadowStatusUnavailable, Reason: alertShadowReasonSourceHealthUnavailable,
		InputAsOf: result.AsOf.UTC(), ObservedAt: observedAt.UTC(), EvidenceAsOf: result.AsOf.UTC(),
		EvidenceHealth: rpc.AlertEvidenceUnavailable, FreshUntil: observedAt.UTC().Add(alertShadowRulebookSilenceHorizon),
		Scope: scope, NegativeDestination: rpc.AlertDestinationMonitor, NegativeSeverity: rpc.AlertSeverityWatch,
		Observations: []EpisodeObservation{},
	}
	if !result.Enabled || result.Status == "disabled" {
		batch.Reason = alertShadowReasonSourceDisabled
		return batch
	}
	if result.PolicyFingerprint == nil || result.PolicyFingerprint.Version != rpc.RulebookPolicyFingerprintVersion ||
		!validRegistryFingerprint(result.PolicyFingerprint.Key) {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonPolicyFingerprintInvalid, rpc.AlertEvidenceError
		return batch
	}
	batch.PolicyFingerprint = result.PolicyFingerprint.Key
	batch.NegativeReady = true
	if result.Status != "ok" && result.Status != "degraded" {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonSnapshotInvalid, rpc.AlertEvidenceError
		return batch
	}
	evidence := &rulebookEvidence{
		worst: rpc.AlertEvidenceCurrent, reason: alertShadowReasonCurrent,
		declaredWorst: rpc.AlertEvidenceCurrent, declaredReason: alertShadowReasonCurrent,
		healthOK:  make(map[string]bool, len(alertShadowCanonicalRulebookHealth)),
		uncovered: make(map[string]struct{}), obsRule: make(map[string]string, len(result.Rules)),
	}
	evidence.readInputs(&batch, result, observedAt)
	// The producer stamps "degraded" exactly when some input health is not ok,
	// so each direction of disagreement identifies a snapshot the real producer
	// cannot emit: a forged all-ok "degraded" (including the deliberately
	// uncovered unbound-evaluation clone) or an "ok" hiding a bad input.
	// Neither may recover an episode or claim any coverage.
	if evidence.worst == rpc.AlertEvidenceCurrent && (result.Status == "ok") == evidence.declaredNotOK {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonSnapshotInconsistent, rpc.AlertEvidenceError
		return batch
	}
	evidence.readRules(&batch, scope, result, observedAt)
	if evidence.worst != rpc.AlertEvidenceCurrent {
		evidence.closeMalformed(&batch)
	} else {
		evidence.closeCovered(&batch, scope)
	}
	return batch
}

// rulebookEvidence is what one Rulebook snapshot has shown about its own
// trustworthiness while its inputs and rules are read.
type rulebookEvidence struct {
	// worst tracks only source-fatal conditions: a malformed shape, a forged
	// vocabulary, or evidence already expired when observed. Honest per-source
	// degradations no longer poison the batch — they become per-rule coverage
	// gaps through RulebookHealthRelevance: an alert is held back only when its
	// own rule is broken.
	worst  rpc.AlertEvidenceHealth
	reason string
	// declaredWorst is the worst degradation the snapshot itself declared for
	// an input, and declaredNotOK whether it declared any.
	declaredWorst  rpc.AlertEvidenceHealth
	declaredReason string
	declaredNotOK  bool
	// healthOK holds the inputs that are ok and unexpired.
	healthOK map[string]bool
	// uncovered holds the rules this snapshot cannot speak for, and obsRule
	// the rule behind each observation by its episode key.
	uncovered map[string]struct{}
	obsRule   map[string]string
}

// fatal records a defect of the whole snapshot. The first of the worst rank
// gives the reason.
func (e *rulebookEvidence) fatal(evidence rpc.AlertEvidenceHealth, why string) {
	if alertShadowEvidenceRank(evidence) > alertShadowEvidenceRank(e.worst) {
		e.worst, e.reason = evidence, why
	}
}

// declared records a degradation the producer stated for one input.
func (e *rulebookEvidence) declared(evidence rpc.AlertEvidenceHealth, why string) {
	e.declaredNotOK = true
	if alertShadowEvidenceRank(evidence) > alertShadowEvidenceRank(e.declaredWorst) {
		e.declaredWorst, e.declaredReason = evidence, why
	}
}

// readInputs reads the health of every canonical input, each named exactly
// once, and shortens the batch's freshness to the earliest input expiry.
func (e *rulebookEvidence) readInputs(batch *SourceBatch, result rpc.RulesResult, observedAt time.Time) {
	required := make(map[string]bool, len(alertShadowCanonicalRulebookHealth))
	for _, source := range alertShadowCanonicalRulebookHealth {
		required[source] = false
	}
	seenHealth := make(map[string]struct{}, len(result.InputHealth))
	for _, health := range result.InputHealth {
		name := strings.TrimSpace(health.Source)
		if name == "" || name != health.Source {
			e.fatal(rpc.AlertEvidenceError, alertShadowReasonSourceHealthError)
			continue
		}
		if _, duplicate := seenHealth[name]; duplicate {
			e.fatal(rpc.AlertEvidenceError, alertShadowReasonSourceHealthError)
			continue
		}
		seenHealth[name] = struct{}{}
		if _, ok := required[name]; !ok {
			e.fatal(rpc.AlertEvidenceError, alertShadowReasonSourceHealthError)
			continue
		}
		required[name] = true
		switch strings.ToLower(strings.TrimSpace(health.Status)) {
		case rpc.SourceStatusOK:
			if health.AsOf.IsZero() || health.AsOf.After(result.AsOf) {
				e.fatal(rpc.AlertEvidenceError, alertShadowReasonSourceTimeInvalid)
				continue
			}
			if health.MaxAgeSeconds > 0 {
				expiresAt := health.AsOf.UTC().Add(time.Duration(health.MaxAgeSeconds) * time.Second)
				if expiresAt.Before(batch.FreshUntil) {
					batch.FreshUntil = expiresAt
				}
				if observedAt.UTC().After(expiresAt) {
					// Expired at observation time is whole-snapshot staleness,
					// not a scoped gap: nothing downstream may trust it.
					e.fatal(rpc.AlertEvidenceStale, alertShadowReasonSourceHealthStale)
					continue
				}
			}
			e.healthOK[name] = true
		case rpc.SourceStatusStale:
			e.declared(rpc.AlertEvidenceStale, alertShadowReasonSourceHealthStale)
		case rpc.SourceStatusPartial, rpc.SourceStatusDegraded, "pending":
			e.declared(rpc.AlertEvidencePartial, alertShadowReasonSourceHealthIncomplete)
		case rpc.SourceStatusUnknown, "unavailable":
			e.declared(rpc.AlertEvidenceUnavailable, alertShadowReasonSourceHealthUnavailable)
		default:
			e.fatal(rpc.AlertEvidenceError, alertShadowReasonSourceHealthError)
		}
	}
	for _, present := range required {
		if !present {
			e.fatal(rpc.AlertEvidencePartial, alertShadowReasonSourceHealthIncomplete)
		}
	}
}

// readRules adds an observation for every alerting rule to the batch. Every
// canonical rule must be present exactly once.
func (e *rulebookEvidence) readRules(batch *SourceBatch, scope BrokerScope, result rpc.RulesResult, observedAt time.Time) {
	seenRules := make(map[string]struct{}, len(result.Rules))
	for _, row := range result.Rules {
		id := strings.TrimSpace(row.ID)
		number, canonical := CanonicalRulebookRow(id)
		if id == "" || id != row.ID || !canonical || row.Number != number {
			e.fatal(rpc.AlertEvidenceError, alertShadowReasonCandidateInvalid)
			continue
		}
		if _, duplicate := seenRules[id]; duplicate {
			e.fatal(rpc.AlertEvidenceError, alertShadowReasonCandidateInvalid)
			continue
		}
		seenRules[id] = struct{}{}
		severity, emit := e.readRule(row, result)
		if !emit {
			continue
		}
		observation, err := rulebookObservation(scope, result, observedAt, row, severity)
		if err != nil {
			e.fatal(rpc.AlertEvidenceError, alertShadowReasonCandidateInvalid)
			continue
		}
		e.obsRule[observation.EpisodeKey] = id
		batch.Observations = append(batch.Observations, observation)
	}
	if len(seenRules) != len(alertShadowCanonicalRulebookRows) {
		e.fatal(rpc.AlertEvidencePartial, alertShadowReasonSourceHealthIncomplete)
	}
}

// readRule returns the severity a canonical row alerts at and whether it
// does. It marks the rule uncovered when its verdict is unknown or rests on an
// input that is not ok.
func (e *rulebookEvidence) readRule(row risk.RuleRow, result rpc.RulesResult) (severity rpc.AlertSeverity, emit bool) {
	mode := strings.ToLower(strings.TrimSpace(row.Mode))
	if mode == "" {
		mode = risk.RuleModeAlert
	}
	if mode != risk.RuleModeOff && mode != risk.RuleModeTrack && mode != risk.RuleModeAlert {
		e.fatal(rpc.AlertEvidenceError, alertShadowReasonCandidateInvalid)
		return "", false
	}
	// Track and off rows remain Rulebook evidence, but they are outside the
	// alert universe. Their current absence is therefore allowed to recover
	// any episode opened under an older policy revision, even when the
	// tracked measurement is unknown.
	if mode != risk.RuleModeAlert {
		return "", false
	}
	if row.ID == risk.RuleGreenDayAction {
		// Coverage-neutral: the nudge's
		// status ceiling is info, so it can never alert; a row that cannot
		// alert must not be able to silence the source either.
		return "", false
	}
	switch row.Status {
	case risk.RuleStatusWatch:
		severity, emit = rpc.AlertSeverityWatch, true
	case risk.RuleStatusAct:
		severity, emit = rpc.AlertSeverityAct, true
	case risk.RuleStatusUnknown:
		e.uncovered[row.ID] = struct{}{}
		return "", false
	case risk.RuleStatusPass, risk.RuleStatusInfo:
	case risk.RuleStatusNotEvaluated:
		if !RulebookSafeNotEvaluated(row, result) {
			e.fatal(rpc.AlertEvidenceError, alertShadowReasonCandidateInvalid)
		}
		// A safely-not-evaluated claim rests on in-result typed authority
		// (session calendar, book shape, earnings proofs), not on the
		// input healths — the rule stays covered.
		return "", false
	default:
		e.fatal(rpc.AlertEvidenceError, alertShadowReasonCandidateInvalid)
		return "", false
	}
	for _, dependency := range RulebookHealthRelevance[row.ID] {
		if !e.healthOK[dependency] {
			e.uncovered[row.ID] = struct{}{}
		}
	}
	return severity, emit
}

// rulebookObservation is the active episode of one alerting rule, bound to
// the policy and the row that raised it.
func rulebookObservation(scope BrokerScope, result rpc.RulesResult, observedAt time.Time, row risk.RuleRow, severity rpc.AlertSeverity) (EpisodeObservation, error) {
	episodeKey, err := rpc.BuildAlertEpisodeKey(rpc.AlertSourceRulebook, rpc.AlertKindGovernance, scope.account, scope.mode, row.ID)
	if err != nil {
		return EpisodeObservation{}, err
	}
	evidenceFingerprint, err := alertShadowFingerprint(struct {
		Policy string       `json:"policy"`
		Rule   risk.RuleRow `json:"rule"`
	}{result.PolicyFingerprint.Key, row})
	if err != nil {
		return EpisodeObservation{}, err
	}
	return EpisodeObservation{
		EpisodeKey: episodeKey, Source: rpc.AlertSourceRulebook, Kind: rpc.AlertKindGovernance,
		PresentationCode: alertRulebookPresentationCode(row.ID), Active: true, Severity: severity,
		EvidenceFingerprint: evidenceFingerprint, EvidenceHealth: rpc.AlertEvidenceCurrent, Destination: rpc.AlertDestinationMonitor,
		EvidenceAsOf: result.AsOf.UTC(), ObservedAt: observedAt.UTC(), PolicyFingerprint: result.PolicyFingerprint.Key,
		ProducerDecisionReason: alertShadowDecisionRulebookActive,
	}, nil
}

// closeMalformed leaves the whole batch uncovered. A fatally malformed
// snapshot reports the worst of everything it declared: the shape defect and
// the declared input degradations rank together, exactly as the scalar model
// did.
func (e *rulebookEvidence) closeMalformed(batch *SourceBatch) {
	if alertShadowEvidenceRank(e.declaredWorst) > alertShadowEvidenceRank(e.worst) {
		e.worst, e.reason = e.declaredWorst, e.declaredReason
	}
	batch.Covered, batch.EvidenceHealth, batch.Reason = false, e.worst, e.reason
	batch.Status = alertShadowStatusForEvidence(e.worst)
	for i := range batch.Observations {
		batch.Observations[i].EvidenceHealth = e.worst
	}
	sort.Slice(batch.Observations, func(i, j int) bool { return batch.Observations[i].EpisodeKey < batch.Observations[j].EpisodeKey })
}

// closeCovered covers the batch except for its uncovered rules, which it
// names, and holds their episodes so that silence cannot recover them.
func (e *rulebookEvidence) closeCovered(batch *SourceBatch, scope BrokerScope) {
	batch.Covered, batch.EvidenceHealth = true, rpc.AlertEvidenceCurrent
	batch.Status, batch.Reason = alertShadowStatusCurrent, alertShadowReasonCurrent
	if len(e.uncovered) > 0 {
		batch.Reason = alertShadowReasonRuleGapDisclosed
		batch.UncoveredRules = make([]string, 0, len(e.uncovered))
		batch.NegativeHold = make(map[string]struct{}, len(e.uncovered))
		for id := range e.uncovered {
			batch.UncoveredRules = append(batch.UncoveredRules, id)
			episodeKey, err := rpc.BuildAlertEpisodeKey(rpc.AlertSourceRulebook, rpc.AlertKindGovernance, scope.account, scope.mode, id)
			if err != nil {
				batch.Covered, batch.Status, batch.Reason, batch.EvidenceHealth = false, alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
				return
			}
			batch.NegativeHold[episodeKey] = struct{}{}
		}
		sort.Strings(batch.UncoveredRules)
	}
	for i := range batch.Observations {
		if _, gapped := e.uncovered[e.obsRule[batch.Observations[i].EpisodeKey]]; gapped {
			// The row indicts on degraded inputs (indict, never acquit), but
			// its evidence must say so rather than claim currency.
			batch.Observations[i].EvidenceHealth = rpc.AlertEvidencePartial
		}
	}
	sort.Slice(batch.Observations, func(i, j int) bool { return batch.Observations[i].EpisodeKey < batch.Observations[j].EpisodeKey })
}

// RulebookHealthRelevance is the conservative operator-approved map
// of the input sources each rule's verdict rests on. The regime-conditional
// rules (3, 4, 12 and 15 since amendment 17) also rest on the regime stage.
// Rule 19 (amendment 18) reads the broker's account figures alone.
var RulebookHealthRelevance = map[string][]string{
	risk.RuleSingleNameExposure:    {"account", "positions"},
	risk.RuleOptionLinePremium:     {"account", "positions"},
	risk.RuleCashSellOnly:          {"account", "positions", "regime_stage"},
	risk.RuleExtrinsicBudget:       {"account", "positions", "regime_stage"},
	risk.RuleExpiryRunway:          {"account", "positions"},
	risk.RuleCatalystCoverage:      {"account", "positions", "earnings"},
	risk.RuleOverwriteEarnings:     {"account", "positions", "earnings"},
	risk.RuleEarningsSizeFreeze:    {"account", "positions", "earnings"},
	risk.RuleRedOnGreen:            {"account", "positions", "tape"},
	risk.RuleWinnerTrim:            {"account", "positions", "tape"},
	risk.RuleHedgeIntegrity:        {"account", "positions", "regime_stage"},
	risk.RuleExitDiscipline:        {"account", "positions"},
	risk.RuleFXExposure:            {"account", "positions"},
	risk.RuleNetExposure:           {"account", "positions", "regime_stage"},
	risk.RuleDeltaSwing:            {"account", "positions"},
	risk.RuleClusterStress:         {"account", "positions"},
	risk.RuleLossBudget:            {"account", "positions"},
	risk.RuleMarginHeadroom:        {"account"},
	risk.RuleEarningsPremiumFreeze: {"account", "positions", "earnings"},
}

// CanonicalRulebookRow returns the published number of rule id, and whether
// the rule exists.
func CanonicalRulebookRow(id string) (int, bool) {
	for _, row := range alertShadowCanonicalRulebookRows {
		if row.ID == id {
			return row.Number, true
		}
	}
	return 0, false
}

func alertRulebookPresentationCode(id string) rpc.AlertPresentationCode {
	switch id {
	case risk.RuleSingleNameExposure:
		return rpc.AlertPresentationRulebookSingleNameExposure
	case risk.RuleOptionLinePremium:
		return rpc.AlertPresentationRulebookOptionLinePremium
	case risk.RuleCashSellOnly:
		return rpc.AlertPresentationRulebookCashSellOnly
	case risk.RuleExtrinsicBudget:
		return rpc.AlertPresentationRulebookExtrinsicBudget
	case risk.RuleExpiryRunway:
		return rpc.AlertPresentationRulebookExpiryRunway
	case risk.RuleCatalystCoverage:
		return rpc.AlertPresentationRulebookCatalystCoverage
	case risk.RuleOverwriteEarnings:
		return rpc.AlertPresentationRulebookOverwriteEarnings
	case risk.RuleEarningsSizeFreeze:
		return rpc.AlertPresentationRulebookEarningsSizeFreeze
	case risk.RuleRedOnGreen:
		return rpc.AlertPresentationRulebookRedOnGreen
	case risk.RuleWinnerTrim:
		return rpc.AlertPresentationRulebookWinnerTrim
	case risk.RuleGreenDayAction:
		return rpc.AlertPresentationRulebookGreenDayAction
	case risk.RuleHedgeIntegrity:
		return rpc.AlertPresentationRulebookHedgeIntegrity
	case risk.RuleExitDiscipline:
		return rpc.AlertPresentationRulebookExitDiscipline
	case risk.RuleFXExposure:
		return rpc.AlertPresentationRulebookFXExposure
	case risk.RuleNetExposure:
		return rpc.AlertPresentationRulebookNetExposure
	case risk.RuleDeltaSwing:
		return rpc.AlertPresentationRulebookDeltaSwing
	case risk.RuleClusterStress:
		return rpc.AlertPresentationRulebookClusterStress
	case risk.RuleLossBudget:
		return rpc.AlertPresentationRulebookLossBudget
	case risk.RuleMarginHeadroom:
		return rpc.AlertPresentationRulebookMarginHeadroom
	case risk.RuleEarningsPremiumFreeze:
		return rpc.AlertPresentationRulebookEarningsPremium
	default:
		return ""
	}
}

// RulebookSafeNotEvaluated reports whether a row that was not evaluated still
// proves the rule has nothing to say, such as a premium rule in a book without
// long options.
func RulebookSafeNotEvaluated(row risk.RuleRow, result rpc.RulesResult) bool {
	switch row.ID {
	case risk.RuleCatalystCoverage, risk.RuleOverwriteEarnings, risk.RuleEarningsSizeFreeze:
		return alertShadowRulebookSafeEarningsNotEvaluated(row, result)
	case risk.RuleEarningsPremiumFreeze:
		// No long option open: no premium to carry into a print, and no
		// offender a reason could hide. Otherwise the earnings exemptions.
		if row.Reason == risk.RuleReasonNoLongOptions {
			return len(row.Offenders) == 0 && len(row.Exempt) == 0
		}
		return alertShadowRulebookSafeEarningsNotEvaluated(row, result)
	case risk.RuleRedOnGreen, risk.RuleWinnerTrim:
		return row.Reason == risk.RuleReasonOffSession
	case risk.RuleHedgeIntegrity:
		// Since amendment 17 a long book without protection is a watch
		// (unhedged); only a book with no long exposure is not evaluated.
		return row.Reason == risk.RuleReasonNoLongBook
	case risk.RuleCashSellOnly:
		// No long option open: no premium to budget, and no offender a
		// reason could hide.
		return row.Reason == risk.RuleReasonNoLongOptions && len(row.Offenders) == 0
	case risk.RuleClusterStress:
		// No declared cluster asks nothing: the policy is the authority, and
		// the row carries no offender that a reason could hide.
		return row.Reason == risk.RuleReasonNoClusters && len(row.Offenders) == 0
	default:
		// Rule 11 never reaches here: it is coverage-neutral and skipped
		// before status inspection.
		return false
	}
}

type alertShadowEarningsAuthority uint8

const (
	alertShadowEarningsAuthorityInvalid alertShadowEarningsAuthority = iota
	alertShadowEarningsAuthorityTerminal
	alertShadowEarningsAuthorityBroker
	alertShadowEarningsAuthoritySecurityType
)

// alertShadowRulebookSafeEarningsNotEvaluated verifies the same-result typed
// authority behind every exempt name. A row reason is disclosure, not proof,
// and cannot by itself recover an active alert episode.
func alertShadowRulebookSafeEarningsNotEvaluated(row risk.RuleRow, result rpc.RulesResult) bool {
	if result.AsOf.IsZero() || len(row.Exempt) == 0 || len(row.Offenders) != 0 {
		return false
	}
	infos := make(map[string]rpc.EarningsInfo, len(result.Earnings))
	duplicates := make(map[string]struct{})
	for _, info := range result.Earnings {
		symbol := strings.TrimSpace(info.Symbol)
		if symbol == "" || symbol != info.Symbol {
			continue
		}
		if _, exists := infos[symbol]; exists {
			duplicates[symbol] = struct{}{}
			continue
		}
		infos[symbol] = info
	}

	seen := make(map[string]struct{}, len(row.Exempt))
	seenBrokerReceipts := make(map[string]struct{})
	seenTerminalContracts := make(map[int]struct{})
	hasTerminal, hasBroker, hasSecurityType := false, false, false
	for _, exempt := range row.Exempt {
		symbol := strings.TrimSpace(exempt.Symbol)
		if symbol == "" || symbol != exempt.Symbol {
			return false
		}
		if _, duplicate := seen[symbol]; duplicate {
			return false
		}
		seen[symbol] = struct{}{}
		if _, duplicate := duplicates[symbol]; duplicate {
			return false
		}
		info, found := infos[symbol]
		if !found {
			return false
		}
		authority := alertShadowRulebookEarningsAuthorityFor(info, result.AsOf.UTC())
		if authority == alertShadowEarningsAuthorityBroker {
			if _, duplicate := seenBrokerReceipts[info.Identity.ObservationID]; duplicate {
				return false
			}
			seenBrokerReceipts[info.Identity.ObservationID] = struct{}{}
		} else if authority == alertShadowEarningsAuthorityTerminal {
			if _, duplicate := seenTerminalContracts[info.Terminal.ContractConID]; duplicate {
				return false
			}
			seenTerminalContracts[info.Terminal.ContractConID] = struct{}{}
		}
		switch row.Reason {
		case risk.EarningsReasonTerminalNonReporting:
			if authority != alertShadowEarningsAuthorityTerminal {
				return false
			}
		case risk.EarningsReasonBrokerNonIssuer:
			if authority != alertShadowEarningsAuthorityBroker {
				return false
			}
		case risk.EarningsReasonNonIssuerSecurity:
			if authority != alertShadowEarningsAuthoritySecurityType {
				return false
			}
		case risk.EarningsReasonNotApplicable:
			if authority == alertShadowEarningsAuthorityInvalid {
				return false
			}
		default:
			return false
		}
		hasTerminal = hasTerminal || authority == alertShadowEarningsAuthorityTerminal
		hasBroker = hasBroker || authority == alertShadowEarningsAuthorityBroker
		hasSecurityType = hasSecurityType || authority == alertShadowEarningsAuthoritySecurityType
	}

	kinds := 0
	for _, present := range []bool{hasTerminal, hasBroker, hasSecurityType} {
		if present {
			kinds++
		}
	}
	switch row.Reason {
	case risk.EarningsReasonTerminalNonReporting:
		return hasTerminal && kinds == 1
	case risk.EarningsReasonBrokerNonIssuer:
		return hasBroker && kinds == 1
	case risk.EarningsReasonNonIssuerSecurity:
		return hasSecurityType && kinds == 1
	case risk.EarningsReasonNotApplicable:
		return kinds > 1
	default:
		return false
	}
}

func alertShadowRulebookEarningsAuthorityFor(info rpc.EarningsInfo, asOf time.Time) alertShadowEarningsAuthority {
	if info.Stale || asOf.IsZero() {
		return alertShadowEarningsAuthorityInvalid
	}
	if earnings.ValidTerminalEarningsAuthority(info, asOf) {
		return alertShadowEarningsAuthorityTerminal
	}
	if earnings.ValidBrokerEarningsAuthority(info, asOf) {
		return alertShadowEarningsAuthorityBroker
	}
	if validRulebookSecurityTypeEarningsAuthority(info) {
		return alertShadowEarningsAuthoritySecurityType
	}
	return alertShadowEarningsAuthorityInvalid
}

// validRulebookSecurityTypeEarningsAuthority accepts the typed classification
// the daemon emits for a security with no issuer. It carries no timestamps
// because it depends on nothing that expires: an index does not acquire an
// issuer later. The security type itself is the whole authority, so it must be
// present and inside the closed vocabulary — Source alone proves nothing.
func validRulebookSecurityTypeEarningsAuthority(info rpc.EarningsInfo) bool {
	if strings.TrimSpace(info.Symbol) == "" || strings.TrimSpace(info.Symbol) != info.Symbol || info.Stale ||
		info.Source != "security_type" || info.Status != rpc.EarningsStatusNotApplicable ||
		info.Reason != risk.EarningsReasonNonIssuerSecurity || info.Date != "" {
		return false
	}
	canonical, nonIssuer := earnings.NonIssuerSecurityType(info.SecurityType)
	return nonIssuer && canonical == info.SecurityType
}

func alertShadowRulebookInputFingerprint(scope BrokerScope, result rpc.RulesResult) (string, error) {
	type healthRow struct {
		Source string    `json:"source"`
		Status string    `json:"status"`
		AsOf   time.Time `json:"as_of"`
	}
	health := make([]healthRow, 0, len(result.InputHealth))
	for _, row := range result.InputHealth {
		health = append(health, healthRow{Source: row.Source, Status: row.Status, AsOf: row.AsOf.UTC()})
	}
	sort.Slice(health, func(i, j int) bool { return health[i].Source < health[j].Source })
	return alertShadowFingerprint(struct {
		Account           string           `json:"account"`
		Mode              string           `json:"mode"`
		AsOf              time.Time        `json:"as_of"`
		Enabled           bool             `json:"enabled"`
		Status            string           `json:"status"`
		Rules             []risk.RuleRow   `json:"rules"`
		Health            []healthRow      `json:"health"`
		PolicyFingerprint *rpc.Fingerprint `json:"policy_fingerprint,omitempty"`
	}{
		Account: scope.account, Mode: scope.mode, AsOf: result.AsOf.UTC(), Enabled: result.Enabled,
		Status: result.Status, Rules: result.Rules, Health: health, PolicyFingerprint: result.PolicyFingerprint,
	})
}
