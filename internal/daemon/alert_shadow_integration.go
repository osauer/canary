// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/alertshadow"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
)

const (
	alertShadowGatewayStartupGrace          = 30 * time.Second
	alertShadowDataHealthPendingTransitions = 256
)

type alertShadowDataHealthPending struct {
	Input       alertshadow.DataHealthInput
	Fingerprint string
}

func (s *Server) attachAlertShadowAuthority(ctx context.Context) error {
	if s == nil || s.coreStore == nil {
		return errors.New("alert registry SQLite authority is unavailable")
	}
	registry, err := alertshadow.NewEpisodeRegistry(ctx, s.coreStore)
	if err != nil {
		return fmt.Errorf("load alert episode registry: %w", err)
	}
	s.alerts.alertEpisodes = registry
	s.alerts.alertShadow = alertshadow.NewComposer(registry)
	s.alerts.alertShadow.SetWarnLog(s.warnf)
	return nil
}

func (s *Server) handleAlertCandidates(ctx context.Context, req *rpc.Request) (*rpc.AlertCandidateSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(req.Params) > 0 {
		var params rpc.AlertCandidatesParams
		if err := decodeFor(api.AlertCandidates, req.Params, &params); err != nil {
			return nil, err
		}
	}
	if s == nil || s.alerts.alertShadow == nil {
		return nil, errors.New("alert authority is unavailable")
	}
	scope, err := alertshadow.NewBrokerScope(s.currentBrokerStateScope())
	if err != nil {
		return nil, errors.New("alert authority scope is unavailable")
	}
	snapshot, ok, err := s.alerts.alertShadow.Snapshot(scope)
	if err != nil {
		return nil, err
	}
	if !ok {
		now := time.Now().UTC()
		if s.now != nil {
			now = s.now().UTC()
		}
		snapshot = unavailableAlertCandidateSnapshot(now, scope.Authority())
	}
	if err := rpc.ValidateAlertCandidateSnapshot(snapshot); err != nil {
		return nil, fmt.Errorf("validate alert candidate snapshot: %w", err)
	}
	return &snapshot, nil
}

func unavailableAlertCandidateSnapshot(asOf time.Time, authorityScope string) rpc.AlertCandidateSnapshot {
	asOf = asOf.UTC()
	return rpc.AlertCandidateSnapshot{
		SchemaVersion: rpc.AlertCandidateSnapshotVersion, AuthorityScope: authorityScope,
		AsOf: asOf, CurrentState: rpc.AlertSnapshotUnknown,
		Coverage: rpc.AlertCoverage{
			State: rpc.AlertCoverageUnavailable, Freshness: rpc.AlertCoverageUnknown, AsOf: asOf,
			ExpectedSources: alertshadow.ExpectedSourceSlice(), CoveredSources: []rpc.AlertSource{},
		},
		Sources:    alertshadow.UnavailableSourceCoverage(alertshadow.ExpectedSourceSlice()),
		Candidates: []rpc.AlertCandidate{},
	}
}

func (s *Server) handleAlertStatus(ctx context.Context, req *rpc.Request) (*rpc.AlertStatusResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(req.Params) > 0 {
		var params rpc.AlertStatusParams
		if err := decodeFor(api.AlertStatus, req.Params, &params); err != nil {
			return nil, err
		}
	}
	if s == nil || s.alerts.alertShadow == nil {
		return nil, errors.New("alert authority is unavailable")
	}
	scope, err := alertshadow.NewBrokerScope(s.currentBrokerStateScope())
	if err != nil {
		return nil, errors.New("alert authority scope is unavailable")
	}
	status := s.alerts.alertShadow.Status(scope)
	result := &rpc.AlertStatusResult{
		AsOf:            status.AsOf,
		ExpectedSources: append([]rpc.AlertSource(nil), status.ExpectedSources...),
		Evaluations:     status.Evaluations, RegistryApplyFailures: status.RegistryApplyFailures,
		Equivocations: status.Equivocations, LastErrorCode: status.LastErrorCode,
		Sources: make([]rpc.AlertSourceStatus, 0, len(status.Sources)),
	}
	for _, source := range status.Sources {
		m := source.Measurements
		result.Sources = append(result.Sources, rpc.AlertSourceStatus{
			Source: source.Source, Status: source.Status, Reason: source.Reason,
			AuthorityUniverse: source.AuthorityUniverse,
			InputAsOf:         source.InputAsOf, ObservedAt: source.ObservedAt, Covered: source.Covered,
			UncoveredRules: append([]string(nil), source.UncoveredRules...), Active: source.Active,
			Measurements: rpc.AlertMeasurements{
				Evaluations: m.Evaluations, CoveredEvaluations: m.CoveredEvaluations,
				ActiveEvaluations: m.ActiveEvaluations, ActiveObservations: m.ActiveObservations,
				EpisodesOpened: m.EpisodesOpened, EpisodesEscalated: m.EpisodesEscalated,
				EpisodesRecovered: m.EpisodesRecovered, EpisodesReopened: m.EpisodesReopened,
				DuplicateInputs: m.DuplicateInputs, DuplicateCandidates: m.DuplicateCandidates,
				RepeatedActive: m.RepeatedActive, ActiveEvidenceChurn: m.ActiveEvidenceChurn,
				Equivocations: m.Equivocations, StaleSuppressions: m.StaleSuppressions,
				CoverageFailures: m.CoverageFailures, TimeToObserveSamples: m.TimeToObserveSamples,
				TimeToObserveTotalSecond: m.TimeToObserveTotal.Seconds(),
				TimeToObserveMaxSecond:   m.TimeToObserveMax.Seconds(),
			},
		})
	}
	return result, nil
}

func (s *Server) observeStressAlertShadow(result *rpc.StressResult, brokerScope stateio.BrokerScope) {
	if s == nil || s.alerts.alertShadow == nil || result == nil {
		return
	}
	scope, err := alertshadow.NewBrokerScope(brokerScope)
	if err != nil {
		s.warnf("alert producer: Stress observation skipped: %v", err)
		return
	}
	ctx := context.Background()
	s.mu.Lock()
	if s.serverCtx != nil {
		ctx = s.serverCtx
	}
	s.mu.Unlock()
	if _, err := s.alerts.alertShadow.ObserveStress(ctx, scope, *result); err != nil {
		s.warnf("alert producer: Stress observation failed: %v", err)
	}
}

func (s *Server) observeNudgesAlertShadow(ctx context.Context, input alertshadow.NudgeInput) {
	if s == nil || s.alerts.alertShadow == nil {
		return
	}
	if _, err := s.alerts.alertShadow.ObserveNudges(ctx, input); err != nil {
		s.warnf("alert producer: Nudge observation failed: %v", err)
	}
}

func (s *Server) observeRegimeAlertShadow(ctx context.Context, result *rpc.RegimeSnapshotResult, brokerScope stateio.BrokerScope) {
	if s == nil || s.alerts.alertShadow == nil || result == nil {
		return
	}
	scope, err := alertshadow.NewBrokerScope(brokerScope)
	if err != nil {
		s.warnf("alert producer: Regime observation skipped: %v", err)
		return
	}
	if _, err := s.alerts.alertShadow.ObserveRegime(ctx, scope, *result); err != nil {
		s.warnf("alert producer: Regime observation failed: %v", err)
	}
}

func (s *Server) observeRulebookAlertShadow(ctx context.Context, result *rpc.RulesResult, brokerScope stateio.BrokerScope) {
	if err := s.commitRulebookAlertShadow(ctx, result, brokerScope); err != nil {
		s.warnf("alert producer: Rulebook observation failed: %v", err)
	}
}

func (s *Server) commitRulebookAlertShadow(ctx context.Context, result *rpc.RulesResult, brokerScope stateio.BrokerScope) error {
	if s == nil || s.alerts.alertShadow == nil || result == nil {
		return nil
	}
	scope, err := alertshadow.NewBrokerScope(brokerScope)
	if err != nil {
		return err
	}
	if _, err := s.alerts.alertShadow.ObserveRulebook(ctx, scope, *result); err != nil {
		return err
	}
	return nil
}

func (s *Server) observeProtectionAlertShadow(ctx context.Context, input alertshadow.ProtectionInput) {
	if s == nil || s.alerts.alertShadow == nil {
		return
	}
	s.noteProtectionEvidenceArm(input)
	if err := s.commitProtectionAlertShadow(ctx, input); err != nil {
		s.warnf("alert producer: Protection observation failed: %v", err)
	}
}

// noteProtectionEvidenceArm routes every protection observation, whichever
// path built it, through the shared transition log.
func (s *Server) noteProtectionEvidenceArm(input alertshadow.ProtectionInput) {
	arm := ""
	if input.Status == alertshadow.OrderIntegrityHealthUnavailable {
		arm = cmp.Or(input.StatusArm, "unspecified")
	}
	s.noteAlertEvidenceArm(rpc.AlertSourceProtection, arm)
}

func (s *Server) commitProtectionAlertShadow(ctx context.Context, input alertshadow.ProtectionInput) error {
	if s == nil || s.alerts.alertShadow == nil {
		return nil
	}
	snapshot, err := s.alerts.alertShadow.ObserveProtection(ctx, input)
	if err != nil {
		return err
	}
	// The notice is recorded only once its episode is in the registry: the
	// veto window is measured from that moment, never from an observation
	// the registry did not take.
	if noticed := alertShadowAutomaticNoticed(input, snapshot); len(noticed) > 0 && s.engines.tradeProposals != nil {
		s.engines.tradeProposals.markAutomaticNoticed(ctx, noticed, s.orderNow())
	}
	return nil
}

// alertShadowAutomaticNoticed returns the pending records whose notice
// episode the registry now carries as open or escalated.
func alertShadowAutomaticNoticed(input alertshadow.ProtectionInput, snapshot rpc.AlertCandidateSnapshot) []alertshadow.AutomaticNotice {
	if len(input.Automatic) == 0 || len(snapshot.Candidates) == 0 {
		return nil
	}
	open := make(map[string]struct{}, len(snapshot.Candidates))
	for _, candidate := range snapshot.Candidates {
		if candidate.Kind == rpc.AlertKindProtectionAutomatic && candidate.State != rpc.AlertEpisodeRecovered {
			open[candidate.EpisodeKey] = struct{}{}
		}
	}
	var out []alertshadow.AutomaticNotice
	for _, notice := range input.Automatic {
		key, err := alertshadow.AutomaticEpisodeKey(input.Scope, notice)
		if err != nil {
			continue
		}
		if _, ok := open[key]; ok {
			out = append(out, notice)
		}
	}
	return out
}

// observeProtectionAlertShadowStable reports whether the observation settled:
// it was either committed or failed terminally. False means the broker,
// portfolio, or journal evidence advanced between read and commit and the
// observation was dropped — a rebuild against the new evidence may land.
func (s *Server) observeProtectionAlertShadowStable(ctx context.Context, binding daemonBrokerEvidenceBinding, orderJournal *orderJournalStore, orderHead int64, input alertshadow.ProtectionInput) bool {
	if s == nil || s.alerts.alertShadow == nil {
		return true
	}
	s.noteProtectionEvidenceArm(input)
	if s.testSeams.protectionBeforeCommit != nil {
		s.testSeams.protectionBeforeCommit()
	}
	committed, err := s.withCheckedBrokerAndOrderEvidence(binding, orderJournal, orderHead, func() error {
		return s.commitProtectionAlertShadow(ctx, input)
	})
	if err != nil {
		s.warnf("alert producer: Protection observation failed: %v", err)
		return true
	}
	if !committed {
		s.debugf("alert producer: Protection broker, portfolio, or journal evidence changed before final commit")
		return false
	}
	return true
}

// observeOrderIntegrityAlertShadow reports whether the observation settled:
// committed, or failed terminally. False means broker or journal evidence
// advanced between read and commit and the observation was dropped — a
// rebuild against the new evidence may land.
func (s *Server) observeOrderIntegrityAlertShadow(ctx context.Context, input orderIntegrityEvaluation) bool {
	if s == nil || s.alerts.alertShadow == nil {
		return true
	}
	arm := ""
	if input.Status == alertshadow.OrderIntegrityHealthUnavailable {
		arm = cmp.Or(input.StatusArm, "unspecified")
	}
	s.noteAlertEvidenceArm(rpc.AlertSourceOrderIntegrity, arm)
	scope, err := alertshadow.NewBrokerScope(input.Scope)
	if err != nil {
		s.warnf("alert producer: Order Integrity observation skipped: %v", err)
		return true
	}
	if input.connector == nil {
		// Injected heartbeat seams use unbound evaluations to exercise mapper
		// policy. Production load paths force unbound evidence unavailable, so
		// this branch can update health but cannot authorize a recovery.
		if err := s.commitOrderIntegrityAlertShadow(ctx, scope, input); err != nil {
			s.warnf("alert producer: Order Integrity observation failed: %v", err)
		}
		return true
	}
	if s.testSeams.orderIntegrityBeforeCommit != nil {
		s.testSeams.orderIntegrityBeforeCommit()
	}
	committed, err := s.withCheckedBrokerAndOrderEvidence(daemonBrokerEvidenceBinding{
		scope: input.Scope, connector: input.connector, connectorEpoch: input.connectorEpoch,
		broker: input.brokerEvidence,
	}, input.orderJournal, input.orderAuthorityHeadSeq, func() error {
		return s.commitOrderIntegrityAlertShadow(ctx, scope, input)
	})
	if err != nil {
		s.warnf("alert producer: Order Integrity observation failed: %v", err)
		return true
	}
	if !committed {
		s.debugf("alert producer: Order Integrity broker or journal evidence changed before final commit")
		return false
	}
	return true
}

func (s *Server) commitOrderIntegrityAlertShadow(ctx context.Context, scope alertshadow.BrokerScope, input orderIntegrityEvaluation) error {
	if s == nil || s.alerts.alertShadow == nil {
		return nil
	}
	_, err := s.alerts.alertShadow.ObserveOrderIntegrity(ctx, scope, alertshadow.OrderIntegrityInput{
		AsOf:         input.AsOf,
		Status:       input.Status,
		StatusArm:    input.StatusArm,
		EvidenceAsOf: input.EvidenceAsOf,
		Scope: stateio.BrokerScope{
			Kind:    input.Scope.Kind,
			Account: input.Scope.Account,
			Mode:    input.Scope.Mode,
		},
		Orders: input.Orders,
	})
	return err
}

func (s *Server) observeDataHealthAlertShadow(result *rpc.HealthResult, brokerScope stateio.BrokerScope, gatewayPhase alertshadow.GatewayPhase, observedAt time.Time) {
	if s == nil || s.alerts.alertShadow == nil || result == nil {
		return
	}
	scope, err := alertshadow.NewBrokerScope(brokerScope)
	if err != nil {
		s.warnf("alert producer: Data Health observation skipped: %v", err)
		return
	}
	if observedAt.IsZero() {
		observedAt = s.dataHealthObservationNow()
	}
	proposalsExpected, opportunitiesExpected := false, false
	if s.cfg != nil {
		proposalsExpected = s.cfg.AutoTrade.WithDefaults().ProposalsEnabledResolved()
		opportunitiesExpected = s.cfg.Opportunities.WithDefaults().EnabledResolved()
	}
	input := alertshadow.DataHealthInput{
		AsOf: observedAt.UTC(), Health: *result, Scope: scope, GatewayPhase: gatewayPhase,
		ProposalsExpected: proposalsExpected, OpportunitiesExpected: opportunitiesExpected,
	}
	s.enqueueDataHealthAlertShadow(input)
}

func alertShadowGatewayPhaseForHealth(gatewayPhase string, setupComplete, connectInFlight bool, uptime time.Duration) alertshadow.GatewayPhase {
	if gatewayPhase == rpc.GatewayPhaseReady {
		return alertshadow.GatewayReady
	}
	if gatewayPhase == rpc.GatewayPhaseConnecting ||
		(gatewayPhase == rpc.GatewayPhaseAPINotReady && !setupComplete && (connectInFlight || uptime < alertShadowGatewayStartupGrace)) {
		return alertshadow.GatewayConnecting
	}
	return alertshadow.GatewayFailed
}

func (s *Server) enqueueDataHealthAlertShadow(input alertshadow.DataHealthInput) {
	if s == nil {
		return
	}
	fingerprint, err := alertshadow.DataHealthInputFingerprint(input)
	if err != nil {
		s.warnf("alert producer: Data Health queue fingerprint failed: %v", err)
		return
	}
	pending := alertShadowDataHealthPending{Input: input, Fingerprint: fingerprint}
	ctx := context.Background()
	s.mu.Lock()
	if s.serverCtx != nil {
		ctx = s.serverCtx
	}
	s.mu.Unlock()
	s.alerts.dataHealthObserveMu.Lock()
	if s.alerts.dataHealthObserveStopped {
		s.alerts.dataHealthObserveMu.Unlock()
		return
	}
	if s.alerts.dataHealthObservePending == nil {
		s.alerts.dataHealthObservePending = make(map[string][]alertShadowDataHealthPending)
	}
	if s.alerts.dataHealthObserveRetryAt == nil {
		s.alerts.dataHealthObserveRetryAt = make(map[string]time.Time)
	}
	if s.alerts.dataHealthObserveWake == nil {
		s.alerts.dataHealthObserveWake = make(chan struct{}, 1)
	}
	authority := input.Scope.Authority()
	queue := s.alerts.dataHealthObservePending[authority]
	if len(queue) > 0 && queue[len(queue)-1].Fingerprint == fingerprint {
		// Repeated polling of the same semantic state only advances its
		// receipt time. A changed state is always appended, preserving an
		// observed outage before a later recovery.
		queue[len(queue)-1] = pending
	} else if len(queue) < alertShadowDataHealthPendingTransitions {
		queue = append(queue, pending)
	} else {
		// SQLite is already unable to keep up with 256 distinct transitions.
		// Retain the older ordered evidence rather than replacing it with a
		// newer clear. The 30-second heartbeat will re-observe current state
		// after the queue begins draining.
		s.alerts.dataHealthObserveMu.Unlock()
		s.warnf("alert producer: Data Health transition queue saturated; retaining older evidence")
		return
	}
	s.alerts.dataHealthObservePending[authority] = queue
	select {
	case s.alerts.dataHealthObserveWake <- struct{}{}:
	default:
	}
	if s.alerts.dataHealthObserveRunning {
		s.alerts.dataHealthObserveMu.Unlock()
		return
	}
	s.alerts.dataHealthObserveRunning = true
	s.alerts.dataHealthObserveWG.Add(1)
	s.alerts.dataHealthObserveMu.Unlock()
	go s.runDataHealthAlertShadowWorker(ctx)
}

func (s *Server) runDataHealthAlertShadowWorker(ctx context.Context) {
	defer s.alerts.dataHealthObserveWG.Done()
	for {
		pending, waitFor, wake, ok := s.nextDataHealthAlertShadowInput()
		if !ok {
			return
		}
		if waitFor > 0 {
			timer := time.NewTimer(waitFor)
			select {
			case <-ctx.Done():
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				s.finishDataHealthAlertShadowWorker()
				return
			case <-wake:
				if !timer.Stop() {
					select {
					case <-timer.C:
					default:
					}
				}
				continue
			case <-timer.C:
				continue
			}
		}
		observeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		observeErr := s.applyDataHealthAlertShadow(observeCtx, pending.Input)
		cancel()
		finishedAt := s.dataHealthObservationNow()
		s.alerts.dataHealthObserveMu.Lock()
		if s.alerts.dataHealthObserveStopped {
			s.alerts.dataHealthObserveRunning = false
			s.alerts.dataHealthObserveMu.Unlock()
			return
		}
		if observeErr != nil {
			backoff := s.alerts.dataHealthObserveBackoff
			if backoff <= 0 {
				backoff = alertshadow.HotPollRefreshInterval
			}
			authority := pending.Input.Scope.Authority()
			s.alerts.dataHealthObserveRetryAt[authority] = finishedAt.Add(backoff)
			queue := s.alerts.dataHealthObservePending[authority]
			if len(queue) == 0 || queue[0].Fingerprint != pending.Fingerprint {
				if len(queue) >= alertShadowDataHealthPendingTransitions {
					queue = queue[:alertShadowDataHealthPendingTransitions-1]
				}
				queue = append([]alertShadowDataHealthPending{pending}, queue...)
			}
			s.alerts.dataHealthObservePending[authority] = queue
		} else {
			delete(s.alerts.dataHealthObserveRetryAt, pending.Input.Scope.Authority())
		}
		s.alerts.dataHealthObserveMu.Unlock()
		if observeErr != nil {
			s.warnf("alert producer: Data Health observation failed: %v", observeErr)
		}
	}
}

func (s *Server) nextDataHealthAlertShadowInput() (alertShadowDataHealthPending, time.Duration, <-chan struct{}, bool) {
	s.alerts.dataHealthObserveMu.Lock()
	defer s.alerts.dataHealthObserveMu.Unlock()
	if s.alerts.dataHealthObserveStopped {
		s.alerts.dataHealthObserveRunning = false
		return alertShadowDataHealthPending{}, 0, nil, false
	}
	now := s.dataHealthObservationNow()
	var selected string
	var waitUntil time.Time
	for authority, queue := range s.alerts.dataHealthObservePending {
		if len(queue) == 0 {
			delete(s.alerts.dataHealthObservePending, authority)
			continue
		}
		retryAt := s.alerts.dataHealthObserveRetryAt[authority]
		if retryAt.IsZero() || !now.Before(retryAt) {
			selected = authority
			break
		}
		if waitUntil.IsZero() || retryAt.Before(waitUntil) {
			waitUntil = retryAt
		}
	}
	if selected != "" {
		queue := s.alerts.dataHealthObservePending[selected]
		pending := queue[0]
		if len(queue) == 1 {
			delete(s.alerts.dataHealthObservePending, selected)
		} else {
			s.alerts.dataHealthObservePending[selected] = queue[1:]
		}
		return pending, 0, s.alerts.dataHealthObserveWake, true
	}
	if !waitUntil.IsZero() {
		return alertShadowDataHealthPending{}, max(waitUntil.Sub(now), time.Millisecond), s.alerts.dataHealthObserveWake, true
	}
	s.alerts.dataHealthObserveRunning = false
	return alertShadowDataHealthPending{}, 0, nil, false
}

func (s *Server) finishDataHealthAlertShadowWorker() {
	s.alerts.dataHealthObserveMu.Lock()
	s.alerts.dataHealthObserveRunning = false
	s.alerts.dataHealthObserveMu.Unlock()
}

func (s *Server) applyDataHealthAlertShadow(ctx context.Context, input alertshadow.DataHealthInput) error {
	if s.testSeams.dataHealthObserveTest != nil {
		return s.testSeams.dataHealthObserveTest(ctx, input)
	}
	_, err := s.alerts.alertShadow.ObserveDataHealth(ctx, input)
	return err
}

func (s *Server) dataHealthObservationNow() time.Time {
	now := time.Now().UTC()
	if s != nil && s.now != nil {
		now = s.now().UTC()
	}
	return now
}

func (s *Server) stopDataHealthAlertShadowWorker() {
	if s == nil {
		return
	}
	s.alerts.dataHealthObserveMu.Lock()
	s.alerts.dataHealthObserveStopped = true
	if s.alerts.dataHealthObserveWake != nil {
		select {
		case s.alerts.dataHealthObserveWake <- struct{}{}:
		default:
		}
	}
	s.alerts.dataHealthObserveMu.Unlock()
	s.alerts.dataHealthObserveWG.Wait()
	s.alerts.dataHealthObserveMu.Lock()
	s.alerts.dataHealthObservePending = nil
	s.alerts.dataHealthObserveRetryAt = nil
	s.alerts.dataHealthObserveRunning = false
	s.alerts.dataHealthObserveMu.Unlock()
}
