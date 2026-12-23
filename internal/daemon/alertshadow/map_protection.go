// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/rpc"
)

type alertShadowProtectionOrderFact struct {
	OrderRef       string    `json:"order_ref,omitempty"`
	Symbol         string    `json:"symbol,omitempty"`
	Action         string    `json:"action,omitempty"`
	OrderType      string    `json:"order_type,omitempty"`
	Remaining      float64   `json:"remaining,omitempty"`
	Reconciliation string    `json:"reconciliation,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitzero"`
}

type alertShadowProtectionFact struct {
	Underlying string                           `json:"underlying"`
	States     []string                         `json:"states"`
	Orders     []alertShadowProtectionOrderFact `json:"orders"`
}

// MapProtection maps journaled API orders that no longer match the position
// onto observations, and adds one for each pre-authorised submission waiting
// to be sent.
func MapProtection(input ProtectionInput, observedAt time.Time) SourceBatch {
	policyFingerprint := stateio.OpaqueIdentity("alert-shadow-protection-policy", "api-order-orphan-reconcile-v2")
	evidenceAsOf := input.EvidenceAsOf.UTC()
	if evidenceAsOf.IsZero() {
		evidenceAsOf = input.AsOf.UTC()
	}
	batch := SourceBatch{
		Source: rpc.AlertSourceProtection, Status: alertShadowStatusUnavailable, Reason: alertShadowReasonPortfolioEvidenceUnavailable,
		AuthorityUniverse: rpc.AlertAuthorityUniverseJournaledAPIOrders,
		InputAsOf:         input.AsOf.UTC(), ObservedAt: observedAt.UTC(), EvidenceAsOf: evidenceAsOf,
		EvidenceHealth: rpc.AlertEvidenceUnavailable, FreshUntil: observedAt.UTC().Add(alertShadowProtectionSilenceHorizon),
		PolicyFingerprint: policyFingerprint, NegativeSeverity: rpc.AlertSeverityWatch,
		NegativeDestination: rpc.AlertDestinationAlerts, Scope: input.Scope, Observations: []EpisodeObservation{},
	}
	switch input.Status {
	case OrderIntegrityHealthStale:
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusStale, alertShadowReasonPortfolioEvidenceStale, rpc.AlertEvidenceStale
		return batch
	case OrderIntegrityHealthUnavailable:
		return batch
	case OrderIntegrityHealthCurrent:
	case "":
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonSnapshotInvalid, rpc.AlertEvidenceError
		return batch
	default:
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonSnapshotInvalid, rpc.AlertEvidenceError
		return batch
	}
	if input.OrderUniverse != ProtectionOrderUniverseJournaledAPI || !input.OrderSnapshotComplete {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusUnavailable, alertShadowReasonSourceHealthUnavailable, rpc.AlertEvidenceUnavailable
		return batch
	}
	orderAsOf := input.OrderSnapshotAsOf.UTC()
	if orderAsOf.IsZero() || orderAsOf.After(input.AsOf.UTC()) || input.AsOf.UTC().Sub(orderAsOf) > ProtectionOrderSnapshotMaxAge {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusStale, alertShadowReasonSourceHealthStale, rpc.AlertEvidenceStale
		return batch
	}
	if evidenceAsOf.IsZero() || orderAsOf.Before(evidenceAsOf) {
		evidenceAsOf = orderAsOf
		batch.EvidenceAsOf = evidenceAsOf
	}
	if input.EvidenceAsOf.IsZero() || input.EvidenceAsOf.After(input.AsOf) || input.Summary.AsOf.IsZero() || input.Summary.AsOf.After(input.AsOf) {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonSourceTimeInvalid, rpc.AlertEvidenceError
		return batch
	}
	facts, ok := alertShadowProtectionFacts(input.Summary)
	if !ok {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonSnapshotInvalid, rpc.AlertEvidenceError
		return batch
	}
	if input.Summary.Status == rpc.ProtectionCoverageStateUnknown {
		batch.Status, batch.Reason, batch.EvidenceHealth = StatusPartial, alertShadowReasonSourceHealthIncomplete, rpc.AlertEvidencePartial
		return batch
	}
	negativeFingerprint, err := alertShadowFingerprint(struct {
		Policy string                      `json:"policy"`
		Facts  []alertShadowProtectionFact `json:"facts"`
	}{policyFingerprint, facts})
	if err != nil {
		batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
		return batch
	}
	batch.NegativeEvidenceFingerprint = negativeFingerprint
	batch.Covered, batch.NegativeReady = true, true
	batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusCurrent, alertShadowReasonCurrent, rpc.AlertEvidenceCurrent
	for _, fact := range facts {
		episodeKey, err := rpc.BuildAlertEpisodeKey(rpc.AlertSourceProtection, rpc.AlertKindProtectionGap,
			input.Scope.account, input.Scope.mode, fact.Underlying)
		if err != nil {
			batch.Covered, batch.NegativeReady = false, false
			batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
			return batch
		}
		evidenceFingerprint, err := alertShadowFingerprint(struct {
			Policy string                    `json:"policy"`
			Fact   alertShadowProtectionFact `json:"fact"`
		}{policyFingerprint, fact})
		if err != nil {
			batch.Covered, batch.NegativeReady = false, false
			batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
			return batch
		}
		batch.Observations = append(batch.Observations, EpisodeObservation{
			EpisodeKey: episodeKey, Source: rpc.AlertSourceProtection, Kind: rpc.AlertKindProtectionGap,
			PresentationCode: alertProtectionPresentationCode(fact), Active: true, Severity: rpc.AlertSeverityWatch,
			EvidenceFingerprint: evidenceFingerprint, EvidenceHealth: rpc.AlertEvidenceCurrent,
			Destination: rpc.AlertDestinationAlerts, EvidenceAsOf: evidenceAsOf, ObservedAt: observedAt.UTC(),
			PolicyFingerprint: policyFingerprint, ProducerDecisionReason: alertShadowDecisionProtectionActive,
		})
	}
	for _, notice := range input.Automatic {
		observation, err := alertShadowAutomaticObservation(input.Scope, notice, policyFingerprint, evidenceAsOf, observedAt)
		if err != nil {
			batch.Covered, batch.NegativeReady = false, false
			batch.Status, batch.Reason, batch.EvidenceHealth = alertShadowStatusError, alertShadowReasonCandidateInvalid, rpc.AlertEvidenceError
			return batch
		}
		batch.Observations = append(batch.Observations, observation)
	}
	return batch
}

// AutomaticEpisodeKey is the opaque identity of the notice for
// one pre-authorised record: the proposal key and revision, so a new
// revision is a new notice and a veto or submission recovers the old one.
func AutomaticEpisodeKey(scope BrokerScope, notice AutomaticNotice) (string, error) {
	return rpc.BuildAlertEpisodeKey(rpc.AlertSourceProtection, rpc.AlertKindProtectionAutomatic, scope.account, scope.mode, notice.Key, alertShadowAutomaticRevision(notice))
}

// alertShadowAutomaticRevision is what a notice is one per: the proposal
// revision, or, for a mandate reduction, its breach episode and veto clock
// (when it started, for what size): a row re-sized within one lot keeps its
// notice, a material growth or a new session raises a new one.
func alertShadowAutomaticRevision(notice AutomaticNotice) string {
	if notice.Episode != "" {
		return fmt.Sprintf("episode:%s:clock:%d:qty:%d", notice.Episode, notice.ClockStart.Unix(), notice.ClockQuantity)
	}
	return notice.Revision
}

// alertShadowAutomaticObservation is the act-severity notice for one waiting
// record. Its evidence fingerprint deliberately excludes the submission time:
// the window moving by the notice latency is not new evidence. A deferral or
// a settling hold is: the same episode stays open with new copy, so the
// record never reads as recovered while it still waits.
func alertShadowAutomaticObservation(scope BrokerScope, notice AutomaticNotice, policyFingerprint string, evidenceAsOf, observedAt time.Time) (EpisodeObservation, error) {
	episodeKey, err := AutomaticEpisodeKey(scope, notice)
	if err != nil {
		return EpisodeObservation{}, err
	}
	evidenceFingerprint, err := alertShadowFingerprint(struct {
		Policy   string `json:"policy"`
		Key      string `json:"key"`
		Revision string `json:"revision"`
		Bucket   string `json:"bucket"`
		Latched  bool   `json:"latched"`
		Deferred bool   `json:"deferred,omitempty"`
		Hold     string `json:"hold,omitempty"`
	}{policyFingerprint, notice.Key, alertShadowAutomaticRevision(notice), notice.Bucket, notice.Latched, notice.Deferred, notice.Hold})
	if err != nil {
		return EpisodeObservation{}, err
	}
	return EpisodeObservation{
		EpisodeKey: episodeKey, Source: rpc.AlertSourceProtection, Kind: rpc.AlertKindProtectionAutomatic,
		PresentationCode: ProtectionAutomaticPresentationCode(notice), Active: true, Severity: rpc.AlertSeverityAct,
		EvidenceFingerprint: evidenceFingerprint, EvidenceHealth: rpc.AlertEvidenceCurrent,
		Destination: rpc.AlertDestinationAlerts, EvidenceAsOf: evidenceAsOf, ObservedAt: observedAt.UTC(),
		PolicyFingerprint: policyFingerprint, ProducerDecisionReason: alertShadowDecisionProtectionAutomatic,
	}, nil
}

// ProtectionAutomaticPresentationCode picks the fixed app copy: one
// code per pre-authorised bucket, with the "now" variant when the latched
// drawdown brake skipped the veto window. A record that still waits after
// its window says what it waits for: the settling rule's hold first (it
// applies only once the freeze is lifted), then the freeze deferral.
func ProtectionAutomaticPresentationCode(notice AutomaticNotice) rpc.AlertPresentationCode {
	switch {
	case notice.Hold == AutomaticNoticeHoldMandate:
		return rpc.AlertPresentationProtectionAutoHeldMandate
	case notice.Hold == AutomaticNoticeHoldUnverified:
		return rpc.AlertPresentationProtectionAutoHeldUnverified
	case notice.Hold != "":
		return rpc.AlertPresentationProtectionAutoHeld
	case notice.Deferred:
		return rpc.AlertPresentationProtectionAutoDeferred
	}
	switch notice.Bucket {
	case rpc.PreAuthorisedBucketOptionLossExit:
		if notice.Latched {
			return rpc.AlertPresentationProtectionAutoOptionLossExitNow
		}
		return rpc.AlertPresentationProtectionAutoOptionLossExit
	case rpc.PreAuthorisedBucketOptionProfitTrail:
		if notice.Latched {
			return rpc.AlertPresentationProtectionAutoOptionProfitTrailNow
		}
		return rpc.AlertPresentationProtectionAutoOptionProfitTrail
	case rpc.PreAuthorisedBucketBudgetReduction:
		if notice.Latched {
			return rpc.AlertPresentationProtectionAutoBudgetReductionNow
		}
		return rpc.AlertPresentationProtectionAutoBudgetReduction
	case rpc.PreAuthorisedBucketCashSweep:
		// NeverSkipVeto: the latched brake never places a sweep row now.
		return rpc.AlertPresentationProtectionAutoCashSweep
	case rpc.PreAuthorisedBucketMandateReduction:
		// NeverSkipVeto as well: a reduction to budget always waits.
		return rpc.AlertPresentationProtectionAutoMandateReduction
	default:
		if notice.Latched {
			return rpc.AlertPresentationProtectionAutoTrailingStopNow
		}
		return rpc.AlertPresentationProtectionAutoTrailingStop
	}
}

func alertShadowProtectionFacts(summary rpc.ProtectionCoverageSummary) ([]alertShadowProtectionFact, bool) {
	if !alertShadowProtectionSummaryValid(summary) {
		return nil, false
	}
	switch summary.Status {
	case "ok", "review", rpc.ProtectionCoverageStateReconcileRequired, rpc.ProtectionCoverageStateUnknown:
	default:
		return nil, false
	}
	byUnderlying := make(map[string]*alertShadowProtectionFact)
	for _, row := range summary.ByUnderlying {
		underlying := strings.ToUpper(strings.TrimSpace(row.Underlying))
		if underlying == "" {
			return nil, false
		}
		switch row.State {
		case rpc.ProtectionCoverageStateCovered, rpc.ProtectionCoverageStatePartial, rpc.ProtectionCoverageStateUnprotected:
			continue
		case rpc.ProtectionCoverageStateUnknown:
			if summary.Status != rpc.ProtectionCoverageStateUnknown {
				return nil, false
			}
			continue
		case rpc.ProtectionCoverageStateOrphanedOrder, rpc.ProtectionCoverageStateReconcileRequired:
		default:
			return nil, false
		}
		fact := byUnderlying[underlying]
		if fact == nil {
			fact = &alertShadowProtectionFact{Underlying: underlying, States: []string{}, Orders: []alertShadowProtectionOrderFact{}}
			byUnderlying[underlying] = fact
		}
		if !slices.Contains(fact.States, row.State) {
			fact.States = append(fact.States, row.State)
		}
		for _, order := range row.Orders {
			fact.Orders = append(fact.Orders, alertShadowProtectionOrderFactFor(order))
		}
	}
	facts := make([]alertShadowProtectionFact, 0, len(byUnderlying))
	for _, fact := range byUnderlying {
		sort.Strings(fact.States)
		sortAlertShadowProtectionOrderFacts(fact.Orders)
		facts = append(facts, *fact)
	}
	sort.Slice(facts, func(i, j int) bool { return facts[i].Underlying < facts[j].Underlying })
	return facts, true
}

func alertProtectionPresentationCode(fact alertShadowProtectionFact) rpc.AlertPresentationCode {
	if slices.Contains(fact.States, rpc.ProtectionCoverageStateReconcileRequired) {
		return rpc.AlertPresentationProtectionReconciliationRequired
	}
	return rpc.AlertPresentationProtectionOrphanedOrder
}

func alertShadowProtectionSummaryValid(summary rpc.ProtectionCoverageSummary) bool {
	counts := rpc.ProtectionCoverageCounts{}
	orphanedFromRows := []alertShadowProtectionOrderFact{}
	reconcileFromRows := []alertShadowProtectionOrderFact{}
	for _, row := range summary.ByUnderlying {
		if strings.TrimSpace(row.Underlying) == "" {
			return false
		}
		switch row.State {
		case rpc.ProtectionCoverageStateCovered:
			counts.Covered++
		case rpc.ProtectionCoverageStatePartial:
			counts.Partial++
		case rpc.ProtectionCoverageStateUnprotected:
			counts.Unprotected++
		case rpc.ProtectionCoverageStateOrphanedOrder:
			counts.OrphanedOrder++
			if len(row.Orders) == 0 {
				return false
			}
			for _, order := range row.Orders {
				orphanedFromRows = append(orphanedFromRows, alertShadowProtectionOrderFactFor(order))
			}
		case rpc.ProtectionCoverageStateReconcileRequired:
			counts.ReconcileRequired++
			if len(row.Orders) == 0 {
				return false
			}
			for _, order := range row.Orders {
				reconcileFromRows = append(reconcileFromRows, alertShadowProtectionOrderFactFor(order))
			}
		case rpc.ProtectionCoverageStateUnknown:
			counts.Unknown++
		case rpc.ProtectionCoverageStateNotProtectable:
			counts.NotProtectable++
		default:
			return false
		}
	}
	if counts != summary.Counts {
		return false
	}
	wantStatus := "ok"
	switch {
	case counts.Unknown > 0:
		wantStatus = rpc.ProtectionCoverageStateUnknown
	case counts.OrphanedOrder > 0 || counts.ReconcileRequired > 0:
		wantStatus = rpc.ProtectionCoverageStateReconcileRequired
	case counts.Unprotected > 0 || counts.Partial > 0:
		wantStatus = "review"
	}
	if summary.Status != wantStatus {
		return false
	}
	orphaned := make([]alertShadowProtectionOrderFact, 0, len(summary.OrphanedOrders))
	for _, order := range summary.OrphanedOrders {
		orphaned = append(orphaned, alertShadowProtectionOrderFactFor(order))
	}
	reconcile := make([]alertShadowProtectionOrderFact, 0, len(summary.ReconcileRequiredOrders))
	for _, order := range summary.ReconcileRequiredOrders {
		reconcile = append(reconcile, alertShadowProtectionOrderFactFor(order))
	}
	sortAlertShadowProtectionOrderFacts(orphanedFromRows)
	sortAlertShadowProtectionOrderFacts(orphaned)
	sortAlertShadowProtectionOrderFacts(reconcileFromRows)
	sortAlertShadowProtectionOrderFacts(reconcile)
	return slices.Equal(orphanedFromRows, orphaned) && slices.Equal(reconcileFromRows, reconcile)
}

func alertShadowProtectionOrderFactFor(order rpc.ProtectionCoverageOrder) alertShadowProtectionOrderFact {
	return alertShadowProtectionOrderFact{
		OrderRef: strings.TrimSpace(order.OrderRef), Symbol: strings.ToUpper(strings.TrimSpace(order.Symbol)),
		Action: strings.ToUpper(strings.TrimSpace(order.Action)), OrderType: strings.ToUpper(strings.TrimSpace(order.OrderType)),
		Remaining: order.Remaining, Reconciliation: strings.TrimSpace(order.ReconciliationState), UpdatedAt: order.UpdatedAt.UTC(),
	}
}

func sortAlertShadowProtectionOrderFacts(facts []alertShadowProtectionOrderFact) {
	sort.Slice(facts, func(i, j int) bool {
		left, right := facts[i], facts[j]
		if left.OrderRef != right.OrderRef {
			return left.OrderRef < right.OrderRef
		}
		if left.Symbol != right.Symbol {
			return left.Symbol < right.Symbol
		}
		if left.Action != right.Action {
			return left.Action < right.Action
		}
		if left.OrderType != right.OrderType {
			return left.OrderType < right.OrderType
		}
		if left.Remaining != right.Remaining {
			return left.Remaining < right.Remaining
		}
		if left.Reconciliation != right.Reconciliation {
			return left.Reconciliation < right.Reconciliation
		}
		return left.UpdatedAt.Before(right.UpdatedAt)
	})
}

// DataHealthFact is one degraded root, reduced to what identifies the
// condition.
func alertShadowProtectionInputFingerprint(input ProtectionInput) (string, error) {
	type rowState struct {
		Underlying string `json:"underlying"`
		State      string `json:"state"`
	}
	rows := make([]rowState, 0, len(input.Summary.ByUnderlying))
	for _, row := range input.Summary.ByUnderlying {
		rows = append(rows, rowState{Underlying: strings.ToUpper(strings.TrimSpace(row.Underlying)), State: strings.TrimSpace(row.State)})
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Underlying != rows[j].Underlying {
			return rows[i].Underlying < rows[j].Underlying
		}
		return rows[i].State < rows[j].State
	})
	facts, valid := alertShadowProtectionFacts(input.Summary)
	type automaticState struct {
		Key      string `json:"key"`
		Revision string `json:"revision"`
		Bucket   string `json:"bucket"`
		Latched  bool   `json:"latched"`
		Deferred bool   `json:"deferred,omitempty"`
		Hold     string `json:"hold,omitempty"`
	}
	automatic := make([]automaticState, 0, len(input.Automatic))
	for _, notice := range input.Automatic {
		automatic = append(automatic, automaticState{Key: notice.Key, Revision: notice.Revision, Bucket: notice.Bucket, Latched: notice.Latched, Deferred: notice.Deferred, Hold: notice.Hold})
	}
	sort.Slice(automatic, func(i, j int) bool {
		if automatic[i].Key != automatic[j].Key {
			return automatic[i].Key < automatic[j].Key
		}
		return automatic[i].Revision < automatic[j].Revision
	})
	return alertShadowFingerprint(struct {
		Account               string                      `json:"account"`
		Mode                  string                      `json:"mode"`
		Status                string                      `json:"status"`
		SummaryStatus         string                      `json:"summary_status"`
		EvidenceAsOf          time.Time                   `json:"evidence_as_of"`
		OrderSnapshotAsOf     time.Time                   `json:"order_snapshot_as_of"`
		SummaryAsOf           time.Time                   `json:"summary_as_of"`
		OrderUniverse         string                      `json:"order_universe"`
		OrderSnapshotComplete bool                        `json:"order_snapshot_complete"`
		Rows                  []rowState                  `json:"rows"`
		Facts                 []alertShadowProtectionFact `json:"facts"`
		Valid                 bool                        `json:"valid"`
		Automatic             []automaticState            `json:"automatic,omitempty"`
	}{input.Scope.account, input.Scope.mode, input.Status, input.Summary.Status,
		input.EvidenceAsOf.UTC(), input.OrderSnapshotAsOf.UTC(), input.Summary.AsOf.UTC(), input.OrderUniverse,
		input.OrderSnapshotComplete, rows, facts, valid, automatic})
}

// DataHealthInputFingerprint identifies the content of an evaluation, so an
// unchanged one is recognised.
