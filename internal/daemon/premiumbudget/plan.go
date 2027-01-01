// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package premiumbudget

import (
	"cmp"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/rulefacts"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// Input is what the governor reads from the risk constitution
// and its runtime verdict. The engine gathers it; tests build it directly.
type Input struct {
	Constitution *risk.Constitution
	Capital      rpc.CapitalStateReport
	Unapproved   []string
	// Rulebook is the Rulebook policy in force; the rulebook basis reads its
	// limits against the account's NLV. Available funds are context only.
	Rulebook            risk.RulebookPolicy
	NLVBase             *float64
	AvailableFundsBase  *float64
	AccountBaseCurrency string
	// RegimeStage and RegimeStageCarried are the latched regime bucket and
	// whether it is stale, read exactly as the Rulebook reads them, so the
	// premium budget is the one rule 3 applies. Empty means never observed
	// (the calm set).
	RegimeStage        string
	RegimeStageCarried bool
	// RulebookStatus is the status of the Rulebook policy in force. Under
	// basis rulebook its review state is advisory: the status and every row
	// name it when it is not a cleanly loaded owner file you reviewed, and the
	// configured mode applies in every state.
	RulebookStatus rpc.RulebookPolicyStatus
	// Rules is the latest Rulebook result the daemon holds for this scope and
	// policy, nil when none is current. The ranking reads from it which open
	// rules each line offends; the governor never re-measures them.
	Rules *rpc.RulesResult
	// RulesPending says the Rulebook is on but no result ranks the lines yet:
	// the sales the total pass chooses are held. It stays false while the
	// Rulebook is switched off, when the ranking reads time value and loss.
	RulesPending bool
	// OrderCapBase and MaxOptionContracts are the [order_limits] caps in
	// force, zero while they are incomplete: the governor sizes an order
	// with the order gate's own test (budgetGate).
	OrderCapBase       float64
	MaxOptionContracts int
	// Ignored reports a governor row key the owner ignored: the plan passes
	// over that line to the next candidate.
	Ignored func(key string) bool
	// Locked leaves the holding in measured exposure but outside every sale.
	Locked func(conID int) bool
}

// measuredLine is one measured non-protection long option leg.
type measuredLine struct {
	row       rpc.PositionView
	contracts int
	// unitBase is the base-currency value of one contract; valueBase is the
	// whole line. lossBase is the unrealised loss (zero when unknown or a
	// gain), the first ordering key of the total pass. atRiskBase is the
	// higher of price paid and value, the Rulebook's per-line measure.
	unitBase   float64
	valueBase  float64
	atRiskBase float64
	lossBase   float64
	pnlBase    *float64
	// unit marks a leg of a multi-leg unit or an ambiguous underlying: it is
	// measured, and a row for it routes to the strategy workflow.
	unit bool
	// perLineCut and totalCut are the contracts each pass asks to sell;
	// order is the line's place in the total pass (1 = first).
	perLineCut int
	totalCut   int
	order      int
	// limit is the most one order of the line may sell this cycle, and
	// heldBy what sets it (budgetGate.size); zero before the plan is laid out.
	limit  int
	heldBy string
	// relief is the open Rulebook rules this line or its issuer offends,
	// timeValuePct its extrinsic value as a percent of its value (nil when
	// unknown), rank its place in the ranking (0 when it cannot be sold), and
	// ignored says the owner ignored its row.
	relief       []openRule
	timeValuePct *float64
	rank         int
	ignored      bool
	locked       bool
}

// openRule is one open Rulebook rule a sale of the line relieves, with
// the line's or its issuer's observed value on that rule.
type openRule struct {
	id       string
	number   int
	observed float64
}

// plannedOrder is one order of the plan: a line (index into
// cutPlan.lines), the contracts it sells, and the cycle it can go in.
type plannedOrder struct {
	line      int
	contracts int
	cycle     int
}

// cutPlan is the pure result of measuring a book against the caps.
type cutPlan struct {
	status     rpc.TradeProposalBudgetStatus
	lines      []measuredLine
	declared   float64
	perLineCap float64
	totalCap   float64
	total      float64
	// Rulebook basis: NLV and the premium at risk above the premium
	// budget's watch level once the total reached its act level.
	nlv    float64
	excess float64
	// ranked holds the sellable lines' indices in rank order; orders is the
	// plan, every order across cycles, one line's orders together.
	ranked []int
	orders []plannedOrder
	// reviewNote is the advisory detail line every rulebook-basis row
	// carries while the Rulebook policy in force is not a reviewed owner
	// file; empty otherwise.
	reviewNote string
}

// OrderSize is the most contracts one order of row may sell toward want
// under the bucket's own max_order_notional, and the words for what holds it
// there. An order it sized counts against the ones sized after it.
type OrderSize func(row rpc.PositionView, want int, maxOrderNotional float64) (limit int, heldBy string)

// Gate starts the sizing of one plan's orders against a book.
type Gate func(input Input, pos *rpc.PositionsResult) OrderSize

const moneyEpsilon = 1e-6

// candidateLimit is how many ranked lines the status lists.
const candidateLimit = 3

// reductionPlan measures the book against the caps. The configured
// mode alone decides shadow: under basis rulebook the review state of the
// Rulebook policy in force is advisory (there is no review gate, because the
// owner approves every order anyway), so the status names it in
// rulebook_review and every row carries it as a detail line.
func reductionPlan(policy policyfiles.Protection, input Input, pos *rpc.PositionsResult, now time.Time, gate Gate) cutPlan {
	plan := measurePlan(policy, input, pos, now, gate)
	if policy.Buckets.BudgetReduction.EffectiveBasis() == rpc.BudgetBasisRulebook {
		plan.status.RulebookReview, plan.reviewNote = RulebookReview(input.RulebookStatus)
	}
	return plan
}

// RulebookReview reads the review state of the Rulebook policy in
// force: reviewed only for an owner file in force, read cleanly, without
// Canary's review marker. Every other state returns its code and the one
// advisory line the rows carry; it holds nothing back.
func RulebookReview(st rpc.RulebookPolicyStatus) (review, note string) {
	fromFile := st.Source == policyfiles.RulebookSourceFile
	switch {
	case st.Status == rpc.RulebookPolicyStatusError && fromFile:
		return rpc.BudgetRulebookError, "Rulebook limits: the file could not be read; the last good file applies"
	case st.Status == rpc.RulebookPolicyStatusError:
		return rpc.BudgetRulebookError, "Rulebook limits: the file could not be read; Canary's compiled defaults apply"
	case st.Status == rpc.RulebookPolicyStatusDrift:
		return rpc.BudgetRulebookDrift, "Rulebook limits: the file on disk is not the one in force"
	case !fromFile:
		return rpc.BudgetRulebookNoFile, "Rulebook limits: no Rulebook policy file; compiled defaults"
	case st.Review == rpc.PolicyReviewUnreviewed || st.Status != rpc.RulebookPolicyStatusActive:
		return rpc.BudgetRulebookUnreviewed, "Rulebook limits: Canary's defaults, not yet reviewed"
	}
	return rpc.BudgetRulebookReviewed, ""
}

// measurePlan measures the book against the caps. It generates no
// proposals; the gates it applies, in order, are the constitution (active and
// approved), its block enforcement class (advisory or stronger), the brake
// (latched or breached), and the base currency (the constitution's must be
// the account's).
func measurePlan(policy policyfiles.Protection, input Input, pos *rpc.PositionsResult, now time.Time, gate Gate) cutPlan {
	bucket := policy.Buckets.BudgetReduction
	if input.Rulebook.ID == "" {
		// An input built without a Rulebook policy (a test seam) must not
		// classify with an empty hedge list: protection legs would become
		// sellable lines.
		input.Rulebook = risk.DefaultRulebookPolicy()
	}
	if missing := bucket.MissingNumbers(); len(missing) > 0 {
		mode := bucket.EffectiveMode()
		return cutPlan{status: rpc.TradeProposalBudgetStatus{
			Mode: mode, Shadow: mode == rpc.BudgetReductionModeShadow, Basis: bucket.EffectiveBasis(),
			BaseCurrency: holdings.BaseCurrency(pos),
			State:        rpc.BudgetStateNeedsYourNumber,
			Reason:       "needs your number: " + strings.Join(missing, ", ") + " in [buckets.budget_reduction]; the governor stays off until you write them",
		}}
	}
	if bucket.EffectiveBasis() == rpc.BudgetBasisRulebook {
		return rulebookPlan(policy, input, pos, now, gate)
	}
	mode := bucket.EffectiveMode()
	plan := cutPlan{status: rpc.TradeProposalBudgetStatus{
		Mode: mode, Shadow: mode == rpc.BudgetReductionModeShadow, Basis: rpc.BudgetBasisDeclaredRiskCapital,
		PremiumAtRiskPctOfRiskCapital: bucket.PremiumAtRiskPctOfRiskCapital,
		PerLinePctOfRiskCapital:       bucket.PerLinePctOfRiskCapital,
		BaseCurrency:                  holdings.BaseCurrency(pos),
	}}
	st := &plan.status
	c := input.Constitution
	switch {
	case c == nil:
		st.State, st.Reason = rpc.BudgetStateConstitutionUnapproved, "no risk constitution is active; the budget is measured against capital.declared_risk_capital, which nobody has declared"
		return plan
	case len(input.Unapproved) > 0 || len(c.UnapprovedKeys()) > 0 || input.Capital.Tier == risk.CapitalTierUnapproved || c.Capital.DeclaredRiskCapital == nil:
		st.State, st.Reason = rpc.BudgetStateConstitutionUnapproved, "the risk constitution has unapproved material keys; the capital tier is unapproved and the governor measures nothing"
		return plan
	case !input.Capital.BlockLatched && input.Capital.Tier != risk.CapitalTierBlock:
		st.State, st.Reason = rpc.BudgetStateNotLatched, fmt.Sprintf("the drawdown block tier is neither latched nor breached (tier %s); the governor waits for the brake", nonEmptyString(input.Capital.Tier, risk.CapitalTierUnknown))
		return plan
	}
	if want, have := normCcy(c.Capital.BaseCurrency), normCcy(st.BaseCurrency); want != "" && have != "" && want != have {
		st.State, st.Reason = rpc.BudgetStateCurrencyMismatch, fmt.Sprintf("the constitution declares risk capital in %s and the account reports base values in %s; the caps cannot be compared", want, have)
		return plan
	}
	plan.declared = *c.Capital.DeclaredRiskCapital
	plan.perLineCap = bucket.PerLinePctOfRiskCapital / 100 * plan.declared
	plan.totalCap = bucket.PremiumAtRiskPctOfRiskCapital / 100 * plan.declared
	st.DeclaredRiskCapitalBase = new(plan.declared)

	plan.lines, plan.total = measureLines(policy, input.Rulebook, pos, st, now)
	if st.IncludedLegs == 0 && st.ExcludedLegs > 0 {
		st.State, st.Reason = rpc.BudgetStateUnmeasurable, fmt.Sprintf("%d long option %s without a base market value or index-put classification; nothing can be measured", st.ExcludedLegs, wording.PluralNoun(st.ExcludedLegs, "leg"))
		return plan
	}
	st.MeasuredPremiumBase = new(plan.total)
	pct := plan.total / plan.declared * 100
	st.MeasuredPctOfRiskCapital = &pct
	annotateLines(plan.lines, input, st)
	plan.ranked = rankLines(plan.lines, lineUnitValue)

	// Per line first: a line above its cap keeps floor(cap / unit) contracts
	// and sells the rest; a cap that rounds to zero contracts is a full close.
	// An ignored line stays over its cap but sells nothing.
	overLine := false
	for i := range plan.lines {
		line := &plan.lines[i]
		if line.unitBase <= 0 || line.valueBase <= plan.perLineCap+moneyEpsilon {
			continue
		}
		overLine = true
		if line.ignored || line.locked {
			continue
		}
		keep := max(int(math.Floor(plan.perLineCap/line.unitBase+1e-9)), 0)
		line.perLineCut = max(line.contracts-keep, 1)
	}
	// Then the total: while the projected sum still exceeds the cap, sell
	// whole contracts from the lines in rank order.
	remaining := plan.total
	for _, line := range plan.lines {
		remaining -= float64(line.perLineCut) * line.unitBase
	}
	totalPass(plan.lines, plan.ranked, remaining-plan.totalCap, lineUnitValue)
	planOrders(&plan, bucket.MaxOrderNotional, gate(input, pos))
	if totalExcess := plan.total - plan.totalCap; totalExcess > moneyEpsilon {
		st.TotalExcessBase = new(totalExcess)
	}
	if st.TotalExcessBase != nil || overLine {
		st.State = rpc.BudgetStateOverBudget
	} else {
		st.State = rpc.BudgetStateWithinBudget
	}
	if st.ExcludedLegs > 0 {
		st.Reason = fmt.Sprintf("%d long option %s excluded because a base market value or index-put classification is missing; the measured total is understated by that much", st.ExcludedLegs, wording.PluralNoun(st.ExcludedLegs, "leg"))
	}
	return plan
}

// measureLines measures every non-protection long option line and
// counts protection and unmeasurable legs into st. The total is the sum of
// line values.
func measureLines(policy policyfiles.Protection, rulebook risk.RulebookPolicy, pos *rpc.PositionsResult, st *rpc.TradeProposalBudgetStatus, now time.Time) ([]measuredLine, float64) {
	if pos == nil {
		return nil, 0
	}
	var lines []measuredLine
	total := 0.0
	intents := optionexit.DirectionalIntents(policy.Buckets.TrailingStop.Options)
	strategyLegs, ambiguous := optionexit.StrategyScope(pos, intents, now)
	for _, row := range pos.Options {
		if row.Quantity <= 0 || math.IsNaN(row.Quantity) || math.IsInf(row.Quantity, 0) || orderbook.WireSecType(row.SecType) != "OPT" {
			continue
		}
		switch LegRole(policy.Buckets.TrailingStop.Options, row, pos, strategyLegs, ambiguous, rulebook, now) {
		case risk.IndexPutRoleUnclassified:
			st.ExcludedLegs++
			continue
		case risk.IndexPutRoleProtection:
			st.ProtectionLegs++
			continue
		}
		contracts := int(math.Floor(row.Quantity + 1e-9))
		if row.MarketValueBase == nil || contracts <= 0 {
			st.ExcludedLegs++
			continue
		}
		line := measuredLine{row: row, contracts: contracts, valueBase: max(*row.MarketValueBase, 0), unit: strategyLegs[row.ConID] || ambiguous[normSym(row.Symbol)]}
		line.unitBase = line.valueBase / float64(contracts)
		line.atRiskBase = line.valueBase
		if rate, ok := bookdelta.BaseRate(row, st.BaseCurrency); ok && row.AvgCost > 0 {
			line.atRiskBase = max(line.valueBase, row.AvgCost*float64(contracts)*rate)
		}
		line.pnlBase = linePnLBase(row, st.BaseCurrency)
		if line.pnlBase != nil && *line.pnlBase < 0 {
			line.lossBase = -*line.pnlBase
		}
		lines = append(lines, line)
		total += line.valueBase
		st.IncludedLegs++
	}
	return lines, total
}

// lineUnitValue is what one contract of a line adds to a total
// measured in value (the declared-risk-capital basis).
func lineUnitValue(line measuredLine) float64 { return line.unitBase }

// lineUnitAtRisk is what one contract of a line adds to a total
// measured as premium at risk, the higher of price paid and value (the
// Rulebook basis): a losing line sheds its price paid per contract sold.
func lineUnitAtRisk(line measuredLine) float64 {
	if line.contracts <= 0 {
		return 0
	}
	return line.atRiskBase / float64(line.contracts)
}

// reliefRules are the Rulebook rows whose offenders are lines or
// issuers, so a sale of the line relieves them: rules 1, 2, 4, 5, 13, 16 and
// 18. Rule 3 is the budget itself; the others have no line to sell.
var reliefRules = []string{
	risk.RuleSingleNameExposure, risk.RuleOptionLinePremium, risk.RuleExtrinsicBudget, risk.RuleExpiryRunway,
	risk.RuleExitDiscipline, risk.RuleDeltaSwing, risk.RuleLossBudget,
}

// RulesRank reports whether a result can rank the lines: at least one of the
// rules the ranking reads was measured, or none of them is in use. A result
// judged before the account or the positions arrived has them all unknown.
func RulesRank(rules *rpc.RulesResult) bool {
	if rules == nil || len(rules.Rules) == 0 {
		return false
	}
	unknown := false
	for _, r := range rules.Rules {
		if !slices.Contains(reliefRules, r.ID) {
			continue
		}
		switch r.Status {
		case risk.RuleStatusUnknown:
			unknown = true
		case risk.RuleStatusNotEvaluated:
		default:
			return true
		}
	}
	return !unknown
}

// annotateLines reads what the ranking needs for every measured line:
// the open rules it relieves from the Rulebook result the daemon holds (none
// held: every line relieves nothing and the status says
// ranking_without_rulebook), its time-value share, and whether the owner
// ignored its row.
func annotateLines(lines []measuredLine, input Input, st *rpc.TradeProposalBudgetStatus) {
	rules := input.Rules
	if rules != nil && len(rules.Rules) == 0 {
		rules = nil // an unavailable result carries no verdicts
	}
	st.RankingWithoutRulebook = rules == nil && len(lines) > 0
	for i := range lines {
		line := &lines[i]
		line.relief = lineRelief(rules, input.Rulebook, line.row)
		line.timeValuePct = timeValuePct(line.row)
		line.ignored = input.Ignored != nil && input.Ignored(RowKey(line.row))
		line.locked = input.Locked != nil && input.Locked(line.row.ConID)
	}
}

// lineRelief lists the Rulebook rows at watch or act on which the line
// (its exact leg) or its issuer is a measured offender, in rulebook order.
func lineRelief(rules *rpc.RulesResult, pol risk.RulebookPolicy, row rpc.PositionView) []openRule {
	if rules == nil {
		return nil
	}
	leg, issuer := bookdelta.OptionDesc(row), pol.IssuerOf(row.Symbol)
	var out []openRule
	for _, r := range rules.Rules {
		if (r.Status != risk.RuleStatusWatch && r.Status != risk.RuleStatusAct) || !slices.Contains(reliefRules, r.ID) {
			continue
		}
		for _, o := range r.Offenders {
			if o.Status == risk.RuleStatusUnknown {
				continue // listed because it could not be measured, not an offender
			}
			if (o.Leg != "" && strings.EqualFold(o.Leg, leg)) || (o.Leg == "" && strings.EqualFold(strings.TrimSpace(o.Symbol), issuer)) {
				out = append(out, openRule{id: r.ID, number: r.Number, observed: o.Observed})
				break
			}
		}
	}
	slices.SortFunc(out, func(a, b openRule) int { return cmp.Compare(a.number, b.number) })
	return out
}

// timeValuePct is the line's extrinsic value as a percent of its value,
// from the shared decomposition the theta bucket and rule 4 use; nil when the
// underlying price or the mark is missing.
func timeValuePct(row rpc.PositionView) *float64 {
	mark := math.Abs(row.Mark)
	if mark <= 0 {
		mark = math.Abs(row.ValuationMark)
	}
	extrinsic, ok := risk.OptionExtrinsicPerShare(row.Right, row.Underlying, row.Strike, mark)
	if !ok {
		return nil
	}
	return new(extrinsic / mark * 100)
}

// RowKey is the key a governor row for the line carries, so an ignore
// can be matched before the row exists.
func RowKey(row rpc.PositionView) string {
	return proposalrow.Key(rpc.TradeProposalBucketBudgetReduction, orderbook.HeldContract(row, orderbook.WireSecType(row.SecType)), rpc.OrderActionSell)
}

// rankLines orders the lines a sale can come from by what the sale fixes:
// the most open Rulebook rules relieved first, then
// the largest time-value share (unknown last), then the largest unrealised
// loss, then the largest value, then the lower contract id. An ignored line,
// or one whose contracts count for nothing, is not ranked. It sets each
// ranked line's rank and returns the indices in rank order.
func rankLines(lines []measuredLine, unit func(measuredLine) float64) []int {
	var order []int
	for i, line := range lines {
		if !line.ignored && !line.locked && unit(line) > 0 {
			order = append(order, i)
		}
	}
	slices.SortStableFunc(order, func(a, b int) int {
		la, lb := lines[a], lines[b]
		if c := cmp.Compare(len(lb.relief), len(la.relief)); c != 0 {
			return c
		}
		switch {
		case la.timeValuePct != nil && lb.timeValuePct == nil:
			return -1
		case la.timeValuePct == nil && lb.timeValuePct != nil:
			return 1
		case la.timeValuePct != nil:
			if c := cmp.Compare(*lb.timeValuePct, *la.timeValuePct); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(lb.lossBase, la.lossBase); c != 0 {
			return c
		}
		if c := cmp.Compare(lb.valueBase, la.valueBase); c != 0 {
			return c
		}
		return cmp.Compare(la.row.ConID, lb.row.ConID)
	})
	for place, i := range order {
		lines[i].rank = place + 1
	}
	return order
}

// totalPass sells whole contracts from the lines in rank order until
// the excess is covered; unit says what one contract of a line counts toward
// it. Contracts the per-line pass already sold are not sold twice.
func totalPass(lines []measuredLine, order []int, excess float64, unit func(measuredLine) float64) {
	if excess <= moneyEpsilon {
		return
	}
	place := 0
	for _, i := range order {
		line := &lines[i]
		available := line.contracts - line.perLineCut
		per := unit(*line)
		if per <= 0 || available <= 0 {
			continue
		}
		take := min(int(math.Ceil(excess/per-1e-9)), available)
		if take <= 0 {
			continue
		}
		place++
		line.totalCut, line.order = take, place
		excess -= float64(take) * per
		if excess <= moneyEpsilon {
			return
		}
	}
}

// rulebookMeasureLines measures long option exposure using Rule 2 /
// Rule 3's exact risk.PremiumAtRiskLegs calculation (netting covering debit
// spreads) and returns:
//   - sellable directional lines for per-line and total reduction passes, and
//   - total Rule 3 premium at risk across sellable + protection legs (so
//     protection puts count in the Rule 3 budget total while remaining
//     non-sellable by the governor).
func rulebookMeasureLines(policy policyfiles.Protection, rulebook risk.RulebookPolicy, pos *rpc.PositionsResult, st *rpc.TradeProposalBudgetStatus, now time.Time) ([]measuredLine, float64) {
	if pos == nil {
		return nil, 0
	}
	book := *pos
	if len(book.ByUnderlying) == 0 {
		book.ByUnderlying = holdings.GroupByUnderlying(book.Stocks, book.Options, st.BaseCurrency, nil)
	}
	names := rulefacts.Names(&book, rulebook, st.BaseCurrency)
	type figKey struct {
		sym  string
		desc string
	}
	figuresByLeg := make(map[figKey][]risk.PremiumAtRiskFigure)
	for _, n := range names {
		figs := risk.PremiumAtRiskLegs(n.Legs)
		for i, leg := range n.Legs {
			if leg.Quantity <= 0 {
				continue
			}
			k := figKey{sym: normSym(n.Symbol), desc: leg.Desc}
			figuresByLeg[k] = append(figuresByLeg[k], figs[i])
		}
	}
	popFigure := func(row rpc.PositionView) (risk.PremiumAtRiskFigure, bool) {
		k := figKey{sym: normSym(row.Symbol), desc: bookdelta.OptionDesc(row)}
		list := figuresByLeg[k]
		if len(list) == 0 {
			return risk.PremiumAtRiskFigure{}, false
		}
		fig := list[0]
		figuresByLeg[k] = list[1:]
		return fig, true
	}

	var lines []measuredLine
	totalAtRisk := 0.0
	intents := optionexit.DirectionalIntents(policy.Buckets.TrailingStop.Options)
	strategyLegs, ambiguous := optionexit.StrategyScope(pos, intents, now)
	for _, row := range pos.Options {
		if row.Quantity <= 0 || math.IsNaN(row.Quantity) || math.IsInf(row.Quantity, 0) || orderbook.WireSecType(row.SecType) != "OPT" {
			continue
		}
		fig, hasFig := popFigure(row)
		role := LegRole(policy.Buckets.TrailingStop.Options, row, pos, strategyLegs, ambiguous, rulebook, now)
		switch role {
		case risk.IndexPutRoleUnclassified:
			st.ExcludedLegs++
			if hasFig && fig.OK {
				totalAtRisk += fig.AtRisk
			}
			continue
		case risk.IndexPutRoleProtection:
			st.ProtectionLegs++
			if hasFig && fig.OK {
				totalAtRisk += fig.AtRisk
			}
			continue
		}
		contracts := int(math.Floor(row.Quantity + 1e-9))
		if row.MarketValueBase == nil || contracts <= 0 || !hasFig || !fig.OK {
			st.ExcludedLegs++
			continue
		}
		line := measuredLine{
			row:        row,
			contracts:  contracts,
			valueBase:  max(*row.MarketValueBase, 0),
			atRiskBase: fig.AtRisk,
			unit:       strategyLegs[row.ConID] || ambiguous[normSym(row.Symbol)],
		}
		line.unitBase = line.valueBase / float64(contracts)
		line.pnlBase = linePnLBase(row, st.BaseCurrency)
		if line.pnlBase != nil && *line.pnlBase < 0 {
			line.lossBase = -*line.pnlBase
		}
		lines = append(lines, line)
		totalAtRisk += line.atRiskBase
		st.IncludedLegs++
	}
	return lines, totalAtRisk
}

// rulebookPlan plans reductions on the Rulebook's own limits, as
// shares of NLV. A line whose premium at risk (the higher of price paid and
// value) exceeds option_line_act_pct is cut to it. When the book's premium at
// risk reaches rule 3's premium budget act level of the regime set in force
// (at or above, like rule 3), lines are sold in rank order until the
// total is back at that set's watch level, counting each contract at its
// premium at risk (rule 1's trim convention: act triggers, watch is the
// target). Protection puts count in Rule 3's total while remaining
// non-sellable, and debit spreads are netted via risk.PremiumAtRiskLegs.
// It needs the account's NLV, not the risk constitution or available funds,
// and waits for no brake.
func rulebookPlan(policy policyfiles.Protection, input Input, pos *rpc.PositionsResult, now time.Time, gate Gate) cutPlan {
	mode := policy.Buckets.BudgetReduction.EffectiveMode()
	rb := input.Rulebook
	watchPct, actPct, set := rb.PremiumBudgetInForce(input.RegimeStage, input.RegimeStageCarried)
	plan := cutPlan{status: rpc.TradeProposalBudgetStatus{
		Mode: mode, Shadow: mode == rpc.BudgetReductionModeShadow, Basis: rpc.BudgetBasisRulebook,
		PerLinePctOfNLV: rb.OptionLineActPct, PremiumBudgetWatchPct: watchPct, PremiumBudgetActPct: actPct, PremiumBudgetSet: set,
		BaseCurrency: holdings.BaseCurrency(pos),
	}}
	st := &plan.status
	if input.NLVBase == nil || *input.NLVBase <= 0 {
		st.State, st.Reason = rpc.BudgetStateAccountUnavailable, "the account's NLV is unavailable; the Rulebook limits are shares of NLV"
		return plan
	}
	if want, have := normCcy(input.AccountBaseCurrency), normCcy(st.BaseCurrency); want != "" && have != "" && want != have {
		st.State, st.Reason = rpc.BudgetStateCurrencyMismatch, fmt.Sprintf("the account reports NLV in %s and positions in %s; the limits cannot be compared", want, have)
		return plan
	}
	plan.nlv = *input.NLVBase
	st.NLVBase = new(plan.nlv)
	if input.AvailableFundsBase != nil {
		st.AvailableFundsBase = new(*input.AvailableFundsBase)
	}
	plan.perLineCap = rb.OptionLineActPct / 100 * plan.nlv
	plan.totalCap = watchPct / 100 * plan.nlv
	plan.lines, plan.total = rulebookMeasureLines(policy, rb, pos, st, now)
	if st.IncludedLegs == 0 && st.ProtectionLegs == 0 && st.ExcludedLegs > 0 {
		st.State, st.Reason = rpc.BudgetStateUnmeasurable, fmt.Sprintf("%d long option %s without a base market value or index-put classification; nothing can be measured", st.ExcludedLegs, wording.PluralNoun(st.ExcludedLegs, "leg"))
		return plan
	}
	st.MeasuredPremiumBase = new(plan.total)
	st.PremiumPctOfNLV = new(plan.total / plan.nlv * 100)
	annotateLines(plan.lines, input, st)
	plan.ranked = rankLines(plan.lines, lineUnitAtRisk)

	overLine := false
	cut := 0.0
	for i := range plan.lines {
		line := &plan.lines[i]
		if line.contracts <= 0 || line.atRiskBase <= plan.perLineCap+moneyEpsilon {
			continue
		}
		overLine = true
		if line.ignored || line.locked {
			continue
		}
		unitRisk := lineUnitAtRisk(*line)
		keep := max(int(math.Floor(plan.perLineCap/unitRisk+1e-9)), 0)
		line.perLineCut = max(line.contracts-keep, 1)
		cut += float64(line.perLineCut) * unitRisk
	}
	if *st.PremiumPctOfNLV >= actPct {
		plan.excess = plan.total - plan.totalCap
		st.PremiumExcessBase = new(plan.excess)
		totalPass(plan.lines, plan.ranked, plan.excess-cut, lineUnitAtRisk)
	}
	planOrders(&plan, policy.Buckets.BudgetReduction.MaxOrderNotional, gate(input, pos))
	if overLine || plan.excess > moneyEpsilon {
		st.State = rpc.BudgetStateOverBudget
	} else {
		st.State = rpc.BudgetStateWithinBudget
	}
	if st.ExcludedLegs > 0 {
		st.Reason = fmt.Sprintf("%d long option %s excluded because a base market value or index-put classification is missing", st.ExcludedLegs, wording.PluralNoun(st.ExcludedLegs, "leg"))
	}
	return plan
}

// LegRole uses the Rulebook's measured index-put role, not a symbol
// exemption. Unknown inputs hold the line without calling it protection.
func LegRole(cfg policyfiles.TrailOption, row rpc.PositionView, pos *rpc.PositionsResult, legs map[int]bool, ambiguous map[string]bool, pol risk.RulebookPolicy, now time.Time) string {
	if strings.EqualFold(strings.TrimSpace(row.Right), "P") && pol.IsHedgeSymbol(row.Symbol) {
		if pos == nil {
			return risk.IndexPutRoleUnclassified
		}
		book := *pos
		base := holdings.BaseCurrency(pos)
		if len(book.ByUnderlying) == 0 {
			book.ByUnderlying = holdings.GroupByUnderlying(book.Stocks, book.Options, base, nil)
		}
		classified := risk.ClassifyIndexPutRoles(risk.RuleInputs{Names: rulefacts.Names(&book, pol, base)}, pol)
		for _, name := range classified.Names {
			for _, leg := range name.Legs {
				if leg.Desc == bookdelta.OptionDesc(row) {
					// A long position the book cannot measure is missing from
					// the long book, which then reads the puts as over-hedged.
					// That proves nothing: no sale may rest on it.
					if leg.IndexPutRole == risk.IndexPutRoleDirectional && slices.ContainsFunc(classified.Names, func(n risk.NameInput) bool { return !n.ExposureBaseComplete }) {
						return risk.IndexPutRoleUnclassified
					}
					return leg.IndexPutRole
				}
			}
		}
		return risk.IndexPutRoleUnclassified
	}
	if optionexit.Purpose(cfg, row, pos, legs, ambiguous, pol, now) == "protection" || optionexit.CallHedge(row, pos, pol) || optionexit.PutHedge(row, pos, pol) {
		return risk.IndexPutRoleProtection
	}
	return risk.IndexPutRoleDirectional
}

// OnUSOptionsCalendar reports whether an option row trades on the US
// options calendar, the only option calendar the daemon holds
// (marketcal.USOptionsOpen). A row is off it only when its currency is known and
// not USD and neither venue is a US exchange: a Eurex option is then not held
// to New York's hours, and its own Stale flag is what says its mark is old.
// An unknown currency stays on the US calendar, so nothing passes unjudged.
func OnUSOptionsCalendar(row rpc.PositionView) bool {
	if ccy := normCcy(row.Currency); ccy == "" || ccy == "USD" {
		return true
	}
	return slices.ContainsFunc([]string{row.PrimaryExch, row.Exchange}, func(venue string) bool {
		m, ok := marketcal.VenueMarket(venue)
		return ok && m == marketcal.MarketUSEquity
	})
}

// linePnLBase reads the unrealised P&L in base currency, converting the
// local figure when only the rate is known. Nil means unknown.
func linePnLBase(row rpc.PositionView, base string) *float64 {
	if row.UnrealizedPnLBase != nil {
		return cloneFloat64Ptr(row.UnrealizedPnLBase)
	}
	if row.UnrealizedPnL == 0 {
		return nil
	}
	if rate, ok := bookdelta.BaseRate(row, base); ok {
		value := row.UnrealizedPnL * rate
		return &value
	}
	return nil
}

// OrderLimit is the most contracts one order may sell under
// max_order_notional at the line's mark, exactly as risk_reduction bounds its
// orders and never below one; zero when nothing bounds it.
func OrderLimit(row rpc.PositionView, maxOrderNotional float64) int {
	mark := math.Abs(row.Mark)
	if mark <= 0 {
		mark = math.Abs(row.ValuationMark)
	}
	if mark <= 0 || maxOrderNotional <= 0 {
		return 0
	}
	return int(math.Max(1, math.Floor(maxOrderNotional/(mark*float64(max(row.Multiplier, 1))))))
}

// planOrders lays out the whole fix: the ranked
// lines' cuts in rank order, each split into orders of at most what
// max_order_notional allows. A line's first order is this cycle's row; the
// rest follow one cycle at a time, each re-measured from the position as it
// then is. The status carries the plan and the first three candidates. size
// holds each line's order to what the order gate admits.
func planOrders(plan *cutPlan, maxOrderNotional float64, size OrderSize) {
	st := &plan.status
	for n, i := range plan.ranked {
		line := plan.lines[i]
		if n < candidateLimit {
			c := rpc.TradeProposalBudgetCandidate{
				Rank: line.rank, Contract: orderbook.DisplayContract(line.row), Contracts: line.contracts, UnitValueBase: line.unitBase,
				TimeValuePct: cloneFloat64Ptr(line.timeValuePct), UnrealizedPnLBase: cloneFloat64Ptr(line.pnlBase),
				Why: lineWhy(line, st.RankingWithoutRulebook),
			}
			for _, r := range line.relief {
				c.Relief = append(c.Relief, r.id)
			}
			st.Candidates = append(st.Candidates, c)
		}
		limit, heldBy := size(line.row, min(line.perLineCut+line.totalCut, line.contracts), maxOrderNotional)
		plan.lines[i].limit, plan.lines[i].heldBy = limit, heldBy
		for left, cycle := min(line.perLineCut+line.totalCut, line.contracts), 1; left > 0; cycle++ {
			contracts := left
			if limit > 0 {
				contracts = min(contracts, limit)
			}
			plan.orders = append(plan.orders, plannedOrder{line: i, contracts: contracts, cycle: cycle})
			st.Plan = append(st.Plan, rpc.TradeProposalBudgetPlanOrder{
				Rank: line.rank, Contract: orderbook.DisplayContract(line.row), Contracts: contracts,
				RaisesBase: float64(contracts) * line.unitBase, Cycle: cycle,
			})
			left -= contracts
		}
	}
}
