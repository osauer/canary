// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const opportunityRefreshRetryBase = 30 * time.Second

// opportunityRefreshBackoffCap bounds sustained-failure retries independently
// of the 2m refresh cadence, mirroring proposalRefreshBackoffCap. Before this
// cap the Run loop retried (and warned) every 2m for the whole outage — a
// multi-hour gateway-down stretch logged ~30 "refresh blocked" WARN/hour
// (observed 652 over one weekend day) while the proposals engine, already
// capped at 15m, logged ~4/hour for the identical outage. Capping the retry at
// 15m thins the trail to match with no lost signal: the onset warn, the
// per-cap heartbeat, the recovery info line, and the status "degraded" row all
// remain, and recovery is kick-driven (postConnectSetup kicks both engines), so
// the wider cap adds no recovery lag.
const opportunityRefreshBackoffCap = 15 * time.Minute

type opportunityEngine struct {
	server  *Server
	store   *proposallog.Opportunities
	cadence time.Duration
	now     func() time.Time

	mu                  sync.Mutex
	snapshot            rpc.OpportunitySnapshot
	lastPersisted       bool
	lastPersistedDigest [sha256.Size]byte
	lastPersistedStore  *proposallog.Opportunities
	ignored             map[string]struct{}

	refreshFailStreak int
	refreshFailSince  time.Time
	refreshFailCodes  []string
	// refreshFailWarned records that the streak was warned, so its end is
	// warned too and the warn-level log shows both ends.
	refreshFailWarned bool

	kickOnce sync.Once
	kick     chan struct{}
}

// opportunityRefreshHealth is the engine's refresh-streak view for the
// status.health opportunities subsystem row, mirroring
// proposalRefreshHealth.
type opportunityRefreshHealth struct {
	Streak     int
	Since      time.Time
	Codes      []string
	ServedAsOf time.Time
}

func (s *Server) installOpportunityEngine() {
	e := &opportunityEngine{
		server:  s,
		store:   proposallog.NewOpportunities(time.Now),
		cadence: s.cfg.Opportunities.WithDefaults().RefreshCadenceDuration(),
		now:     s.now,
		ignored: map[string]struct{}{},
	}
	s.engines.opportunities = e
}

func (e *opportunityEngine) Run(ctx context.Context) {
	if e == nil {
		return
	}
	e.Kick()
	timer := time.NewTimer(0)
	if !timer.Stop() {
		<-timer.C
	}
	defer timer.Stop()
	next := e.cadence
	if next <= 0 {
		next = config.Opportunities{}.WithDefaults().RefreshCadenceDuration()
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-e.kickCh():
		case <-timer.C:
		}
		// Refresh records the outcome itself (noteRefreshOutcome); a second
		// call here would double-count the failure streak, halving the
		// warn threshold and inflating the "blocked N consecutive times"
		// status trail.
		snap, err := e.Refresh(ctx, false)
		wait := next
		if err != nil || opportunityRefreshTransient(snap) {
			wait = refreshBackoff(next, opportunityRefreshRetryBase, opportunityRefreshBackoffCap, e.RefreshHealth().Streak)
		}
		timer.Reset(wait)
	}
}

func (e *opportunityEngine) Kick() {
	if e == nil {
		return
	}
	select {
	case e.kickCh() <- struct{}{}:
	default:
	}
}

func (e *opportunityEngine) kickCh() chan struct{} {
	e.kickOnce.Do(func() {
		e.kick = make(chan struct{}, 1)
	})
	return e.kick
}

func (e *opportunityEngine) Snapshot(show bool) rpc.OpportunitySnapshot {
	if e == nil {
		return proposallog.EmptyOpportunities(time.Now().UTC())
	}
	e.mu.Lock()
	snap := cloneOpportunitySnapshot(e.snapshot)
	e.mu.Unlock()
	if snap.Kind == "" {
		snap = proposallog.EmptyOpportunities(e.clock())
	}
	if show {
		e.appendShownEvents(snap)
	}
	return snap
}

func (e *opportunityEngine) Refresh(ctx context.Context, show bool) (rpc.OpportunitySnapshot, error) {
	if e == nil {
		return proposallog.EmptyOpportunities(time.Now().UTC()), nil
	}
	snap, err := e.refresh(ctx, show)
	e.noteRefreshOutcome(snap, err)
	return snap, err
}

// RefreshHealth reports the current transient-failure streak and the as_of
// of the snapshot being served. Zero streak means the last refresh
// installed cleanly.
func (e *opportunityEngine) RefreshHealth() opportunityRefreshHealth {
	if e == nil {
		return opportunityRefreshHealth{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return opportunityRefreshHealth{
		Streak:     e.refreshFailStreak,
		Since:      e.refreshFailSince,
		Codes:      append([]string(nil), e.refreshFailCodes...),
		ServedAsOf: e.snapshot.AsOf,
	}
}

// noteRefreshOutcome advances the transient-failure streak after every
// refresh, regardless of caller, and emits the throttled log trail.
// Transient failures preserve the last-good snapshot and return err == nil
// — the blocker codes are the only signal — so this is where a stalled
// panel becomes diagnosable. Quiet below proposalRefreshWarnStreak, then
// one warn per failed attempt: Run's backoff (refreshBackoff) paces those at
// 30s/1m/2m/… doubling up to opportunityRefreshBackoffCap, so a persistent
// outage logs once per escalation and then once per cap (15m), not once per
// poll. A failure whose only blocker is account_unavailable during a known
// gateway outage logs at debug through logGatewayDependency instead of warning.
// One line closes the streak when a refresh finally lands, at warn when the
// streak warned. Shares
// refreshBackoff with the proposals engine so both broker-state feeds diagnose
// the same way.
func (e *opportunityEngine) noteRefreshOutcome(snap rpc.OpportunitySnapshot, err error) {
	if e == nil {
		return
	}
	noteEngineRefreshOutcome("opportunities", &e.mu, e.server, &e.refreshFailStreak, &e.refreshFailSince, &e.refreshFailCodes, &e.refreshFailWarned, err != nil || opportunityRefreshTransient(snap), snap.AsOf, e.clock(), snap.Blockers, err)
}

// opportunityRefreshTransient reports whether the installed snapshot is
// blocked on a condition the next broker heartbeat can clear (connection
// not yet up, session identity not yet concrete, session switch still
// settling). Refresh failures that preserve a last-good snapshot return
// err == nil but still carry these blocker codes, so the codes are the
// signal, not the returned error. Deliberately excludes
// opportunities_disabled and policy drift/error blockers: those are
// operator-owned states, not outages, and must not count as refresh
// failures.
func opportunityRefreshTransient(snap rpc.OpportunitySnapshot) bool {
	for _, b := range snap.Blockers {
		switch b.Code {
		case "opportunity_scope_unavailable", "opportunity_scope_mismatch", "account_unavailable", "positions_unavailable", "positions_pending":
			return true
		}
	}
	return false
}

func (e *opportunityEngine) refresh(ctx context.Context, show bool) (rpc.OpportunitySnapshot, error) {
	now := e.clock()
	cfg := e.server.cfg.Opportunities.WithDefaults()
	status := e.server.opportunityStatus()
	if !cfg.EnabledResolved() {
		snap := proposallog.EmptyOpportunities(now)
		snap.Status = status
		snap.PolicyStatus = status.Policy
		snap.Trading = status.Trading
		snap.Blockers = []rpc.TradingBlocker{{Code: "opportunities_disabled", Message: "opportunities are disabled by config"}}
		if err := e.installSnapshot(snap, show); err != nil {
			return e.Snapshot(false), err
		}
		return snap, nil
	}
	policy, policyStatus := e.server.policies.opportunityPolicies.Active()
	policyBroken := policyStatus.Status == rpc.OpportunityPolicyStatusDrift || policyStatus.Status == rpc.OpportunityPolicyStatusError
	if policyBroken {
		// A drifted or unreadable file never blocks reads: the list is still
		// computed under the policy in force. Exercise is not an exit or a
		// trim, so its preview and submit stay blocked by the policy blockers
		// attached to the snapshot below.
		if err := e.appendEvent(proposallog.OpportunityEvent{At: now, Type: "policy-" + policyStatus.Status, PolicyID: policyStatus.PolicyID, PolicyVersion: policyStatus.PolicyVersion, PolicyFingerprint: policyStatus.Fingerprint, Message: policyStatus.Message}); err != nil && e.server != nil && e.server.logger != nil {
			e.server.logger.Warnf("opportunity policy %s event not journaled: %v", policyStatus.Status, err)
		}
	}
	scope := e.currentScope()
	if !brokerScopeConcrete(scope) {
		snap := proposallog.EmptyOpportunities(now)
		snap.Status = status
		snap.PolicyStatus = policyStatus
		snap.Trading = status.Trading
		snap.Blockers = []rpc.TradingBlocker{opportunityScopeUnscopedBlocker(scope)}
		if err := e.installSnapshot(snap, show); err != nil {
			return e.Snapshot(false), err
		}
		return snap, nil
	}
	acct, err := e.server.handleAccountSummary(ctx)
	if err != nil {
		blockers := []rpc.TradingBlocker{{Code: "account_unavailable", Message: err.Error()}}
		return e.failRefresh(scope, now, status, policyStatus, blockers, show, err)
	}
	// Captured before the positions are read, so a reconnect in between leaves
	// a session no write is bound to. Without one the preview is refused.
	session, _ := e.server.captureOrderPreviewBrokerAuthority()
	var portfolioHealth ibkrlib.PortfolioStreamHealth
	pos, err := e.server.handlePositionsListCaptured(ctx, &rpc.Request{}, &portfolioHealth)
	if err != nil {
		blockers := []rpc.TradingBlocker{{Code: "positions_unavailable", Message: err.Error()}}
		return e.failRefresh(scope, now, status, policyStatus, blockers, show, err)
	}
	pos = e.server.analysisPositions(pos, now)
	if proposalPositionsUnprimed(pos, acct, portfolioHealth) {
		blockers := []rpc.TradingBlocker{{Code: "positions_pending", Message: "portfolio stream not yet primed; an empty position list needs a completed account-scoped receipt and no contradicting account summary"}}
		return e.failRefresh(scope, now, status, policyStatus, blockers, show, nil)
	}
	accountFP := rpc.BuildAccountFingerprint(acct)
	positionsFP := rpc.BuildPositionsFingerprint(pos, acct.NetLiquidation)
	sources := rpc.OpportunitySourceFingerprints{Account: &accountFP, Positions: &positionsFP}
	pos = e.withExerciseQuotes(ctx, policy, policyStatus, pos, now)
	opportunities := e.generate(policy, policyStatus, pos, sources, scope, now)
	for i := range opportunities {
		opportunities[i].BrokerSession = session.tokenSession()
		opportunities[i].PortfolioGeneration = portfolioHealth.ProjectionGeneration
		opportunities[i].PortfolioAccount = portfolioHealth.Account
		applyExerciseFundingPreflight(&opportunities[i], acct)
	}
	slices.SortStableFunc(opportunities, func(a, b rpc.Opportunity) int {
		if a.Score > b.Score {
			return -1
		}
		if a.Score < b.Score {
			return 1
		}
		return strings.Compare(a.Key, b.Key)
	})
	e.mu.Lock()
	previous := e.snapshot
	e.mu.Unlock()
	revision, effectiveRevision := opportunityPolicyRevision(previous, policyStatus, sources, scope, opportunities)
	for i := range opportunities {
		opportunities[i].Rank = i + 1
		opportunities[i].Revision = revision
	}
	snap := rpc.OpportunitySnapshot{
		Kind:                       rpc.OpportunitySnapshotKind,
		SchemaVersion:              rpc.OpportunitySnapshotSchemaVersion,
		AsOf:                       now,
		Revision:                   revision,
		EffectiveRevision:          effectiveRevision,
		AccountID:                  scope.Account,
		AccountMode:                scope.Mode,
		Broker:                     scope.BrokerField(),
		PolicyID:                   policy.PolicyID,
		PolicyVersion:              policy.PolicyVersion,
		PolicyFingerprint:          policyStatus.Fingerprint,
		EffectivePolicyFingerprint: policyStatus.EffectiveFingerprint,
		PolicyStatus:               policyStatus,
		Status:                     status,
		Trading:                    status.Trading,
		SourceFingerprints:         sources,
		Opportunities:              opportunities,
		Counts:                     opportunityCounts(opportunities),
	}
	if policyBroken {
		snap.Blockers = append([]rpc.TradingBlocker(nil), policyStatus.Blockers...)
	}
	return e.installScoped(snap, scope, show)
}

func (e *opportunityEngine) installScoped(snap rpc.OpportunitySnapshot, scope stateio.BrokerScope, show bool) (rpc.OpportunitySnapshot, error) {
	if current := e.currentScope(); !sameBrokerScope(current, scope) {
		shell := proposallog.EmptyOpportunities(snap.AsOf)
		shell.Status = snap.Status
		shell.PolicyStatus = snap.PolicyStatus
		shell.Trading = snap.Trading
		shell.Blockers = opportunityScopeBlockers(scope.BrokerField(), scope.Account, scope.Mode, current)
		if err := e.installSnapshot(shell, show); err != nil {
			return e.Snapshot(false), err
		}
		return shell, nil
	}
	if err := e.installSnapshot(snap, show); err != nil {
		return e.Snapshot(false), err
	}
	return snap, nil
}

// withExerciseQuotes gives the held options an exercise could be worth more
// than selling an exact quote of their own contract, read now on the broker
// session. The positions carry no option bid, and the exercise rule compares
// with nothing older or keyed by symbol. An option whose exercise fails the
// policy even against a bid of zero is not asked for, and none is while the
// policy requires an open options session and there is none.
func (e *opportunityEngine) withExerciseQuotes(ctx context.Context, policy policyfiles.Opportunity, status rpc.OpportunityPolicyStatus, pos *rpc.PositionsResult, now time.Time) *rpc.PositionsResult {
	bucket := policy.Buckets.OptionExercise
	if pos == nil || !bucket.Enabled || e.server == nil || e.server.engines.tradeProposals == nil || bucket.RequireRTH && !marketcal.USOptionsOpen(now) {
		return pos
	}
	stocks := exerciseStocks(pos)
	out := *pos
	out.Options = slices.Clone(pos.Options)
	var asked []int
	for i, row := range out.Options {
		row.OptionBid = new(0.0)
		if _, ok := optionexit.ExerciseOpportunity(policy, status, row, stocks[strings.ToUpper(strings.TrimSpace(row.Symbol))], rpc.OpportunitySourceFingerprints{}, now); ok {
			asked = append(asked, i)
		}
	}
	ibkrpoll.RunBounded(asked, exerciseQuoteWorkers, func(i int) {
		out.Options[i], _ = e.server.engines.tradeProposals.optionExitExactQuote(ctx, out.Options[i])
	})
	return &out
}

// exerciseQuoteWorkers bounds the option quotes one refresh reads at a time.
const exerciseQuoteWorkers = 4

// exerciseStocks are the held shares an exercise delivers or adds to, by symbol.
func exerciseStocks(pos *rpc.PositionsResult) map[string]rpc.PositionView {
	stocks := map[string]rpc.PositionView{}
	for _, row := range pos.Stocks {
		if positionCanAnchorUnderlyingGroup(row) {
			stocks[strings.ToUpper(strings.TrimSpace(row.Symbol))] = row
		}
	}
	return stocks
}

func (e *opportunityEngine) generate(policy policyfiles.Opportunity, status rpc.OpportunityPolicyStatus, pos *rpc.PositionsResult, sources rpc.OpportunitySourceFingerprints, scope stateio.BrokerScope, now time.Time) []rpc.Opportunity {
	if pos == nil || !policy.Buckets.OptionExercise.Enabled {
		return nil
	}
	stocks := exerciseStocks(pos)
	coverage := optionexit.CoverageByUnderlying(pos.ProtectionCoverage)
	var out []rpc.Opportunity
	for _, row := range pos.Options {
		symbol := strings.ToUpper(strings.TrimSpace(row.Symbol))
		opp, ok := optionexit.ExerciseOpportunity(policy, status, row, stocks[symbol], sources, now, coverage[symbol])
		if !ok {
			continue
		}
		// Exercising a long option held against a sold one leaves the sold
		// option uncovered: it is listed, held, with the strategy route.
		if b := optionexit.SoldAgainstBlocker(pos, row); b != nil {
			opp.Blockers = appendTradingBlockerOnce(opp.Blockers, *b)
			opp.State = rpc.OpportunityStateBlocked
			opp.Reason = "held: this option is one leg of a multi-leg position"
		}
		if e.isIgnored(scope, opp.Key) {
			continue
		}
		out = append(out, opp)
	}
	return out
}

// applyExerciseFundingPreflight adds current account funding evidence to call
// exercises that buy stock to close or reduce a short. Puts deliver existing
// long shares and therefore do not consume strike cash. This is a local,
// account-scoped preflight; IBKR remains authoritative for final acceptance.
func applyExerciseFundingPreflight(opp *rpc.Opportunity, account *rpc.AccountResult) {
	if opp == nil || !strings.EqualFold(opp.Contract.Right, "C") ||
		(opp.PositionEffect != rpc.ExercisePositionEffectClose && opp.PositionEffect != rpc.ExercisePositionEffectReduce) {
		return
	}
	add := func(code, message, action string) {
		opp.Blockers = appendTradingBlockerOnce(opp.Blockers, rpc.TradingBlocker{Code: code, Message: message, Action: action})
		opp.State = rpc.OpportunityStateBlocked
	}
	multiplier := max(opp.Contract.Multiplier, 1)
	required := opp.Contract.Strike * float64(opp.Quantity) * float64(multiplier)
	opp.RequiredCash = required
	opp.RequiredCashCurrency = nonEmptyString(opp.Contract.Currency, "USD")
	if account == nil || account.Authority == nil || account.Authority.Availability != rpc.AccountDataAvailable ||
		account.Authority.Freshness != rpc.AccountDataFreshnessCurrent || account.Authority.Fields == nil ||
		!account.Authority.Fields.AvailableFunds || !account.Authority.Fields.BaseCurrency {
		add("exercise_funding_preflight_unavailable", "fresh account funding evidence is unavailable for this call exercise", "Refresh the account and opportunity snapshot before previewing exercise.")
		return
	}
	if !strings.EqualFold(strings.TrimSpace(account.BaseCurrency), strings.TrimSpace(opp.RequiredCashCurrency)) {
		add("exercise_funding_currency_unresolved", "exercise cash requirement is not in the account base currency", "Use TWS to review currency funding or wait for a contract-equivalent FX funding preflight.")
		return
	}
	if account.AvailableFunds+1e-9 < required {
		add("exercise_funding_insufficient", fmt.Sprintf("exercise requires about %.2f %s but current available funds are %.2f %s", required, opp.RequiredCashCurrency, account.AvailableFunds, account.BaseCurrency), "Reduce the exercise quantity or add settled funds, then refresh the preview.")
		return
	}
	opp.Details = append(opp.Details, fmt.Sprintf("funding preflight %.2f %s required; %.2f %s available", required, opp.RequiredCashCurrency, account.AvailableFunds, account.BaseCurrency))
}

func (e *opportunityEngine) Preview(ctx context.Context, p rpc.OpportunityExercisePreviewParams) (rpc.OpportunityExercisePreviewResult, error) {
	now := e.clock()
	opp, blockers, err := e.revalidatedOpportunity(ctx, p.Key, p.Revision)
	if err != nil {
		return rpc.OpportunityExercisePreviewResult{Opportunity: opp, Blockers: blockers, AsOf: now}, err
	}
	return e.previewRevalidatedOpportunity(p, opp, blockers, now), nil
}

func (e *opportunityEngine) previewRevalidatedOpportunity(p rpc.OpportunityExercisePreviewParams, opp rpc.Opportunity, blockers []rpc.TradingBlocker, now time.Time) rpc.OpportunityExercisePreviewResult {
	qty := p.Quantity
	if qty <= 0 {
		qty = opp.Quantity
	}
	if qty <= 0 || qty != opp.Quantity {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{Code: "invalid_quantity", Message: "exercise quantity must match the freshly preflighted opportunity quantity"})
	}
	if opp.UnderlyingContract.ConID <= 0 {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{Code: "exercise_underlying_identity_unavailable", Message: "exercise requires an exact broker identity for the underlying position"})
	}
	if opp.PortfolioGeneration == 0 || strings.TrimSpace(opp.PortfolioAccount) == "" {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{Code: "exercise_portfolio_authority_unavailable", Message: "exercise requires a current account-scoped portfolio generation"})
	}
	if opp.BrokerSession == "" {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{Code: previewBrokerSessionChangedCode, Message: "the opportunity was read without a broker session; refresh the opportunities and preview again"})
	}
	auth := e.exerciseAuthorization(p.Origin)
	if !auth.Allowed {
		blockers = proposalrow.MergeBlockers(blockers, auth.Blockers)
	}
	submitEligible := len(blockers) == 0
	res := rpc.OpportunityExercisePreviewResult{
		Accepted:       submitEligible,
		Opportunity:    opp,
		SubmitEligible: submitEligible,
		TokenMinted:    submitEligible,
		Blockers:       blockers,
		AsOf:           now,
	}
	if submitEligible {
		if e.server == nil || e.server.orders.orderTokens == nil {
			res.Accepted, res.SubmitEligible = false, false
			res.TokenMinted = false
			res.Blockers = appendTradingBlockerOnce(res.Blockers, rpc.TradingBlocker{Code: "exercise_preview_signer_unavailable", Message: "exercise preview signer is unavailable"})
			return res
		}
		draft := exerciseOrderDraft(opp, qty, now)
		token, tokenID, expiresAt, err := e.server.orders.orderTokens.mint(orderPreviewTokenPayload{
			Scope:               rpc.OrderTokenScopeExercise,
			Mode:                auth.Status.Mode,
			Account:             auth.Status.Account,
			Endpoint:            auth.Status.Endpoint,
			ClientID:            auth.Status.ClientID,
			Draft:               draft,
			Position:            rpc.OrderPositionImpact{Before: opp.UnderlyingQuantityBefore, After: opp.UnderlyingQuantityAfter, Effect: opp.PositionEffect},
			BrokerSession:       opp.BrokerSession,
			PortfolioGeneration: opp.PortfolioGeneration,
			PortfolioAccount:    opp.PortfolioAccount,
			Notional:            opp.RequiredCash,
			ExerciseKey:         opp.Key,
			ExerciseRevision:    opp.Revision,
			ExerciseUnderlying:  opp.UnderlyingContract,
			ExpiresAt:           now.Add(5 * time.Minute),
		})
		if err != nil {
			res.Accepted, res.SubmitEligible = false, false
			res.TokenMinted = false
			res.Blockers = appendTradingBlockerOnce(res.Blockers, rpc.TradingBlocker{Code: "exercise_preview_token_failed", Message: err.Error()})
			return res
		}
		res.PreviewToken, res.PreviewTokenID = token, tokenID
		res.PreviewTokenExpiresAt = expiresAt
		res.TokenMinted = true
	}
	return res
}

func (e *opportunityEngine) Submit(ctx context.Context, p rpc.OpportunityExerciseSubmitParams) (rpc.OpportunityExerciseSubmitResult, error) {
	now := e.clock()
	opp, blockers, err := e.revalidatedOpportunity(ctx, p.Key, p.Revision)
	preview := rpc.OpportunityExercisePreviewResult{Opportunity: opp, Blockers: blockers, AsOf: now}
	if err != nil {
		return rpc.OpportunityExerciseSubmitResult{Preview: &preview, Opportunity: opp, Blockers: blockers, AsOf: now}, err
	}
	origin := normalizedWriteOrigin(p.Origin)
	qty := p.Quantity
	if qty <= 0 {
		qty = opp.Quantity
	}
	if qty <= 0 || qty != opp.Quantity {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{Code: "invalid_quantity", Message: "exercise quantity must match the freshly preflighted opportunity quantity"})
	}
	payload, tokenErr := e.verifyExercisePreviewToken(p.PreviewToken, opp, qty)
	if tokenErr != nil {
		blockers = appendTradingBlockerOnce(blockers, rpc.TradingBlocker{Code: "exercise_preview_token_invalid", Message: tokenErr.Error(), Action: "Run a fresh exercise preview, then confirm that exact token."})
	}
	preview.PreviewTokenID = payload.TokenID
	preview.TokenMinted = payload.TokenID != ""
	preview.SubmitEligible = len(blockers) == 0
	preview.Accepted = preview.SubmitEligible
	preview.Blockers = blockers
	if !preview.SubmitEligible {
		e.appendEvent(proposallog.OpportunityEvent{At: now, Type: "submit-blocked", Key: opp.Key, Revision: opp.Revision, PreviewTokenID: payload.TokenID, AccountID: e.currentScope().Account, PolicyID: opp.PolicyID, PolicyVersion: opp.PolicyVersion, PolicyFingerprint: opp.PolicyFingerprint, Message: firstTradingBlockerMessage(blockers), SourceFingerprints: opp.SourceFingerprints})
		return rpc.OpportunityExerciseSubmitResult{Preview: &preview, Opportunity: opp, PreviewTokenID: payload.TokenID, Blockers: blockers, Message: "exercise submit blocked", AsOf: now}, nil
	}
	submitErr := e.server.submitOptionExercise(ctx, payload, opp, qty, origin)
	return e.recordExerciseSubmission(preview, opp, payload, now, submitErr), nil
}

// recordExerciseSubmission keeps outcome recording identical for both builds;
// only the trading build can supply a successful broker submission result.
func (e *opportunityEngine) recordExerciseSubmission(preview rpc.OpportunityExercisePreviewResult, opp rpc.Opportunity, payload orderPreviewTokenPayload, now time.Time, err error) rpc.OpportunityExerciseSubmitResult {
	orderRef := payload.Draft.OrderRef
	if err != nil {
		blockers := []rpc.TradingBlocker{{Code: "exercise_submit_failed", Message: err.Error(), Action: "Reconcile in TWS before trying again."}}
		e.appendEvent(proposallog.OpportunityEvent{At: now, Type: "submit-error", Key: opp.Key, Revision: opp.Revision, PreviewTokenID: payload.TokenID, OrderRef: orderRef, AccountID: e.currentScope().Account, PolicyID: opp.PolicyID, PolicyVersion: opp.PolicyVersion, PolicyFingerprint: opp.PolicyFingerprint, Message: err.Error(), SourceFingerprints: opp.SourceFingerprints})
		return rpc.OpportunityExerciseSubmitResult{Preview: &preview, Opportunity: opp, PreviewTokenID: payload.TokenID, OrderRef: orderRef, Blockers: blockers, Message: "exercise submit failed; broker receipt may be uncertain, reconcile before retrying", AsOf: now}
	}
	e.appendEvent(proposallog.OpportunityEvent{At: now, Type: "submitted", Key: opp.Key, Revision: opp.Revision, PreviewTokenID: payload.TokenID, OrderRef: orderRef, AccountID: e.currentScope().Account, PolicyID: opp.PolicyID, PolicyVersion: opp.PolicyVersion, PolicyFingerprint: opp.PolicyFingerprint, Message: "option exercise instruction sent; reconcile status in TWS", SourceFingerprints: opp.SourceFingerprints})
	return rpc.OpportunityExerciseSubmitResult{Accepted: true, Preview: &preview, Opportunity: opp, PreviewTokenID: payload.TokenID, OrderRef: orderRef, Message: "option exercise instruction sent; verify broker status in TWS", AsOf: now}
}

func exerciseOrderDraft(opp rpc.Opportunity, qty int, now time.Time) rpc.OrderDraft {
	return rpc.OrderDraft{
		Action:    rpc.OpportunityActionExercise,
		Contract:  opp.Contract,
		Quantity:  qty,
		OrderRef:  "option-exercise-" + shortStableHash(opp.Key+"|"+opp.Revision+"|"+strconv.Itoa(qty)+"|"+now.UTC().Format(time.RFC3339Nano)),
		OpenClose: opp.PositionEffect,
		Source:    "option_exercise",
	}
}

func (e *opportunityEngine) verifyExercisePreviewToken(token string, opp rpc.Opportunity, qty int) (orderPreviewTokenPayload, error) {
	if e == nil || e.server == nil {
		return orderPreviewTokenPayload{}, fmt.Errorf("exercise authority is unavailable")
	}
	payload, err := e.server.verifyPreviewTokenForCurrentGate(token)
	if err != nil {
		return orderPreviewTokenPayload{}, err
	}
	if payload.Scope != rpc.OrderTokenScopeExercise {
		return orderPreviewTokenPayload{}, fmt.Errorf("preview token scope %q cannot authorize option exercise", payload.Scope)
	}
	if payload.ExerciseKey != opp.Key || payload.ExerciseRevision != opp.Revision || payload.Draft.Quantity != qty ||
		payload.Draft.Contract != opp.Contract || payload.ExerciseUnderlying != opp.UnderlyingContract ||
		payload.PortfolioGeneration == 0 || payload.PortfolioGeneration != opp.PortfolioGeneration ||
		!strings.EqualFold(strings.TrimSpace(payload.PortfolioAccount), strings.TrimSpace(opp.PortfolioAccount)) ||
		payload.Position.Effect != opp.PositionEffect ||
		payload.Position.Before != opp.UnderlyingQuantityBefore || payload.Position.After != opp.UnderlyingQuantityAfter {
		return orderPreviewTokenPayload{}, fmt.Errorf("exercise facts changed after preview; preview again")
	}
	if opp.PositionEffect != rpc.ExercisePositionEffectClose && opp.PositionEffect != rpc.ExercisePositionEffectReduce {
		return orderPreviewTokenPayload{}, fmt.Errorf("exercise is not close/reduce-only")
	}
	return payload, nil
}

func (e *opportunityEngine) Ignore(p rpc.OpportunityIgnoreParams) rpc.OpportunityIgnoreResult {
	now := e.clock()
	key := strings.TrimSpace(p.Key)
	if key == "" {
		return rpc.OpportunityIgnoreResult{Accepted: false, Message: "opportunity key is required", AsOf: now}
	}
	scope := e.currentScope()
	if !brokerScopeConcrete(scope) {
		return rpc.OpportunityIgnoreResult{Accepted: false, Key: key, Revision: strings.TrimSpace(p.Revision), Message: "opportunity ignore requires a concrete account and paper/live mode", AsOf: now}
	}
	ev := proposallog.OpportunityEvent{At: now, Type: "ignored", Key: key, Revision: strings.TrimSpace(p.Revision), Reason: strings.TrimSpace(p.Reason), Message: "opportunity ignored",
		AccountID:   scope.Account,
		AccountMode: scope.Mode,
		Broker:      scope.BrokerField()}
	if err := e.appendEvent(ev); err != nil {
		return rpc.OpportunityIgnoreResult{Accepted: false, Key: key, Revision: strings.TrimSpace(p.Revision), Message: "opportunity ignore was not persisted", AsOf: now}
	}
	e.mu.Lock()
	if e.ignored == nil {
		e.ignored = map[string]struct{}{}
	}
	e.ignored[proposallog.OpportunityIgnoreKey(scope, key)] = struct{}{}
	e.mu.Unlock()
	return rpc.OpportunityIgnoreResult{Accepted: true, Key: key, Revision: strings.TrimSpace(p.Revision), Message: "opportunity ignored", AsOf: now}
}

func (e *opportunityEngine) revalidatedOpportunity(ctx context.Context, key, revision string) (rpc.Opportunity, []rpc.TradingBlocker, error) {
	key, revision = strings.TrimSpace(key), strings.TrimSpace(revision)
	if key == "" || revision == "" {
		return rpc.Opportunity{}, []rpc.TradingBlocker{{Code: "bad_request", Message: "opportunity key and revision are required"}}, nil
	}
	snap, err := e.Refresh(ctx, false)
	if err != nil && len(snap.Opportunities) == 0 {
		return rpc.Opportunity{}, snap.Blockers, err
	}
	if len(snap.Blockers) > 0 && len(snap.Opportunities) == 0 {
		return rpc.Opportunity{}, snap.Blockers, nil
	}
	if snap.PolicyStatus.Status == rpc.OpportunityPolicyStatusDrift || snap.PolicyStatus.Status == rpc.OpportunityPolicyStatusError {
		return rpc.Opportunity{}, snap.PolicyStatus.Blockers, nil
	}
	if len(snap.Status.Blockers) > 0 {
		return rpc.Opportunity{}, snap.Status.Blockers, nil
	}
	if snap.Revision != revision {
		return rpc.Opportunity{}, []rpc.TradingBlocker{{Code: "stale_revision", Message: "opportunity revision is stale; refresh opportunities before preview or exercise"}}, nil
	}
	for _, opp := range snap.Opportunities {
		if opp.Key == key {
			if len(snap.Blockers) > 0 {
				return opp, proposalrow.MergeBlockers(snap.Blockers, opp.Blockers), nil
			}
			return opp, opp.Blockers, nil
		}
	}
	return rpc.Opportunity{}, []rpc.TradingBlocker{{Code: "opportunity_not_found", Message: "opportunity key is not present in the current snapshot"}}, nil
}

func (e *opportunityEngine) exerciseAuthorization(origin string) brokerWriteAuthorization {
	return e.server.brokerWriteAuthorizationForRequest(origin)
}

func (e *opportunityEngine) installSnapshot(snap rpc.OpportunitySnapshot, show bool) error {
	if proposallog.OpportunitiesPersistable(snap) {
		if e.store == nil {
			return errors.New("opportunity store is not attached")
		}
		digest, digestOK := proposallog.OpportunitiesDigest(snap)
		e.mu.Lock()
		skipSave := digestOK && e.lastPersisted && e.lastPersistedStore == e.store && e.lastPersistedDigest == digest
		e.mu.Unlock()
		if !skipSave {
			if err := e.store.SaveCurrent(snap); err != nil {
				return fmt.Errorf("persist opportunity snapshot: %w", err)
			}
			if digestOK {
				e.mu.Lock()
				e.lastPersisted, e.lastPersistedDigest, e.lastPersistedStore = true, digest, e.store
				e.mu.Unlock()
			}
		}
	}
	e.replaceSnapshot(snap)
	if show {
		e.appendShownEvents(snap)
	}
	return nil
}

// preserveSnapshotOnRefreshFailure keeps serving the last-good snapshot
// through a transient fetch failure instead of clobbering it with an empty
// blocker shell — without it, every daemon boot wiped the snapshot just
// re-adopted from disk because the startup kick races the gateway connect.
// The transient blockers are merged in so callers still see why the data
// is stale. Mirrors the proposals engine's guard.
func (e *opportunityEngine) preserveSnapshotOnRefreshFailure(scope stateio.BrokerScope, status rpc.OpportunityStatus, policyStatus rpc.OpportunityPolicyStatus, blockers []rpc.TradingBlocker, show bool) (rpc.OpportunitySnapshot, bool) {
	e.mu.Lock()
	snap := cloneOpportunitySnapshot(e.snapshot)
	e.mu.Unlock()
	if !proposallog.OpportunitiesUsable(snap) || !proposallog.OpportunitiesUnderPolicy(snap, policyStatus) {
		return rpc.OpportunitySnapshot{}, false
	}
	// Preserving last-good opportunities through a transient fetch failure
	// is only safe when they were generated for the same session: a paper
	// snapshot preserved through the reconnect blips of a paper→live
	// switch would resurface paper opportunities under live.
	if !sameBrokerScope(stateio.RecordScope(snap.Broker, snap.AccountID, snap.AccountMode), scope) {
		if e.server != nil {
			e.server.warnf("opportunities: dropping preserved snapshot on refresh failure: snapshot scope %q/%q does not match connected session %q/%q", snap.AccountID, snap.AccountMode, scope.Account, scope.Mode)
		}
		return rpc.OpportunitySnapshot{}, false
	}
	snap.Status = status
	snap.PolicyStatus = policyStatus
	snap.Trading = status.Trading
	merged := append([]rpc.TradingBlocker(nil), blockers...)
	for _, blocker := range snap.Blockers {
		merged = appendTradingBlockerOnce(merged, blocker)
	}
	snap.Blockers = merged
	e.installPreservedSnapshot(snap, show)
	return snap, true
}

// installPreservedSnapshot swaps the served snapshot without persisting:
// the preserved copy carries transient blockers that must not survive a
// restart, and the on-disk last-good copy is exactly what preservation is
// protecting.
func (e *opportunityEngine) installPreservedSnapshot(snap rpc.OpportunitySnapshot, show bool) {
	e.replaceSnapshot(snap)
	if show {
		e.appendShownEvents(snap)
	}
}

func (e *opportunityEngine) replaceSnapshot(snap rpc.OpportunitySnapshot) {
	e.mu.Lock()
	e.snapshot = cloneOpportunitySnapshot(snap)
	e.mu.Unlock()
}

func (e *opportunityEngine) appendShownEvents(snap rpc.OpportunitySnapshot) {
	for _, opp := range snap.Opportunities {
		e.appendEvent(proposallog.OpportunityEvent{At: e.clock(), Type: "shown", Key: opp.Key, Revision: opp.Revision, AccountID: snap.AccountID, PolicyID: opp.PolicyID, PolicyVersion: opp.PolicyVersion, PolicyFingerprint: opp.PolicyFingerprint, SourceFingerprints: opp.SourceFingerprints})
	}
}

func (e *opportunityEngine) appendEvent(ev proposallog.OpportunityEvent) error {
	if e == nil || e.store == nil {
		return errors.New("opportunity store is not attached")
	}
	if ev.AccountID == "" || ev.AccountMode == "" {
		e.mu.Lock()
		if ev.AccountID == "" {
			ev.AccountID = e.snapshot.AccountID
		}
		if ev.AccountMode == "" {
			ev.AccountMode = e.snapshot.AccountMode
			ev.Broker = e.snapshot.Broker
		}
		e.mu.Unlock()
	}
	if err := e.store.AppendEvent(ev); err != nil {
		if e.server != nil {
			e.server.warnf("opportunities: append event: %v", err)
		}
		return err
	}
	return nil
}

func (e *opportunityEngine) isIgnored(scope stateio.BrokerScope, key string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	_, ok := e.ignored[proposallog.OpportunityIgnoreKey(scope, key)]
	return ok
}

func (e *opportunityEngine) currentScope() stateio.BrokerScope {
	if e == nil || e.server == nil {
		return stateio.BrokerScope{}
	}
	return e.server.currentBrokerStateScope()
}

func (e *opportunityEngine) clock() time.Time {
	if e.now != nil {
		return e.now().UTC()
	}
	return time.Now().UTC()
}

func opportunityCounts(rows []rpc.Opportunity) rpc.OpportunityCounts {
	var out rpc.OpportunityCounts
	out.Total = len(rows)
	for _, row := range rows {
		if len(row.Blockers) == 0 {
			out.Actionable++
			out.ExpectedGain += row.ExpectedGain
			out.ExpectedGainCurrency = mergedCurrency(out.ExpectedGainCurrency, row.ExpectedGainCurrency)
		} else {
			out.Blocked++
		}
		if row.Bucket == rpc.OpportunityBucketOptionExercise {
			out.OptionExercise++
		}
	}
	if out.ExpectedGainCurrency == "MIX" {
		out.ExpectedGain = 0
		out.ExpectedGainCurrency = ""
	}
	return out
}

func opportunityRevision(policy rpc.Fingerprint, sources rpc.OpportunitySourceFingerprints, scope stateio.BrokerScope, rows []rpc.Opportunity) string {
	projection := struct {
		Policy      rpc.Fingerprint                   `json:"policy"`
		Account     string                            `json:"account"`
		Mode        string                            `json:"mode"`
		Sources     rpc.OpportunitySourceFingerprints `json:"sources"`
		Opportunity []string                          `json:"opportunity"`
	}{Policy: policy, Account: strings.ToUpper(strings.TrimSpace(scope.KeyAccount())), Mode: strings.ToLower(strings.TrimSpace(scope.Mode)), Sources: sources}
	for _, row := range rows {
		risk := ""
		if row.PostExerciseRisk != nil {
			risk = ":" + row.PostExerciseRisk.RiskChange +
				":" + row.PostExerciseRisk.ProtectionCoverageState +
				":" + strconv.FormatBool(row.PostExerciseRisk.ProtectionReviewNeeded) +
				":" + fmt.Sprintf("%.4f", row.PostExerciseRisk.CurrentProtectedQuantity) +
				":" + fmt.Sprintf("%.4f", row.PostExerciseRisk.CurrentUnprotectedQuantity)
		}
		projection.Opportunity = append(projection.Opportunity, row.Key+":"+strconv.Itoa(row.Quantity)+":"+row.PositionEffect+":"+fmt.Sprintf("%.2f", row.ExpectedGain)+risk)
	}
	raw, _ := json.Marshal(projection)
	sum := sha256.Sum256(raw)
	return "sha256:" + hex.EncodeToString(sum[:])
}

func opportunityScopeBlockers(snapBroker, snapAccount, snapMode string, scope stateio.BrokerScope) []rpc.TradingBlocker {
	if !brokerScopeConcrete(scope) {
		return []rpc.TradingBlocker{opportunityScopeUnscopedBlocker(scope)}
	}
	if !sameBrokerScope(stateio.RecordScope(snapBroker, snapAccount, snapMode), scope) {
		return []rpc.TradingBlocker{{
			Code:    "opportunity_scope_mismatch",
			Message: fmt.Sprintf("opportunity snapshot was generated for account %q mode %q but the connected session is account %q mode %q", snapAccount, snapMode, scope.Account, scope.Mode),
			Action:  "Refresh opportunities to regenerate them for the connected session.",
		}}
	}
	return nil
}

func opportunityScopeUnscopedBlocker(scope stateio.BrokerScope) rpc.TradingBlocker {
	return rpc.TradingBlocker{
		Code:    "opportunity_scope_unavailable",
		Message: fmt.Sprintf("connected session has no concrete single-account identity (observed account %q mode %q); opportunities are scoped per account and paper/live mode", scope.Account, scope.Mode),
		Action:  brokerReconnectAction(scope, "refresh opportunities"),
	}
}

func cloneOpportunitySnapshot(in rpc.OpportunitySnapshot) rpc.OpportunitySnapshot {
	out := in
	out.Opportunities = append([]rpc.Opportunity(nil), in.Opportunities...)
	out.Blockers = append([]rpc.TradingBlocker(nil), in.Blockers...)
	for i := range out.Opportunities {
		out.Opportunities[i].Details = append([]string(nil), in.Opportunities[i].Details...)
		out.Opportunities[i].Blockers = append([]rpc.TradingBlocker(nil), in.Opportunities[i].Blockers...)
	}
	return out
}

func shortStableHash(raw string) string {
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:8])
}

func (s *Server) handleOpportunitiesStatus() *rpc.OpportunityStatus {
	st := s.opportunityStatus()
	return &st
}

func (s *Server) handleOpportunitiesSnapshot(req *rpc.Request) *rpc.OpportunitySnapshot {
	var p rpc.OpportunitySnapshotParams
	_ = decodeFor(api.OpportunitiesSnapshot, req.Params, &p)
	if s.engines.opportunities == nil {
		snap := proposallog.EmptyOpportunities(s.orderNow())
		return &snap
	}
	snap := s.engines.opportunities.Snapshot(p.Show)
	return &snap
}

func (s *Server) handleOpportunitiesRefresh(ctx context.Context, req *rpc.Request) (*rpc.OpportunitySnapshot, error) {
	var p rpc.OpportunityRefreshParams
	if err := decodeFor(api.OpportunitiesRefresh, req.Params, &p); err != nil {
		return nil, err
	}
	if s.engines.opportunities == nil {
		snap := proposallog.EmptyOpportunities(s.orderNow())
		return &snap, nil
	}
	snap, err := s.engines.opportunities.Refresh(ctx, p.Show)
	return &snap, err
}

func (s *Server) handleOpportunitiesPreviewExercise(ctx context.Context, req *rpc.Request) (*rpc.OpportunityExercisePreviewResult, error) {
	var p rpc.OpportunityExercisePreviewParams
	if err := decodeFor(api.OpportunitiesPreviewExercise, req.Params, &p); err != nil {
		return nil, err
	}
	if s.engines.opportunities == nil {
		return &rpc.OpportunityExercisePreviewResult{Accepted: false, AsOf: s.orderNow(), Blockers: []rpc.TradingBlocker{{Code: "opportunity_engine_unavailable", Message: "opportunity engine is unavailable"}}}, nil
	}
	res, err := s.engines.opportunities.Preview(ctx, p)
	return &res, err
}

func (s *Server) handleOpportunitiesSubmitExercise(ctx context.Context, req *rpc.Request) (*rpc.OpportunityExerciseSubmitResult, error) {
	var p rpc.OpportunityExerciseSubmitParams
	if err := decodeFor(api.OpportunitiesSubmitExercise, req.Params, &p); err != nil {
		return nil, err
	}
	if s.engines.opportunities == nil {
		return &rpc.OpportunityExerciseSubmitResult{Accepted: false, AsOf: s.orderNow(), Blockers: []rpc.TradingBlocker{{Code: "opportunity_engine_unavailable", Message: "opportunity engine is unavailable"}}}, nil
	}
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	res, err := s.engines.opportunities.Submit(ctx, p)
	return &res, err
}

func (s *Server) handleOpportunitiesIgnore(req *rpc.Request) *rpc.OpportunityIgnoreResult {
	var p rpc.OpportunityIgnoreParams
	_ = decodeFor(api.OpportunitiesIgnore, req.Params, &p)
	if s.engines.opportunities == nil {
		return &rpc.OpportunityIgnoreResult{Accepted: false, Key: p.Key, Revision: p.Revision, Message: "opportunity engine is unavailable", AsOf: s.orderNow()}
	}
	res := s.engines.opportunities.Ignore(p)
	return &res
}

func (s *Server) opportunityStatus() rpc.OpportunityStatus {
	now := s.orderNow()
	cfg := s.cfg.Opportunities.WithDefaults()
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	trading := s.tradingStatus(ep)
	policy := rpc.OpportunityPolicyStatus{Status: rpc.OpportunityPolicyStatusDisabled}
	if s.policies.opportunityPolicies != nil {
		policy = s.policies.opportunityPolicies.Status()
	}
	out := rpc.OpportunityStatus{
		Kind:           rpc.OpportunityStatusKind,
		AsOf:           now,
		Enabled:        cfg.EnabledResolved(),
		HotReload:      cfg.HotReloadEnabled(),
		ReloadInterval: cfg.ReloadIntervalDuration().String(),
		RefreshCadence: cfg.RefreshCadenceDuration().String(),
		Policy:         policy,
		Trading:        trading,
	}
	if !out.Enabled {
		out.Blockers = append(out.Blockers, rpc.TradingBlocker{Code: "opportunities_disabled", Message: "opportunities are disabled by config"})
	}
	if policy.Status == rpc.OpportunityPolicyStatusDrift || policy.Status == rpc.OpportunityPolicyStatusError {
		out.Blockers = append(out.Blockers, policy.Blockers...)
	}
	out.Blocked = len(out.Blockers) > 0
	return out
}

// failRefresh ends a refresh that could not read what it needs. The snapshot
// still being served stays when it may; otherwise an empty one that carries
// blockers replaces it, and cause is returned with it.
func (e *opportunityEngine) failRefresh(scope stateio.BrokerScope, now time.Time, status rpc.OpportunityStatus, policyStatus rpc.OpportunityPolicyStatus, blockers []rpc.TradingBlocker, show bool, cause error) (rpc.OpportunitySnapshot, error) {
	if snap, ok := e.preserveSnapshotOnRefreshFailure(scope, status, policyStatus, blockers, show); ok {
		return snap, nil
	}
	snap := proposallog.EmptyOpportunities(now)
	snap.Status = status
	snap.Trading = status.Trading
	snap.PolicyStatus = policyStatus
	snap.AccountID = scope.Account
	snap.AccountMode = scope.Mode
	snap.Broker = scope.BrokerField()
	snap.Blockers = blockers
	if err := e.installSnapshot(snap, show); err != nil {
		return e.Snapshot(false), err
	}
	return snap, cause
}
