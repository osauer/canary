// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"os"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v4/internal/broker"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/risk"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// Trading rulebook assembly (internal-docs/design/trading-rulebook.md). The pure
// evaluator lives in internal/risk; this file maps daemon state into
// risk.RuleInputs, and owns the cached evaluation preview causes read and the
// rules-decisions journal. Verdicts are advisory: nothing here touches
// submit eligibility or broker-write authorization.

const (
	// rulesPreviewTTL spans the established one-minute Stress cadence with a
	// small scheduling margin. All cache reuse remains scope- and connector-
	// generation-bound; after this budget a preview gets a bounded canonical
	// evaluation or an explicit unavailable advisory.
	rulesPreviewTTL = 75 * time.Second
	// rulebookDaemonRefreshEvery moves the app's established complete Rulebook
	// workload into the daemon so alerts remain operational with the app shut.
	rulebookDaemonRefreshEvery = time.Minute
	rulebookRefreshRetryEvery  = 5 * time.Second
	// rulesSPYQuoteTimeout bounds the one best-effort SPY snapshot quote
	// per evaluation during regular hours (rules 9/10 tape context).
	rulesSPYQuoteTimeout = 2500 * time.Millisecond
)

type rulebookCacheBinding struct {
	scope          brokerStateScope
	connector      *ibkrlib.Connector
	connectorEpoch uint64
	broker         ibkrlib.BrokerEvidenceBinding
	brokerCaptured bool
}

func (s *Server) currentRulebookBinding() rulebookCacheBinding {
	if s == nil {
		return rulebookCacheBinding{}
	}
	scope := s.currentBrokerStateScope()
	s.mu.Lock()
	connector, epoch := s.connector, s.connectorEpoch
	s.mu.Unlock()
	binding := rulebookCacheBinding{scope: scope, connector: connector, connectorEpoch: epoch}
	if connector != nil {
		binding.broker, binding.brokerCaptured = connector.CaptureBrokerEvidence()
	}
	return binding
}

func sameRulebookBinding(a, b rulebookCacheBinding) bool {
	if !sameBrokerScope(a.scope, b.scope) || a.connector != b.connector || a.connectorEpoch != b.connectorEpoch {
		return false
	}
	if a.connector == nil {
		return true
	}
	return a.brokerCaptured && b.brokerCaptured && a.broker == b.broker
}

func (s *Server) cachedRulebookResult(binding rulebookCacheBinding, maxAge time.Duration, now time.Time) (*rpc.RulesResult, bool) {
	if s == nil || maxAge <= 0 || !brokerScopeConcrete(binding.scope) {
		return nil, false
	}
	s.rules.rulesMu.Lock()
	cached, at := s.rules.lastRules, s.rules.lastRulesAt
	cachedBinding := rulebookCacheBinding{
		scope: s.rules.lastRulesScope, connector: s.rules.lastRulesConnector, connectorEpoch: s.rules.lastRulesConnectorEpoch,
		broker: s.rules.lastRulesBroker, brokerCaptured: s.rules.lastRulesBrokerCaptured,
	}
	s.rules.rulesMu.Unlock()
	now = now.UTC()
	if cached == nil || at.IsZero() || at.After(now) || now.Sub(at.UTC()) > maxAge || !sameRulebookBinding(binding, cachedBinding) {
		return nil, false
	}
	// A verdict computed under a superseded policy is not served: the owner's
	// edit takes effect on the next read, not after the cache ages out.
	if cached.PolicyFingerprint == nil || cached.PolicyFingerprint.Key != s.rulebookPolicy().FingerprintKey() {
		return nil, false
	}
	return cloneRulesResult(cached), true
}

// cacheRulebookResultStable publishes after the caller has either validated
// an unbound/unavailable result or checked the exact Connector evidence
// (withCheckedBrokerEvidence). The cached result keeps the binding it was
// judged on and is served only while that binding is current, so a result
// whose evidence moved during the commit is never served. It must not call
// currentRulebookBinding under a Connector evidence barrier, which would
// recursively acquire its read side.
func (s *Server) cacheRulebookResultStable(result *rpc.RulesResult, binding rulebookCacheBinding, cachedAt time.Time) bool {
	copyResult := cloneRulesResult(result)
	if copyResult == nil {
		return false
	}
	s.rules.rulesMu.Lock()
	s.rules.lastRules = copyResult
	s.rules.lastRulesAt = cachedAt.UTC()
	s.rules.lastRulesScope = binding.scope
	s.rules.lastRulesConnector = binding.connector
	s.rules.lastRulesConnectorEpoch = binding.connectorEpoch
	s.rules.lastRulesBroker = binding.broker
	s.rules.lastRulesBrokerCaptured = binding.brokerCaptured
	wake := s.rules.rulesRefreshWake
	s.rules.rulesMu.Unlock()
	if wake != nil {
		select {
		case wake <- struct{}{}:
		default:
		}
	}
	return true
}

func (s *Server) rulebookRefreshWakeChannel() <-chan struct{} {
	s.rules.rulesMu.Lock()
	if s.rules.rulesRefreshWake == nil {
		s.rules.rulesRefreshWake = make(chan struct{}, 1)
	}
	wake := s.rules.rulesRefreshWake
	s.rules.rulesMu.Unlock()
	return wake
}

func (s *Server) rulebookNextRefreshDue(binding rulebookCacheBinding, now time.Time) time.Time {
	s.rules.rulesMu.Lock()
	at := s.rules.lastRulesAt
	cachedBinding := rulebookCacheBinding{
		scope: s.rules.lastRulesScope, connector: s.rules.lastRulesConnector, connectorEpoch: s.rules.lastRulesConnectorEpoch,
		broker: s.rules.lastRulesBroker, brokerCaptured: s.rules.lastRulesBrokerCaptured,
	}
	current := s.rules.lastRules != nil && !at.IsZero() && sameRulebookBinding(binding, cachedBinding)
	s.rules.rulesMu.Unlock()
	if !current || at.After(now.UTC()) {
		return now.UTC()
	}
	return at.UTC().Add(rulebookDaemonRefreshEvery)
}

func (s *Server) publishCanonicalRulebookResult(ctx context.Context, result *rpc.RulesResult, binding rulebookCacheBinding) bool {
	if s == nil || result == nil || ctx == nil || ctx.Err() != nil || !sameRulebookBinding(binding, s.currentRulebookBinding()) {
		return false
	}
	commit := func(shadowResult *rpc.RulesResult) error {
		if err := s.commitRulebookAlertShadow(ctx, shadowResult, binding.scope); err != nil {
			return err
		}
		s.journalRuleTransitionsForBinding(result, binding)
		if !s.cacheRulebookResultStable(result, binding, s.orderNow().UTC()) {
			return fmt.Errorf("cache canonical rulebook result")
		}
		return nil
	}
	if binding.connector == nil {
		// A real unbound evaluation is necessarily degraded because neither
		// account nor portfolio authority is available. Preserve that useful
		// diagnostic and the test seam, but make the candidate copy explicitly
		// uncovered so an injected/current-looking result can never recover.
		shadowResult := cloneRulesResult(result)
		if shadowResult.Status == "ok" {
			shadowResult.Status = "degraded"
		}
		return commit(shadowResult) == nil
	}
	if !binding.brokerCaptured {
		return false
	}
	committed, err := s.withCheckedBrokerEvidence(daemonBrokerEvidenceBinding{
		scope: binding.scope, connector: binding.connector, connectorEpoch: binding.connectorEpoch, broker: binding.broker,
	}, func() error { return commit(result) })
	return committed && err == nil
}

func cloneRulesResult(in *rpc.RulesResult) *rpc.RulesResult {
	if in == nil {
		return nil
	}
	out := *in
	out.Rules = append([]risk.RuleRow(nil), in.Rules...)
	for i := range out.Rules {
		out.Rules[i].Offenders = append([]risk.RuleOffender(nil), in.Rules[i].Offenders...)
		out.Rules[i].Exempt = append([]risk.RuleOffender(nil), in.Rules[i].Exempt...)
		out.Rules[i].Notes = append([]string(nil), in.Rules[i].Notes...)
		if in.Rules[i].Observed != nil {
			value := *in.Rules[i].Observed
			out.Rules[i].Observed = &value
		}
		if in.Rules[i].Threshold != nil {
			value := *in.Rules[i].Threshold
			out.Rules[i].Threshold = &value
		}
		if in.Rules[i].WatchThreshold != nil {
			value := *in.Rules[i].WatchThreshold
			out.Rules[i].WatchThreshold = &value
		}
		if in.Rules[i].ActThreshold != nil {
			value := *in.Rules[i].ActThreshold
			out.Rules[i].ActThreshold = &value
		}
	}
	out.Ranked = append([]int(nil), in.Ranked...)
	out.SellOnly.Rules = append([]string(nil), in.SellOnly.Rules...)
	if in.BreachCounts != nil {
		out.BreachCounts = make(map[string]int, len(in.BreachCounts))
		maps.Copy(out.BreachCounts, in.BreachCounts)
	}
	out.InputHealth = append([]rpc.SourceHealth(nil), in.InputHealth...)
	for i := range out.InputHealth {
		out.InputHealth[i].Notes = append([]string(nil), in.InputHealth[i].Notes...)
		if in.InputHealth[i].Fingerprint != nil {
			value := *in.InputHealth[i].Fingerprint
			out.InputHealth[i].Fingerprint = &value
		}
		if in.InputHealth[i].NextAttempt != nil {
			value := *in.InputHealth[i].NextAttempt
			out.InputHealth[i].NextAttempt = &value
		}
		if in.InputHealth[i].LastFailure != nil {
			value := *in.InputHealth[i].LastFailure
			out.InputHealth[i].LastFailure = &value
		}
	}
	out.Earnings = append([]rpc.EarningsInfo(nil), in.Earnings...)
	for i := range out.Earnings {
		out.Earnings[i].Providers = append([]rpc.EarningsProviderInfo(nil), in.Earnings[i].Providers...)
		for j := range out.Earnings[i].Providers {
			provider := &out.Earnings[i].Providers[j]
			if in.Earnings[i].Providers[j].NextAttempt != nil {
				value := *in.Earnings[i].Providers[j].NextAttempt
				provider.NextAttempt = &value
			}
			if in.Earnings[i].Providers[j].LastFailure != nil {
				value := *in.Earnings[i].Providers[j].LastFailure
				provider.LastFailure = &value
			}
		}
		if in.Earnings[i].SessionsUntil != nil {
			out.Earnings[i].SessionsUntil = new(*in.Earnings[i].SessionsUntil)
		}
		if in.Earnings[i].Terminal != nil {
			terminal := *in.Earnings[i].Terminal
			terminal.Evidence = append([]rpc.EarningsEvidenceReference(nil), in.Earnings[i].Terminal.Evidence...)
			out.Earnings[i].Terminal = &terminal
		}
		if in.Earnings[i].Identity != nil {
			identity := *in.Earnings[i].Identity
			if in.Earnings[i].Identity.NextAttempt != nil {
				value := *in.Earnings[i].Identity.NextAttempt
				identity.NextAttempt = &value
			}
			if in.Earnings[i].Identity.LastFailure != nil {
				value := *in.Earnings[i].Identity.LastFailure
				identity.LastFailure = &value
			}
			out.Earnings[i].Identity = &identity
		}
	}
	if in.PolicyFingerprint != nil {
		value := *in.PolicyFingerprint
		out.PolicyFingerprint = &value
	}
	if in.PolicyStatus != nil {
		value := *in.PolicyStatus
		value.Overrides = append([]string(nil), in.PolicyStatus.Overrides...)
		out.PolicyStatus = &value
	}
	if in.Policy != nil {
		value := *in.Policy
		value.Modes = maps.Clone(in.Policy.Modes)
		value.HedgeSymbols = append([]string(nil), in.Policy.HedgeSymbols...)
		out.Policy = &value
	}
	if in.TerminalEvidence != nil {
		value := *in.TerminalEvidence
		out.TerminalEvidence = &value
	}
	return &out
}

// terminalEvidenceStatus reports the terminal-evidence authority rules 6-8
// read and its startup import's outcome; nil when no store is installed.
func (s *Server) terminalEvidenceStatus() *rpc.TerminalEvidenceStatus {
	if s == nil || s.earningsState.earningsTerminal == nil {
		return nil
	}
	status := s.earningsState.earningsTerminal.ImportStatus()
	return &status
}

func (s *Server) rulebookUnavailableResult(reason string) *rpc.RulesResult {
	now := time.Now().UTC()
	if s != nil {
		now = s.orderNow().UTC()
	}
	pol, status := s.activeRulebookPolicy()
	fingerprint := rpc.Fingerprint{Version: rpc.RulebookPolicyFingerprintVersion, Key: pol.FingerprintKey()}
	if strings.TrimSpace(reason) == "" {
		reason = "canonical_cache_unavailable"
	}
	health := make([]rpc.SourceHealth, 0, 5)
	for _, source := range []string{"account", "positions", "earnings", "regime_stage", "tape"} {
		health = append(health, rpc.SourceHealth{
			Source: source, Status: "unavailable", Notes: []string{reason},
		})
	}
	return &rpc.RulesResult{
		AsOf: now, Enabled: true, Status: "degraded", InputHealth: health,
		PolicyID: pol.ID, PolicyVersion: pol.Version, PolicyFingerprint: &fingerprint,
		PolicyStatus: &status, Policy: &pol, TerminalEvidence: s.terminalEvidenceStatus(),
	}
}

// rulebookEnabled reads features.rulebook.enabled (runtime, default true).
func (s *Server) rulebookEnabled() bool {
	if s.policies.platformSettings == nil {
		return true
	}
	data := s.policies.platformSettings.snapshot()
	if data.Features.Rulebook.Enabled != nil {
		return *data.Features.Rulebook.Enabled
	}
	return true
}

// rulebookEarningsOverrides returns the operator's manual per-symbol
// earnings dates ("YYYY-MM-DD" or "YYYY-MM-DDTamc"/"Tbmo"), uppercased keys.
func (s *Server) rulebookEarningsOverrides() map[string]string {
	if s.policies.platformSettings == nil {
		return nil
	}
	data := s.policies.platformSettings.snapshot()
	if len(data.Features.Rulebook.EarningsOverrides) == 0 {
		return nil
	}
	out := make(map[string]string, len(data.Features.Rulebook.EarningsOverrides))
	for sym, v := range data.Features.Rulebook.EarningsOverrides {
		out[strings.ToUpper(strings.TrimSpace(sym))] = strings.TrimSpace(v)
	}
	return out
}

func (s *Server) handleRulesSnapshot(ctx context.Context, req *rpc.Request) (*rpc.RulesResult, error) {
	var params rpc.RulesSnapshotParams
	if len(req.Params) > 0 {
		if err := decodeFor(api.RulesSnapshot, req.Params, &params); err != nil {
			return nil, err
		}
	}
	binding := s.currentRulebookBinding()
	if cached, ok := s.cachedRulebookResult(binding, rulesPreviewTTL, s.orderNow().UTC()); ok {
		if params.Symbol != "" {
			filterRuleOffenders(cached, strings.ToUpper(strings.TrimSpace(params.Symbol)))
		}
		return cached, nil
	}
	res := s.canonicalRulebookResult(ctx, binding)
	if params.Symbol != "" {
		filterRuleOffenders(res, strings.ToUpper(strings.TrimSpace(params.Symbol)))
	}
	return res, nil
}

// rulesForPreview returns a scope-bound canonical evaluation. If neither a
// fresh cache nor a bounded canonical read is available, the returned
// degraded result produces a typed rulebook_unavailable advisory; contention
// can never silently erase warnings.
func (s *Server) rulesForPreview(ctx context.Context) *rpc.RulesResult {
	if !s.rulebookEnabled() {
		return nil
	}
	binding := s.currentRulebookBinding()
	if cached, ok := s.cachedRulebookResult(binding, rulesPreviewTTL, s.orderNow().UTC()); ok {
		return cached
	}
	return s.canonicalRulebookResult(ctx, binding)
}

// canonicalRulebookResult is the full Rulebook single-flight used by user,
// app, and preview reads. It rechecks the cache after acquiring the evaluation
// lock so a caller queued behind the daemon refresh reuses that result instead
// of issuing a second account/positions/quote fanout.
func (s *Server) canonicalRulebookResult(ctx context.Context, binding rulebookCacheBinding) *rpc.RulesResult {
	if ctx == nil {
		return s.rulebookUnavailableResult("canonical_read_context_missing")
	}
	if cached, ok := s.cachedRulebookResult(binding, rulesPreviewTTL, s.orderNow().UTC()); ok {
		return cached
	}
	if !s.lockRulesEvaluation(ctx) {
		return s.rulebookUnavailableResult("canonical_read_contention")
	}
	defer s.rules.rulesEvaluationMu.Unlock()
	if cached, ok := s.cachedRulebookResult(binding, rulesPreviewTTL, s.orderNow().UTC()); ok {
		return cached
	}
	result := s.evaluateRulesModeLocked(ctx, true, true)
	if ctx.Err() != nil || !sameRulebookBinding(binding, s.currentRulebookBinding()) {
		return s.rulebookUnavailableResult("canonical_read_interrupted")
	}
	// Publish while the single-flight remains held. A queued caller's post-lock
	// recheck therefore cannot slip between evaluation completion and caching.
	if !s.publishCanonicalRulebookResult(ctx, result, binding) {
		return s.rulebookUnavailableResult("canonical_publish_interrupted")
	}
	return cloneRulesResult(result)
}

func (s *Server) lockRulesEvaluation(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	for !s.rules.rulesEvaluationMu.TryLock() {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(5 * time.Millisecond):
		}
	}
	return true
}

// evaluateRulesMode lets read-only daemon composition reuse the exact rule
// mapper/evaluator without turning its account fetch into a capital-state
// observation. Transition journaling remains exclusively in
// handleRulesSnapshot. All canonical callers serialize here so two complete
// account/positions/tape assemblies cannot overlap.
func (s *Server) evaluateRulesMode(ctx context.Context, includeTape, allowMaintenance bool) *rpc.RulesResult {
	if ctx == nil {
		return s.rulebookUnavailableResult("canonical_read_context_missing")
	}
	binding := s.currentRulebookBinding()
	if cached, ok := s.cachedRulebookResult(binding, rulesPreviewTTL, s.orderNow().UTC()); ok {
		return cached
	}
	if !s.lockRulesEvaluation(ctx) {
		return s.rulebookUnavailableResult("canonical_read_contention")
	}
	defer s.rules.rulesEvaluationMu.Unlock()
	if cached, ok := s.cachedRulebookResult(binding, rulesPreviewTTL, s.orderNow().UTC()); ok {
		return cached
	}
	return s.evaluateRulesModeLocked(ctx, includeTape, allowMaintenance)
}

func (s *Server) evaluateRulesModeLocked(ctx context.Context, includeTape, allowMaintenance bool) *rpc.RulesResult {
	now := time.Now()
	brokerScope := s.currentBrokerStateScope()
	pol, policyStatus := s.activeRulebookPolicy()
	fp := rpc.Fingerprint{Version: rpc.RulebookPolicyFingerprintVersion, Key: pol.FingerprintKey()}
	policyCopy := pol
	res := &rpc.RulesResult{
		AsOf:              now,
		Enabled:           s.rulebookEnabled(),
		Status:            "ok",
		PolicyID:          pol.ID,
		PolicyVersion:     pol.Version,
		PolicyFingerprint: &fp,
		PolicyStatus:      &policyStatus,
		Policy:            &policyCopy,
		TerminalEvidence:  s.terminalEvidenceStatus(),
	}
	if !res.Enabled {
		res.Status = "disabled"
		return res
	}

	in := risk.RuleInputs{AsOf: now}
	var health []rpc.SourceHealth
	cal := marketcal.New()
	dailyPnLDue := true
	if session, err := cal.SessionAt(marketcal.MarketUSEquity, now); err == nil && session.State != marketcal.StateUnknown {
		in.SessionOpen = session.IsOpen
		dailyPnLDue = session.IsOpen
	}

	acct, accountAuthority, acctErr := s.buildAccountSummaryWithAuthority(ctx, allowMaintenance)
	accountCompletedAt := time.Now().UTC()
	if acctErr != nil || acct == nil {
		in.Account = risk.SourceState{Healthy: false, Reason: "account_unavailable"}
		health = append(health, rpc.SourceHealth{Source: "account", Status: "unavailable", Notes: []string{errText(acctErr)}})
	} else {
		accountState, accountHealth := rulebookAccountSourceHealth(brokerScope, acct, accountAuthority, dailyPnLDue, accountCompletedAt)
		in.Account = accountState
		if accountAuthority.NetLiquidationAvailable {
			in.NLVBase = new(acct.NetLiquidation)
		}
		if accountAuthority.TotalCashAvailable {
			in.CashBase = new(acct.TotalCash)
		}
		if accountAuthority.AvailableFundsAvailable {
			in.AvailableFundsBase = new(acct.AvailableFunds)
		}
		in.ExcessLiquidityBase, in.LookAheadExcessLiquidityBase, in.InitialMarginBase, in.MaintenanceMarginBase = rulebookMarginInputs(acct, accountAuthority)
		in.DailyPnLBase = acct.DailyPnL
		if accountAuthority.BaseCurrencyAvailable {
			if baseCurrency, ok := rulebookBaseCurrency(acct.BaseCurrency); ok {
				in.BaseCurrency = baseCurrency
				res.BaseCurrency = baseCurrency
			}
		}
		health = append(health, accountHealth)
	}

	var portfolioHealth ibkrlib.PortfolioStreamHealth
	pos, posErr := s.handlePositionsListCapturedForScope(ctx, &rpc.Request{}, &portfolioHealth, brokerScope)
	positionsCompletedAt := time.Now().UTC()
	switch {
	case posErr != nil || pos == nil:
		in.Positions = risk.SourceState{Healthy: false, Reason: "positions_unavailable"}
		health = append(health, rpc.SourceHealth{Source: "positions", Status: "unavailable", Notes: []string{errText(posErr)}})
	case proposalPositionsUnprimed(pos, acct, portfolioHealth):
		in.Positions = risk.SourceState{Healthy: false, Reason: "positions_pending"}
		health = append(health, rpc.SourceHealth{Source: "positions", Status: "pending",
			Notes: []string{"portfolio stream not yet primed; an empty position list needs a completed account-scoped receipt and no contradicting account summary"}})
	default:
		positionsState, positionsHealth := rulebookPortfolioSourceHealth(brokerScope, portfolioHealth, positionsCompletedAt)
		in.Positions = positionsState
		health = append(health, positionsHealth)
	}

	// Rule 14 inputs: base-normalized non-base NLV, corroborated against the
	// positions snapshot so an empty currency report on a book with non-base
	// legs degrades to unknown instead of passing (never-false-pass). An
	// unhealthy or unprimed snapshot cannot corroborate anything — pass nil
	// so the empty-report case stays unknown during boot races.
	if acct != nil {
		corr := pos
		if !in.Positions.Healthy {
			corr = nil
		}
		in.NonBaseNLVBase, in.NonBaseCurrencies = nonBaseExposure(acct, corr)
		in.CashLike = s.rulebookCashLike(acct, corr, corr != nil)
	}

	// Rules 3, 4, 12 and 15 read regime-conditional thresholds: serve the
	// latched stage, and refresh a cold or stale latch with one async read
	// (single-flight; never from previews).
	if st, carried := s.rulebookRegimeStage(pol, time.Now()); st.Bucket != "" {
		in.RegimeStage = st.Bucket
		in.RegimeStageAsOf = st.AsOf
		in.RegimeStageCarried = carried
		stageStatus := "ok"
		if in.RegimeStageCarried {
			stageStatus = "stale"
		}
		health = append(health, rpc.SourceHealth{Source: "regime_stage", Status: stageStatus, AsOf: st.AsOf,
			Notes: []string{fmt.Sprintf("stage %s (%s bucket)", st.Stage, st.Bucket)}})
	} else {
		health = append(health, rpc.SourceHealth{Source: "regime_stage", Status: "unavailable",
			Notes: []string{"no regime stage observed yet; calm thresholds apply until a regime snapshot lands"}})
	}
	if includeTape && (in.RegimeStage == "" || in.RegimeStageCarried) {
		s.kickRulesRegimeStageRefresh(ctx)
	}

	earningsDegraded := false
	if in.Positions.Healthy && pos != nil {
		in.Names = mapRuleNames(pos, pol, in.BaseCurrency)
		s.attachRulebookLiquidity(ctx, in.Names, pos, now, allowMaintenance)
		earnings, infos := s.assembleEarnings(ctx, in.Names, pol, cal, now, allowMaintenance)
		in.Earnings = earnings
		in.Names = rulebookEconomicNames(in.Names, earnings)
		res.Earnings = infos
		earningsHealth, degraded := rulesEarningsSourceHealth(infos, now)
		earningsDegraded = degraded
		health = append(health, earningsHealth)
	} else {
		earningsDegraded = true
		health = append(health, rpc.SourceHealth{
			Source: "earnings", Status: "unavailable",
			Notes: []string{"earnings cannot be projected without a current scoped portfolio"},
		})
	}

	if includeTape && in.SessionOpen && in.Positions.Healthy {
		in.SPYDayChangePct = s.spyDayChangePct(ctx)
	}
	// Rule 18 reads the constitution's effective risk capital; every gap is
	// named on the row rather than passed.
	in.RiskCapital = s.rulebookRiskCapital(acct, acctErr, in.BaseCurrency, now)
	health = append(health, rulebookTapeSourceHealth(includeTape, in.SessionOpen, in.Positions.Healthy, in.SPYDayChangePct, now))

	ev := risk.EvaluateRulebook(in, pol)
	res.Rules = ev.Rows
	res.Ranked = ev.Ranked
	res.SellOnly = ev.SellOnly
	res.InputHealth = health
	counts := map[string]int{}
	for _, r := range ev.Rows {
		counts[r.Status]++
	}
	res.BreachCounts = counts
	if !in.Positions.Healthy || !in.Account.Healthy || earningsDegraded || rulebookInputHealthDegraded(health) {
		res.Status = "degraded"
	}
	// The envelope is the completion boundary for the assembled inputs. Some
	// components (notably the positions read model) stamp their own receipt
	// after evaluation starts; retaining the start time here makes valid
	// same-call evidence appear to come from the future to strict consumers.
	res.AsOf = time.Now().UTC()
	return res
}

// rulebookEconomicNames removes economic exposure only after exact-contract
// authority has established that a stock-only holding is terminal and
// non-reporting. Identity remains on the row so earnings rules 6-8 can render
// their explicit exemption. Missing, stale, conflicted, or option-bearing
// evidence remains untouched and therefore fails closed in the pure rules.
func rulebookEconomicNames(names []risk.NameInput, earnings map[string]risk.EarningsInput) []risk.NameInput {
	var out []risk.NameInput
	for i, name := range names {
		evidence, ok := earnings[strings.ToUpper(name.Symbol)]
		if !ok || !evidence.TerminalNonReporting || evidence.Stale || evidence.Source != "verified_terminal" || evidence.Reason == "" || len(name.Legs) != 0 {
			continue
		}
		if out == nil {
			out = append([]risk.NameInput(nil), names...)
		}
		out[i] = risk.NameInput{
			Symbol:               name.Symbol,
			StockConID:           name.StockConID,
			StockSecType:         name.StockSecType,
			UnderlyingSecType:    name.UnderlyingSecType,
			ExposureBaseComplete: true,
		}
	}
	if out == nil {
		return names
	}
	return out
}

func rulebookInputHealthDegraded(health []rpc.SourceHealth) bool {
	for _, source := range health {
		if source.Status != rpc.SourceStatusOK {
			return true
		}
	}
	return false
}

func rulebookTapeSourceHealth(includeTape, sessionOpen, positionsHealthy bool, dayChange *float64, now time.Time) rpc.SourceHealth {
	switch {
	case !includeTape:
		return rpc.SourceHealth{Source: "tape", Status: "unavailable", Notes: []string{"canonical tape read was not requested"}}
	case !sessionOpen:
		return rpc.SourceHealth{
			Source: "tape", Status: rpc.SourceStatusOK, AsOf: now.UTC(), RefreshState: rpc.SourceRefreshNotDue,
			Notes: []string{"US equity tape rules are not due outside the live session"},
		}
	case !positionsHealthy:
		return rpc.SourceHealth{Source: "tape", Status: "unavailable", Notes: []string{"tape rules require a current scoped portfolio"}}
	case dayChange == nil:
		return rpc.SourceHealth{Source: "tape", Status: "unavailable", AsOf: now.UTC(), Notes: []string{"current SPY tape quote is unavailable"}}
	default:
		return rpc.SourceHealth{Source: "tape", Status: rpc.SourceStatusOK, AsOf: now.UTC()}
	}
}

func rulebookAccountSourceHealth(scope brokerStateScope, account *rpc.AccountResult, authority accountSummaryAuthority, dailyPnLDue bool, completedAt time.Time) (risk.SourceState, rpc.SourceHealth) {
	health := rpc.SourceHealth{Source: "account"}
	if account == nil || !brokerScopeConcrete(scope) || !brokerScopeAccountConcrete(account.AccountID) ||
		!strings.EqualFold(strings.TrimSpace(account.AccountID), strings.TrimSpace(scope.Account)) {
		health.Status = "unavailable"
		health.Notes = []string{"account snapshot is missing or belongs to another broker account"}
		return risk.SourceState{Reason: "account_unavailable"}, health
	}
	if authority.Provenance != broker.ProvenanceRequest {
		health.Status = rpc.SourceStatusDegraded
		health.Notes = []string{"one-shot account snapshot was unavailable; unstamped cache is context only"}
		return risk.SourceState{Reason: "account_cached_fallback"}, health
	}
	health.AsOf = authority.AsOf.UTC()
	if health.AsOf.IsZero() || health.AsOf.After(completedAt.UTC()) {
		health.Status = "unavailable"
		health.Notes = []string{"account snapshot receipt time is missing or future-dated"}
		return risk.SourceState{Reason: "account_unavailable"}, health
	}
	missing := make([]string, 0, 4)
	if !authority.NetLiquidationAvailable || account.NetLiquidation <= 0 || math.IsNaN(account.NetLiquidation) || math.IsInf(account.NetLiquidation, 0) {
		missing = append(missing, "positive net liquidation")
	}
	if _, ok := rulebookBaseCurrency(account.BaseCurrency); !authority.BaseCurrencyAvailable || !ok {
		missing = append(missing, "base currency")
	}
	if !authority.AvailableFundsAvailable || math.IsNaN(account.AvailableFunds) || math.IsInf(account.AvailableFunds, 0) {
		missing = append(missing, "available funds")
	}
	pnlFailed, pnlNotDue := rulebookDailyPnLState(account, dailyPnLDue)
	if pnlFailed {
		missing = append(missing, "daily P&L")
	}
	if len(missing) > 0 {
		health.Status = rpc.SourceStatusDegraded
		health.Notes = []string{"fresh account snapshot is incomplete: " + strings.Join(missing, ", ")}
		return risk.SourceState{Reason: "account_incomplete"}, health
	}
	health.Status = rpc.SourceStatusOK
	if pnlNotDue {
		health.RefreshState = rpc.SourceRefreshNotDue
		health.Notes = []string{"daily P&L is not due outside the US equity regular session"}
	}
	return risk.SourceState{Healthy: true}, health
}

// rulebookMarginInputs maps rule 19's inputs (amendments 18 and 19) from the
// account summary: the broker's excess liquidity and its look-ahead excess
// liquidity, the measure (the worse of the two), and its initial and
// maintenance margin, context. A field the broker did not report, or one that
// is not a finite number, stays nil: no current figure reads unknown, no
// look-ahead figure leaves the current one alone.
func rulebookMarginInputs(account *rpc.AccountResult, authority accountSummaryAuthority) (excess, lookAhead, initial, maintenance *float64) {
	if account == nil {
		return nil, nil, nil, nil
	}
	read := func(available bool, v float64) *float64 {
		if !available || math.IsNaN(v) || math.IsInf(v, 0) {
			return nil
		}
		return new(v)
	}
	return read(authority.ExcessLiquidityAvailable, account.ExcessLiquidity),
		read(authority.LookAheadExcessLiquidityAvailable, account.LookAheadExcess),
		read(authority.InitialMarginAvailable, account.InitialMargin),
		read(authority.MaintenanceMarginAvailable, account.MaintenanceMargin)
}

func rulebookDailyPnLState(account *rpc.AccountResult, dailyPnLDue bool) (failed, notDue bool) {
	if account == nil {
		return true, false
	}
	if observation := account.DailyPnLObservation; observation != nil {
		switch observation.Status {
		case rpc.DailyPnLObservationNotDue:
			return false, true
		case rpc.DailyPnLObservationMissing, rpc.DailyPnLObservationInvalid, rpc.DailyPnLObservationStale:
			return true, false
		case rpc.DailyPnLObservationOK:
			return account.DailyPnL == nil || math.IsNaN(*account.DailyPnL) || math.IsInf(*account.DailyPnL, 0), false
		default:
			return true, false
		}
	}
	if account.DailyPnL == nil {
		return dailyPnLDue, !dailyPnLDue
	}
	return math.IsNaN(*account.DailyPnL) || math.IsInf(*account.DailyPnL, 0), false
}

func rulebookBaseCurrency(raw string) (string, bool) {
	currency := normCcy(raw)
	if len(currency) != 3 || currency == "BASE" {
		return "", false
	}
	for i := range len(currency) {
		if currency[i] < 'A' || currency[i] > 'Z' {
			return "", false
		}
	}
	return currency, true
}

func rulebookPortfolioSourceHealth(scope brokerStateScope, receipt ibkrlib.PortfolioStreamHealth, now time.Time) (risk.SourceState, rpc.SourceHealth) {
	evidenceAt := portfolioStreamEvidenceAsOf(receipt)
	health := rpc.SourceHealth{
		Source: "positions", AsOf: evidenceAt,
		MaxAgeSeconds: int64(portfolioStreamReceiptMaxAge / time.Second),
	}
	if !evidenceAt.IsZero() && !evidenceAt.After(now.UTC()) {
		health.AgeSeconds = int64(now.UTC().Sub(evidenceAt) / time.Second)
	}
	switch classifyPortfolioStreamHealth(scope, receipt, now) {
	case orderIntegrityHealthCurrent:
		health.Status = rpc.SourceStatusOK
		return risk.SourceState{Healthy: true}, health
	case orderIntegrityHealthStale:
		health.Status = rpc.SourceStatusStale
		health.Notes = []string{"portfolio stream receipt exceeded its freshness budget"}
		return risk.SourceState{Reason: "positions_stale"}, health
	default:
		if receipt.InitialCompletedAt.IsZero() && !receipt.RequestedAt.IsZero() && !receipt.RequestedAt.After(now.UTC()) {
			health.Status = "pending"
			health.AsOf = receipt.RequestedAt.UTC()
			health.AgeSeconds = int64(now.UTC().Sub(receipt.RequestedAt.UTC()) / time.Second)
			health.Notes = []string{"portfolio stream has not completed its initial snapshot"}
			return risk.SourceState{Reason: "positions_pending"}, health
		}
		health.Status = "unavailable"
		health.Notes = []string{"portfolio stream receipt is missing, future-dated, or belongs to another broker account"}
		return risk.SourceState{Reason: "positions_unavailable"}, health
	}
}

func rulesEarningsSourceHealth(infos []rpc.EarningsInfo, now time.Time) (rpc.SourceHealth, bool) {
	status := rpc.SourceStatusOK
	degraded := false
	var lastFailure *rpc.SourceFailure
	var nextAttempt *time.Time
	var notes []string
	informational := map[string]struct{}{}
	for _, info := range infos {
		resolved := info.Status == rpc.EarningsStatusDate || info.Status == rpc.EarningsStatusTerminalNonReporting || info.Status == rpc.EarningsStatusNotApplicable
		definitive := earningsSingleSourceDefinitive(info)
		if info.Source == "unknown" || info.Stale || (!resolved && !((info.Status == rpc.EarningsStatusNoDatePublished || info.Status == rpc.EarningsStatusReported || info.Status == rpc.EarningsStatusUnsupportedSecurity) && definitive)) {
			status = rpc.SourceStatusDegraded
			degraded = true
			notes = append(notes, info.Symbol+": "+nonEmptyString(info.Reason, nonEmptyString(info.Status, "not_observed")))
		} else if !resolved && definitive {
			// Policy: the primary vendor's definitive
			// no-date or unsupported verdict is accepted, and an unentitled
			// secondary provider is nonexistent for this decision. The gap is
			// disclosed per name in the notes; the health status stays ok so a
			// routine post-report gap cannot relabel the whole rulebook result
			// degraded. The affected name's rules still read unknown — the
			// row, not the source, carries the missing-date truth.
			notes = append(notes, info.Symbol+": "+nonEmptyString(info.Reason, info.Status)+" (vendor definitive; disclosed gap)")
		} else if info.Reason == earningsReasonSingleSource && !definitive && status == rpc.SourceStatusOK {
			status = rpc.SourceStatusPartial
		}
		for _, provider := range info.Providers {
			failure := provider.LastFailure
			// A permanently-unentitled provider is an account notice, never a
			// source failure: it must neither stamp LastFailure/NextAttempt nor
			// emit a per-symbol retained-issue note.
			if earningsProviderUnentitled(provider.Status, failure) {
				continue
			}
			if failure != nil && (lastFailure == nil || failure.FailedAt.After(lastFailure.FailedAt)) {
				copyFailure := *failure
				lastFailure = &copyFailure
				nextAttempt = cloneTimePointer(provider.NextAttempt)
			}
			if (resolved || definitive) && failure != nil {
				retry := "retry=scheduled"
				if !failure.Retryable {
					retry = "retry=daily"
				}
				note := fmt.Sprintf("retained provider issue: source=%s code=%s stage=%s %s", provider.Provider, failure.Code, failure.Stage, retry)
				informational[note] = struct{}{}
			}
		}
		if failure := func() *rpc.SourceFailure {
			if info.Identity == nil {
				return nil
			}
			return info.Identity.LastFailure
		}(); failure != nil && (lastFailure == nil || failure.FailedAt.After(lastFailure.FailedAt)) {
			copyFailure := *failure
			lastFailure = &copyFailure
			nextAttempt = cloneTimePointer(info.Identity.NextAttempt)
		}
		if resolved && info.Identity != nil && info.Identity.NotApplicable && info.Identity.LastFailure != nil {
			failure := info.Identity.LastFailure
			note := fmt.Sprintf("retained broker identity issue: code=%s stage=%s retry=scheduled", failure.Code, failure.Stage)
			informational[note] = struct{}{}
		}
	}
	infoNotes := make([]string, 0, len(informational))
	for note := range informational {
		infoNotes = append(infoNotes, note)
	}
	sort.Strings(infoNotes)
	notes = append(notes, infoNotes...)
	return rpc.SourceHealth{Source: "earnings", Status: status, AsOf: now, NextAttempt: nextAttempt, LastFailure: lastFailure, Notes: notes}, degraded
}

// earningsSingleSourceDefinitive reports that an active provider answered
// definitively and no reachable second opinion exists to contradict it: every
// other configured provider is either permanently unentitled (which policy
// treats as nonexistent) or in sustained refusal at the backoff cap. A peer
// that is merely transiently down still withholds the verdict, so a brief
// outage of an active feed cannot be laundered into a definitive answer.
func earningsSingleSourceDefinitive(info rpc.EarningsInfo) bool {
	if info.Status != rpc.EarningsStatusDate && info.Status != rpc.EarningsStatusNoDatePublished && info.Status != rpc.EarningsStatusReported && info.Status != rpc.EarningsStatusUnsupportedSecurity {
		return false
	}
	seenDefinitive := false
	for _, provider := range info.Providers {
		if provider.Provider != earningsNasdaqProvider && provider.Provider != earningsWSHProvider {
			return false
		}
		if provider.Status == rpc.EarningsStatusDate || provider.Status == rpc.EarningsStatusNoDatePublished || provider.Status == rpc.EarningsStatusUnsupportedSecurity {
			seenDefinitive = true
			continue
		}
		if earningsProviderUnentitled(provider.Status, provider.LastFailure) || earningsProviderInfoSustainedFailure(provider) {
			continue
		}
		return false
	}
	return seenDefinitive
}

func earningsProviderInfoSustainedFailure(provider rpc.EarningsProviderInfo) bool {
	if provider.Status != rpc.EarningsStatusTransportFailure && provider.Status != rpc.EarningsStatusFormatChange {
		return false
	}
	failure := provider.LastFailure
	if failure == nil {
		return false
	}
	if !failure.Retryable {
		return true
	}
	if provider.NextAttempt == nil || failure.FailedAt.IsZero() {
		return false
	}
	return provider.NextAttempt.Sub(failure.FailedAt) >= sourceRefusalRetryMax
}

// mapRuleNames converts the positions snapshot into pure rule inputs. The
// exposure figure is the same DollarDeltaBase the Stress read uses — one
// aggregation, several bars.
func mapRuleNames(pos *rpc.PositionsResult, pol risk.RulebookPolicy, baseCcy string) []risk.NameInput {
	loc, _ := time.LoadLocation("America/New_York")
	today := time.Now().In(loc)
	exactStocks, stocksAuthoritative := rulebookExactStocksBySymbol(pos)
	stockLines := rulebookStockLines(pos, baseCcy)
	names := make([]risk.NameInput, 0, len(pos.ByUnderlying))
	for _, g := range pos.ByUnderlying {
		n := risk.NameInput{Symbol: g.Underlying}
		if stocksAuthoritative {
			identity, ok := exactStocks[strings.ToUpper(strings.TrimSpace(g.Underlying))]
			if ok && !identity.ambiguous && g.Stock != nil && g.Stock.ConID == identity.conID &&
				sameRulebookStockSecurityType(g.Stock.SecType, identity.secType) {
				n.StockConID = identity.conID
				n.StockSecType = identity.secType
			}
		} else if g.Stock != nil {
			n.StockConID = g.Stock.ConID
			n.StockSecType = g.Stock.SecType
		}
		if g.Stock != nil {
			// Deliberately outside the equity-identity gate above: this field
			// exists to recognize the non-equity types, which that gate rejects.
			n.UnderlyingSecType = g.Stock.SecType
		}
		// ExposureBaseComplete guards rule 1's lower bound: the group sum
		// excludes legs the aggregator couldn't price (delta without spot,
		// markless stock, missing FX) — a bound seeded from a partial sum
		// could overstate, and "proven ≥" must never overstate.
		n.ExposureBaseComplete = g.GroupDollarDeltaBase != nil
		if g.GroupDollarDeltaBase != nil {
			n.ExposureBase = *g.GroupDollarDeltaBase
		}
		if g.GroupMarketValueBase != nil {
			n.MarketValueBase = *g.GroupMarketValueBase
		}
		var stockSpot *float64
		if g.Stock != nil && g.Stock.Quantity != 0 {
			n.HasStockLeg = true
			n.StockDayChangePct = g.Stock.DayChangePct
			// Rule 1 values every held share of the symbol at its mark. The
			// flat stock rows are the share authority; a result built without
			// them falls back to the group's one stock pointer.
			if line, ok := stockLines[strings.ToUpper(strings.TrimSpace(g.Underlying))]; ok {
				n.StockQuantity, n.StockMark, n.StockFXToBase = line.quantity, line.mark, line.fx
			} else {
				n.StockQuantity = g.Stock.Quantity
				if g.Stock.Mark > 0 {
					n.StockMark = g.Stock.Mark
				}
				if rate, ok := positionBaseRate(*g.Stock, baseCcy); ok {
					n.StockFXToBase = new(rate)
				}
			}
			// The account mark that values the book is good enough to assess
			// an option leg's OTM-ness/extrinsic when the leg's own greeks
			// tick carried no spot (routine off-session). Stale marks are
			// not: nil stays nil rather than valuing against a dead price.
			// Indicative is deliberately NOT gated: it describes the quote
			// enrichment layer, not the account mark, and pre-market — where
			// every stock row is indicative — is exactly when this join
			// earns its keep.
			if g.Stock.Mark > 0 && !g.Stock.Stale {
				stockSpot = new(g.Stock.Mark)
			}
			if g.Stock.Mark <= 0 {
				n.ExposureBaseComplete = false
			}
		}
		for _, o := range g.Options {
			if o.Quantity == 0 {
				continue
			}
			leg := risk.LegInput{
				Desc:       legDesc(o),
				Right:      o.Right,
				Strike:     o.Strike,
				Quantity:   o.Quantity,
				Multiplier: float64(max(o.Multiplier, 1)),
				// The pair rules read the class: a sold option of another
				// class caps nothing (risk.spreadCovers).
				TradingClass: o.TradingClass,
				Mark:         o.Mark,
				Underlying:   o.Underlying,
				Delta:        o.Delta,
				Gamma:        o.Gamma,
				HedgeListed:  pol.IsHedgeSymbol(g.Underlying),
			}
			if o.Delta != nil && o.Underlying == nil {
				// The aggregator can't pair this delta with a spot, so the
				// group sum excluded the leg — no lower bound may build on it.
				n.ExposureBaseComplete = false
			}
			if leg.Underlying == nil && stockSpot != nil {
				leg.Underlying = stockSpot
				leg.UnderlyingSource = risk.UnderlyingSourceStockLegMark
			}
			if o.MarketValueBase != nil {
				leg.MarketValueBase = *o.MarketValueBase
			} else {
				// No FX rate for this leg, so the raw contract-currency figure
				// stands in. It is only right when the leg's currency is already
				// the base, and otherwise wrong by the exchange rate — in either
				// direction. Marked so the thresholds that read it can refuse to
				// compare rather than let an understating pair silence them, and
				// no lower bound may be built on it.
				leg.MarketValueBase = o.MarketValue
				leg.MarketValueBaseSource = risk.MarketValueBaseSourceSubstituted
				n.ExposureBaseComplete = false
			}
			// FX path: same-currency is implicitly 1 and non-base uses the
			// gateway rate (positionBaseRate) — the MV ratio is only a
			// fallback and is undefined on a zero-marked leg, which is
			// exactly the −100% line rule 13 exists to catch.
			if rate, ok := positionBaseRate(o, baseCcy); ok {
				leg.FXToBase = &rate
			} else if o.MarketValueBase != nil && o.MarketValue != 0 {
				leg.FXToBase = new(*o.MarketValueBase / o.MarketValue)
			}
			// IBKR AvgCost is multiplier-inclusive on options: cost basis is
			// AvgCost × |contracts| × fx, with NO extra multiplier.
			if leg.FXToBase != nil && o.AvgCost > 0 {
				leg.CostBasisBase = new(o.AvgCost * math.Abs(o.Quantity) * *leg.FXToBase)
			}
			if exp, err := time.ParseInLocation("20060102", o.Expiry, loc); err == nil {
				leg.Expiry = exp
				leg.DTE = int(exp.Sub(time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, loc)).Hours() / 24)
			}
			// A substituted leg (MarketValueBase nil) has no FX path, so its
			// extrinsic cannot be converted either: serving the raw
			// contract-currency figure here would feed rule 4's base-currency
			// budget a number wrong by the exchange rate, while the rule's
			// substitution guard sits inside its ExtrinsicBase == nil branch —
			// unreachable for a leg this line filled. Nil routes the leg into
			// that guarded branch, where it is disclosed as uncomputable.
			if extPerShare, ok := risk.OptionExtrinsicPerShare(o.Right, leg.Underlying, o.Strike, o.Mark); ok && o.Quantity > 0 && o.MarketValueBase != nil {
				ext := extPerShare * o.Quantity * leg.Multiplier
				if o.MarketValue != 0 {
					ext *= *o.MarketValueBase / o.MarketValue
				}
				leg.ExtrinsicBase = &ext
			}
			if o.Delta == nil {
				gap := leg.MarketValueBase
				if gap < 0 {
					gap = -gap
				}
				n.GreeksGapNotionalBase += gap
			}
			n.Legs = append(n.Legs, leg)
		}
		if n.HasStockLeg || len(n.Legs) > 0 {
			names = append(names, n)
		}
	}
	return names
}

type rulebookExactStockIdentity struct {
	conID     int
	secType   string
	ambiguous bool
}

// rulebookExactStocksBySymbol uses the ungrouped position rows as identity
// authority. PositionGroup is intentionally symbol-aggregated and has room
// for only one stock pointer, so it cannot prove exact identity when two
// listings share a ticker. A non-nil Stocks slice means the full projection
// was supplied; any missing, malformed, or conflicting identity then stays
// unclassified instead of falling back to the group's overwritten pointer.
func rulebookExactStocksBySymbol(pos *rpc.PositionsResult) (map[string]rulebookExactStockIdentity, bool) {
	if pos == nil || pos.Stocks == nil {
		return nil, false
	}
	identities := make(map[string]rulebookExactStockIdentity, len(pos.Stocks))
	for _, stock := range pos.Stocks {
		symbol := strings.ToUpper(strings.TrimSpace(stock.Symbol))
		secType := strings.ToUpper(strings.TrimSpace(stock.SecType))
		if symbol == "" || stock.ConID <= 0 || !isRulebookStockSecurityType(secType) {
			if symbol != "" {
				identity := identities[symbol]
				identity.ambiguous = true
				identities[symbol] = identity
			}
			continue
		}
		secType = "STK"
		identity, exists := identities[symbol]
		if exists && (identity.ambiguous || identity.conID != stock.ConID || identity.secType != secType) {
			identity.ambiguous = true
			identities[symbol] = identity
			continue
		}
		identities[symbol] = rulebookExactStockIdentity{conID: stock.ConID, secType: secType}
	}
	return identities, true
}

// nonIssuerEarningsSecurityType is the closed vocabulary of held security types
// that have no issuer earnings event at all, returning the canonical spelling so
// the classification is auditable downstream. Equities and anything unrecognized
// are excluded: an unknown type is not evidence that earnings do not apply.
func nonIssuerEarningsSecurityType(secType string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case rpc.SecTypeIndex, "IND":
		return rpc.SecTypeIndex, true
	case rpc.SecTypeFuture, "FUT":
		return rpc.SecTypeFuture, true
	case "FUND", "BOND", "BILL", "CASH", "CMDTY":
		return strings.ToUpper(strings.TrimSpace(secType)), true
	default:
		return "", false
	}
}

func isRulebookStockSecurityType(secType string) bool {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "STK", "STOCK", "ETF":
		return true
	default:
		return false
	}
}

func sameRulebookStockSecurityType(got, want string) bool {
	return isRulebookStockSecurityType(got) && isRulebookStockSecurityType(want)
}

func legDesc(o rpc.PositionView) string {
	return fmt.Sprintf("%s %s %s %s", o.Symbol, o.Expiry, o.Right, trimFloat(o.Strike))
}

// nonBaseExposure sums base-normalized NLV held outside the account's base
// currency (rule 14). nil = unavailable: an empty currency report is only
// trusted as "base-only" when the positions snapshot corroborates it —
// $LEDGER flakes must degrade to unknown, never pass a 90%-USD book.
func nonBaseExposure(acct *rpc.AccountResult, pos *rpc.PositionsResult) (*float64, []string) {
	base := strings.ToUpper(strings.TrimSpace(acct.BaseCurrency))
	if base == "" {
		return nil, nil
	}
	if len(acct.CurrencyExposure) == 0 {
		if positionsCarryNonBase(pos, base) {
			return nil, nil // report absent but the book visibly holds non-base legs
		}
		return new(0.0), nil // documented same-currency shape, corroborated
	}
	total := 0.0
	var ccys []string
	for _, row := range acct.CurrencyExposure {
		ccy := strings.ToUpper(strings.TrimSpace(row.Currency))
		if ccy == "" || ccy == base || ccy == "BASE" {
			continue
		}
		if row.ExchangeRate == 0 || (row.NetLiquidationBase == 0 && row.NetLiquidationCcy != 0) {
			return nil, nil // FX conversion unavailable for this slice of NLV
		}
		if !row.NetLiquidationObserved && (row.CashCcy != 0 || row.StockMarketValueCcy != 0 || row.OptionMarketValueCcy != 0) {
			// The broker sent cash, stock, or options in this currency and no
			// net liquidation for it: the zero is a missing figure, not a
			// measurement, and summing it would pass a book that holds
			// foreign currency.
			return nil, nil
		}
		total += row.NetLiquidationBase
		ccys = append(ccys, ccy)
	}
	return &total, ccys
}

func positionsCarryNonBase(pos *rpc.PositionsResult, base string) bool {
	if pos == nil {
		return true // can't corroborate — stay unknown
	}
	// Walk the flat lists, not ByUnderlying. Only equities anchor a group, so a
	// bond, bill, fund, future or cash leg never appears there — and this
	// function decides whether an absent currency report may be read as a
	// corroborated base-only book. Missing those rows meant a desk holding a
	// foreign bond looked same-currency, and rule 14 asserted a clean 0.0% on a
	// book it had not measured. A false pass is the one direction the rulebook
	// must never take, so every held leg is inspected regardless of grouping.
	for _, p := range pos.Stocks {
		if p.Currency != "" && !strings.EqualFold(p.Currency, base) {
			return true
		}
	}
	for _, o := range pos.Options {
		if o.Currency != "" && !strings.EqualFold(o.Currency, base) {
			return true
		}
	}
	if pos.Portfolio != nil && pos.Portfolio.FXSensitivityPerPct != nil {
		return true
	}
	return false
}

func trimFloat(v float64) string {
	s := fmt.Sprintf("%.2f", v)
	s = strings.TrimRight(s, "0")
	return strings.TrimRight(s, ".")
}

// assembleEarnings merges manual overrides with the cache, applies reviewed
// exact-contract terminal evidence, kicks the async refresher for gaps, and
// computes ET session distances. Overrides remain authoritative over ordinary
// provider dates, but they cannot silently overrule a terminal classification:
// a date on the same exact cancelled contract is an explicit conflict. An
// override whose date has passed is set aside and disclosed instead.
func (s *Server) assembleEarnings(ctx context.Context, names []risk.NameInput, pol risk.RulebookPolicy, cal *marketcal.Calendar, now time.Time, allowRefresh bool) (map[string]risk.EarningsInput, []rpc.EarningsInfo) {
	loc, _ := time.LoadLocation("America/New_York")
	overrides := s.rulebookEarningsOverrides()
	earnings := make(map[string]risk.EarningsInput, len(names))
	infos := make([]rpc.EarningsInfo, 0, len(names))
	var toFetch []earningsRefreshTarget
	for _, n := range names {
		sym := strings.ToUpper(n.Symbol)
		info := rpc.EarningsInfo{Symbol: sym, Source: "unknown", Reason: "not_observed"}
		override, hasOverride := risk.EarningsInput{}, false
		if raw, ok := overrides[sym]; ok {
			override, hasOverride = parseEarningsOverride(raw, loc)
			if hasOverride && earningsOverrideElapsed(override.Date, now.In(loc)) {
				// A pin whose date has passed is a print that happened, not
				// the next date. The name resolves from the providers as if
				// no override were set, and the info discloses the elapsed
				// pin so the owner sets the next date or clears it.
				info.OverrideElapsed = override.Date.Format(time.DateOnly)
				hasOverride = false
			}
		}
		view, observed := earningsResolutionView{}, false
		if s.earningsState.earnings != nil {
			if len(n.Legs) == 0 {
				view, observed = s.earningsState.earnings.ResolutionForIdentity(sym, n.StockConID, n.StockSecType)
			} else {
				// Position groups do not carry each option leg's exact underlying
				// ConID. A stock identity proof may therefore exempt only a
				// stock-only name; mixed groups use ordinary provider evidence.
				view, observed = s.earningsState.earnings.Resolution(sym)
			}
		}
		if observed {
			info.Status = view.Status
			info.Reason = view.Reason
			info.Providers = view.Providers
			info.Identity = view.Identity
		}

		if terminal, found := s.earningsState.earningsTerminal.TerminalEarningsFor(n, now); found {
			terminalInfo := terminal.Info
			info.Terminal = &terminalInfo
			switch {
			case terminal.Status != rpc.EarningsStatusTerminalNonReporting:
				info.Status = terminal.Status
				info.Reason = terminal.Reason
			case hasOverride || (observed && (view.Status == rpc.EarningsStatusDate || view.Status == rpc.EarningsStatusConflictingSources)):
				info.Status = rpc.EarningsStatusConflictingSources
				info.Reason = earningsTerminalReasonSourceConflict
			default:
				info.Source = "verified_terminal"
				info.Status = rpc.EarningsStatusTerminalNonReporting
				info.Reason = terminal.Reason
				earnings[sym] = risk.EarningsInput{
					TerminalNonReporting: true,
					Source:               "verified_terminal",
					Reason:               terminal.Reason,
				}
				infos = append(infos, info)
				continue
			}
			earnings[sym] = risk.EarningsInput{Source: "verified_terminal", Reason: info.Reason}
			toFetch = append(toFetch, earningsRefreshTarget{Symbol: sym, ConID: n.StockConID, SecType: n.StockSecType})
			infos = append(infos, info)
			continue
		}

		if hasOverride && observed && view.Identity != nil && view.Identity.NotApplicable {
			info.Source = "broker_identity"
			info.Status = rpc.EarningsStatusConflictingSources
			info.Reason = earningsReasonConflicting
			earnings[sym] = risk.EarningsInput{Source: "broker_identity", Reason: earningsReasonConflicting}
			toFetch = append(toFetch, earningsRefreshTarget{Symbol: sym, ConID: n.StockConID, SecType: n.StockSecType})
			infos = append(infos, info)
			continue
		}

		if hasOverride {
			override.Source = "override"
			override.Reason = "override"
			override.SessionsUntil = sessionsUntil(cal, now.In(loc), override.Date)
			earnings[sym] = override
			info.Source = "override"
			info.Status = rpc.EarningsStatusDate
			info.Reason = "override"
			info.Date = override.Date.Format("2006-01-02")
			info.TimeOfDay = override.TimeOfDay
			infos = append(infos, info)
			continue
		}

		// Broad-market option underlyings have no issuer earnings event. Option-
		// only groups do not carry an underlying stock identity, so recognize the
		// closed built-in index/fund vocabulary before polling issuer providers.
		if secType, nonIssuer := rulebookIndexUnderlyingSecurityType(sym); nonIssuer {
			earnings[sym] = risk.EarningsInput{NonIssuerSecurity: true, Source: "security_type",
				Reason: risk.EarningsReasonNonIssuerSecurity}
			info.Source = "security_type"
			info.Status = rpc.EarningsStatusNotApplicable
			info.Reason = risk.EarningsReasonNonIssuerSecurity
			info.SecurityType = secType
			infos = append(infos, info)
			continue
		}

		// A security type with no issuer cannot have an issuer earnings date, so
		// no provider is asked and no absence is held against the source. An
		// operator override still wins: it is handled above.
		if secType, nonIssuer := nonIssuerEarningsSecurityType(n.UnderlyingSecType); nonIssuer {
			earnings[sym] = risk.EarningsInput{NonIssuerSecurity: true, Source: "security_type",
				Reason: risk.EarningsReasonNonIssuerSecurity}
			info.Source = "security_type"
			info.Status = rpc.EarningsStatusNotApplicable
			info.Reason = risk.EarningsReasonNonIssuerSecurity
			info.SecurityType = secType
			infos = append(infos, info)
			continue
		}

		if observed {
			if view.Status == rpc.EarningsStatusNotApplicable {
				earnings[sym] = risk.EarningsInput{NotApplicable: true, Source: "broker_identity", Reason: earningsReasonBrokerNonIssuer}
				info.Source = "broker_identity"
			} else if view.Status == rpc.EarningsStatusDate {
				entry := view.Entry
				if d, err := time.ParseInLocation("2006-01-02", entry.Date, loc); err == nil {
					e := risk.EarningsInput{Known: true, Date: d, TimeOfDay: entry.TimeOfDay,
						Estimated: entry.Estimated, Stale: view.Stale, Source: "fetched", Reason: view.Reason,
						SessionsUntil: sessionsUntil(cal, now.In(loc), d)}
					earnings[sym] = e
					info.Source = "fetched"
					info.Date = entry.Date
					info.TimeOfDay = entry.TimeOfDay
					info.Estimated = entry.Estimated
					info.ObservedAt = entry.ObservedAt
					info.Stale = view.Stale
				}
			} else if view.Status == rpc.EarningsStatusReported {
				// The print is a kept event; the next date is not published.
				// Known stays false: the rules read unknown, naming the print.
				e := risk.EarningsInput{Known: false, Source: "fetched", Reason: earningsReasonReported}
				if d, err := time.ParseInLocation(time.DateOnly, view.ReportedOn, loc); err == nil {
					e.ReportedOn = d
				}
				earnings[sym] = e
				info.Source = "fetched"
				info.ReportedOn = view.ReportedOn
			} else {
				earnings[sym] = risk.EarningsInput{Known: false, Source: "fetched", Reason: nonEmptyString(view.Reason, view.Status)}
				if view.Status == rpc.EarningsStatusNoDatePublished || view.Status == rpc.EarningsStatusUnsupportedSecurity {
					info.Source = "fetched"
				}
			}
		}
		if _, ok := earnings[sym]; !ok {
			earnings[sym] = risk.EarningsInput{Known: false, Source: "unknown", Reason: info.Reason}
		}
		// Aggregate freshness and provider retry readiness are different
		// clocks. Always hand non-override names to the cache;
		// kickRefreshTargets cheaply filters them by each provider's durable
		// NextAttempt.
		toFetch = append(toFetch, earningsRefreshTarget{Symbol: sym, ConID: n.StockConID, SecType: n.StockSecType})
		infos = append(infos, info)
	}
	// Each row carries the rules' own window verdict on its date.
	for i := range infos {
		e := earnings[infos[i].Symbol]
		if infos[i].Date != "" && e.SessionsUntil != nil {
			infos[i].SessionsUntil = new(*e.SessionsUntil)
		}
		infos[i].Window = risk.EarningsWindow(e, pol.EarningsFreezeSessions)
	}
	// Async, bounded, off the snapshot path — this call returns immediately.
	if allowRefresh && s.earningsState.earnings != nil {
		s.earningsState.earnings.KickRefreshTargets(context.WithoutCancel(ctx), toFetch)
	}
	return earnings, infos
}

func rulebookIndexUnderlyingSecurityType(symbol string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(symbol)) {
	case "SPX", "SPXW":
		return rpc.SecTypeIndex, true
	case "SPY", "QQQ", "IWM":
		return "FUND", true
	default:
		return "", false
	}
}

// earningsOverrideElapsed reports whether an override date is strictly before
// the current ET day. The day itself is not elapsed: an amc print is still
// ahead, and the window rules count it as one session inside the window.
func earningsOverrideElapsed(date, nowET time.Time) bool {
	today := time.Date(nowET.Year(), nowET.Month(), nowET.Day(), 0, 0, 0, 0, nowET.Location())
	return date.Before(today)
}

// parseEarningsOverride accepts "YYYY-MM-DD" or "YYYY-MM-DDTamc"/"Tbmo".
func parseEarningsOverride(raw string, loc *time.Location) (risk.EarningsInput, bool) {
	tod := ""
	if date, half, found := strings.Cut(raw, "T"); found {
		half = strings.ToLower(strings.TrimSpace(half))
		if half == "amc" || half == "bmo" {
			tod = half
		}
		raw = date
	}
	d, err := time.ParseInLocation("2006-01-02", strings.TrimSpace(raw), loc)
	if err != nil {
		return risk.EarningsInput{}, false
	}
	return risk.EarningsInput{Known: true, Date: d, TimeOfDay: tod}, true
}

// sessionsUntil counts US equity sessions from today to target inclusive,
// in ET; nil when the target is behind us or unreasonably far.
func sessionsUntil(cal *marketcal.Calendar, today time.Time, target time.Time) *int {
	start := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, today.Location())
	end := time.Date(target.Year(), target.Month(), target.Day(), 0, 0, 0, 0, today.Location())
	if end.Before(start) {
		return nil
	}
	count := 0
	for d := start; !d.After(end) && count <= 40; d = d.AddDate(0, 0, 1) {
		session, err := cal.SessionAt(marketcal.MarketUSEquity, d.Add(16*time.Hour+30*time.Minute))
		if err != nil {
			return nil
		}
		if session.State == marketcal.StateRegular || session.State == marketcal.StateEarlyClose {
			count++
		}
	}
	return &count
}

// spyDayChangePct fetches one best-effort SPY snapshot quote for the tape
// rules. Snapshot quotes are transient (no standing subscription); failure
// degrades rule 9 to unknown rather than failing the evaluation.
func (s *Server) spyDayChangePct(ctx context.Context) *float64 {
	ctx, cancel := context.WithTimeout(ctx, rulesSPYQuoteTimeout)
	defer cancel()
	params, err := json.Marshal(rpc.QuoteSnapshotParams{
		Contract:  rpc.ContractParams{Symbol: "SPY", SecType: "STK", Exchange: "SMART", PrimaryExch: "ARCA", Currency: "USD"},
		TimeoutMs: int(rulesSPYQuoteTimeout / time.Millisecond),
	})
	if err != nil {
		return nil
	}
	q, err := s.handleQuoteSnapshot(ctx, &rpc.Request{Params: params})
	if err != nil || q == nil {
		return nil
	}
	if q.QuoteChangePct != nil {
		return q.QuoteChangePct
	}
	return q.ChangePct
}

// filterRuleOffenders narrows offender/exempt lists to one symbol without
// changing verdicts — scoping is presentation, not policy.
func filterRuleOffenders(res *rpc.RulesResult, sym string) {
	for i := range res.Rules {
		res.Rules[i].Offenders = filterOffenders(res.Rules[i].Offenders, sym)
		res.Rules[i].Exempt = filterOffenders(res.Rules[i].Exempt, sym)
	}
}

func filterOffenders(list []risk.RuleOffender, sym string) []risk.RuleOffender {
	if len(list) == 0 {
		return list
	}
	out := list[:0:0]
	for _, o := range list {
		// An issuer group's offender stays when the symbol is one of its
		// lines: rule 1 and its watches name the issuer, not the line.
		if strings.EqualFold(o.Symbol, sym) || (o.Issuer != nil && slices.ContainsFunc(o.Issuer.Lines, func(line string) bool { return strings.EqualFold(line, sym) })) {
			out = append(out, o)
		}
	}
	return out
}

// issuerOffenderFor finds the rule 1 offender whose issuer holds sym: the
// issuer itself or one of its grouped lines.
func issuerOffenderFor(r risk.RuleRow, sym string) (risk.RuleOffender, bool) {
	for _, o := range r.Offenders {
		if o.Status != risk.RuleStatusAct && o.Status != risk.RuleStatusWatch {
			continue
		}
		if strings.EqualFold(o.Symbol, sym) || (o.Issuer != nil && slices.ContainsFunc(o.Issuer.Lines, func(line string) bool { return strings.EqualFold(line, sym) })) {
			return o, true
		}
	}
	return risk.RuleOffender{}, false
}

// draftGainsAtWorstPrice reports whether an opening order gains at the
// issuer's worst price, so it lowers rule 1's worst-case loss instead of
// adding to it: a bought put or a sold call when the worst case is a fall, a
// bought call, a sold put or bought stock when it is a rise. A bought put
// counts only when it could be credited as protection (at least
// hedge_min_days to expiry; earnings are checked by the Rulebook itself). An
// unknown worst price never exempts an order.
func draftGainsAtWorstPrice(res *rpc.RulesResult, draft rpc.OrderDraft, x *risk.IssuerExposure) bool {
	if x == nil || x.WorstMovePct == nil || *x.WorstMovePct == 0 {
		return false
	}
	fall := *x.WorstMovePct < 0
	isBuy := strings.EqualFold(draft.Action, "BUY")
	if !strings.EqualFold(draft.Contract.SecType, "OPT") {
		return !fall && isBuy
	}
	switch strings.ToUpper(strings.TrimSpace(draft.Contract.Right)) {
	case "P", "PUT":
		if fall && isBuy {
			return putOutlastsHedgeMinimum(res, draft)
		}
		return !fall && !isBuy
	case "C", "CALL":
		return fall != isBuy
	}
	return false
}

// putOutlastsHedgeMinimum reports whether a drafted put expires at least
// hedge_min_days after the Rulebook's evaluation date.
func putOutlastsHedgeMinimum(res *rpc.RulesResult, draft rpc.OrderDraft) bool {
	minDays := risk.DefaultRulebookPolicy().HedgeMinDays
	if res.Policy != nil {
		minDays = res.Policy.HedgeMinDays
	}
	expiry, err := time.Parse("20060102", strings.ReplaceAll(draft.Contract.Expiry, "-", ""))
	if err != nil {
		return false
	}
	asOf := res.AsOf
	if asOf.IsZero() {
		return false
	}
	days := int(expiry.Sub(time.Date(asOf.Year(), asOf.Month(), asOf.Day(), 0, 0, 0, 0, time.UTC)).Hours() / 24)
	return days >= minDays
}

// ruleTransitionTerminalAuthority is the minimum exact-contract linkage a
// rule transition needs to name the accepted terminal/non-reporting authority
// it consumed. Human-facing issuer text and source-document references remain
// on the live RulesResult; immutable transition evidence carries only typed
// identities, revisions, timestamps, and fingerprints.
type ruleTransitionTerminalAuthority struct {
	ContractConID        int       `json:"contract_con_id"`
	AuthorityRevision    int64     `json:"authority_revision"`
	AuthorityFingerprint string    `json:"authority_fingerprint"`
	AuthorityBinding     string    `json:"authority_binding"`
	AuthorityReviewedAt  time.Time `json:"authority_reviewed_at"`
	VerifiedAt           time.Time `json:"verified_at"`
	RevalidateAfter      time.Time `json:"revalidate_after"`
	Classification       string    `json:"classification"`
}

// ruleTransitionIdentityAuthority links an accepted broker-nonissuer proof to
// its exact append-only observation and state revision without exposing the
// held contract identifier.
type ruleTransitionIdentityAuthority struct {
	AuthorityRevision    int64     `json:"authority_revision"`
	AuthorityFingerprint string    `json:"authority_fingerprint"`
	ObservationID        string    `json:"observation_id"`
	AuthorityBinding     string    `json:"authority_binding"`
	ObservedAt           time.Time `json:"observed_at"`
	Outcome              string    `json:"outcome"`
}

func acceptedRuleTransitionIdentityAuthorities(res *rpc.RulesResult) []ruleTransitionIdentityAuthority {
	out := make([]ruleTransitionIdentityAuthority, 0)
	if res == nil || res.AsOf.IsZero() {
		return out
	}
	type candidate struct {
		symbol    string
		authority ruleTransitionIdentityAuthority
	}
	candidates := make([]candidate, 0, len(res.Earnings))
	receipts := make(map[string]candidate)
	conflictedReceipts := make(map[string]bool)
	for _, info := range res.Earnings {
		if !validRulebookBrokerEarningsAuthority(info, res.AsOf.UTC()) {
			continue
		}
		identity := info.Identity
		authority := ruleTransitionIdentityAuthority{
			AuthorityRevision: identity.AuthorityRevision, AuthorityFingerprint: identity.AuthorityFingerprint,
			ObservationID: identity.ObservationID, AuthorityBinding: identity.AuthorityBinding,
			ObservedAt: identity.ProofObservedAt.UTC(), Outcome: identity.ProofOutcome,
		}
		item := candidate{symbol: info.Symbol, authority: authority}
		if previous, exists := receipts[authority.ObservationID]; exists && previous != item {
			conflictedReceipts[authority.ObservationID] = true
		}
		receipts[authority.ObservationID] = item
		candidates = append(candidates, item)
	}

	byRevision := make(map[int64]ruleTransitionIdentityAuthority)
	conflicted := make(map[int64]bool)
	for _, item := range candidates {
		authority := item.authority
		if conflictedReceipts[authority.ObservationID] || conflicted[authority.AuthorityRevision] {
			continue
		}
		if previous, exists := byRevision[authority.AuthorityRevision]; exists && previous != authority {
			delete(byRevision, authority.AuthorityRevision)
			conflicted[authority.AuthorityRevision] = true
			continue
		}
		byRevision[authority.AuthorityRevision] = authority
	}
	for _, authority := range byRevision {
		out = append(out, authority)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].AuthorityRevision != out[j].AuthorityRevision {
			return out[i].AuthorityRevision < out[j].AuthorityRevision
		}
		return out[i].AuthorityFingerprint < out[j].AuthorityFingerprint
	})
	return out
}

// validRulebookBrokerEarningsAuthority recognizes only the exact public
// projection emitted by earningsCache. In particular, a retained proof remains
// usable only for the cache's five-minute exact-contract retry contract.
func validRulebookBrokerEarningsAuthority(info rpc.EarningsInfo, asOf time.Time) bool {
	identity := info.Identity
	if strings.TrimSpace(info.Symbol) == "" || strings.TrimSpace(info.Symbol) != info.Symbol || info.Stale ||
		info.Source != "broker_identity" || info.Status != rpc.EarningsStatusNotApplicable || identity == nil ||
		!identity.NotApplicable || identity.ProofOutcome != rpc.EarningsStatusNotApplicable ||
		identity.AuthorityRevision <= 0 || !validAlertRegistryFingerprint(identity.AuthorityFingerprint) ||
		!validOpaqueEarningsIdentityObservationID(identity.ObservationID) ||
		!validAlertRegistryFingerprint(identity.AuthorityBinding) ||
		identity.AuthorityBinding != rpc.BuildEarningsIdentityAuthorityBinding(info.Symbol, *identity) || asOf.IsZero() {
		return false
	}
	attemptedAt := identity.AttemptedAt.UTC()
	proofObservedAt := identity.ProofObservedAt.UTC()
	if attemptedAt.IsZero() || proofObservedAt.IsZero() || attemptedAt.After(asOf) || proofObservedAt.After(asOf) || identity.NextAttempt == nil {
		return false
	}
	nextAttempt := identity.NextAttempt.UTC()
	switch identity.Outcome {
	case earningsIdentityNotApplicable:
		return identity.LastFailure == nil && !proofObservedAt.Before(attemptedAt) &&
			nextAttempt.Equal(proofObservedAt.Add(earningsFreshWindow))
	case earningsIdentityUnknown:
		failure := identity.LastFailure
		if failure == nil || !failure.Retryable || failure.Stage != rpc.SourceFailureStageWSHContractResolve ||
			!validEarningsSourceFailure(*failure) {
			return false
		}
		switch failure.Code {
		case rpc.SourceFailureContractUnavailable, rpc.SourceFailureTimeout, rpc.SourceFailureGatewayUnavailable:
		default:
			return false
		}
		failedAt := failure.FailedAt.UTC()
		return !failedAt.IsZero() && !failedAt.After(asOf) && !failedAt.Before(attemptedAt) &&
			!proofObservedAt.After(attemptedAt) && nextAttempt.Equal(failedAt.Add(earningsContractResolutionRetry))
	default:
		return false
	}
}

func acceptedRuleTransitionTerminalAuthorities(res *rpc.RulesResult) []ruleTransitionTerminalAuthority {
	// A non-nil empty slice deliberately serializes as [] on every transition:
	// omission must not be mistaken for a writer-version or ingest failure.
	out := make([]ruleTransitionTerminalAuthority, 0)
	if res == nil || res.AsOf.IsZero() {
		return out
	}
	byConID := make(map[int]ruleTransitionTerminalAuthority)
	conflicted := make(map[int]bool)
	for _, info := range res.Earnings {
		if !validRulebookTerminalEarningsAuthority(info, res.AsOf.UTC()) {
			continue
		}
		terminal := info.Terminal
		authority := ruleTransitionTerminalAuthority{
			ContractConID:        terminal.ContractConID,
			AuthorityRevision:    terminal.AuthorityRevision,
			AuthorityFingerprint: terminal.AuthorityFingerprint,
			AuthorityBinding:     terminal.AuthorityBinding,
			AuthorityReviewedAt:  terminal.AuthorityReviewedAt.UTC(),
			VerifiedAt:           terminal.VerifiedAt.UTC(),
			RevalidateAfter:      terminal.RevalidateAfter.UTC(),
			Classification:       terminal.Classification,
		}
		if conflicted[authority.ContractConID] {
			continue
		}
		if previous, exists := byConID[authority.ContractConID]; exists && previous != authority {
			delete(byConID, authority.ContractConID)
			conflicted[authority.ContractConID] = true
			continue
		}
		byConID[authority.ContractConID] = authority
	}
	for _, authority := range byConID {
		out = append(out, authority)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ContractConID != out[j].ContractConID {
			return out[i].ContractConID < out[j].ContractConID
		}
		return out[i].AuthorityFingerprint < out[j].AuthorityFingerprint
	})
	return out
}

// validRulebookTerminalEarningsAuthority recognizes only a current terminal
// projection whose safe digest binds the exact public symbol to the contract,
// authority revision, fingerprint, timestamps, and closed classification.
func validRulebookTerminalEarningsAuthority(info rpc.EarningsInfo, asOf time.Time) bool {
	terminal := info.Terminal
	if strings.TrimSpace(info.Symbol) == "" || strings.TrimSpace(info.Symbol) != info.Symbol || info.Stale || asOf.IsZero() ||
		info.Source != "verified_terminal" || info.Status != rpc.EarningsStatusTerminalNonReporting || terminal == nil ||
		terminal.ContractConID <= 0 || terminal.AuthorityRevision <= 0 ||
		!validAlertRegistryFingerprint(terminal.AuthorityFingerprint) ||
		!validAlertRegistryFingerprint(terminal.AuthorityBinding) ||
		terminal.AuthorityBinding != rpc.BuildEarningsTerminalAuthorityBinding(info.Symbol, *terminal) {
		return false
	}
	if terminal.Classification != earningsTerminalClassEquityCancelled && terminal.Classification != earningsTerminalClassIssuerDissolved {
		return false
	}
	effective, err := time.Parse(time.DateOnly, terminal.EffectiveDate)
	if err != nil {
		return false
	}
	verifiedAt := terminal.VerifiedAt.UTC()
	reviewedAt := terminal.AuthorityReviewedAt.UTC()
	revalidateAfter := terminal.RevalidateAfter.UTC()
	return !verifiedAt.IsZero() && !reviewedAt.IsZero() && !revalidateAfter.IsZero() &&
		!effective.After(verifiedAt) && !verifiedAt.After(reviewedAt) && !reviewedAt.After(asOf) &&
		revalidateAfter.After(asOf) && revalidateAfter.After(verifiedAt) &&
		revalidateAfter.Sub(verifiedAt) <= 366*24*time.Hour
}

func (s *Server) journalRuleTransitionsForBinding(res *rpc.RulesResult, binding rulebookCacheBinding) {
	s.journalRuleTransitionsBound(res, binding, true)
}

func (s *Server) journalRuleTransitionsBound(res *rpc.RulesResult, binding rulebookCacheBinding, enforceBinding bool) {
	s.rules.rulesMu.Lock()
	prev := s.rules.lastRules
	if enforceBinding {
		cachedBinding := rulebookCacheBinding{
			scope: s.rules.lastRulesScope, connector: s.rules.lastRulesConnector, connectorEpoch: s.rules.lastRulesConnectorEpoch,
			broker: s.rules.lastRulesBroker, brokerCaptured: s.rules.lastRulesBrokerCaptured,
		}
		if !sameRulebookBinding(binding, cachedBinding) {
			prev = nil
		}
	}
	s.rules.rulesMu.Unlock()
	if res == nil || len(res.Rules) == 0 {
		return
	}
	if s.coreStore != nil {
		// Current rule state is held by the bound rulebook cache. The beta
		// transition corpus had no operational reader and grew without bound.
		return
	}
	policyFingerprint := ""
	if res.PolicyFingerprint != nil {
		policyFingerprint = res.PolicyFingerprint.Key
	}
	terminalAuthorities := acceptedRuleTransitionTerminalAuthorities(res)
	identityAuthorities := acceptedRuleTransitionIdentityAuthorities(res)
	prevStatus := map[string]string{}
	if prev != nil {
		for _, r := range prev.Rules {
			prevStatus[r.ID] = r.Status
		}
	}
	// All transition lines are buffered and land in ONE write syscall: to
	// the history-index ingester a torn multi-syscall append would be
	// indistinguishable from a crash mid-write. Line shape is unchanged
	// (json.Encoder emits each map with a trailing newline).
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	for _, r := range res.Rules {
		if was, seen := prevStatus[r.ID]; seen && was == r.Status {
			continue
		}
		entry := map[string]any{
			"version": 1, "at": res.AsOf, "rule": r.ID, "status": r.Status,
			"was": prevStatus[r.ID], "evidence": r.Evidence,
			"policy_id": res.PolicyID, "policy_version": res.PolicyVersion,
			"policy_fingerprint":   policyFingerprint,
			"terminal_authorities": terminalAuthorities,
			"identity_authorities": identityAuthorities,
		}
		if enforceBinding {
			entry["account"] = binding.scope.Account
			entry["mode"] = binding.scope.Mode
			entry["connector_epoch"] = binding.connectorEpoch
		}
		_ = enc.Encode(entry)
	}
	// rulesJournalMu is the writer-quiescence lock journal rotation
	// excludes: held across path resolve, open, write, and close so a
	// live-file swap can never interleave with an append. Line shape,
	// dedupe, and the 0o644 mode are untouched.
	s.rules.rulesJournalMu.Lock()
	path, err := defaultTradingStatePath("rules-decisions.jsonl")
	if err != nil {
		s.rules.rulesJournalMu.Unlock()
		return
	}
	if err := ensurePrivateStateDir(path); err != nil {
		s.rules.rulesJournalMu.Unlock()
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		s.rules.rulesJournalMu.Unlock()
		return
	}
	if buf.Len() > 0 {
		_, _ = f.Write(buf.Bytes())
	}
	_ = f.Close()
	s.rules.rulesJournalMu.Unlock()
}

func errText(err error) string {
	if err == nil {
		return "unavailable"
	}
	return err.Error()
}

// netExposureSide names the side rule 15 flags, from its contributors' signed
// shares of NLV; a row without one reads long, the side a buy most often adds.
func netExposureSide(r risk.RuleRow) string {
	for _, o := range r.Offenders {
		if o.Observed < 0 {
			return "short"
		}
		if o.Observed > 0 {
			return "long"
		}
	}
	return "long"
}

// draftNetExposureSide is the side an opening or adding order pushes the
// book's net exposure: a stock or call bought
// and a put sold add long, a stock or call sold and a put bought add short.
// A bill or bond never enters rule 15's measure and pushes no side. Close
// and reduce never reach here.
func draftNetExposureSide(draft rpc.OrderDraft) string {
	if ibkrlib.IsBillOrBond(draft.Contract.SecType) {
		return ""
	}
	put := strings.EqualFold(draft.Contract.SecType, "OPT") && strings.HasPrefix(strings.ToUpper(strings.TrimSpace(draft.Contract.Right)), "P")
	if strings.EqualFold(draft.Action, "BUY") != put {
		return "long"
	}
	return "short"
}

// rulebookPercentText renders a row figure for a preview sentence: "31.2%",
// "at least 31.2%" on a lower bound, "an unmeasured share" without one.
func rulebookPercentText(v *float64, lowerBound bool) string {
	if v == nil {
		return "an unmeasured share"
	}
	text := trimFloat(*v) + "%"
	if lowerBound {
		return "at least " + text
	}
	return text
}

func rulebookLevelWord(status string) string {
	if status == risk.RuleStatusAct {
		return "act level"
	}
	return "watch level"
}

// rulebookPreviewWarnings maps currently breached rules to advisory
// DataWarnings on an order preview — only when the draft would WORSEN the
// breached metric. Reduce/close intents never warn; submit eligibility is
// never touched (advisory-only, internal-docs/design/trading-rulebook.md).
func rulebookPreviewWarnings(res *rpc.RulesResult, draft rpc.OrderDraft, position rpc.OrderPositionImpact) []rpc.DataWarning {
	if res == nil || !res.Enabled {
		return nil
	}
	var out []rpc.DataWarning
	if res.Status != "ok" {
		out = append(out, rpc.DataWarning{
			Code:     "rulebook_unavailable",
			Scope:    "rulebook",
			Severity: "warning",
			Message:  "The canonical Rulebook evaluation is unavailable or incomplete for this broker scope.",
			Impact:   "Rulebook causes may be missing from this advisory preview; submit eligibility is unaffected.",
			Action:   "Resolve the reported account, portfolio, earnings, regime, or tape input gap and preview again.",
		})
	}
	if len(res.Rules) == 0 {
		return out
	}
	switch position.Effect {
	case "close", "reduce":
		return out
	}
	sym := strings.ToUpper(draft.Contract.Symbol)
	isBuy := strings.EqualFold(draft.Action, "BUY")
	isOption := strings.EqualFold(draft.Contract.SecType, "OPT")
	rows := map[string]risk.RuleRow{}
	for _, r := range res.Rules {
		rows[r.ID] = r
	}
	breached := func(id string) (risk.RuleRow, bool) {
		r, found := rows[id]
		return r, found && (r.Status == risk.RuleStatusWatch || r.Status == risk.RuleStatusAct)
	}
	offends := func(r risk.RuleRow) bool {
		for _, o := range r.Offenders {
			if strings.EqualFold(o.Symbol, sym) {
				return true
			}
		}
		return false
	}
	warn := func(r risk.RuleRow, msg string) rpc.DataWarning {
		return rpc.DataWarning{
			Code:     "rule_" + r.ID,
			Scope:    "rulebook",
			Severity: r.Status,
			Message:  msg,
			Impact:   fmt.Sprintf("Advisory rulebook cause (rule %d, as of %s); submit eligibility is unaffected.", r.Number, res.AsOf.Format(time.RFC3339)),
			Action:   "Run `canary rules` for the full checklist.",
		}
	}
	if r, ok := breached(risk.RuleSingleNameExposure); ok {
		if o, found := issuerOffenderFor(r, sym); found && !draftGainsAtWorstPrice(res, draft, o.Issuer) {
			level, part := "watch level", ""
			if o.Status == risk.RuleStatusAct {
				level = "cap"
			}
			if !strings.EqualFold(o.Symbol, sym) {
				part = " (part of " + o.Symbol + ")"
			}
			w := warn(r, fmt.Sprintf("%s%s is already at or above its rule 1 %s on worst-case loss; this order loses more at the issuer's worst price.", sym, part, level))
			if o.Status != "" {
				w.Severity = o.Status
			}
			out = append(out, w)
		}
	}
	if r, ok := breached(risk.RuleOptionLinePremium); ok && isBuy && isOption && offends(r) {
		out = append(out, warn(r, fmt.Sprintf("%s already holds an option line over the premium cap; this adds premium.", sym)))
	}
	// Rules 3 and 15 hold the orders that work against them. Rule 3 warns a buy
	// that adds option premium; rule 15 warns an opening or adding order,
	// bought or sold, that pushes the side it flags.
	if r, ok := breached(risk.RuleCashSellOnly); ok && isBuy && isOption {
		out = append(out, warn(r, fmt.Sprintf("Option premium at risk is %s of NLV, at or above the premium budget's %s %s; this option buy adds premium.",
			rulebookPercentText(r.Observed, r.ObservedIsLowerBound), rulebookPercentText(r.Threshold, false), rulebookLevelWord(r.Status))))
	}
	if r, ok := breached(risk.RuleNetExposure); ok && draftNetExposureSide(draft) == netExposureSide(r) {
		out = append(out, warn(r, fmt.Sprintf("The book is net %s %s of NLV, at or above the net-exposure %s %s; this order adds to the net %s.",
			netExposureSide(r), rulebookPercentText(r.Observed, r.ObservedIsLowerBound), rulebookPercentText(r.Threshold, false), rulebookLevelWord(r.Status), netExposureSide(r))))
	}
	if r, ok := breached(risk.RuleExtrinsicBudget); ok && isBuy && isOption {
		out = append(out, warn(r, "Portfolio extrinsic already exceeds its budget; buying options adds nightly decay."))
	}
	if r, ok := breached(risk.RuleEarningsSizeFreeze); ok && offends(r) {
		out = append(out, warn(r, fmt.Sprintf("%s is oversized inside its pre-earnings freeze window; adding is the opposite of at-size.", sym)))
	}
	if r, ok := breached(risk.RuleEarningsPremiumFreeze); ok && isBuy && isOption && offends(r) {
		out = append(out, warn(r, fmt.Sprintf("%s carries option premium at risk inside the pre-earnings window or without a current earnings date; this buy adds premium into the print.", sym)))
	}
	// Averaging down is the one behavior that resets rule 13's loss fence —
	// warn when the drafted option leg matches a line already past it. Rule
	// 14 (fx_exposure) deliberately has no preview cause: at structurally
	// high non-base exposure it would fire on every ordinary order, and a
	// warning with a 100% base rate trains the operator to ignore rule_*
	// causes entirely.
	if r, ok := breached(risk.RuleExitDiscipline); ok && isBuy && isOption {
		draftDesc := fmt.Sprintf("%s %s %s %s", sym,
			strings.ReplaceAll(draft.Contract.Expiry, "-", ""), strings.ToUpper(draft.Contract.Right), trimFloat(draft.Contract.Strike))
		for _, o := range r.Offenders {
			if strings.EqualFold(o.Leg, draftDesc) {
				out = append(out, warn(r, fmt.Sprintf("%s is already past the exit-discipline loss fence; averaging down resets the basis and hides the loss.", draftDesc)))
				break
			}
		}
	}
	// Rule 19 reads downward (amendment 19): while margin headroom is at
	// watch or act, every buy warns, because a buy consumes margin, and so
	// does a sale that opens or adds to a short stock or option position
	// (R4). A sale that closes or reduces returned above.
	if r, ok := breached(risk.RuleMarginHeadroom); ok {
		consumes := ""
		switch {
		case isBuy:
			consumes = "a buy consumes margin"
		case draftSellsShortOnMargin(draft, position):
			consumes = "a sale that opens or adds to a short position consumes margin"
		}
		if consumes != "" {
			out = append(out, warn(r, fmt.Sprintf("Excess liquidity is %s of NLV, below the margin-headroom %s %s; %s, so this order shrinks the headroom further.",
				rulebookPercentText(r.Observed, false), rulebookPercentText(r.Threshold, false), rulebookLevelWord(r.Status), consumes)))
		}
	}
	return out
}

// draftSellsShortOnMargin reports whether a SELL opens or increases a short
// stock or option position, on the preview's own position-effect
// classification: open_short, flip (through zero to short) or increase (a
// larger short). A close or reduce, an unclassified effect and any other
// security type do not count.
func draftSellsShortOnMargin(draft rpc.OrderDraft, position rpc.OrderPositionImpact) bool {
	if !strings.EqualFold(draft.Action, rpc.OrderActionSell) ||
		!(isStockLikeRiskSecType(draft.Contract.SecType) || strings.EqualFold(draft.Contract.SecType, "OPT")) {
		return false
	}
	switch position.Effect {
	case rpc.OrderPositionEffectOpenShort, rpc.OrderPositionEffectFlip, rpc.OrderPositionEffectIncrease:
		return true
	default:
		return false
	}
}
