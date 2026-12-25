// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"slices"

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/register"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Allocations (internal-docs/design/mandate-risk-budget.md, "Risk
// allocations"): the machine has its own seat. The machine's allocation is
// only as big as what it actually runs: each machine sleeve's stage times its
// allocation. The owner has the rest. Each position stays in the sleeve of
// whoever opened it, and the core's pinned contract is reserved to the core.
// The additions gate refuses an order that takes its own sleeve over its
// allocation, on top of every whole-book check; the forced reduction cuts the
// sleeve furthest over its allocation first.

// registerRules is the compiled rule catalogue as this daemon runs it
// (internal-docs/design/strategy-register.md).
func (s *Server) registerRules() []register.Rule {
	return register.Catalogue()
}

// resolvedRegister is the policy's strategy register against this build's
// rules: each entry's effective stage and the part of its risk allocation it
// reserves. The allocation plan, the core's buy and the shadow record read
// this one result.
func (s *Server) resolvedRegister(c *risk.Constitution) []register.Resolved {
	if c == nil || c.Mandate == nil {
		return nil
	}
	return register.Resolve(c.Mandate.Register(), s.registerRules())
}

// resolvedCore is the core's entry in a resolved register, or false while
// the constitution carries no [mandate.core].
func resolvedCore(resolved []register.Resolved) (register.Resolved, bool) {
	for _, r := range resolved {
		if r.Entry.Form == risk.StrategyFormCore {
			return r, true
		}
	}
	return register.Resolved{}, false
}

// mandateCoreContracts are the core's contracts, reserved to the core
// whoever buys them: the line IBKR lists under the core's ISIN and the one
// the core last used (core_resolve.go, since the policy names only the
// fund and its currency), and a
// written [mandate.core] con_id. None before the first resolution with no
// con_id written; the core then runs nothing, so it has no allocation to keep,
// and a holding is adopted once the contract is known.
func (s *Server) mandateCoreContracts(ctx context.Context, c *risk.Constitution) []int {
	if c == nil || c.Mandate == nil || c.Mandate.Core == nil {
		return nil
	}
	out := s.coreContractIDs(ctx)
	if p := c.Mandate.Core.ConID; p != nil && *p > 0 && !slices.Contains(out, *p) {
		out = append(out, *p)
	}
	return out
}

// mandateOverBudgetHolds says why a book over budget holds an order of
// sleeve, or "" when the sleeve may keep adding inside its own risk
// allocation: not at the maximum loss, where
// the book goes to its hedges, and not while the sleeve is over its own
// allocation or its allocation cannot be measured.
func mandateOverBudgetHolds(v *mandate.Verdict, sleeve, ccy string) string {
	if v == nil || !v.Capital.Known || !(v.Capital.BudgetAnnualSD > 0) || !(v.Capital.Room > 0) {
		return "at the maximum loss no sleeve adds"
	}
	allocation, ok := v.Allocation(sleeve)
	if !ok {
		return "the risk allocations cannot be measured"
	}
	if over, alone := mandatebook.SleeveOver(allocation); over {
		return mandatebook.AllocationOverSentence(sleeve, allocation, mandatebook.MachineAllocations(*v), "", mandatebook.SleeveUse(allocation, alone), alone, ccy)
	}
	return ""
}

// mandateVerdictHolds judges a risk-adding order of sleeve on the standing
// verdict, one reading for the order gate and the strategy decision step,
// so the two never disagree: within the budget it
// passes; over it (over, reduce) it passes while the sleeve adds inside its
// own risk allocation (mandateOverBudgetHolds), and overBudget then says the
// whole-book budget check does not bind the order; an unknown verdict, or
// none, holds every addition. The sentence is the gate's refusal.
func mandateVerdictHolds(v *mandate.Verdict, sleeve, ccy string) (why string, overBudget bool) {
	if v == nil {
		return "no verdict has been measured for the policy in force yet", false
	}
	switch v.Status {
	case mandate.StatusWithin:
		return "", false
	case mandate.StatusOver, mandate.StatusReduce:
		if why := mandateOverBudgetHolds(v, sleeve, ccy); why != "" {
			return mandatebook.StatusSentence(v, ccy) + "; " + why, false
		}
		return "", true
	default:
		return mandatebook.StatusSentence(v, ccy), false
	}
}

// verdictCurrency is a verdict's base currency, "" without one.
func verdictCurrency(v *mandate.Verdict) string {
	if v == nil {
		return ""
	}
	return v.BaseCurrency
}

// mandateAllocationRefusal judges an order's sleeve: a sleeve over its
// allocation adds nothing, as a book over budget adds nothing, and an addition
// must leave its sleeve inside its allocation on the book with the order added.
// Nil when it fits, or when the evaluations carry no allocations (no plan).
func mandateAllocationRefusal(sleeve string, standing *mandate.Verdict, with mandate.Verdict, ccy, open string) *rpc.TradingBlocker {
	const action = "Size it smaller, or reduce in the same sleeve first; `canary mandate` has each sleeve's allocation."
	if standing != nil {
		if allocation, ok := standing.Allocation(sleeve); ok {
			if over, alone := mandatebook.SleeveOver(allocation); over {
				return &rpc.TradingBlocker{Code: mandateBudgetCode, Action: action,
					Message: "Mandate budget: " + mandatebook.AllocationOverSentence(sleeve, allocation, mandatebook.MachineAllocations(*standing), "", mandatebook.SleeveUse(allocation, alone), alone, ccy) + "; this order adds risk." + open}
			}
		}
	}
	allocation, ok := with.Allocation(sleeve)
	if !ok {
		return nil
	}
	over, alone := mandatebook.SleeveOver(allocation)
	if !over {
		return nil
	}
	return &rpc.TradingBlocker{Code: mandateBudgetCode, Action: action,
		Message: "Mandate budget: with this order " + mandatebook.AllocationOverSentence(sleeve, allocation, mandatebook.MachineAllocations(with), "would", mandatebook.SleeveUse(allocation, alone), alone, ccy) + "." + open}
}
