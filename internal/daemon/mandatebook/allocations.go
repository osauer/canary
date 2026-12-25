// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"fmt"
	"maps"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/register"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// AllocationPlan is the allocation plan of the policy in force on the
// register's placement of the book: each placed leg in its sleeve, the core's
// lines in the core's and each entry's own units in its own.
func AllocationPlan(c *risk.Constitution, resolved []register.Resolved, placed map[string]string, legs []mandate.Leg) *mandate.AllocationPlan {
	if c == nil || c.Mandate == nil {
		return nil
	}
	m := c.Mandate
	plan := &mandate.AllocationPlan{Placed: map[string]string{}}
	maps.Copy(plan.Placed, placed)
	holds := func(sleeve string) bool {
		for _, l := range legs {
			if l.Quantity != 0 && plan.SleeveOf(l.ID) == sleeve {
				return true
			}
		}
		return false
	}
	var coreTarget, overlayTarget float64
	if sl := m.Sleeves; sl != nil {
		coreTarget, overlayTarget = riskcapital.ValueOrZero(sl.CoreVolPct), riskcapital.ValueOrZero(sl.OverlayVolPct)
	}
	coreLine := mandate.MachineAllocation{Sleeve: mandate.SleeveCore, TargetPct: coreTarget, Note: "no [mandate.core]: the core is inactive"}
	overlayLine := mandate.MachineAllocation{Sleeve: mandate.SleeveOverlay, TargetPct: overlayTarget,
		Note: "no strategy registered in the overlay yet"}
	var others []mandate.MachineAllocation
	for _, r := range resolved {
		line := registerAllocation(r, holds(r.Entry.Sleeve))
		switch r.Entry.Sleeve {
		case mandate.SleeveCore:
			coreLine = line
		case mandate.SleeveOverlay:
			overlayLine = line
		default:
			others = append(others, line)
		}
	}
	plan.Machine = append([]mandate.MachineAllocation{coreLine, overlayLine}, others...)
	return plan
}

// RegisterView is the resolved register as the mandate serves it.
func RegisterView(resolved []register.Resolved) []rpc.MandateStrategyView {
	out := make([]rpc.MandateStrategyView, 0, len(resolved))
	for _, r := range resolved {
		v := rpc.MandateStrategyView{ID: r.Entry.ID, Sleeve: r.Entry.Sleeve, Rule: r.Entry.Rule, RuleCompiled: r.Rule != nil, SpecHash: r.Entry.SpecHash, SpecCited: r.Entry.SpecHash != "",
			AllocationPct: r.AllocationPct, AllocationKey: r.Entry.AllocationKey, Stage: r.Entry.Stage, State: string(r.State), ScalePct: r.ScalePct, ReservedPct: r.ReservedPct,
			Reasons: r.Reasons, Notes: r.Notes}
		if r.Rule != nil {
			v.Sends = r.Rule.Sends
			v.ISIN, v.Currency, v.Signal = r.Instrument.ISIN, r.Instrument.Currency, r.Trend
			for _, n := range r.Data.Series {
				v.DeclaredSeries = append(v.DeclaredSeries, fmt.Sprintf("%s %s daily closes, %d sessions", nonEmptyString(n.Symbol, n.ISIN), n.Currency, n.Sessions))
			}
			for _, n := range r.Data.Chains {
				v.DeclaredChains = append(v.DeclaredChains, n.Underlying)
			}
		}
		out = append(out, v)
	}
	return out
}

// registerAllocation is one resolved entry's line in the allocation plan.
func registerAllocation(r register.Resolved, holdsPositions bool) mandate.MachineAllocation {
	name := "the " + r.Entry.ID + " strategy"
	if r.Entry.Form == risk.StrategyFormCore {
		name = "the core"
	}
	line := mandate.MachineAllocation{Sleeve: r.Entry.Sleeve, TargetPct: r.AllocationPct}
	notes := ""
	if len(r.Notes) > 0 {
		notes = " (" + strings.Join(r.Notes, "; ") + ")"
	}
	switch r.State {
	case register.StateLive:
		line.StagePct = r.ReservedPct
		line.Note = fmt.Sprintf("%s is live at scale %g of its %g allocation", name, r.ReservedPct, r.AllocationPct)
	case register.StateShadow:
		line.Note = name + " runs in shadow: it serves its target and sends no orders, so it reserves nothing" + notes
	case register.StateSuspended:
		line.Note = name + " is suspended, so it reserves nothing"
	default:
		why := strings.Join(r.Reasons, "; ")
		if scale := riskcapital.ValueOrZero(r.Entry.ScalePct); r.Entry.Stage == risk.StageLive && holdsPositions && scale > 0 {
			line.StagePct = scale
			line.Note = fmt.Sprintf("%s holds (%s); live and holding positions, it keeps its scale %g of its %g allocation", name, why, scale, r.AllocationPct)
		} else {
			line.Note = name + " holds: " + why
		}
	}
	return line
}

// SleeveOver says whether a sleeve is over its allocation, and whether
// it is so only on its own: a sleeve's use (its Euler contribution) is its
// standalone risk times its correlation with the book, so a book far over
// budget dampens the use of a small sleeve to nothing whatever it holds. The
// gate therefore binds a sleeve by both: its use and its standalone risk must
// fit its allocation (mandate-risk-budget.md, "The gate").
func SleeveOver(a mandate.AllocationReport) (over, alone bool) {
	if a.Over {
		return true, false
	}
	if a.StandaloneBase > a.AllocationBase*(1+1e-9)+1e-6 {
		return true, true
	}
	return false, false
}

// SleeveUse is the figure a refusal names: the sleeve's use, or its
// standalone risk when only that is over.
func SleeveUse(a mandate.AllocationReport, alone bool) float64 {
	if alone {
		return a.StandaloneBase
	}
	return a.UseBase
}

// AllocationOverSentence says a sleeve's use against its allocation:
// "your sleeve would carry X a year, over its allocation Y (the budget less
// the machine's allocations of Z)"; without a verb, what it carries now; with
// alone, the figure is the sleeve's standalone risk ("on its own").
func AllocationOverSentence(sleeve string, allocation mandate.AllocationReport, machine float64, verb string, use float64, alone bool, ccy string) string {
	carry := "carries"
	if verb != "" {
		carry = verb + " carry"
	}
	own := ""
	if alone {
		own = " on its own"
	}
	s := fmt.Sprintf("%s %s %s a year%s, over its allocation %s", riskcapital.SleeveName(sleeve), carry, riskcapital.FormatMoney(use, ccy), own, riskcapital.FormatMoney(allocation.AllocationBase, ccy))
	switch {
	case sleeve == mandate.SleeveOwner:
		s += fmt.Sprintf(" (the budget less the machine's allocations of %s)", riskcapital.FormatMoney(machine, ccy))
	case allocation.AllocationBase <= 0 && allocation.Note != "":
		s += " (" + allocation.Note + ")"
	}
	if sleeve == mandate.SleeveCore {
		s += "; every unit of the core's fund is the core's"
	}
	return s
}

// MachineAllocations is the machine's allocations in sum on a verdict.
func MachineAllocations(v mandate.Verdict) float64 {
	sum := 0.0
	for _, s := range v.Allocations {
		if s.Sleeve != mandate.SleeveOwner {
			sum += s.AllocationBase
		}
	}
	return sum
}

// GapBreachAdded finds the first underlying whose gap loss breaches
// its cap with the order and did not before it, or breaches by more than it
// did: an addition that creates or deepens a gap-cap breach. A broad-index
// line is judged by the index gap group it moves with: a hedge that leaves
// the group's standing breach smaller adds none, though its own line is new.
func GapBreachAdded(before *mandate.Verdict, with mandate.Verdict) (mandate.UnderlyingReport, bool) {
	prior := map[string]mandate.UnderlyingReport{}
	var index *mandate.IndexGapReport
	if before != nil {
		for _, u := range before.Underlyings {
			prior[u.Underlying] = u
		}
		if before.Stresses != nil {
			index = before.Stresses.IndexGap
		}
	}
	for _, u := range with.Underlyings {
		if !u.GapBreach {
			continue
		}
		if u.BroadIndex {
			if index == nil || !index.Breach || u.GapLossBase > index.LossBase+1e-6 {
				return u, true
			}
			continue
		}
		was, held := prior[u.Underlying]
		if !held || !was.GapBreach || u.GapLossBase > was.GapLossBase+1e-6 {
			return u, true
		}
	}
	return mandate.UnderlyingReport{}, false
}
