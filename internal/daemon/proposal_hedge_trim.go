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
	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/mandatecut"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The hedge trim is rule 12's remedy in the risk-reduction bucket, beside rule 1's
// issuer trim. The forced reduction sells the calls and never a put, so the
// index puts can end worth more than what is left to protect. Once their
// short delta passes the over-hedge line the bucket offers their sale back to
// the band top (risk.PlanHedgeTrim, on rule 12's own measurement and the
// policy's own numbers).
//
// It amends "flatten to hedges" and the rule that a hedge-listed put is never
// sold, for one case only: a sale the owner confirms on the device. Nothing
// sells a put unattended: the bucket is outside the pre-authorised
// vocabulary, automaticBucket refuses a hedge-listed put in every bucket, and
// Desk's controller is refused one under its standing mandate
// (deskSubmitBlockers).
//
// What bounds it: the owner's confirmation for every order; the order caps,
// sized as a forced cut's are; whole contracts rounded down, so the hedge
// never ends under the band top; and no row at all unless the positions read
// is current and complete, every line of the book is measured and a long
// book is left to compare with. Worst case: the owner confirms the trim and the index
// then falls, with the remaining calls losing more than the smaller hedge
// pays. Those calls can lose no more than their value, which the loss
// measure counts.

// hedgeTrimProposals offers rule 12's trim on the book as read.
func (e *proposalEngine) hedgeTrimProposals(ctx context.Context, policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, now time.Time) []rpc.TradeProposal {
	plan, pol, base, ok := e.hedgeTrimPlan(ctx, acct, pos, now)
	if !ok {
		return nil
	}
	sizing := mandateReductionInput{MaxOrderNotional: policy.Buckets.RiskReduction.MaxOrderNotional}
	if e != nil && e.server != nil {
		if limits := e.server.orderLimitsInForce(base); limits.Complete {
			sizing.OrderCapBase, sizing.MaxOptionContracts = limits.CapBase, limits.MaxOptionContracts
			sizing.Exits = &deltaExitPlan{pos: pos, pol: pol}
		}
	}
	return hedgeTrimRows(policy, status, sources, now, pos, pol, plan, sizing, base)
}

// hedgeTrimPlan is rule 12's trim on the book as read, for the card and for
// the mandate's loss measure, which counts the contracts it names
// (mandateMarkProtectionExcess): one measurement, so the card and the
// measure never disagree about how much protection is too much.
func (e *proposalEngine) hedgeTrimPlan(ctx context.Context, acct *rpc.AccountResult, pos *rpc.PositionsResult, now time.Time) (risk.HedgeTrimPlan, risk.RulebookPolicy, string, bool) {
	a, pol, base := e.hedgeTrimAssessment(ctx, acct, pos, now)
	return a.Plan, pol, base, a.State == risk.HedgeTrimPlanned
}

// hedgeTrimAssessment is hedgeTrimPlan with the reason there is no plan, for
// the loss measure (mandateApplyHedgeTrim).
func (e *proposalEngine) hedgeTrimAssessment(ctx context.Context, acct *rpc.AccountResult, pos *rpc.PositionsResult, now time.Time) (risk.HedgeTrimAssessment, risk.RulebookPolicy, string) {
	// A positions read that is not current and whole can have lost its long
	// lines, which reads as an over-sized hedge.
	if pos == nil || !stateio.AccountDataCurrent(pos.Authority) || !pos.Authority.PortfolioComplete {
		return risk.HedgeTrimAssessment{State: risk.HedgeTrimBookIncomplete, Reason: "the positions read is not current and complete"}, risk.RulebookPolicy{}, ""
	}
	in, pol, ok := e.issuerConcentrationInputs(ctx, acct, pos, now)
	if !ok {
		return risk.HedgeTrimAssessment{State: risk.HedgeTrimBookIncomplete, Reason: "the account value is unknown"}, pol, ""
	}
	if e != nil && e.server != nil {
		if st, carried := e.server.rulebookRegimeStage(pol, now); st.Bucket != "" {
			in.RegimeStage, in.RegimeStageAsOf, in.RegimeStageCarried = st.Bucket, st.AsOf, carried
		}
	}
	return risk.AssessHedgeTrim(in, pol), pol, in.BaseCurrency
}

// mandateApplyHedgeTrim carries rule 12's measurement into the loss measure,
// failing closed: the contracts the trim names count; with no
// long book left every protection leg counts whole, as it protects nothing;
// a put the trim cannot measure returns a reason, which makes the verdict
// unknown. Inside the over-hedge line, or on a book incomplete for another
// reason, nothing is counted. Every path only adds to the measure: the
// forced reduction sizes without the excess and sells no put.
func mandateApplyHedgeTrim(legs []mandate.Leg, pos *rpc.PositionsResult, a risk.HedgeTrimAssessment, pol risk.RulebookPolicy) string {
	if !slices.ContainsFunc(legs, func(l mandate.Leg) bool { return l.Protection && l.Quantity > 0 }) {
		return ""
	}
	switch a.State {
	case risk.HedgeTrimPlanned:
		mandateMarkProtectionExcess(legs, pos, pol, a.Plan)
	case risk.HedgeTrimNoLongBook:
		for i := range legs {
			if legs[i].Protection && legs[i].Quantity > 0 {
				legs[i].ProtectionExcess = legs[i].Quantity
			}
		}
	case risk.HedgeTrimPutUnmeasured:
		return "index protection cannot be measured against the book: " + a.Reason
	}
	return ""
}

// mandateMarkProtectionExcess writes onto the protection legs how many
// contracts the book has outgrown: the ones rule 12's trim would sell. The
// loss measure counts them; the puts the band still allows stay beside it.
// With no plan nothing is marked, which is the measure as it was.
func mandateMarkProtectionExcess(legs []mandate.Leg, pos *rpc.PositionsResult, pol risk.RulebookPolicy, plan risk.HedgeTrimPlan) {
	for _, line := range plan.Lines {
		row, found := hedgeTrimRow(pos, pol, line)
		if !found {
			continue
		}
		id := mandatebook.LegID(row)
		for i := range legs {
			if legs[i].ID == id && legs[i].Protection {
				legs[i].ProtectionExcess = line.Sell
			}
		}
	}
}

// hedgeTrimRows turns the plan into one sale per put line, each held to the
// caps a forced cut is held to (mandateCycleQuantity: the money caps, and the
// option contract cap unless the order gate would pass the sale). A sale of
// protection is judged against the whole book, and each row against the book
// as the rows before it leave it.
func hedgeTrimRows(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, pos *rpc.PositionsResult, pol risk.RulebookPolicy, plan risk.HedgeTrimPlan, sizing mandateReductionInput, baseCcy string) []rpc.TradeProposal {
	lead := fmt.Sprintf("index protection is %.0f%% of the long book, past the %s%% over-hedge line (%s× the %s%% band top)",
		plan.RatioPct, rulebookLimitText(plan.ActPct), rulebookLimitText(pol.OverhedgeMultiple), rulebookLimitText(plan.TopPct))
	inStrategy, _ := optionExitStrategyScope(pos, directionalOptionIntents(policy.Buckets.TrailingStop.Options), now)
	// What the plan sells of each put line, by contract: a unit of a strategy
	// sells every bought put it holds, so no unit row may sell more of any
	// of them than this, and one strategy gets one row.
	planSell := map[int]int{}
	for _, line := range plan.Lines {
		if row, found := hedgeTrimRow(pos, pol, line); found {
			planSell[row.ConID] = int(math.Floor(line.Sell + 1e-9))
		}
	}
	unitRow := map[string]bool{}
	var out []rpc.TradeProposal
	for _, line := range plan.Lines {
		row, found := hedgeTrimRow(pos, pol, line)
		if !found {
			continue
		}
		full := int(math.Floor(row.Quantity + 1e-9))
		units := min(int(math.Floor(line.Sell+1e-9)), full)
		// A put held as one leg of a strategy is trimmed in whole units of
		// it, never alone (proposal_strategy_legs.go). Rule 12 counts the
		// long puts, so the units that sell the plan's contracts take the
		// same short delta off its measure.
		if inStrategy[row.ConID] {
			if s, ok := routableStrategyOfLeg(pos, row.ConID); ok && unitRow[s.ID] {
				continue
			}
			if p, ok := hedgeTrimUnitRow(policy, status, sources, now, pos, pol, plan, planSell, row, units, full, lead, sizing, baseCcy); ok {
				unitRow[p.Unit.StrategyID] = true
				out = append(out, p)
				continue
			}
		}
		qty, waits := mandateCycleQuantity(&mandatecut.Cut{Row: row, Full: full, Step: 1, Units: units}, sizing, baseCcy)
		if qty <= 0 {
			continue
		}
		sizing.Exits.record(row, rpc.OrderActionSell, qty)
		effect := rpc.OrderPositionEffectReduce
		if qty == full {
			effect = rpc.OrderPositionEffectClose
		}
		reason := fmt.Sprintf("%s; the trim back to the band top sells %d of this line's %d %s", lead, units, full, briefview.PluralNoun(full, "contract"))
		if qty < units {
			reason += fmt.Sprintf(", %d in this order", qty)
		}
		p := baseProposal(policy, status, sources, now, rpc.TradeProposalBucketRiskReduction, row, rpc.OrderActionSell, qty, effect, reason)
		p.Details = append(p.Details, fmt.Sprintf("the puts' short delta is %s against a long book of %s; the %s%% band top allows %s (Rulebook rule 12)",
			riskcapital.FormatMoney(plan.ShortBase, baseCcy), riskcapital.FormatMoney(plan.GrossLongBase, baseCcy), rulebookLimitText(plan.TopPct), riskcapital.FormatMoney(plan.TargetBase, baseCcy)))
		if waits != "" {
			p.Details = append(p.Details, waits)
		}
		p.Details = append(p.Details, "offered for your confirmation only: Canary never sells protection unattended")
		p.Score = plan.RatioPct
		out = append(out, p)
	}
	return out
}

// hedgeTrimUnitRow is the trim of a put line held inside a strategy: whole
// units of the strategy, each selling the line's put with the legs it is
// held against. ok is false where the strategy has no combo route or no whole
// unit fits the caps or the plan; the line's own row then stands, blocked.
// planSell is what the plan sells of each put line: a unit sells every
// bought hedge put of the strategy, so the units are held to the line the
// plan sells least of, and a put line the plan keeps allows none.
func hedgeTrimUnitRow(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, pos *rpc.PositionsResult, pol risk.RulebookPolicy, plan risk.HedgeTrimPlan, planSell map[int]int, row rpc.PositionView, cut, full int, lead string, sizing mandateReductionInput, baseCcy string) (rpc.TradeProposal, bool) {
	s, ok := routableStrategyOfLeg(pos, row.ConID)
	if !ok {
		return rpc.TradeProposal{}, false
	}
	most, rowRatio := s.Units, 0
	for _, leg := range s.Legs {
		if leg.Ratio <= 0 || !strings.EqualFold(strings.TrimSpace(leg.Contract.Right), "P") || !pol.IsHedgeSymbol(leg.Contract.Symbol) {
			continue
		}
		most = min(most, planSell[leg.Contract.ConID]/leg.Ratio)
		if leg.Contract.ConID == row.ConID {
			rowRatio = leg.Ratio
		}
	}
	if most <= 0 || rowRatio <= 0 {
		return rpc.TradeProposal{}, false
	}
	cut = min(cut, most*rowRatio)
	units, waits, ok := strategyUnitCut(pos, s, row, cut, sizing, baseCcy)
	if !ok {
		return rpc.TradeProposal{}, false
	}
	reason := fmt.Sprintf("%s; the trim back to the band top sells %d of the %d %s put %s, held as %d %s of one strategy, so it sells %d %s of the strategy",
		lead, cut, full, bookdelta.OptionDesc(row), briefview.PluralNoun(full, "contract"), s.Units, briefview.PluralNoun(s.Units, "unit"), units, briefview.PluralNoun(units, "unit"))
	p := strategyUnitRow(policy, status, sources, now, rpc.TradeProposalBucketRiskReduction, pos, s, units, reason)
	p.Details = append(p.Details, fmt.Sprintf("the puts' short delta is %s against a long book of %s; the %s%% band top allows %s (Rulebook rule 12)",
		riskcapital.FormatMoney(plan.ShortBase, baseCcy), riskcapital.FormatMoney(plan.GrossLongBase, baseCcy), rulebookLimitText(plan.TopPct), riskcapital.FormatMoney(plan.TargetBase, baseCcy)),
		"rule 12 counts the long puts; each unit also buys back the short legs held against them")
	if waits != "" {
		p.Details = append(p.Details, waits)
	}
	p.Details = append(p.Details, "offered for your confirmation only: Canary never sells protection unattended", p.Unit.Route)
	p.Score = plan.RatioPct
	return p, true
}

// hedgeTrimRow finds the held put line a trim line sells.
func hedgeTrimRow(pos *rpc.PositionsResult, pol risk.RulebookPolicy, line risk.HedgeTrimLine) (rpc.PositionView, bool) {
	if pos == nil {
		return rpc.PositionView{}, false
	}
	for _, row := range pos.Options {
		if mandatebook.HedgePut(pol, row) && strings.EqualFold(strings.TrimSpace(row.Symbol), line.Symbol) && bookdelta.OptionDesc(row) == line.Leg {
			return row, true
		}
	}
	return rpc.PositionView{}, false
}

// hedgeTrimProposal reports rule 12's trim among the bucket's rows: a sale of
// a put that names no issuer, which the issuer trim always does.
func hedgeTrimProposal(p rpc.TradeProposal) bool {
	return p.Bucket == rpc.TradeProposalBucketRiskReduction && p.Issuer == "" &&
		strings.EqualFold(p.Action, rpc.OrderActionSell) && strings.EqualFold(strings.TrimSpace(p.Contract.Right), "P")
}

// hedgePutSale reports a sale of a put on a hedge-listed index: protection,
// or what was bought as protection, which only the owner sells.
func hedgePutSale(pol risk.RulebookPolicy, p rpc.TradeProposal) bool {
	return unitSellsHedgePut(pol, p) || strings.EqualFold(p.Action, rpc.OrderActionSell) && strings.EqualFold(strings.TrimSpace(p.Contract.Right), "P") &&
		pol.IsHedgeSymbol(p.Contract.Symbol)
}
