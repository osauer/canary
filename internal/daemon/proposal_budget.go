// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/premiumbudget"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// resolveBudgetInput honours the test seam, else reads the daemon's own
// risk-policy manager and capital state.
func (e *proposalEngine) resolveBudgetInput(acct *rpc.AccountResult, now time.Time) premiumbudget.Input {
	if e != nil && e.budgetInput != nil {
		return e.budgetInput(acct, now)
	}
	return e.budgetGovernorInput(acct, now)
}

// premiumbudget.Input resolves the active constitution and its capital report
// for the connected account. A daemon without the risk-policy manager (tests,
// or a build that never installed it) reads as no constitution.
func (e *proposalEngine) budgetGovernorInput(acct *rpc.AccountResult, now time.Time) premiumbudget.Input {
	var server *Server
	if e != nil {
		server = e.server
	}
	// One read, so the review state named on the rows is the one of the
	// policy the limits come from.
	rulebook, rulebookStatus := server.activeRulebookPolicy()
	in := premiumbudget.Input{Rulebook: rulebook, RulebookStatus: rulebookStatus}
	if server != nil {
		// The Rulebook's own current verdict, exactly as the stress read
		// takes it: bound to this broker scope and policy, never re-measured.
		in.Rules, _ = server.cachedRulebookResult(server.currentRulebookBinding(), rulesPreviewTTL, server.orderNow().UTC())
	}
	if acct != nil && stateio.AccountDataCurrent(acct.Authority) && acct.AccountID == acct.Authority.Scope.AccountID &&
		acct.Authority.Fields != nil && acct.Authority.Fields.BaseCurrency && normCcy(acct.BaseCurrency) != "" {
		in.AccountBaseCurrency = normCcy(acct.BaseCurrency)
		if acct.Authority.Fields.NetLiquidation && positiveFinite(acct.NetLiquidation) {
			in.NLVBase = new(acct.NetLiquidation)
		}
		// Legacy scalar zeros are not evidence that the broker observed zero.
		if acct.Authority.Fields.AvailableFunds && !math.IsNaN(acct.AvailableFunds) && !math.IsInf(acct.AvailableFunds, 0) {
			in.AvailableFundsBase = new(acct.AvailableFunds)
		}
	}
	if e != nil && e.server != nil {
		stage, carried := e.server.rulebookRegimeStage(in.Rulebook, now)
		in.RegimeStage, in.RegimeStageCarried = stage.Bucket, carried
		if limits := e.server.orderLimitsInForce(in.AccountBaseCurrency); limits.Complete {
			in.OrderCapBase, in.MaxOptionContracts = limits.CapBase, limits.MaxOptionContracts
		}
	}
	if e == nil || e.server == nil || e.server.policies.riskPolicies == nil || e.server.policies.riskCapital == nil {
		return in
	}
	authority := e.server.acceptedRiskPolicy(now)
	res := e.server.policyResultForEvaluation(acct, nil, authority, now)
	in.Constitution, in.Capital, in.Unapproved = authority.policy, res.Capital, res.Unapproved
	return in
}

// budgetOrderGate sizes the plan's orders with the order gate's own test.
func budgetOrderGate(input premiumbudget.Input, pos *rpc.PositionsResult) premiumbudget.OrderSize {
	return newBudgetGate(input, pos).size
}

// budgetGate sizes one governor order as the order gate will judge it, as the
// forced reduction does. Sized by max_order_notional alone, a card could ask
// for more contracts than [order_limits] max_option_contracts admits, and the
// gate would refuse it at the send. The money caps hold every order; an
// option order past the contract cap stands only where the gate would pass it
// as a delta-reducing exit, each line judged against the book as the lines
// ranked before it leave it.
type budgetGate struct {
	base      string
	capBase   float64
	contracts int
	exits     *deltaExitPlan
}

func newBudgetGate(input premiumbudget.Input, pos *rpc.PositionsResult) *budgetGate {
	g := &budgetGate{base: holdings.BaseCurrency(pos), capBase: input.OrderCapBase, contracts: input.MaxOptionContracts}
	if g.capBase > 0 || g.contracts > 0 {
		g.exits = &deltaExitPlan{pos: pos, pol: input.Rulebook}
	}
	return g
}

// size is the most contracts one order of row may sell toward want, and the
// words for what holds it there.
func (g *budgetGate) size(row rpc.PositionView, want int, maxOrderNotional float64) (int, string) {
	limit, heldBy := premiumbudget.OrderLimit(row, maxOrderNotional), fmt.Sprintf("max_order_notional %.0f", maxOrderNotional)
	if g == nil {
		return limit, heldBy
	}
	// A row without its exchange rate cannot be held to a cap in the base
	// currency; the gate judges that order itself.
	if _, rated := bookdelta.BaseRate(row, g.base); rated && g.capBase > 0 {
		if byCap := mandateMoneyOrderLimit(row, g.base, 0, g.capBase); byCap > 0 && (limit <= 0 || byCap < limit) {
			limit, heldBy = byCap, "the order cap in force"
		}
	}
	qty := want
	if limit > 0 {
		qty = min(qty, limit)
	}
	if g.contracts > 0 && orderbook.WireSecType(row.SecType) == "OPT" && qty > g.contracts && !g.exits.admits(row, rpc.OrderActionSell, qty) {
		limit, heldBy, qty = g.contracts, fmt.Sprintf("max_option_contracts %d", g.contracts), g.contracts
	}
	g.exits.record(row, rpc.OrderActionSell, qty)
	return limit, heldBy
}

// budgetReductionProposals turns a plan into proposals. Every row is a SELL
// that reduces or closes; blockers name what would stop the order in active
// mode, and shadow mode adds shadow_mode in front of them. An ignored row's
// line leaves the plan, which moves on to the next candidate.
func (e *proposalEngine) budgetReductionProposals(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, input premiumbudget.Input, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, scope stateio.BrokerScope, now time.Time) ([]rpc.TradeProposal, *rpc.TradeProposalBudgetStatus) {
	bucket := policy.Buckets.BudgetReduction
	if !bucket.On() {
		return nil, nil
	}
	if e != nil && input.Ignored == nil {
		input.Ignored = func(key string) bool { return e.isIgnored(scope, key) }
	}
	var locksErr error
	if e != nil && e.server != nil {
		var locks rpc.HoldingLocks
		locks, locksErr = e.server.holdingLocks(context.Background())
		resolved := locks.Resolve(pos)
		input.Locked = func(conID int) bool { return locksErr != nil || resolved.Locked(conID) }
	}
	out, st := premiumbudget.Rows(proposalrow.Inputs{Policy: policy, Status: status, Acct: acct, Pos: pos, Sources: sources, MarketEvents: marketEvents, Scope: scope, Now: now}, input, budgetOrderGate)
	if locksErr != nil {
		st.Reason = strings.TrimSpace(st.Reason + " The locked holdings list cannot be confirmed; budget reductions are held.")
	}
	out = slices.DeleteFunc(out, func(p rpc.TradeProposal) bool { return e != nil && e.isIgnored(scope, p.Key) })
	st.Rows = len(out)
	return out, &st
}

// shadowProposalBlockers is the preview and submit refusal for a shadow row.
// It reads the flag, not the bucket, so any future shadow-mode bucket is
// refused the same way.
func shadowProposalBlockers(p rpc.TradeProposal) []rpc.TradingBlocker {
	if !p.Shadow {
		return nil
	}
	if p.Bucket == rpc.TradeProposalBucketCashSweep {
		return []rpc.TradingBlocker{cashSweepShadowBlocker()}
	}
	return []rpc.TradingBlocker{premiumbudget.ShadowBlocker()}
}

// budgetHoldingLockBlockers guards automatic budget sales independently of
// the generated snapshot. A keep-list change may follow a proposal's notice.
// Protective exits and explicit single-holding reductions keep their own
// authority; this check applies only to the discretionary budget sweep.
func (e *proposalEngine) budgetHoldingLockBlockers(ctx context.Context, p rpc.TradeProposal) []rpc.TradingBlocker {
	if p.Bucket != rpc.TradeProposalBucketBudgetReduction {
		return nil
	}
	if e == nil || e.server == nil {
		return []rpc.TradingBlocker{{Code: "holding_locks_unavailable", Message: "The locked holdings list cannot be confirmed; budget reductions are held."}}
	}
	locks, err := e.server.holdingLocks(ctx)
	if err != nil {
		return []rpc.TradingBlocker{{Code: "holding_locks_unavailable", Message: "The locked holdings list cannot be confirmed; budget reductions are held."}}
	}
	if _, locked := locks.Match(p.Contract.Symbol, p.Contract.ConID); locked {
		return []rpc.TradingBlocker{{Code: "holding_locked", Message: "This holding is locked; the budget sweep cannot sell it.", Action: "Unlock it first, or reduce it on its own."}}
	}
	return nil
}
