// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package briefrows

import (
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

const (
	briefMoverLimit = 3
)

// Movers aggregates daily P&L by underlying — the same basis as the
// Underlyings panel — so the two surfaces reconcile. The residual beyond the
// top rows is disclosed so the row's implied total matches the account-level
// daily attribution instead of silently truncating.
func Movers(pos *rpc.PositionsResult, sessionOpen bool) rpc.BriefMoversRow {
	detail := "daily P&L by underlying, largest absolute first; position-level sums can differ from the account row by fees and FX"
	if !sessionOpen {
		detail += " (market closed — broker running values at off-session marks)"
	}
	row := rpc.BriefMoversRow{BriefRowState: briefview.OKState(detail)}
	for _, group := range pos.ByUnderlying {
		if group.GroupDailyPnLBase != nil {
			row.Rows = append(row.Rows, rpc.BriefMover{Symbol: strings.ToUpper(group.Underlying), DailyPnLBase: *group.GroupDailyPnLBase})
		}
	}
	sort.SliceStable(row.Rows, func(i, j int) bool {
		return math.Abs(row.Rows[i].DailyPnLBase) > math.Abs(row.Rows[j].DailyPnLBase)
	})
	if len(row.Rows) > briefMoverLimit {
		var rest float64
		for _, mover := range row.Rows[briefMoverLimit:] {
			rest += mover.DailyPnLBase
		}
		row.OtherPnLBase = &rest
		row.OtherCount = len(row.Rows) - briefMoverLimit
		row.Rows = row.Rows[:briefMoverLimit]
	}
	if len(row.Rows) == 0 {
		row.BriefRowState = briefview.DegradedState("no per-underlying daily P&L values are available")
	}
	return row
}

// PremiumAtRisk sums the market value of the long options, and counts the legs
// it had to leave out.
func PremiumAtRisk(pos *rpc.PositionsResult, base string) rpc.BriefMoneyCoverageRow {
	row := rpc.BriefMoneyCoverageRow{BriefRowState: briefview.OKState("long-option market value in base currency"), BaseCurrency: base}
	var sum float64
	for _, p := range pos.Options {
		if p.Quantity <= 0 {
			continue
		}
		if p.MarketValueBase == nil {
			row.ExcludedLegs++
			continue
		}
		sum += *p.MarketValueBase
		row.IncludedLegs++
	}
	if row.IncludedLegs > 0 {
		row.AmountBase = new(sum)
	}
	if row.ExcludedLegs > 0 {
		row.BriefRowState = briefview.DegradedState(fmt.Sprintf("%d long option %s excluded because base market value is unavailable", row.ExcludedLegs, wording.PluralNoun(row.ExcludedLegs, "leg")))
	} else if row.IncludedLegs == 0 {
		row.BriefRowState = briefview.OKState("no long option positions")
		zero := 0.0
		row.AmountBase = &zero
	}
	return row
}

// HedgeCost sums a day's theta of the long index puts, and counts the legs it
// had to leave out.
func HedgeCost(pos *rpc.PositionsResult, base string, pol risk.RulebookPolicy) rpc.BriefMoneyCoverageRow {
	row := rpc.BriefMoneyCoverageRow{BriefRowState: briefview.OKState("daily theta of long index puts"), BaseCurrency: base}
	var sum float64
	for _, p := range pos.Options {
		candidate := p.Quantity > 0 && strings.EqualFold(p.Right, "P") && pol.IsHedgeSymbol(p.Symbol)
		if !candidate {
			continue
		}
		if p.Delta == nil || p.Underlying == nil || p.Theta == nil {
			row.ExcludedLegs++
			continue
		}
		value := *p.Theta * p.Quantity * float64(max(p.Multiplier, 1))
		if rate, ok := bookdelta.BaseRate(p, base); ok {
			value *= rate
		} else {
			row.ExcludedLegs++
			continue
		}
		sum += value
		row.IncludedLegs++
	}
	if row.IncludedLegs > 0 {
		row.AmountBase = new(sum)
	}
	if row.ExcludedLegs > 0 {
		row.BriefRowState = briefview.DegradedState(fmt.Sprintf("%d long index-put %s excluded because Greeks, theta, or FX are unavailable", row.ExcludedLegs, wording.PluralNoun(row.ExcludedLegs, "leg")))
	} else if row.IncludedLegs == 0 {
		row.BriefRowState = briefview.OKState("no long index puts")
		zero := 0.0
		row.AmountBase = &zero
	}
	return row
}

// briefPremiumPctOfRiskCapital measures the premium-at-risk amount against the
// declared risk capital the capital row carries. Nil when either side is
// missing; a zero premium over an approved budget is a genuine 0%.
func briefPremiumPctOfRiskCapital(premium rpc.BriefMoneyCoverageRow, capital rpc.BriefCapitalRow) *float64 {
	if premium.AmountBase == nil || capital.DeclaredRiskCapitalBase == nil || *capital.DeclaredRiskCapitalBase <= 0 {
		return nil
	}
	pct := *premium.AmountBase / *capital.DeclaredRiskCapitalBase * 100
	return &pct
}
