// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package premiumbudget

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// Rows measures the book against the budget, plans what to sell and
// writes a row for every line the plan cuts, with the budget's status.
func Rows(in proposalrow.Inputs, input Input, gate Gate) ([]rpc.TradeProposal, rpc.TradeProposalBudgetStatus) {
	policy, now := in.Policy, in.Now
	plan := reductionPlan(policy, input, in.Pos, now, gate)
	var out []rpc.TradeProposal
	for _, line := range plan.lines {
		cut := line.perLineCut + line.totalCut
		if cut <= 0 {
			continue
		}
		p := reductionRow(policy, in.Status, in.Sources, now, plan, line, cut)
		// 23/5 mixed-mark policy: outside the US options session, option
		// marks are frozen at the prior close and cannot serve as a fresh
		// quote for automated sizing.
		if line.row.Stale {
			proposalrow.BlockBy(&p, rpc.TradingBlocker{Code: "fresh_option_quote_required", Message: "the position mark is stale, so the measured line value cannot price an order", Action: "Refresh during the options session (09:30-16:00 ET) so the mark is current before acting."})
		} else if OnUSOptionsCalendar(line.row) && !marketcal.USOptionsOpen(now) {
			proposalrow.BlockBy(&p, rpc.TradingBlocker{Code: "fresh_option_quote_required", Message: "the US options session is closed, so the option mark is not a fresh quote for order sizing", Action: "Refresh during the options session (09:30-16:15 ET) so the mark is current before acting."})
		}
		if line.unit {
			proposalrow.BlockBy(&p, optionexit.StrategyLegBlocker(in.Pos, line.row.ConID))
		}
		proposalrow.AddPositionContext(&p, line.row, in.Acct)
		proposalrow.ApplyMarketEvents(&p, in.MarketEvents)
		if plan.status.Shadow {
			// In front of every other blocker: the mode is the first thing a
			// reader must know about the row.
			p.Blockers = append([]rpc.TradingBlocker{ShadowBlocker()}, p.Blockers...)
			p.State = rpc.TradeProposalStateBlocked
		}
		out = append(out, p)
	}
	return out, plan.status
}

// reductionRow builds one governor proposal. The quantity is the sum of
// both passes' cuts, bounded by the order notional cap exactly as
// risk_reduction bounds its orders; a bounded row is a reduce even when the
// plan asked for the whole line, and the next cycle measures what is left.
func reductionRow(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, plan cutPlan, line measuredLine, cut int) rpc.TradeProposal {
	bucket := policy.Buckets.BudgetReduction
	row := line.row
	qty := cut
	limit := line.limit
	if line.heldBy == "" {
		// A line the plan did not lay out (planOrders ranks the sellable
		// ones) keeps the bucket's own cap.
		limit, line.heldBy = OrderLimit(row, bucket.MaxOrderNotional), fmt.Sprintf("max_order_notional %.0f", bucket.MaxOrderNotional)
	}
	if limit > 0 {
		qty = min(qty, limit)
	}
	qty = max(1, min(qty, line.contracts))
	effect := rpc.OrderPositionEffectReduce
	if qty == line.contracts {
		effect = rpc.OrderPositionEffectClose
	}
	if plan.status.Basis == rpc.BudgetBasisRulebook {
		return rulebookRow(policy, status, sources, now, plan, line, cut, qty, effect)
	}
	base := plan.status.BaseCurrency
	linePct := line.valueBase / plan.declared * 100
	totalPct := plan.total / plan.declared * 100
	budget := &rpc.TradeProposalBudget{
		Basis:                         rpc.BudgetBasisDeclaredRiskCapital,
		Mode:                          plan.status.Mode,
		PremiumAtRiskPctOfRiskCapital: bucket.PremiumAtRiskPctOfRiskCapital,
		PerLinePctOfRiskCapital:       bucket.PerLinePctOfRiskCapital,
		DeclaredRiskCapitalBase:       plan.declared,
		LineMarketValueBase:           line.valueBase,
		LinePctOfRiskCapital:          linePct,
		TotalMeasuredBase:             plan.total,
		TotalPctOfRiskCapital:         totalPct,
		Order:                         line.order,
		ContractsPerLine:              line.perLineCut,
		ContractsTotal:                line.totalCut,
		UnrealizedPnLBase:             line.pnlBase,
		BaseCurrency:                  base,
	}
	if line.perLineCut > 0 {
		budget.LineExcessBase = new(line.valueBase - plan.perLineCap)
	}
	if excess := plan.total - plan.totalCap; excess > moneyEpsilon {
		budget.TotalExcessBase = new(excess)
	}
	var reason string
	var details []string
	switch {
	case line.perLineCut > 0 && line.totalCut > 0:
		budget.Cap = "per_line+total"
		reason = fmt.Sprintf("premium line is %.1f%% of declared risk capital, above the %.1f%% per-line cap (%d %s), and total premium at risk is %.1f%%, above the %.1f%% cap (%s in the reduction order: %s; %d %s); %s",
			linePct, bucket.PerLinePctOfRiskCapital, line.perLineCut, wording.PluralNoun(line.perLineCut, "contract"),
			totalPct, bucket.PremiumAtRiskPctOfRiskCapital, ordinal(line.order), rankingText(plan), line.totalCut, wording.PluralNoun(line.totalCut, "contract"),
			sellClause(qty, cut, line.contracts, line.heldBy, ""))
	case line.perLineCut > 0:
		budget.Cap = "per_line"
		reason = fmt.Sprintf("premium line is %.1f%% of declared risk capital, above the %.1f%% per-line cap; %s",
			linePct, bucket.PerLinePctOfRiskCapital, sellClause(qty, cut, line.contracts, line.heldBy, " to the cap"))
	default:
		budget.Cap = "total"
		reason = fmt.Sprintf("total premium at risk is %.1f%% of declared risk capital, above the %.1f%% cap; %s in the reduction order (%s): %s",
			totalPct, bucket.PremiumAtRiskPctOfRiskCapital, ordinal(line.order), rankingText(plan), sellClause(qty, cut, line.contracts, line.heldBy, ""))
	}
	details = append(details, fmt.Sprintf("line %s (%.1f%%) · per-line cap %s (%.1f%% of %s declared)",
		proposalrow.FormatMoney(line.valueBase, base), linePct, proposalrow.FormatMoney(plan.perLineCap, base), bucket.PerLinePctOfRiskCapital, proposalrow.FormatMoney(plan.declared, base)))
	details = append(details, fmt.Sprintf("total %s (%.1f%%) · total cap %s (%.1f%%)",
		proposalrow.FormatMoney(plan.total, base), totalPct, proposalrow.FormatMoney(plan.totalCap, base), bucket.PremiumAtRiskPctOfRiskCapital))
	if line.pnlBase != nil {
		details = append(details, fmt.Sprintf("unrealised %s", proposalrow.FormatMoney(*line.pnlBase, base)))
	}
	if qty < cut {
		details = append(details, fmt.Sprintf("order held to %d %s by %s; the next cycle measures the remainder", qty, wording.PluralNoun(qty, "contract"), line.heldBy))
	}
	if effect == rpc.OrderPositionEffectClose {
		details = append(details, "full close: the cap leaves no whole contract to keep")
	}
	details = append(details, planDetails(plan, line)...)
	details = append(details, "waits the full veto window even under a latched brake: a reduction to budget is a discretionary-scale action, not a stop")

	p := proposalrow.New(policy, status, sources, now, rpc.TradeProposalBucketBudgetReduction, row, rpc.OrderActionSell, qty, effect, reason)
	p.Budget = budget
	p.Details = details
	p.Score = float64(cut) * line.unitBase
	p.Shadow = plan.status.Shadow
	p.NeverSkipVeto = true
	return p
}

// rulebookRow builds one governor row measured against the Rulebook's
// limits. The quantity is already bounded by the order notional cap.
func rulebookRow(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, plan cutPlan, line measuredLine, cut, qty int, effect string) rpc.TradeProposal {
	base := plan.status.BaseCurrency
	linePct := line.atRiskBase / plan.nlv * 100
	totalPct := plan.total / plan.nlv * 100
	watchPct, actPct, set := plan.status.PremiumBudgetWatchPct, plan.status.PremiumBudgetActPct, plan.status.PremiumBudgetSet
	budget := &rpc.TradeProposalBudget{
		Mode: plan.status.Mode, Basis: rpc.BudgetBasisRulebook,
		LineMarketValueBase: line.valueBase, LineAtRiskBase: line.atRiskBase, LinePctOfNLV: linePct,
		PerLinePctOfNLV:       plan.status.PerLinePctOfNLV,
		PremiumBudgetWatchPct: watchPct, PremiumBudgetActPct: actPct, PremiumPctOfNLV: totalPct,
		TotalMeasuredBase: plan.total, Order: line.order,
		ContractsPerLine: line.perLineCut, ContractsTotal: line.totalCut,
		UnrealizedPnLBase: line.pnlBase, BaseCurrency: base,
	}
	if line.perLineCut > 0 {
		budget.LineExcessBase = new(line.atRiskBase - plan.perLineCap)
	}
	if plan.excess > moneyEpsilon {
		budget.PremiumExcessBase = new(plan.excess)
	}
	budgetText := fmt.Sprintf("option premium at risk is %.1f%% of NLV, at or above the Rulebook's %s%% premium budget act level (%s set), so the total is cut back to its %s%% budget",
		totalPct, bookdelta.TrimFloat(actPct), set, bookdelta.TrimFloat(watchPct))
	var reason string
	switch {
	case line.perLineCut > 0 && line.totalCut > 0:
		budget.Cap = "per_line+total"
		reason = fmt.Sprintf("the line puts %.1f%% of NLV at risk, above the Rulebook's %.1f%% line limit (%d %s), and %s (%s in the reduction order: %s; %d %s); %s",
			linePct, plan.status.PerLinePctOfNLV, line.perLineCut, wording.PluralNoun(line.perLineCut, "contract"),
			budgetText, ordinal(line.order), rankingText(plan), line.totalCut, wording.PluralNoun(line.totalCut, "contract"),
			sellClause(qty, cut, line.contracts, line.heldBy, ""))
	case line.perLineCut > 0:
		budget.Cap = "per_line"
		reason = fmt.Sprintf("the line puts %.1f%% of NLV at risk, above the Rulebook's %.1f%% line limit; %s",
			linePct, plan.status.PerLinePctOfNLV, sellClause(qty, cut, line.contracts, line.heldBy, " to the limit"))
	default:
		budget.Cap = "total"
		reason = fmt.Sprintf("%s; %s in the reduction order (%s): %s",
			budgetText, ordinal(line.order), rankingText(plan), sellClause(qty, cut, line.contracts, line.heldBy, ""))
	}
	details := []string{
		fmt.Sprintf("line %s at risk (%.1f%% of NLV; the higher of price paid and value) · line limit %s (%.1f%% of %s NLV)",
			proposalrow.FormatMoney(line.atRiskBase, base), linePct, proposalrow.FormatMoney(plan.perLineCap, base), plan.status.PerLinePctOfNLV, proposalrow.FormatMoney(plan.nlv, base)),
	}
	if plan.excess > moneyEpsilon {
		details = append(details, fmt.Sprintf("premium budget (%s set): %s at risk (%.1f%% of NLV) · act at %s%%, back to %s (%s%%) · %s over; each contract sold removes about %s at risk",
			set, proposalrow.FormatMoney(plan.total, base), totalPct, bookdelta.TrimFloat(actPct), proposalrow.FormatMoney(plan.totalCap, base), bookdelta.TrimFloat(watchPct),
			proposalrow.FormatMoney(plan.excess, base), proposalrow.FormatMoney(lineUnitAtRisk(line), base)))
	}
	if line.pnlBase != nil {
		details = append(details, fmt.Sprintf("unrealised %s", proposalrow.FormatMoney(*line.pnlBase, base)))
	}
	if qty < cut {
		details = append(details, fmt.Sprintf("order held to %d %s by %s; the next cycle measures the remainder", qty, wording.PluralNoun(qty, "contract"), line.heldBy))
	}
	if effect == rpc.OrderPositionEffectClose {
		details = append(details, "full close: the limit leaves no whole contract to keep")
	}
	details = append(details, planDetails(plan, line)...)
	if plan.reviewNote != "" {
		// Advisory: the limits may still be Canary's; the owner's approval of
		// the order is the gate.
		details = append(details, plan.reviewNote)
	}
	details = append(details, "waits the full veto window even under a latched brake: a reduction to budget is a discretionary-scale action, not a stop")

	p := proposalrow.New(policy, status, sources, now, rpc.TradeProposalBucketBudgetReduction, line.row, rpc.OrderActionSell, qty, effect, reason)
	p.Budget = budget
	p.Details = details
	p.Score = float64(cut) * line.unitBase
	p.Shadow = plan.status.Shadow
	p.NeverSkipVeto = true
	return p
}

// sellClause states the order the row actually carries. The plan's cut
// can exceed what one order may sell: max_order_notional holds qty below it,
// and the reason then names both numbers and the limit, so the sentence never
// disagrees with the row's quantity. tail finishes an unheld clause (" to the
// cap"); a held order does not reach the cap, so it drops the tail.
func sellClause(qty, cut, contracts int, heldBy, tail string) string {
	if qty >= cut {
		return fmt.Sprintf("sell %d of %d %s%s", qty, contracts, wording.PluralNoun(contracts, "contract"), tail)
	}
	return fmt.Sprintf("sell %d of %d %s now (the plan calls for %d; %s holds one order to %d, and the next cycle measures the rest)",
		qty, contracts, wording.PluralNoun(contracts, "contract"), cut, heldBy, qty)
}

// rankingText names the order the total pass used.
func rankingText(plan cutPlan) string {
	if plan.status.RankingWithoutRulebook {
		return "no current Rulebook result, so most time value first, then largest loss"
	}
	return "most open Rulebook rules relieved first, then most time value, then largest loss"
}

// lineWhy is a line's ranking in one line: the open rules it offends, its
// time-value share and its unrealised P&L.
func lineWhy(line measuredLine, withoutRulebook bool) string {
	var parts []string
	switch n := len(line.relief); {
	case withoutRulebook:
		parts = append(parts, "no Rulebook result")
	case n == 0:
		parts = append(parts, "offends no open rule")
	default:
		parts = append(parts, fmt.Sprintf("offends %d open %s", n, wording.PluralNoun(n, "rule")))
	}
	if line.timeValuePct != nil {
		parts = append(parts, fmt.Sprintf("%.0f%% time value", *line.timeValuePct))
	} else {
		parts = append(parts, "time value unknown")
	}
	if line.pnlBase != nil {
		parts = append(parts, "unrealised "+compactMoney(*line.pnlBase))
	} else {
		parts = append(parts, "unrealised unknown")
	}
	return strings.Join(parts, "; ")
}

// compactMoney writes a signed amount in thousands or millions:
// −2.1k, +850, 1.2M.
func compactMoney(v float64) string {
	sign := ""
	switch {
	case v < 0:
		sign = "−"
	case v > 0:
		sign = "+"
	}
	switch a := math.Abs(v); {
	case a >= 1e6:
		return fmt.Sprintf("%s%.1fM", sign, a/1e6)
	case a >= 1e3:
		return fmt.Sprintf("%s%.1fk", sign, a/1e3)
	default:
		return fmt.Sprintf("%s%.0f", sign, a)
	}
}

// planDetails are the three lines every governor row carries about the
// whole fix: its place in the plan, the other open rules the sale relieves,
// and the next two candidates, so the owner sees the choice.
func planDetails(plan cutPlan, line measuredLine) []string {
	var out []string
	total := len(plan.orders)
	if at := slices.IndexFunc(plan.orders, func(o plannedOrder) bool { return plan.lines[o.line].rank == line.rank }); at >= 0 {
		place := fmt.Sprintf("order %d of %d in the plan", at+1, total)
		if at+1 < total {
			next := plan.orders[at+1]
			if nextLine := plan.lines[next.line]; nextLine.rank == line.rank {
				place += fmt.Sprintf("; order %d of %d (%d %s of the same line) follows after this fill", at+2, total, next.contracts, wording.PluralNoun(next.contracts, "contract"))
			} else {
				place += fmt.Sprintf("; order %d of %d (%d %s of %s) is the next line", at+2, total, next.contracts, wording.PluralNoun(next.contracts, "contract"), bookdelta.OptionDesc(nextLine.row))
			}
		} else {
			place += ", the last"
		}
		out = append(out, place)
	}
	if plan.status.RankingWithoutRulebook {
		out = append(out, "relief unknown: Canary holds no current Rulebook result, so the ranking reads time value, then loss")
	} else {
		var named []string
		for _, r := range line.relief {
			if r.id == risk.RuleOptionLinePremium && plan.status.Basis == rpc.BudgetBasisRulebook && line.perLineCut > 0 {
				continue // rule 2's act level is this row's own reason
			}
			named = append(named, reliefText(r))
		}
		if len(named) == 0 {
			out = append(out, "relieves no other open Rulebook rule")
		} else {
			out = append(out, "also relieves "+strings.Join(named, ", "))
		}
	}
	var alternatives []string
	if at := slices.IndexFunc(plan.ranked, func(i int) bool { return plan.lines[i].rank == line.rank }); at >= 0 {
		for _, i := range plan.ranked[at+1 : min(at+3, len(plan.ranked))] {
			alt := plan.lines[i]
			alternatives = append(alternatives, fmt.Sprintf("%s %s (%s)", ordinal(alt.rank), bookdelta.OptionDesc(alt.row), lineWhy(alt, plan.status.RankingWithoutRulebook)))
		}
	}
	if len(alternatives) == 0 {
		out = append(out, "alternatives: none, no other line can be sold")
	} else {
		out = append(out, "alternatives: "+strings.Join(alternatives, "; "))
	}
	return out
}

// reliefText names one relieved rule with the line's or its issuer's
// observed value on it.
func reliefText(r openRule) string {
	switch r.id {
	case risk.RuleSingleNameExposure:
		return fmt.Sprintf("rule 1 (issuer worst case %.1f%% of NLV)", r.observed)
	case risk.RuleOptionLinePremium:
		return fmt.Sprintf("rule 2 (line %.1f%% of NLV)", r.observed)
	case risk.RuleExpiryRunway:
		return fmt.Sprintf("rule 5 (%.0f DTE)", r.observed)
	case risk.RuleExitDiscipline:
		return fmt.Sprintf("rule 13 (%.0f%% of premium lost)", r.observed)
	case risk.RuleDeltaSwing:
		return fmt.Sprintf("rule 16 (delta %.1f%% of NLV)", r.observed)
	case risk.RuleLossBudget:
		if r.observed > 0 {
			return fmt.Sprintf("rule 18 (%.1f%% of risk capital)", r.observed)
		}
	}
	return fmt.Sprintf("rule %d", r.number)
}

func ShadowBlocker() rpc.TradingBlocker {
	return rpc.TradingBlocker{
		Code:    "shadow_mode",
		Message: "budget reduction runs in shadow mode; this row is listed for observation and cannot be previewed or submitted",
		Action:  "Set mode = \"active\" under [buckets.budget_reduction] and bump policy_version to make these rows ordinary proposals.",
	}
}

func ordinal(n int) string {
	switch {
	case n <= 0:
		return "unranked"
	case n%100 >= 11 && n%100 <= 13:
		return fmt.Sprintf("%dth", n)
	case n%10 == 1:
		return fmt.Sprintf("%dst", n)
	case n%10 == 2:
		return fmt.Sprintf("%dnd", n)
	case n%10 == 3:
		return fmt.Sprintf("%drd", n)
	default:
		return fmt.Sprintf("%dth", n)
	}
}
