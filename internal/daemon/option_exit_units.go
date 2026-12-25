// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A multi-leg unit is one virtual position: every current strategy, whatever
// its source, and every ambiguous underlying. Its exit rules read the unit's
// net premium paid against its net close value at fresh leg quotes, never one
// leg alone, so no leg of a spread is ever sold on its own and no leg needs an
// owner declaration. A unit closes through the strategy workflow or at the
// broker; a single-leg proposal order cannot carry it.

// optionExitUnitHedge reports whether the unit is portfolio protection: a
// long hedge-listed put leg whose measured whole-book role is not directional,
// or a long call leg covering a short. Protection is never sold on a loss.
func (e *proposalEngine) optionExitUnitHedge(unit optionexit.Unit, pos *rpc.PositionsResult, pol risk.RulebookPolicy, evidence optionexit.Evidence) (bool, string) {
	role := risk.IndexPutRoleDirectional
	for _, leg := range unit.Legs {
		if leg.Ratio <= 0 {
			continue
		}
		row := leg.Row
		if strings.EqualFold(strings.TrimSpace(row.Right), "P") && pol.IsHedgeSymbol(row.Symbol) {
			allowed, measured := optionexit.EconomicRole(row, pol, optionexit.EvidenceAt(evidence, e.clock()))
			if evidence.Closed && e.optionExitPreviouslyProtection(row.ConID) {
				allowed, measured = false, risk.IndexPutRoleProtection
			}
			if !allowed || measured != risk.IndexPutRoleDirectional {
				return true, measured
			}
		}
		if optionexit.CallHedge(row, pos, pol) {
			return true, risk.IndexPutRoleProtection
		}
	}
	return false, role
}

// unitHighWater carries the profit trail's high-water mark across refreshes
// from the last published row of the same unit, with the net premium paid per
// share and the unit count it was recorded against, so a change in either
// resets it. A daemon restart starts it again from the current value.
func (e *proposalEngine) unitHighWater(key string) risk.OptionExitHighWater {
	if e == nil {
		return risk.OptionExitHighWater{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.snapshot.Proposals {
		if p.Key == key && p.Unit != nil && p.Unit.HighWaterPerShare != nil {
			return risk.OptionExitHighWater{PerShare: *p.Unit.HighWaterPerShare, CostPremium: p.Unit.CostPerShare, Quantity: float64(p.Unit.Units)}
		}
	}
	return risk.OptionExitHighWater{}
}

// unitExitProposals evaluates every unit with the approved long-premium exit
// rules: the Rulebook loss line on net premium paid, and a profit trail Canary
// manages itself from the unit's high-water close value, since a broker trail
// cannot follow a combo. A unit held as a hedge raises nothing, and neither
// does one no rule applies to yet.
func (e *proposalEngine) unitExitProposals(ctx context.Context, in proposalrow.Inputs, book optionexit.Book) []rpc.TradeProposal {
	var out []rpc.TradeProposal
	for _, unit := range book.Units {
		if hedge, _ := e.optionExitUnitHedge(unit, in.Pos, book.Rulebook, book.Evidence); hedge {
			continue
		}
		p, ok := optionexit.UnitRow(in, unit, book.Rulebook.ExitActLossPct, book.Evidence.Closed,
			func(row rpc.PositionView) (rpc.PositionView, string) { return e.optionExitExactQuote(ctx, row) }, e.unitHighWater)
		if !ok {
			continue
		}
		proposalrow.SetOptionExitReadiness(&p, book.Evidence.Closed)
		proposalrow.ApplyMarketEvents(&p, in.MarketEvents)
		if !e.isIgnored(in.Scope, p.Key) {
			out = append(out, p)
		}
	}
	return out
}

// unitProposalOrderBlockers refuses to route a unit through the single-leg
// proposal order path; the unit's own route is on the record.
func unitProposalOrderBlockers(p rpc.TradeProposal) []rpc.TradingBlocker {
	if p.Unit == nil && !strings.EqualFold(p.SecType, "BAG") {
		return nil
	}
	route := "close the unit through the strategy workflow"
	if p.Unit != nil && p.Unit.Route != "" {
		route = p.Unit.Route
	}
	return []rpc.TradingBlocker{{Code: "strategy_workflow_required", Message: "a multi-leg unit cannot be previewed or submitted as a single-leg proposal order", Action: route}}
}
