// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/rulefacts"
	"github.com/osauer/canary/v5/internal/daemon/ruleresult"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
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
	scope          stateio.BrokerScope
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

// sameRulebookBinding reports whether two evaluations rest on the same broker
// evidence. Without a ready session there is none, and that is one state
// however it arises: each failed reconnect makes a new connector and epoch, and
// a result judged without a broker is as good after the attempt as before it.
func sameRulebookBinding(a, b rulebookCacheBinding) bool {
	if !sameBrokerScope(a.scope, b.scope) || a.brokerCaptured != b.brokerCaptured {
		return false
	}
	return !a.brokerCaptured || a.connector == b.connector && a.connectorEpoch == b.connectorEpoch && a.broker == b.broker
}

// sameRulebookBook is sameRulebookBinding without the order frames. No rule
// reads an order, so a frame about one takes nothing from a verdict: it says
// only that a newer judgement could be had.
func sameRulebookBook(a, b rulebookCacheBinding) bool {
	a.broker.OrderLifecycleGeneration = b.broker.OrderLifecycleGeneration
	return sameRulebookBinding(a, b)
}

func (s *Server) cachedRulebookResult(binding rulebookCacheBinding, maxAge time.Duration, now time.Time) (*rpc.RulesResult, bool) {
	return s.cachedRulebookResultWhere(sameRulebookBinding, binding, maxAge, now)
}

// cachedRulebookResultWhere serves the last result while it is young enough,
// judged under the policy in force, and on evidence that same holds equal to
// binding's.
func (s *Server) cachedRulebookResultWhere(same func(a, b rulebookCacheBinding) bool, binding rulebookCacheBinding, maxAge time.Duration, now time.Time) (*rpc.RulesResult, bool) {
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
	if cached == nil || at.IsZero() || at.After(now) || now.Sub(at.UTC()) > maxAge || !same(binding, cachedBinding) {
		return nil, false
	}
	// A verdict computed under a superseded policy is not served: the owner's
	// edit takes effect on the next read, not after the cache ages out.
	if cached.PolicyFingerprint == nil || cached.PolicyFingerprint.Key != s.rulebookPolicy().FingerprintKey() {
		return nil, false
	}
	return ruleresult.Clone(cached), true
}

// cacheRulebookResultStable publishes after the caller has either validated
// an unbound/unavailable result or checked the exact Connector evidence
// (withCheckedBrokerEvidence). The cached result keeps the binding it was
// judged on and is served only while that binding is current, so a result
// whose evidence moved during the commit is never served. It must not call
// currentRulebookBinding under a Connector evidence barrier, which would
// recursively acquire its read side.
func (s *Server) cacheRulebookResultStable(result *rpc.RulesResult, binding rulebookCacheBinding, cachedAt time.Time) bool {
	copyResult := ruleresult.Clone(result)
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

// expireResult makes the cached result ineligible for every read and
// immediately due for replacement, and returns the refresh loop's wake. The
// result stays as the transition journal's baseline.
func (r *rulesRuntime) expireResult() chan<- struct{} {
	r.rulesMu.Lock()
	defer r.rulesMu.Unlock()
	r.lastRulesAt = time.Time{}
	return r.refreshWakeLocked()
}

// refreshWakeLocked is the refresh loop's wake, made on first use. The caller
// holds rulesMu.
func (r *rulesRuntime) refreshWakeLocked() chan struct{} {
	if r.rulesRefreshWake == nil {
		r.rulesRefreshWake = make(chan struct{}, 1)
	}
	return r.rulesRefreshWake
}

func (s *Server) rulebookRefreshWakeChannel() <-chan struct{} {
	s.rules.rulesMu.Lock()
	defer s.rules.rulesMu.Unlock()
	return s.rules.refreshWakeLocked()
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
	if !binding.brokerCaptured {
		// A real unbound evaluation is necessarily degraded because neither
		// account nor portfolio authority is available. Preserve that useful
		// diagnostic and the test seam, but make the candidate copy explicitly
		// uncovered so an injected/current-looking result can never recover.
		shadowResult := ruleresult.Clone(result)
		if shadowResult.Status == "ok" {
			shadowResult.Status = "degraded"
		}
		return commit(shadowResult) == nil
	}
	committed, err := s.withCheckedBrokerEvidence(daemonBrokerEvidenceBinding{
		scope: binding.scope, connector: binding.connector, connectorEpoch: binding.connectorEpoch, broker: binding.broker,
	}, func() error { return commit(result) })
	if !committed || err != nil {
		return false
	}
	s.engines.tradeProposals.kickIfBudgetHeld()
	return true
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
			ruleresult.OnlySymbol(cached, strings.ToUpper(strings.TrimSpace(params.Symbol)))
		}
		return cached, nil
	}
	res := s.canonicalRulebookResult(ctx, binding)
	if params.Symbol != "" {
		ruleresult.OnlySymbol(res, strings.ToUpper(strings.TrimSpace(params.Symbol)))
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
	return ruleresult.Clone(result)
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
		health = append(health, rpc.SourceHealth{Source: "account", Status: "unavailable", Notes: []string{wording.ErrorText(acctErr)}})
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
			if baseCurrency, ok := rulefacts.BaseCurrency(acct.BaseCurrency); ok {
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
		health = append(health, rpc.SourceHealth{Source: "positions", Status: "unavailable", Notes: []string{wording.ErrorText(posErr)}})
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
		in.NonBaseNLVBase, in.NonBaseCurrencies = rulefacts.NonBaseExposure(acct, corr)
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
		in.Names = rulefacts.Names(pos, pol, in.BaseCurrency)
		s.attachRulebookLiquidity(ctx, in.Names, pos, now, allowMaintenance)
		dates, infos := s.assembleEarnings(ctx, in.Names, pol, cal, now, allowMaintenance)
		in.Earnings = dates
		in.Names = rulefacts.EconomicNames(in.Names, dates)
		res.Earnings = infos
		earningsHealth, degraded := earnings.BookHealth(infos, now)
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
	health = append(health, rulefacts.TapeHealth(includeTape, in.SessionOpen, in.Positions.Healthy, in.SPYDayChangePct, now))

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
	if !in.Positions.Healthy || !in.Account.Healthy || earningsDegraded || rulefacts.Degraded(health) {
		res.Status = "degraded"
	}
	// The envelope is the completion boundary for the assembled inputs. Some
	// components (notably the positions read model) stamp their own receipt
	// after evaluation starts; retaining the start time here makes valid
	// same-call evidence appear to come from the future to strict consumers.
	res.AsOf = time.Now().UTC()
	return res
}

func rulebookAccountSourceHealth(scope stateio.BrokerScope, account *rpc.AccountResult, authority accountSummaryAuthority, dailyPnLDue bool, completedAt time.Time) (risk.SourceState, rpc.SourceHealth) {
	health := rpc.SourceHealth{Source: "account"}
	if account == nil || !brokerScopeConcrete(scope) || !stateio.BrokerScopeAccountConcrete(account.AccountID) ||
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
	if _, ok := rulefacts.BaseCurrency(account.BaseCurrency); !authority.BaseCurrencyAvailable || !ok {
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

func rulebookPortfolioSourceHealth(scope stateio.BrokerScope, receipt ibkrlib.PortfolioStreamHealth, now time.Time) (risk.SourceState, rpc.SourceHealth) {
	evidenceAt := portfolioStreamEvidenceAsOf(receipt)
	health := rpc.SourceHealth{
		Source: "positions", AsOf: evidenceAt,
		MaxAgeSeconds: int64(portfolioStreamReceiptMaxAge / time.Second),
	}
	if !evidenceAt.IsZero() && !evidenceAt.After(now.UTC()) {
		health.AgeSeconds = int64(now.UTC().Sub(evidenceAt) / time.Second)
	}
	switch classifyPortfolioStreamHealth(scope, receipt, now) {
	case alertshadow.OrderIntegrityHealthCurrent:
		health.Status = rpc.SourceStatusOK
		return risk.SourceState{Healthy: true}, health
	case alertshadow.OrderIntegrityHealthStale:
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

// assembleEarnings merges manual overrides with the cache, applies reviewed
// exact-contract terminal evidence, kicks the async refresher for gaps, and
// computes ET session distances. Overrides remain authoritative over ordinary
// provider dates, but they cannot silently overrule a terminal classification:
// a date on the same exact cancelled contract is an explicit conflict. An
// override whose date has passed is set aside and disclosed instead.
func (s *Server) assembleEarnings(ctx context.Context, names []risk.NameInput, pol risk.RulebookPolicy, cal *marketcal.Calendar, now time.Time, allowRefresh bool) (map[string]risk.EarningsInput, []rpc.EarningsInfo) {
	loc := marketcal.NewYork()
	overrides := s.rulebookEarningsOverrides()
	bySymbol := make(map[string]risk.EarningsInput, len(names))
	infos := make([]rpc.EarningsInfo, 0, len(names))
	var toFetch []earnings.RefreshTarget
	withWindow, wantWindow := 0, 0
	for _, n := range names {
		sym := strings.ToUpper(n.Symbol)
		info := rpc.EarningsInfo{Symbol: sym, Source: "unknown", Reason: "not_observed"}
		override, hasOverride := risk.EarningsInput{}, false
		if raw, ok := overrides[sym]; ok {
			override, hasOverride = earnings.ParseOverride(raw, loc)
			if hasOverride && earnings.OverrideElapsed(override.Date, now.In(loc)) {
				// A pin whose date has passed is a print that happened, not
				// the next date. The name resolves from the providers as if
				// no override were set, and the info discloses the elapsed
				// pin so the owner sets the next date or clears it.
				info.OverrideElapsed = override.Date.Format(time.DateOnly)
				hasOverride = false
			}
		}
		view, observed := earnings.ResolutionView{}, false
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
				info.Reason = earnings.TerminalReasonSourceConflict
			default:
				info.Source = "verified_terminal"
				info.Status = rpc.EarningsStatusTerminalNonReporting
				info.Reason = terminal.Reason
				bySymbol[sym] = risk.EarningsInput{
					TerminalNonReporting: true,
					Source:               "verified_terminal",
					Reason:               terminal.Reason,
				}
				infos = append(infos, info)
				continue
			}
			bySymbol[sym] = risk.EarningsInput{Source: "verified_terminal", Reason: info.Reason}
			toFetch = append(toFetch, earnings.RefreshTarget{Symbol: sym, ConID: n.StockConID, SecType: n.StockSecType})
			infos = append(infos, info)
			continue
		}

		if hasOverride && observed && view.Identity != nil && view.Identity.NotApplicable {
			info.Source = "broker_identity"
			info.Status = rpc.EarningsStatusConflictingSources
			info.Reason = earnings.ReasonConflicting
			bySymbol[sym] = risk.EarningsInput{Source: "broker_identity", Reason: earnings.ReasonConflicting}
			toFetch = append(toFetch, earnings.RefreshTarget{Symbol: sym, ConID: n.StockConID, SecType: n.StockSecType})
			infos = append(infos, info)
			continue
		}

		if hasOverride {
			override.Source = "override"
			override.Reason = "override"
			override.SessionsUntil = earnings.SessionsUntil(cal, now.In(loc), override.Date)
			bySymbol[sym] = override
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
		secType, nonIssuer := rulefacts.IndexSecurityType(sym)
		if !nonIssuer {
			secType, nonIssuer = earnings.NonIssuerSecurityType(n.UnderlyingSecType)
		}
		// A security type with no issuer cannot have an issuer earnings date, so
		// no provider is asked and no absence is held against the source. An
		// operator override still wins: it is handled above.
		if nonIssuer {
			bySymbol[sym] = risk.EarningsInput{NonIssuerSecurity: true, Source: "security_type",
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
				bySymbol[sym] = risk.EarningsInput{NotApplicable: true, Source: "broker_identity", Reason: earnings.ReasonBrokerNonIssuer}
				info.Source = "broker_identity"
			} else if view.Status == rpc.EarningsStatusDate {
				entry := view.Entry
				if d, err := time.ParseInLocation("2006-01-02", entry.Date, loc); err == nil {
					e := risk.EarningsInput{Known: true, Date: d, TimeOfDay: entry.TimeOfDay,
						Estimated: entry.Estimated, Stale: view.Stale, Source: "fetched", Reason: view.Reason,
						SessionsUntil: earnings.SessionsUntil(cal, now.In(loc), d)}
					bySymbol[sym] = e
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
				e := risk.EarningsInput{Known: false, Source: "fetched", Reason: earnings.ReasonReported}
				if d, err := time.ParseInLocation(time.DateOnly, view.ReportedOn, loc); err == nil {
					e.ReportedOn = d
				}
				bySymbol[sym] = e
				info.Source = "fetched"
				info.ReportedOn = view.ReportedOn
			} else {
				bySymbol[sym] = risk.EarningsInput{Known: false, Source: "fetched", Reason: nonEmptyString(view.Reason, view.Status)}
				if view.Status == rpc.EarningsStatusNoDatePublished || view.Status == rpc.EarningsStatusUnsupportedSecurity {
					info.Source = "fetched"
				}
			}
		}
		if _, ok := bySymbol[sym]; !ok {
			bySymbol[sym] = risk.EarningsInput{Known: false, Source: "unknown", Reason: info.Reason}
		}
		if len(n.Legs) > 0 && s.earningsState.earnings != nil {
			// The proof the view above leaves out for a name with options: rule 1
			// credits a hedge of an ETF, which has no earnings to outlive. A
			// provider date beside the proof is a conflict and proves nothing.
			if held, ok := s.earningsState.earnings.ResolutionForIdentity(sym, n.StockConID, n.StockSecType); ok && held.Status == rpc.EarningsStatusNotApplicable {
				e := bySymbol[sym]
				e.HeldStockNonIssuer = true
				bySymbol[sym] = e
			}
		}
		if s.earningsState.releases != nil && n.USListed && view.WantsExpected() {
			wantWindow++
			e := bySymbol[sym]
			e.Expected, info.Expected, info.ExpectedGap = s.expectedEarnings(sym, view.ReportedOn, cal, now.In(loc))
			bySymbol[sym] = e
			if e.Expected != nil {
				withWindow++
			}
		}
		// Aggregate freshness and provider retry readiness are different
		// clocks. Always hand non-override names to the cache;
		// kickRefreshTargets cheaply filters them by each provider's durable
		// NextAttempt.
		toFetch = append(toFetch, earnings.RefreshTarget{Symbol: sym, ConID: n.StockConID, SecType: n.StockSecType})
		infos = append(infos, info)
	}
	// Each row carries the rules' own window verdict on its date.
	for i := range infos {
		e := bySymbol[infos[i].Symbol]
		if infos[i].Date != "" && e.SessionsUntil != nil {
			infos[i].SessionsUntil = new(*e.SessionsUntil)
		}
		infos[i].Window = risk.EarningsWindow(e, pol.EarningsFreezeSessions)
	}
	// Async, bounded, off the snapshot path — this call returns immediately.
	if allowRefresh && s.earningsState.earnings != nil {
		s.earningsState.earnings.KickRefreshTargets(context.WithoutCancel(ctx), toFetch)
	}
	if allowRefresh && s.earningsState.releases != nil {
		s.earningsState.releases.NoteBook(withWindow, wantWindow)
		if wantWindow > 0 {
			s.earningsState.releases.Kick(ctx)
		}
	}
	return bySymbol, infos
}

// expectedEarnings is a US-listed name's window from the published list of
// past releases, for the rules and for the row that shows it. reportedOn is
// the last published date that has passed: once it falls inside the window
// that quarter has reported, and the list has yet to receive the filing.
func (s *Server) expectedEarnings(sym, reportedOn string, cal *marketcal.Calendar, today time.Time) (*risk.ExpectedEarnings, *rpc.EarningsExpected, string) {
	window, gap := s.earningsState.releases.Expected(sym, earnings.EquitySession(cal))
	if gap != "" {
		return nil, nil, string(gap)
	}
	from, to := window.Opens.Format(time.DateOnly), window.Ends.Format(time.DateOnly)
	if reportedOn >= from {
		return nil, nil, ""
	}
	eastern := func(day time.Time) time.Time {
		return time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, today.Location())
	}
	day := today.Format(time.DateOnly)
	x := &risk.ExpectedEarnings{Around: eastern(window.Estimate), From: eastern(window.Opens), To: eastern(window.Ends),
		Overdue: window.FilingsThrough > to, Irregular: window.Irregular}
	if day >= from {
		x.SessionsUntilOpen = new(0)
	} else {
		x.SessionsUntilOpen = earnings.SessionsUntil(cal, today, x.From)
	}
	return x, &rpc.EarningsExpected{Date: window.Estimate.Format(time.DateOnly), From: from, To: to, Open: day >= from,
		Overdue: x.Overdue, Irregular: x.Irregular, Source: rpc.EarningsExpectedSourceSECFilings, FilingsThrough: window.FilingsThrough}, ""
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
	terminalAuthorities := earnings.TerminalAuthorities(res)
	identityAuthorities := earnings.IdentityAuthorities(res)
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
	path, err := stateio.DefaultTradingStatePath("rules-decisions.jsonl")
	if err != nil {
		s.rules.rulesJournalMu.Unlock()
		return
	}
	if err := stateio.EnsurePrivateStateDir(path); err != nil {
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
