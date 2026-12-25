// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Deliberately stronger than the bucketed display fingerprints: a planning
// generation cannot outlive a change in the actual financial observations.
func portfolioPlanBookFingerprint(account *rpc.AccountResult, positions *rpc.PositionsResult) string {
	if account == nil || positions == nil {
		return ""
	}
	a, p := *account, *positions
	a.AsOf, p.AsOf = time.Time{}, time.Time{}
	a.Authority, p.Authority = nil, nil
	if a.StreamObservation != nil {
		observation := *a.StreamObservation
		observation.ReadAt = time.Time{}
		a.StreamObservation = &observation
	}
	if a.DailyPnLObservation != nil && a.DailyPnLObservation.Status == rpc.DailyPnLObservationNotDue {
		observation := *a.DailyPnLObservation
		observation.AsOf = time.Time{}
		a.DailyPnLObservation = &observation
	}
	// These decorations are read-time UI context, not financial evidence.
	// Coverage is independently fenced by the working-order generation.
	p.ProtectionCoverage, p.ByUnderlying = nil, nil
	normalize := func(rows []rpc.PositionView) []rpc.PositionView {
		rows = slices.Clone(rows)
		for i := range rows {
			rows[i].SessionContext = nil
			rows[i].PriceAsOf, rows[i].QuotePriceAsOf = "", ""
		}
		slices.SortFunc(rows, func(a, b rpc.PositionView) int { return cmp.Compare(a.ConID, b.ConID) })
		return rows
	}
	p.Stocks, p.Options = normalize(p.Stocks), normalize(p.Options)
	raw, err := json.Marshal(struct {
		Account   rpc.AccountResult
		Positions rpc.PositionsResult
	}{a, p})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

func portfolioPlanHold(out *rpc.PortfolioPlanResult, code, reason string) {
	out.State, out.Reason, out.Next = "held", reason, nil
	out.Blockers = append(out.Blockers, rpc.TradingBlocker{Code: code, Message: reason})
}

// Bind the producer's decision policies and latched regime, not their reload
// timestamps. Opting into portfolio planning creates no new active policy.
func (s *Server) portfolioPlanningPolicyFingerprint(now time.Time) string {
	mgr := s.policies.riskPolicies.snapshot()
	if mgr.policy == nil || mgr.policy.PortfolioPlan == nil {
		return ""
	}
	rules, rs := s.activeRulebookPolicy()
	_, ps := s.policies.protectionPolicies.Active()
	stage, carried := s.rulebookRegimeStage(rules, now)
	raw, err := json.Marshal(struct {
		Risk, Rulebook, Protection string
		Status                     [6]string
		Stage                      string
		AsOf                       time.Time
		Carried                    bool
	}{mgr.policy.FingerprintKey(), rules.FingerprintKey(), ps.Fingerprint.Key, [6]string{string(mgr.status), mgr.review, rs.Status, rs.Review, ps.Status, ps.Review}, stage.Bucket, stage.AsOf, carried})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// Served automatic/queue state can change without changing the proposal's
// immutable row revision. Include it in the plan's final concurrency fence.
func portfolioPlanProposalFingerprint(snap rpc.TradeProposalSnapshot) string {
	snap.Proposals = slices.Clone(snap.Proposals)
	for i := range snap.Proposals {
		snap.Proposals[i].Readiness = nil
		snap.Proposals[i].IndexLoss = nil
	}
	raw, err := json.Marshal(struct {
		Rows     []rpc.TradeProposal
		Blockers []rpc.TradingBlocker
		Loaded   bool
	}{snap.Proposals, snap.Blockers, snap.LoadedFromState})
	if err != nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256(raw))
}

// handlePortfolioPlan compares the book with the policy's target bands and
// names at most one next action to review. It holds, with the reason, whenever
// the policy, the book, the watchlist or the reduction review is not current,
// or changed while the plan was calculated.
func (s *Server) handlePortfolioPlan(ctx context.Context, req *rpc.Request) (*rpc.PortfolioPlanResult, error) {
	if err := rpc.ValidatePortfolioPlanParams(req.Params); err != nil {
		return nil, errBadRequest(err.Error())
	}
	now := s.orderNow()
	out := &rpc.PortfolioPlanResult{Kind: "ibkr.portfolio_plan", AsOf: now, State: "hold", Targets: []risk.PortfolioIntent{}, Reductions: []rpc.TradeProposal{}, Unassigned: []rpc.ContractParams{}, Blockers: []rpc.TradingBlocker{}}
	mgr := s.policies.riskPolicies.snapshot()
	if mgr.policy == nil || mgr.policy.PortfolioPlan == nil {
		portfolioPlanHold(out, "portfolio_policy_missing", "Portfolio target bands, priorities, entry regimes and price ceilings have not been specified.")
		return out, nil
	}
	mandate := mgr.policy.PortfolioPlan
	out.ValidUntil, out.PolicyFingerprint = mandate.ValidUntil, mgr.policy.FingerprintKey()
	if mgr.status != rpc.RiskPolicyStatusActive || mgr.review == rpc.PolicyReviewUnreviewed || !now.Before(mandate.ValidUntil) {
		portfolioPlanHold(out, "portfolio_policy_unavailable", "A current reviewed portfolio planning mandate is required.")
		return out, nil
	}
	broker, err := s.captureOrderPreviewBrokerAuthority()
	if err != nil || broker == nil {
		portfolioPlanHold(out, "portfolio_book_unavailable", "The current broker session is unavailable.")
		return out, nil
	}
	accountFingerprint := stockAddAccountFingerprint(broker)
	ordersGeneration := s.currentProtectionOrderSnapshotBinding().generation
	scope := s.currentBrokerStateScope()
	acct, _, err := s.buildAccountSummaryWithAuthority(ctx, false)
	if err != nil {
		portfolioPlanHold(out, "portfolio_book_unavailable", "Current account evidence is unavailable.")
		return out, nil
	}
	var health ibkrlib.PortfolioStreamHealth
	pos, err := s.handlePositionsListCapturedForScope(ctx, &rpc.Request{}, &health, scope)
	if err != nil || !portfolioPlanBookComplete(acct, pos, health) {
		portfolioPlanHold(out, "portfolio_book_unavailable", "A complete current account and portfolio from the same broker session are required.")
		return out, nil
	}
	pos = s.analysisPositions(pos, now)
	out.Authority = pos.Authority
	out.BaseCurrency = acct.BaseCurrency
	watch, err := s.handleWatchlistList(ctx)
	if err != nil {
		portfolioPlanHold(out, "portfolio_watchlist_unavailable", "The accepted watchlist cannot be read.")
		return out, nil
	}
	out.WatchlistRevision = watch.Revision
	rulebook, status := s.activeRulebookPolicy()
	out.Regime, out.RegimeAsOf = s.portfolioPlanRegime(rulebook, status, now)
	var nlv *float64
	if acct.Authority.Fields != nil && acct.Authority.Fields.NetLiquidation {
		nlv = new(acct.NetLiquidation)
	}
	evidence, unassigned := portfolioTargetEvidence(mandate, acct, pos, watch, now)
	out.Unassigned = unassigned
	out.Targets, err = risk.EvaluatePortfolioTargets(mandate, now, nlv, out.Regime, evidence)
	if err != nil {
		portfolioPlanHold(out, "portfolio_policy_invalid", err.Error())
		return out, nil
	}
	snap := s.engines.tradeProposals.snapshotForRead(false, false)
	planningPolicy := s.portfolioPlanningPolicyFingerprint(now)
	proposalFingerprint := portfolioPlanProposalFingerprint(snap)
	_, protectionStatus := s.policies.protectionPolicies.Active()
	out.ProposalRevision, out.ProposalAsOf = snap.Revision, snap.AsOf
	if !proposallog.ProposalsUnderPolicy(snap, protectionStatus) || !portfolioProposalEvidenceCurrent(snap, acct, pos, now, s.cfg.AutoTrade.WithDefaults().ProposalCadenceDuration(), planningPolicy) {
		portfolioPlanHold(out, "portfolio_reductions_unavailable", "The reduction review must match this complete portfolio and broker session before a next action can be selected.")
		return out, nil
	}
	inputs := portfolioPlanInputs{
		mandate: mandate, broker: broker, accountFingerprint: accountFingerprint, ordersGeneration: ordersGeneration, projectionGeneration: health.ProjectionGeneration,
		acct: acct, pos: pos, watchRevision: watch.Revision, rulebookFingerprint: rulebook.FingerprintKey(), rulebookStatus: status, protectionStatus: protectionStatus,
		snap: snap, proposalFingerprint: proposalFingerprint, planningPolicy: planningPolicy,
	}
	selectPortfolioAction(ctx, out, snap, s.planStockAdd)
	if code, reason := s.portfolioPlanChanged(ctx, out, inputs); code != "" {
		portfolioPlanHold(out, code, reason)
	}
	return out, nil
}

// portfolioPlanRegime is the regime bucket a plan may enter under, empty
// unless a current stage was read under a reviewed Rulebook policy, and when
// the latched stage was read.
func (s *Server) portfolioPlanRegime(rulebook risk.RulebookPolicy, status rpc.RulebookPolicyStatus, now time.Time) (string, time.Time) {
	stage, carried := s.rulebookRegimeStage(rulebook, now)
	if status.Status != "active" || status.Review == rpc.PolicyReviewUnreviewed || carried || stage.AsOf.After(now) {
		return "", stage.AsOf
	}
	return stage.Bucket, stage.AsOf
}

// portfolioPlanBookComplete reports a complete, current account and portfolio
// read in the same broker session and scope.
func portfolioPlanBookComplete(acct *rpc.AccountResult, pos *rpc.PositionsResult, health ibkrlib.PortfolioStreamHealth) bool {
	return acct != nil && pos != nil && stateio.AccountDataCurrent(acct.Authority) && stateio.AccountDataCurrent(pos.Authority) && pos.Authority.PortfolioComplete && acct.Authority.Scope == pos.Authority.Scope && acct.Authority.BrokerReadSession == pos.Authority.BrokerReadSession && !proposalPositionsUnprimed(pos, acct, health)
}

// portfolioPlanInputs is every source a plan was calculated from, as it was
// read, so that the fence can tell whether any of them moved meanwhile.
type portfolioPlanInputs struct {
	mandate              *risk.PortfolioPlanPolicy
	broker               *orderPreviewBrokerAuthority
	accountFingerprint   string
	ordersGeneration     uint64
	projectionGeneration uint64
	acct                 *rpc.AccountResult
	pos                  *rpc.PositionsResult
	watchRevision        int64
	rulebookFingerprint  string
	rulebookStatus       rpc.RulebookPolicyStatus
	protectionStatus     rpc.ProtectionPolicyStatus
	snap                 rpc.TradeProposalSnapshot
	proposalFingerprint  string
	planningPolicy       string
}

// portfolioPlanChanged fences every source again after the bounded broker
// WhatIf reads and returns the hold's code and reason when one changed or
// expired, the proposals before the rest. The plan is observation only;
// preview and submission still re-read all their own gates.
func (s *Server) portfolioPlanChanged(ctx context.Context, out *rpc.PortfolioPlanResult, in portfolioPlanInputs) (code, reason string) {
	watchAfter, watchErr := s.handleWatchlistList(ctx)
	after := s.policies.riskPolicies.snapshot()
	rulebookAfter, rulebookStatusAfter := s.activeRulebookPolicy()
	_, protectionStatusAfter := s.policies.protectionPolicies.Active()
	stageAfter, carriedAfter := s.rulebookRegimeStage(rulebookAfter, s.orderNow())
	snapAfter := s.engines.tradeProposals.snapshotForRead(false, false)
	if in.proposalFingerprint == "" || portfolioPlanProposalFingerprint(snapAfter) != in.proposalFingerprint || s.portfolioPlanningPolicyFingerprint(s.orderNow()) != in.planningPolicy || !portfolioProposalEvidenceCurrent(snapAfter, in.acct, in.pos, s.orderNow(), s.cfg.AutoTrade.WithDefaults().ProposalCadenceDuration(), in.planningPolicy) {
		return "portfolio_proposals_changed", "The reduction or existing-instruction evidence changed or expired during planning; calculate again."
	}
	if ctx.Err() != nil || watchErr != nil || watchAfter.Revision != in.watchRevision || after.policy == nil || after.status != rpc.RiskPolicyStatusActive || after.review == rpc.PolicyReviewUnreviewed || after.policy.FingerprintKey() != out.PolicyFingerprint || !s.orderNow().Before(in.mandate.ValidUntil) || !s.orderPreviewBrokerAuthorityCurrent(in.broker) || in.broker.connector.PortfolioProjectionGeneration() != in.projectionGeneration || in.accountFingerprint == "" || stockAddAccountFingerprint(in.broker) != in.accountFingerprint || s.currentProtectionOrderSnapshotBinding().generation != in.ordersGeneration || snapAfter.Revision != in.snap.Revision || snapAfter.PlanningEvidence != in.snap.PlanningEvidence || stageAfter.Bucket != out.Regime || !stageAfter.AsOf.Equal(out.RegimeAsOf) || carriedAfter || rulebookAfter.FingerprintKey() != in.rulebookFingerprint || rulebookStatusAfter.Status != in.rulebookStatus.Status || rulebookStatusAfter.Review != in.rulebookStatus.Review || protectionStatusAfter.Fingerprint != in.protectionStatus.Fingerprint || protectionStatusAfter.Status != in.protectionStatus.Status || protectionStatusAfter.Review != in.protectionStatus.Review {
		return "portfolio_evidence_changed", "Portfolio, orders, policy, watchlist or regime changed during planning; calculate again."
	}
	return "", ""
}

func portfolioProposalEvidenceCurrent(snap rpc.TradeProposalSnapshot, acct *rpc.AccountResult, pos *rpc.PositionsResult, now time.Time, cadence time.Duration, policy string) bool {
	a := snap.PlanningAuthority
	if policy == "" || snap.PlanningPolicyFingerprint != policy {
		return false
	}
	return acct != nil && pos != nil && stateio.AccountDataCurrent(pos.Authority) && stateio.AccountDataCurrent(a) && a.PortfolioComplete && !a.BrokerReadSession.DaemonStartedAt.IsZero() && a.BrokerReadSession.ConnectorGeneration > 0 && a.BrokerReadSession.SocketEpoch > 0 && a.Scope == pos.Authority.Scope && a.BrokerReadSession == pos.Authority.BrokerReadSession && snap.AccountID == a.Scope.AccountID && snap.AccountMode == a.Scope.AccountMode && !snap.LoadedFromState && len(snap.Blockers) == 0 && cadence > 0 && !snap.AsOf.IsZero() && !snap.AsOf.After(now) && now.Sub(snap.AsOf) <= cadence && snap.PlanningEvidence != "" && snap.PlanningEvidence == portfolioPlanBookFingerprint(acct, pos)
}

func portfolioTargetEvidence(policy *risk.PortfolioPlanPolicy, acct *rpc.AccountResult, pos *rpc.PositionsResult, watch *rpc.Watchlist, now time.Time) ([]risk.PortfolioTargetEvidence, []rpc.ContractParams) {
	evidence := []risk.PortfolioTargetEvidence{}
	unassigned := []rpc.ContractParams{}
	_, ledger, ledgerWhy := cashplan.LedgerAt(acct, now)
	if ledgerWhy != "" {
		ledger = nil
	}
	configured := func(c rpc.ContractParams) bool {
		return slices.ContainsFunc(policy.Targets, func(t risk.PortfolioPlanTarget) bool {
			return c.SecType == "STK" && t.ConID == c.ConID && t.Symbol == c.Symbol && t.Currency == c.Currency
		})
	}
	for _, p := range pos.Stocks {
		secType := p.SecType
		if rpc.PositionQuotesAsStock(p) {
			secType = "STK"
		}
		c := orderbook.HeldContract(p, secType)
		if !configured(c) {
			unassigned = append(unassigned, c)
		}
		if !rpc.PositionQuotesAsStock(p) {
			continue
		}
		fx, ok := bookdelta.BaseRate(p, acct.BaseCurrency)
		evidence = append(evidence, risk.PortfolioTargetEvidence{ConID: p.ConID, Symbol: p.Symbol, Currency: p.Currency, Quantity: p.Quantity, Mark: p.Mark, FX: fx, Complete: ok && !p.Stale, InUniverse: true})
	}
	for _, w := range watch.Symbols {
		c := rpc.ContractParams{ConID: w.ConID, Symbol: w.Symbol, SecType: w.SecType, Currency: w.Currency, Exchange: w.Exchange}
		if slices.ContainsFunc(pos.Stocks, func(p rpc.PositionView) bool {
			return p.ConID == w.ConID && p.Symbol == w.Symbol && p.Currency == w.Currency
		}) {
			continue
		}
		if !configured(c) {
			unassigned = append(unassigned, c)
		}
		fx := ledger[w.Currency].ExchangeRate
		if w.Currency == acct.BaseCurrency {
			fx = 1
		}
		evidence = append(evidence, risk.PortfolioTargetEvidence{ConID: w.ConID, Symbol: w.Symbol, Currency: w.Currency, FX: fx, Complete: w.ConID > 0 && w.SecType == "STK", InUniverse: true})
	}
	return evidence, unassigned
}

// Only one candidate is sized. Pending purchases of the chosen stock must
// resolve first: their quantity must never be bought again to fill a target gap.
func selectPortfolioAction(ctx context.Context, out *rpc.PortfolioPlanResult, snap rpc.TradeProposalSnapshot, size func(context.Context, rpc.AddParams) (*rpc.AddPlanResult, error)) {
	for _, p := range snap.Proposals {
		if p.PositionEffect != rpc.OrderPositionEffectReduce && p.PositionEffect != rpc.OrderPositionEffectClose {
			continue
		}
		out.Reductions = append(out.Reductions, p)
	}
	if slices.ContainsFunc(snap.Proposals, portfolioInstructionPending) {
		portfolioPlanHold(out, "portfolio_existing_instruction", "An existing automatic or queued instruction must resolve before a new portfolio action.")
		return
	}
	for _, p := range out.Reductions {
		if p.CoveredBy != "" {
			continue
		}
		reviewPortfolioReduction(out, snap, p)
		return
	}
	for _, r := range out.Targets {
		if r.Decision == "cannot_evaluate" || r.Decision == "review_reduction" {
			portfolioPlanHold(out, "portfolio_target_review", r.Symbol+": "+r.Reason)
			return
		}
	}
	for i, r := range out.Targets {
		if r.Decision != "add" {
			continue
		}
		add := sizePortfolioAdd(ctx, out, r, size)
		if add == nil {
			return
		}
		out.State, out.Reason = "review", "One addition is checked for review. Calculate again after its outcome before sizing another candidate."
		out.Next = &rpc.PortfolioPlanAction{Kind: "add", Add: add}
		for j := i + 1; j < len(out.Targets); j++ {
			if out.Targets[j].Decision == "add" {
				out.Targets[j].Decision, out.Targets[j].Reason = "wait_for_replan", "This desired addition has no reserved allowance; calculate again after the first action's outcome."
			}
		}
		return
	}
	out.State, out.Reason = "hold", "No configured target currently calls for an addition or reduction."
}

// portfolioInstructionPending reports a queued instruction or an automatic one
// that is authorised or already under way.
func portfolioInstructionPending(p rpc.TradeProposal) bool {
	return (p.Automatic != nil && (p.Automatic.PreAuthorised || slices.Contains([]string{rpc.TradeProposalAutomaticPending, rpc.TradeProposalAutomaticDeferred, rpc.TradeProposalAutomaticSubmitting, rpc.TradeProposalAutomaticSubmitted}, p.Automatic.State))) || p.Queued != nil
}

// reviewPortfolioReduction names an existing reduction or protection as the
// next action, or holds the plan while it cannot be reviewed as it stands.
func reviewPortfolioReduction(out *rpc.PortfolioPlanResult, snap rpc.TradeProposalSnapshot, p rpc.TradeProposal) {
	if !proposalUnblocked(snap, p) || p.Quantity <= 0 || p.Key == "" || p.Revision == "" {
		portfolioPlanHold(out, "portfolio_reduction_review", "A reduction or protection review needs resolution before adding exposure.")
		return
	}
	kind := "reduction"
	if p.Trail != nil || slices.Contains([]string{"STP", "STP LMT", "TRAIL", "TRAIL LIMIT"}, p.OrderType) {
		kind = "protection"
	}
	out.State, out.Reason = "review", "Review the existing exact proposal first, then calculate again after its outcome. No sale proceeds are credited."
	out.Next = &rpc.PortfolioPlanAction{Kind: kind, ProposalKey: p.Key, ProposalRevision: p.Revision}
}

// sizePortfolioAdd sizes the addition one target calls for, at most to the
// quantity the target desires, and confirms it against the target. It returns
// nil, with the plan held, when it cannot.
func sizePortfolioAdd(ctx context.Context, out *rpc.PortfolioPlanResult, r risk.PortfolioIntent, size func(context.Context, rpc.AddParams) (*rpc.AddPlanResult, error)) *rpc.AddPlanResult {
	p := rpc.AddParams{Contract: rpc.ContractParams{ConID: r.ConID, Symbol: r.Symbol, Currency: r.Currency, SecType: "STK", Exchange: "SMART"}, LimitPrice: *r.LimitPrice, Max: true}
	add, err := size(ctx, p)
	if err != nil || add == nil {
		portfolioPlanHold(out, "portfolio_add_unavailable", "The selected target's current addition could not be checked.")
		return nil
	}
	if len(add.Blockers) > 0 || !add.MaximumKnown || add.Quantity <= 0 {
		portfolioPlanHold(out, "portfolio_add_held", addBlockerText(add.StockAddPlan))
		return nil
	}
	if add.Protection == nil || add.Protection.PendingQuantity != 0 {
		portfolioPlanHold(out, "portfolio_pending_add", "A purchase commitment for the selected stock must resolve before filling its target gap.")
		return nil
	}
	if add.Quantity > r.DesiredQuantity {
		p.Max, p.Quantity = false, r.DesiredQuantity
		add, err = size(ctx, p) // Smaller quantities need their own fee/margin quote.
	}
	if err != nil || add == nil || !portfolioAddMatchesTarget(add, r, out) {
		portfolioPlanHold(out, "portfolio_add_changed", "The exact target quantity, position, policy or regime could not be confirmed; calculate again.")
		return nil
	}
	if add.BaseCurrency != out.BaseCurrency || r.TargetPctNLV == nil || !positiveFinite(add.UnderlyingPctAfter) || add.UnderlyingPctAfter > *r.TargetPctNLV || (!p.Max && add.Quantity != p.Quantity) {
		portfolioPlanHold(out, "portfolio_target_changed", "The checked addition does not fit the target under its current currency and account valuation; calculate again.")
		return nil
	}
	return add
}

// portfolioAddMatchesTarget reports an unblocked addition of the target's own
// contract, limit and starting quantity, reviewed under the plan's policy and
// regime, with no purchase of it pending.
func portfolioAddMatchesTarget(add *rpc.AddPlanResult, r risk.PortfolioIntent, out *rpc.PortfolioPlanResult) bool {
	return len(add.Blockers) == 0 && add.Quantity > 0 && add.Quantity <= r.DesiredQuantity && add.Review != nil && add.Review.PolicyFingerprint == out.PolicyFingerprint && add.Review.RegimeStage == out.Regime && add.Review.RegimeAsOf.Equal(out.RegimeAsOf) && add.Contract.ConID == r.ConID && add.Contract.Symbol == r.Symbol && add.Contract.Currency == r.Currency && add.Contract.SecType == "STK" && add.LimitPrice == *r.LimitPrice && r.QuantityBefore != nil && add.Before == *r.QuantityBefore && add.Protection != nil && add.Protection.PendingQuantity == 0
}
