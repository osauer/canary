// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/regimecore"
	"github.com/osauer/canary/v4/internal/rpc"
)

// docgen:env CANARY_SIM_REGIME_FRESH_FOR | Override regime snapshot cache freshness in canary-sim (simulator only; ignored by production daemons)
const envSimRegimeFreshFor = "CANARY_SIM_REGIME_FRESH_FOR"

func (s *Server) regimeSnapshotTiming() (freshFor, refreshAhead, pollEvery time.Duration) {
	freshFor = regimeSnapshotFreshFor
	refreshAhead = regimeSnapshotRefreshAhead
	pollEvery = regimeSnapshotRefreshPoll
	if s == nil || !s.sim.simulator {
		return freshFor, refreshAhead, pollEvery
	}
	raw := strings.TrimSpace(os.Getenv(envSimRegimeFreshFor))
	if raw == "" {
		return freshFor, refreshAhead, pollEvery
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 || d >= freshFor {
		return freshFor, refreshAhead, pollEvery
	}
	freshFor = d
	if ahead := d / 3; ahead > 0 && ahead < refreshAhead {
		refreshAhead = ahead
	}
	if poll := d / 6; poll > 0 && poll < pollEvery {
		if poll < 250*time.Millisecond {
			poll = 250 * time.Millisecond
		}
		pollEvery = poll
	}
	return freshFor, refreshAhead, pollEvery
}

const (
	// Regime's operational last-good window follows the existing five-minute
	// evidence cadence. This is cache scheduling, not a market threshold: row
	// cadence and confirmation eligibility remain owned by the typed Regime
	// policy already carried in each snapshot.
	regimeSnapshotFreshFor       = stressJournalEvery
	regimeSnapshotRefreshTimeout = 45 * time.Second
	// Start a normal refresh one full timeout before the hard freshness
	// ceiling, with a small scheduler cushion. The hard five-minute limit is
	// unchanged: if this work cannot finish, consumers still see stale state.
	regimeSnapshotRefreshAhead = regimeSnapshotRefreshTimeout + 15*time.Second
	regimeSnapshotRefreshPoll  = 5 * time.Second
	// A failed early refresh should not suppress recovery for another complete
	// five-minute window. The single-flight and 45-second timeout still bound
	// pressure while a source is unhealthy.
	regimeSnapshotFailureRetry = 30 * time.Second
)

// attachRegimeSnapshotAuthority strictly hydrates the one daemon.db document
// after the daemon-lifetime context exists and before the RPC socket is
// published. Missing state is a valid cold start; malformed state fails
// startup instead of silently falling back to a file or history projection.
func (s *Server) attachRegimeSnapshotAuthority(startupContext, daemonContext context.Context) error {
	if s == nil || s.coreStore == nil {
		return fmt.Errorf("regime snapshot SQLite authority is unavailable")
	}
	freshFor, _, _ := s.regimeSnapshotTiming()
	cache, err := regimecore.LoadSnapshotCache(startupContext, daemonContext, s.coreStore, regimecore.SnapshotCacheOptions{
		FreshFor:          freshFor,
		RefreshTimeout:    regimeSnapshotRefreshTimeout,
		FailureRetryAfter: regimeSnapshotFailureRetry,
	})
	if err != nil {
		return err
	}
	if err := s.reconcileRegimeSnapshotProjections(startupContext, cache); err != nil {
		return fmt.Errorf("reconcile regime snapshot projections: %w", err)
	}
	s.regime.regimeSnapshots = cache
	return nil
}

// stopServerContextAndWait is the shutdown barrier for daemon-owned Regime
// work. It is idempotent so both Start's deferred cleanup and Stop may call it.
// The refresh itself is already bounded by regimeSnapshotRefreshTimeout; once
// cancellation is observed, wait cannot admit a replacement refresh.
func (s *Server) stopServerContextAndWait() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.serverCancel
	s.serverCancel = nil
	cache := s.regime.regimeSnapshots
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.gateway.gatewaySchedule.wg.Wait()
	s.storage.macroLoopWG.Wait()
	s.marketCaches.marketData.loopWG.Wait()
	s.marketCaches.dataHealth.loopWG.Wait()
	s.regime.regimeRefreshLoopWG.Wait()
	s.rules.rulebookRefreshLoopWG.Wait()
	s.alerts.alertShadowLoopWG.Wait()
	s.storage.retentionLoopWG.Wait()
	s.regime.stressEvaluationLoopWG.Wait()
	s.stopDataHealthAlertShadowWorker()
	if cache != nil {
		cache.Wait()
	}
	s.flex.flexFetch.stopAndWait()
	s.edge.edgeWorkerWG.Wait()
	s.edge.scorecardWorkerWG.Wait()
}

// regimeRefreshWakeChannel returns the daemon-lifetime, capacity-one wake
// channel used by successful direct-dependency publications.
func (s *Server) regimeRefreshWakeChannel() <-chan struct{} {
	return s.regimeRefreshWakeSender()
}

func (s *Server) regimeRefreshWakeSender() chan struct{} {
	if s == nil {
		return nil
	}
	s.regime.regimeConsumerWakeMu.Lock()
	if s.regime.regimeRefreshWake == nil {
		s.regime.regimeRefreshWake = make(chan struct{}, 1)
	}
	wake := s.regime.regimeRefreshWake
	s.regime.regimeConsumerWakeMu.Unlock()
	return wake
}

// handleGammaPublication links the canonical combined gamma publication to
// Regime without making Gamma own Regime scheduling. Failed, canceled, and
// superseded jobs never call this hook; diagnostic single-index publications
// cannot invalidate the combined Regime input.
func (s *Server) handleGammaPublication(scope string) {
	if s == nil || scope != rpc.GammaZeroScopeCombined || s.regime.regimeSnapshots == nil ||
		!s.regime.regimeSnapshots.InvalidateForDependencyPublication() {
		return
	}
	wake := s.regimeRefreshWakeSender()
	select {
	case wake <- struct{}{}:
	default:
	}
}

// wakeRegimeRefreshOnBrokerReady clears any pre-connect failure backoff on the
// regime snapshot cache and wakes the refresh loop so a regime read right after
// TWS or OpenD connects does not wait out a 30s retry window from a pre-connect
// session-unavailable attempt.
func (s *Server) wakeRegimeRefreshOnBrokerReady() {
	if s == nil {
		return
	}
	if s.regime.regimeSnapshots != nil {
		s.regime.regimeSnapshots.ClearFailureBackoff()
	}
	wake := s.regimeRefreshWakeSender()
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// stressEvaluationWakeChannel returns the daemon-lifetime, capacity-one wake
// channel. A buffered wake survives startup ordering and naturally coalesces
// repeated signals while Stress is already evaluating.
func (s *Server) stressEvaluationWakeChannel() <-chan struct{} {
	return s.stressEvaluationWakeSender()
}

func (s *Server) stressEvaluationWakeSender() chan struct{} {
	if s == nil {
		return nil
	}
	s.regime.regimeConsumerWakeMu.Lock()
	if s.regime.stressEvaluationWake == nil {
		s.regime.stressEvaluationWake = make(chan struct{}, 1)
	}
	wake := s.regime.stressEvaluationWake
	s.regime.regimeConsumerWakeMu.Unlock()
	return wake
}

func (s *Server) wakeStressEvaluation() {
	wake := s.stressEvaluationWakeSender()
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// publishRulesRegimeStageState makes the new Regime stage and Rulebook cache
// boundary atomic with respect to a complete Rulebook evaluation. An
// evaluation already in flight finishes first and is then invalidated; one
// starting later sees the new stage. Interactive reads therefore cannot serve
// an older cached Rulebook result after the Regime stage becomes visible.
func (s *Server) publishRulesRegimeStageState(state rulesRegimeStageState, publication regimecore.SnapshotPublication) {
	if s == nil {
		return
	}
	state = s.simulatedRegimeStageOr(state)
	s.rules.rulesEvaluationMu.Lock()
	s.rules.rulesRegimeStageMu.Lock()
	s.rules.rulesRegimeStage = state
	s.rules.rulesRegimeStageLoaded = true
	s.rules.rulesRegimeStageMu.Unlock()

	notify := s.claimRegimeConsumerPublication(publication)
	var rulebookWake chan struct{}
	if notify {
		s.rules.rulesMu.Lock()
		// Retain the prior result as the transition-journal baseline, but make it
		// ineligible for every read and immediately due for replacement.
		s.rules.lastRulesAt = time.Time{}
		if s.rules.rulesRefreshWake == nil {
			s.rules.rulesRefreshWake = make(chan struct{}, 1)
		}
		rulebookWake = s.rules.rulesRefreshWake
		s.rules.rulesMu.Unlock()
	}
	s.rules.rulesEvaluationMu.Unlock()

	if !notify {
		return
	}
	select {
	case rulebookWake <- struct{}{}:
	default:
	}
	s.wakeStressEvaluation()
}

// claimRegimeConsumerPublication admits each monotonic publication revision at
// most once. Consumers always read the latest immutable snapshot, so a burst
// of newer publications may share one buffered wake without losing state.
func (s *Server) claimRegimeConsumerPublication(publication regimecore.SnapshotPublication) bool {
	if s == nil || publication.Revision <= 0 {
		return false
	}
	s.regime.regimeConsumerWakeMu.Lock()
	defer s.regime.regimeConsumerWakeMu.Unlock()
	if publication.Revision <= s.regime.regimeConsumerRevision {
		return false
	}
	s.regime.regimeConsumerRevision = publication.Revision
	return true
}

// startRegimeRefreshLoop starts the daemon-owned Regime freshness scheduler.
// It waits for gateway readiness without consuming refresh backoff and is
// deliberately independent of the alert registry, Stress journaling, and app
// polling.
func (s *Server) startRegimeRefreshLoop(ctx context.Context) {
	if s == nil || ctx == nil || ctx.Err() != nil || s.regime.regimeSnapshots == nil {
		return
	}
	_, refreshAhead, pollEvery := s.regimeSnapshotTiming()
	s.regime.regimeRefreshLoopWG.Go(func() {
		runRegimeRefreshLoop(ctx, s.regime.regimeSnapshots, pollEvery, refreshAhead, s.regimeRefreshWakeChannel(), s.regimeRefreshGatewayReady, s.acquireRegimeSnapshot,
			func() { s.recordHeldEdgeSessionStamp(ctx) })
	})
}

// regimeRefreshLoop is the loop the daemon runs for its whole life: the
// scheduler below on this daemon's cache and wake channel. Each tick first
// writes the Edge session record the held snapshot owes, so a session gets
// its record from the daemon's own work and not from whoever reads Regime
// that evening.
func (s *Server) regimeRefreshLoop(ctx context.Context, pollEvery time.Duration, ready func() bool, refresh regimecore.SnapshotRefreshFunc) {
	runRegimeRefreshLoop(ctx, s.regime.regimeSnapshots, pollEvery, regimeSnapshotRefreshAhead, s.regimeRefreshWakeChannel(), ready, refresh,
		func() { s.recordHeldEdgeSessionStamp(ctx) })
}

// regimeRefreshGatewayReady is a non-triggering readiness read. The scheduler
// must not race cold-start discovery or create a reconnect loop of its own;
// normal connection ownership will make the next poll eligible.
func (s *Server) regimeRefreshGatewayReady() bool {
	if s.opendBroker.opend != nil {
		// OpenD reconnects on its own; reading its readiness starts nothing.
		return s.opendBroker.opend.Connector().IsReady()
	}
	s.mu.Lock()
	c := s.connector
	s.mu.Unlock()
	return c != nil && c.IsReady()
}

func runRegimeRefreshLoop(
	ctx context.Context,
	cache *regimecore.SnapshotCache,
	pollEvery time.Duration,
	refreshAhead time.Duration,
	wake <-chan struct{},
	ready func() bool,
	refresh regimecore.SnapshotRefreshFunc,
	eachTick func(),
) {
	if ctx == nil || cache == nil || ready == nil || refresh == nil || pollEvery <= 0 || refreshAhead <= 0 {
		return
	}
	// eachTick is the daemon's own work on the snapshot the cache holds. It
	// runs whether or not the gateway is ready, and before a refresh starts,
	// so it always sees the snapshot held when the tick began.
	kick := func() {
		if eachTick != nil {
			eachTick()
		}
		if ready() {
			cache.StartRefreshAhead(refresh, refreshAhead)
		}
	}
	kick()

	ticker := time.NewTicker(pollEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-wake:
			kick()
		case <-ticker.C:
			kick()
		}
	}
}
