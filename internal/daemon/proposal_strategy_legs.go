// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/mandatecut"
	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A held strategy trades as whole units. A rule that measures one contract
// (theta hygiene, the issuer trim, the protection trim, the budget governor,
// an exit) knows nothing of the legs that contract is held against: selling a
// spread's long put alone leaves its short put uncovered. So no generated row
// is a sendable single-contract order for a leg of a strategy. Two mechanisms
// hold that, in this file:
//
//   - optionexit.HoldStrategyLegs is the last word on every generated book. It blocks
//     any single-contract option row whose contract is a leg of a strategy or
//     sits on an underlying whose legs cannot be grouped, whatever bucket
//     raised it, so a new rule cannot forget the check.
//   - A rule whose cut translates into whole units proposes the units
//     instead (optionexit.StrategyUnitRow): the protection trim does.
//
// The scope is optionexit.StrategyScope's, the one the exits, the budget
// governor and the forced reduction already use: a pair of long options the
// operator declared independent exits for, contract by contract, keeps its
// per-leg rows.

// strategyUnitCut turns a cut of cut contracts of one leg into whole units of
// its strategy, held to the caps a forced cut is held to. Units are rounded
// down, so the order never trades more of the leg than the rule asked for.
// The money caps read the order's gross premium (every leg at its mark, as
// the strategy preview prices it), and the option contract cap binds the
// largest leg; the delta-reducing exemption is a single contract's test and
// does not lift it here. ok is false where no whole unit fits: the leg's row
// then stays, blocked by optionexit.HoldStrategyLegs.
func strategyUnitCut(pos *rpc.PositionsResult, s rpc.PositionStrategy, row rpc.PositionView, cut int, sizing mandateReductionInput, baseCcy string) (units int, waits string, ok bool) {
	rows := map[int]rpc.PositionView{}
	for _, held := range pos.Options {
		rows[held.ConID] = held
	}
	legRatio, maxRatio, gross := 0, 0, 0.0
	for _, leg := range s.Legs {
		held, found := rows[leg.Contract.ConID]
		if !found || held.Multiplier != row.Multiplier || !strings.EqualFold(strings.TrimSpace(held.Currency), strings.TrimSpace(row.Currency)) {
			return 0, "", false
		}
		ratio := optionexit.AbsUnit(leg.Ratio)
		maxRatio = max(maxRatio, ratio)
		if leg.Contract.ConID == row.ConID {
			legRatio = leg.Ratio
		}
		mark := math.Abs(held.Mark)
		if mark <= 0 {
			mark = math.Abs(held.ValuationMark)
		}
		if mark <= 0 {
			return 0, "", false
		}
		gross += float64(ratio) * mark
	}
	if legRatio <= 0 || maxRatio <= 0 {
		return 0, "", false
	}
	wanted := min(cut/legRatio, s.Units)
	if wanted <= 0 {
		return 0, "", false
	}
	if sizing.MaxOptionContracts > 0 {
		if sizing.MaxOptionContracts = sizing.MaxOptionContracts / maxRatio; sizing.MaxOptionContracts <= 0 {
			return 0, "", false
		}
	}
	sizing.Exits = nil
	unit := row
	unit.Mark, unit.ValuationMark, unit.Quantity = gross, gross, float64(s.Units)
	units, waits = mandateCycleQuantity(&mandatecut.Cut{Row: unit, Full: s.Units, Step: 1, Units: wanted}, sizing, baseCcy)
	return units, waits, units > 0
}
