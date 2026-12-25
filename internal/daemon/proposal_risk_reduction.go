// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/rulefacts"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The risk-reduction bucket trims an issuer at
// rule 1's act level back to its watch level on the Rulebook's own
// worst-case-loss measure; the levels live in rulebook-policy.toml.

// issuerConcentrationInputs maps the book into the Rulebook's issuer inputs
// exactly as the canonical evaluation does, so the risk-reduction bucket trims
// on rule 1's own measurement rather than a second one. It issues no broker
// read and starts no background refresh.
func (e *proposalEngine) issuerConcentrationInputs(ctx context.Context, acct *rpc.AccountResult, pos *rpc.PositionsResult, now time.Time) (risk.RuleInputs, risk.RulebookPolicy, bool) {
	pol := e.rulebookPolicy()
	if acct == nil || pos == nil || !positiveFinite(acct.NetLiquidation) {
		return risk.RuleInputs{}, pol, false
	}
	baseCcy := normCcy(acct.BaseCurrency)
	names := rulefacts.Names(pos, pol, baseCcy)
	var earnings map[string]risk.EarningsInput
	if e != nil && e.server != nil {
		e.server.attachRulebookLiquidity(ctx, names, pos, now, false)
		earnings, _ = e.server.assembleEarnings(ctx, names, pol, marketcal.New(), now, false)
		names = rulefacts.EconomicNames(names, earnings)
	}
	return risk.RuleInputs{
		AsOf: now, BaseCurrency: baseCcy,
		Positions: risk.SourceState{Healthy: true}, Account: risk.SourceState{Healthy: true},
		NLVBase: new(acct.NetLiquidation), Names: names, Earnings: earnings,
	}, pol, true
}

// riskReductionProposals trims every issuer at rule 1's act level back to its
// watch level on the same worst-case-loss measure.
// Cost-ranked alternatives (rolls, collars, trims spread across legs) are a
// later step; each issuer gets one reduce-only order on the leg that loses
// most at its worst price.
func (e *proposalEngine) riskReductionProposals(ctx context.Context, policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, now time.Time) []rpc.TradeProposal {
	in, pol, ok := e.issuerConcentrationInputs(ctx, acct, pos, now)
	if !ok {
		return nil
	}
	var out []rpc.TradeProposal
	for _, issuer := range risk.EvaluateIssuerConcentration(in, pol) {
		if issuer.Status != risk.RuleStatusAct || len(issuer.Exposure.Lines) == 0 {
			continue
		}
		plan, ok := risk.PlanIssuerTrim(in, pol, issuer.Exposure.Lines[0])
		if !ok {
			continue
		}
		row, found := riskReductionRow(pos, plan)
		if !found {
			continue
		}
		p, ok := proposalrow.RiskReductionRow(policy, status, plan, row, *in.NLVBase, in.BaseCurrency, sources, now)
		if !ok {
			continue
		}
		for _, group := range pos.ByUnderlying {
			if strings.EqualFold(group.Underlying, plan.Symbol) {
				p.MarketValuePctNLV = cloneFloat64Ptr(group.GroupMarketValuePctNLV)
				proposalrow.AddGroupContext(&p, group, acct)
				break
			}
		}
		out = append(out, p)
	}
	return out
}

// riskReductionRow finds the position row a trim plan reduces: the largest
// stock row of the line, or the option row with the plan's leg description.
func riskReductionRow(pos *rpc.PositionsResult, plan risk.IssuerTrimPlan) (rpc.PositionView, bool) {
	var best rpc.PositionView
	found := false
	if plan.Stock {
		for _, row := range pos.Stocks {
			if strings.EqualFold(strings.TrimSpace(row.Symbol), plan.Symbol) && bookdelta.IsStockType(row.SecType) &&
				row.Quantity != 0 && (!found || math.Abs(row.Quantity) > math.Abs(best.Quantity)) {
				best, found = row, true
			}
		}
		return best, found
	}
	for _, row := range pos.Options {
		if row.Quantity != 0 && bookdelta.OptionDesc(row) == plan.Leg {
			return row, true
		}
	}
	return rpc.PositionView{}, false
}
