// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package strategymonth

import (
	"slices"

	"github.com/osauer/canary/v5/internal/core"
	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/mandate"
)

// ShadowBook is the book a live strategy would be judged on: a copy of the
// kept book with the strategy's paper position in its sleeve, and its
// allocation counted as if reserved at scalePct. The account's units of the
// strategy's reserved contracts (the core's fund: every unit is the core's,
// so real units would otherwise count twice) are replaced by the paper
// position; a strategy that reserves nothing keeps the owner's real units of
// the fund beside its own leg, placed in its sleeve.
func ShadowBook(in *mandate.Input, k *Line, sleeve string, reserved []int, held int, price, scalePct float64) *mandate.Input {
	book := *in
	book.Legs = nil
	template := mandate.Leg{ID: mandatebook.ContractLegID(k.ConID), Symbol: k.Symbol, Underlying: k.Symbol, Kind: mandate.KindStock, Multiplier: 1, Currency: k.Currency, Spot: price, ISIN: k.ISIN}
	ids := map[string]bool{}
	for _, id := range reserved {
		ids[mandatebook.ContractLegID(id)] = true
	}
	placed := ""
	for _, l := range in.Legs {
		if l.ID == template.ID {
			template.Symbol, template.Underlying = l.Symbol, l.Underlying
			if l.Spot > 0 {
				template.Spot = l.Spot
			}
		}
		if ids[l.ID] || l.ID == template.ID && len(reserved) > 0 {
			continue
		}
		book.Legs = append(book.Legs, l)
	}
	if len(reserved) == 0 {
		// Not reserved: the paper position is a leg of its own in the
		// strategy's sleeve, beside the owner's real units.
		template.ID = mandatebook.SleeveLegID(sleeve, k.ConID)
		placed = sleeve
	}
	if held > 0 {
		template.Quantity = float64(held)
		book.Legs = append(book.Legs, template)
	}
	if plan := in.Allocations; plan != nil {
		copied := &mandate.AllocationPlan{Placed: plan.Placed, Machine: slices.Clone(plan.Machine)}
		for i := range copied.Machine {
			if copied.Machine[i].Sleeve == sleeve {
				copied.Machine[i].StagePct = scalePct
			}
		}
		if placed != "" {
			copied = copied.WithPlaced(template.ID, placed)
		}
		book.Allocations = copied
	}
	return &book
}

// HeadroomFits reports whether the book with q more shares of the
// strategy's contract stays at most at core.HeadroomFactor of the budget,
// carries no gap-cap breach, keeps the strategy's own gap at most at that
// share of its cap, and keeps its sleeve inside its allocation: the forced
// reduction's target with margin, so a buy cannot set up a forced sale by
// itself (core-sleeve.md §3; review B1), and the gate's allocation check
// (allocations). The leg is judged in the strategy's sleeve; a
// non-core strategy's leg is its own, so the owner's real units of the fund
// are never moved into its sleeve.
func HeadroomFits(book *mandate.Input, k *Line, sleeve string, q int, price float64, standing *mandate.Verdict, overBudget bool) bool {
	if book == nil || k == nil {
		return false
	}
	if q <= 0 {
		return true
	}
	real := mandatebook.ContractLegID(k.ConID)
	leg := mandate.Leg{ID: real, Symbol: k.Symbol, Underlying: k.Symbol, Kind: mandate.KindStock, Quantity: float64(q), Multiplier: 1, Currency: k.Currency, Spot: price, ISIN: k.ISIN}
	// A line the plan reserves to the sleeve is the sleeve's leg itself
	// (strategy_placement.go); otherwise a non-core strategy's units are a
	// leg of their own beside the owner's real units, which stay the owner's.
	if sleeve != mandate.SleeveCore && book.Allocations.SleeveOf(real) != sleeve {
		leg.ID = mandatebook.SleeveLegID(sleeve, k.ConID)
	}
	for _, l := range book.Legs {
		if l.ID == real || l.ID == leg.ID {
			leg.Symbol, leg.Underlying = l.Symbol, l.Underlying // the held line's names, so the merged leg is one underlying
			if l.Spot > 0 {
				leg.Spot = l.Spot
			}
		}
	}
	judged := mandate.WithLeg(*book, leg)
	if sleeve != mandate.SleeveCore {
		judged.Allocations = judged.Allocations.WithPlaced(leg.ID, sleeve)
	}
	with := mandate.Evaluate(judged)
	if with.Status == mandate.StatusUnknown || with.Risk == nil || with.Stresses == nil {
		return false
	}
	// The whole-book checks as the gate applies them (mandate_verdict.go),
	// with the row's margin: the book at most at HeadroomFactor of the
	// budget, unless it is over the budget already and the sleeve adds
	// inside its own allocation; no gap-cap
	// breach created or deepened, and the strategy's own gap at most at
	// that share of its cap; the sleeve inside its allocation by use and on
	// its own risk (mandatebook.SleeveOver), as the gate binds it.
	if !overBudget && with.Risk.SDAnnualBase > core.HeadroomFactor*with.Capital.BudgetAnnualSD {
		return false
	}
	if _, added := mandatebook.GapBreachAdded(standing, with); added {
		return false
	}
	for _, u := range with.Underlyings {
		if u.Underlying == leg.Underlying && u.GapLossBase > core.HeadroomFactor*u.GapCapBase {
			return false
		}
	}
	if allocation, ok := with.Allocation(sleeve); ok {
		if over, _ := mandatebook.SleeveOver(allocation); over {
			return false
		}
	}
	return true
}
