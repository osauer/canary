// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/mandatecut"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// mandateMoneyOrderLimit is the most units one order may carry under the
// money caps in force at the row's mark: max_order_notional as the issuer
// trim and the governor apply it, and the [order_limits] cap in base
// currency when the row's rate is known. Never below one, as the governor's:
// one unit above a cap is the order gate's to judge, which admits it only as
// a delta-reducing exit. Zero when nothing bounds it.
func mandateMoneyOrderLimit(row rpc.PositionView, base string, maxOrderNotional, capBase float64) int {
	mark := math.Abs(row.Mark)
	if mark <= 0 {
		mark = math.Abs(row.ValuationMark)
	}
	if mark <= 0 || maxOrderNotional <= 0 && capBase <= 0 {
		return 0
	}
	unit := mark * float64(max(row.Multiplier, 1))
	limit := 0
	if maxOrderNotional > 0 {
		limit = int(math.Floor(maxOrderNotional / unit))
	}
	if capBase > 0 {
		if rate, ok := bookdelta.BaseRate(row, base); ok && rate > 0 {
			// A positive cap may admit zero whole units. Keep it binding;
			// only an absent cap yields to the other limit before the
			// existing one-unit exit exception is applied below.
			if byCap := int(math.Floor(capBase / (unit * rate))); maxOrderNotional <= 0 || byCap < limit {
				limit = byCap
			}
		}
	}
	return max(1, limit)
}

// mandateCycleQuantity is this cycle's order for a planned cut: no more
// shares than are free of cover with the short options as they are held now
// (a buyback goes first and must fill before the shares it frees are sold),
// held to the money caps, and an option to max_option_contracts as well
// unless the order gate would pass it as a delta-reducing exit (in.Exits,
// the gate's own test: a cut the gate does not admit past the contract cap
// was refused at every send, so that one keeps the cap).
// A kept cut keeps its order while the caps still admit it, so a moving
// mark does not re-size it; an order last held within the contract cap is
// sized again once the gate lifts that cap. waits says why the order is
// below the cut, and names the order as it is kept, not the cap of the
// cycle that set it (a kept order under a cap that no longer
// binds read "the batch asks for 150; " with nothing after, and one kept at
// 110 under a cap now at 111 named the 111).
func mandateCycleQuantity(c *mandatecut.Cut, in mandateReductionInput, base string) (int, string) {
	qty := c.Units
	limit := mandateMoneyOrderLimit(c.Row, base, in.MaxOrderNotional, in.OrderCapBase)
	if limit > 0 {
		qty = min(qty, limit)
	}
	lifted := false
	if contracts := in.MaxOptionContracts; contracts > 0 && orderbook.WireSecType(c.Row.SecType) == "OPT" && qty > contracts {
		if lifted = in.Exits.admits(c.Row, mandateAction(c.Row), qty); !lifted {
			limit, qty = contracts, contracts
		}
	}
	capped := limit > 0 && c.Units > limit
	kept := c.Units == c.PrevUnits && c.PrevQty > 0 && c.PrevQty < qty && !(lifted && c.PrevQty <= in.MaxOptionContracts)
	if kept {
		qty = c.PrevQty
	}
	qty = max(0, min(qty, c.Full))
	waits := ""
	switch {
	case qty >= c.Units:
	case kept && capped:
		waits = fmt.Sprintf("the order caps hold one order to %d; this order is kept at %d, the size the caps admitted last cycle, so a moving mark does not re-size it, and the next cycle measures the rest", limit, qty)
	case kept:
		waits = fmt.Sprintf("this order is kept at %d, the size the order caps admitted last cycle, so a moving mark does not re-size it; the next cycle measures the rest", qty)
	case capped:
		waits = fmt.Sprintf("the order caps hold one order to %d, and the next cycle measures the rest", limit)
	}
	return qty, waits
}

// mandateReductionRow builds one row of the batch: a reduce-only order of
// qty on the leg this cycle, with the arithmetic and the verdict it was
// sized on. Every row is NeverSkipVeto.
func (e *proposalEngine) mandateReductionRow(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, in mandateReductionInput, st *rpc.TradeProposalMandateStatus, batch mandatecut.Batch, c *mandatecut.Cut, qty int, waits, ccy string) rpc.TradeProposal {
	row := c.Row
	action := mandateAction(row)
	effect := rpc.OrderPositionEffectReduce
	if qty == c.Full && c.Full == int(math.Ceil(math.Abs(row.Quantity))) {
		effect = rpc.OrderPositionEffectClose
	}
	unit := "shares"
	if c.Leg.Kind == mandate.KindOption {
		unit = wording.PluralNoun(c.Full, "contract")
	}
	verb := "sell"
	if action == rpc.OrderActionBuy {
		verb = "buy back"
	}
	v := in.Result.Verdict
	risk := fmt.Sprintf("the loss measure %s is %s of the mandate's loss room %s (%s)", riskcapital.FormatMoney(batch.LossBefore, ccy), mandatePctOfRoom(v), riskcapital.FormatMoney(batch.Budget, ccy), v.Status)
	order := fmt.Sprintf("%s %d of %d %s", verb, qty, c.Full, unit)
	if qty < c.Units {
		order += fmt.Sprintf(" now (the full plan asks for %d; %s)", c.Units, waits)
	}
	var why string
	switch {
	case c.Phase == rpc.MandatePhaseExpiry:
		sessions := 0
		if c.Sessions != nil {
			sessions = *c.Sessions
		}
		why = fmt.Sprintf("in the money %d %s before expiry; exercised, the delivered shares would push the reduced book's volatility over its budget, so it goes first", sessions, wording.PluralNoun(sessions, "session"))
	case c.Phase == rpc.MandatePhaseGap:
		loss, capBase := 0.0, 0.0
		if c.GapLoss != nil {
			loss = *c.GapLoss
		}
		if c.GapCap != nil {
			capBase = *c.GapCap
		}
		why = fmt.Sprintf("a gap in %s would lose %s, over the cap %s", c.Leg.Underlying, riskcapital.FormatMoney(loss, ccy), riskcapital.FormatMoney(capBase, ccy))
	case c.Phase == rpc.MandatePhaseStop && v.OwnerStop != nil:
		why = fmt.Sprintf("%s: the largest risk contributor left in %s, cut to half the sleeve's risk at the stop (%s a year) (%.0f%% of the risk)",
			riskcapital.MandateOwnerStopSentence(v.OwnerStop, ccy), riskcapital.SleeveName(c.Sleeve), riskcapital.FormatMoney(v.OwnerStop.TargetUseBase, ccy), c.Contribution)
	default:
		why = fmt.Sprintf("the cheapest relief left, %s in %s: %s of the loss measure for %s of value", c.Leg.Underlying, riskcapital.SleeveName(c.Sleeve), riskcapital.FormatMoney(c.Loss, ccy), riskcapital.FormatMoney(c.Value, ccy))
		if c.Paid > 0 {
			why = fmt.Sprintf("the cheapest relief left, %s in %s: premium at risk %s against %s of value", c.Leg.Underlying, riskcapital.SleeveName(c.Sleeve), riskcapital.FormatMoney(c.Paid, ccy), riskcapital.FormatMoney(c.Value, ccy))
		}
	}
	reason := fmt.Sprintf("%s; %s: %s; the full plan projects the loss measure to %s if all planned units fill", risk, why, order, riskcapital.FormatMoney(batch.LossAfter, ccy))
	if batch.Reached {
		reason += fmt.Sprintf(", inside the %s target", riskcapital.FormatMoney(batch.Target, ccy))
	} else {
		reason += fmt.Sprintf(", short of the %s target", riskcapital.FormatMoney(batch.Target, ccy))
	}
	details := []string{
		fmt.Sprintf("loss measure %s · loss room %s · target %s (%.0f%% of the room, the full plan's sizing objective)", riskcapital.FormatMoney(batch.LossBefore, ccy), riskcapital.FormatMoney(batch.Budget, ccy), riskcapital.FormatMoney(batch.Target, ccy), mandatecut.TargetFactor*100),
		fmt.Sprintf("planned cut %d of %d, acted on in this order; if all %d planned %s fill, this cut takes %s off the loss measure and %s a year off the volatility", c.Rank, len(batch.Cuts), c.Units, unit, riskcapital.FormatMoney(c.LossCut, ccy), riskcapital.FormatMoney(c.RiskCut, ccy)),
		fmt.Sprintf("volatility %s a year against the sizing budget %s, the 1-day swing beside the loss measure", riskcapital.FormatMoney(batch.RiskBefore, ccy), riskcapital.FormatMoney(v.Capital.BudgetAnnualSD, ccy)),
	}
	if c.Phase != rpc.MandatePhasePremium && c.Phase != rpc.MandatePhaseStop {
		details = append(details, fmt.Sprintf("%.0f%% of the risk on the verdict", c.Contribution))
	}
	if stop := v.OwnerStop; stop != nil && stop.Engaged {
		details = append(details, fmt.Sprintf("owner sleeve stop: %.0f%% below its high-water mark %s, stop %g%%, releases under %g%%; engaged since %s, reduce-only to %s a year, half its risk %s at the stop, the target pinned until the release",
			stop.DrawdownPct, riskcapital.FormatMoney(stop.HWMRiskBase, ccy), stop.StopPct, stop.ReleasePct, mandateClock(stop.EngagedAt), riskcapital.FormatMoney(stop.TargetUseBase, ccy), riskcapital.FormatMoney(stop.UseAtStopBase, ccy)))
	}
	details = append(details, fmt.Sprintf("sized on the %s verdict of %s (%s), afresh at every verdict", v.Status, mandateClock(v.AsOf), st.VerdictFingerprint))
	if qty < c.Units {
		details = append(details, fmt.Sprintf("current order: %d of %d planned %s; %s; after it fills, a fresh verdict measures the remaining cut from the resulting holding", qty, c.Units, unit, waits))
	}
	if effect == rpc.OrderPositionEffectClose {
		details = append(details, "full close: the target leaves nothing of this line to keep")
	}
	if !batch.Reached {
		note := "even if the full plan fills, its projection does not reach the target; there is no further eligible cut on this verdict"
		if len(batch.LeftOut) > 0 {
			note += " (left out: " + strings.Join(batch.LeftOut, "; ") + ")"
		}
		details = append(details, note)
	}
	details = append(details, "waits the full veto window even under a latched brake: a reduction to budget is a discretionary-scale action, not a stop; re-sized within this breach, it keeps its veto clock")

	p := proposalrow.New(policy, status, sources, now, rpc.TradeProposalBucketMandateReduction, row, action, qty, effect, reason)
	p.Details = details
	p.Score = c.LossCut
	if p.Score <= 0 {
		p.Score = c.RiskCut
	}
	p.NeverSkipVeto = true
	p.Mandate = &rpc.TradeProposalMandate{
		Rank: c.Rank, BatchRows: len(batch.Cuts), Phase: c.Phase, ContributionPct: c.Contribution, Units: c.Units,
		GapLossBase: cloneFloat64Ptr(c.GapLoss), GapCapBase: cloneFloat64Ptr(c.GapCap),
		LossBase: batch.LossBefore, LossRoomBase: batch.Budget, LossTargetBase: batch.Target,
		LegLossBase: c.Loss, LossCutBase: c.LossCut, LossAfterBase: batch.LossAfter,
		RiskAnnualBase: batch.RiskBefore, BudgetAnnualSD: v.Capital.BudgetAnnualSD,
		RiskCutAnnualBase: c.RiskCut, RiskAfterAnnualBase: batch.RiskAfter,
		VerdictStatus: v.Status, VerdictAt: v.AsOf, VerdictFingerprint: st.VerdictFingerprint, Episode: st.Episode, BaseCurrency: ccy,
		Lot: c.Step, Session: riskcapital.MandateSessionDate(v.AsOf), Sleeve: c.Sleeve,
	}
	if c.Sessions != nil {
		s := *c.Sessions
		p.Mandate.SessionsToExpiry = &s
	}
	return p
}

// sizingHeldBlockers is the preview and submit refusal of a held row: what it
// was sized on, a mandate verdict or the budget's ranking, cannot be confirmed
// right now, so nobody sends it, the daemon or a hand. The row itself stays
// unblocked, so its automatic record and veto window stand; the scheduler
// holds it (submitDueAutomatic).
func sizingHeldBlockers(p rpc.TradeProposal) []rpc.TradingBlocker {
	if p.Budget != nil && p.Budget.Held {
		return []rpc.TradingBlocker{budgetHeldBlocker(p.Budget.HoldReason)}
	}
	if p.Mandate == nil || !p.Mandate.Held {
		return nil
	}
	return []rpc.TradingBlocker{{Code: mandateSizingHeldCode,
		Message: "the mandate verdict this row was sized on cannot be confirmed right now: " + p.Mandate.HoldReason,
		Action:  "Wait for a fresh verdict (`canary mandate --refresh`); the row is sent, or withdrawn, once one reads."}}
}

// sizingHeldRefusal is the hold of a submission refused only because its row
// is held, "" for any other refusal: the record keeps waiting instead of
// failing.
func sizingHeldRefusal(blockers []rpc.TradingBlocker) string {
	for code, hold := range map[string]string{mandateSizingHeldCode: automaticHoldMandateVerdict, budgetSizingHeldCode: automaticHoldBudgetRanking} {
		if len(blockers) > 0 && !slices.ContainsFunc(blockers, func(b rpc.TradingBlocker) bool { return b.Code != code }) {
			return hold
		}
	}
	return ""
}

// prioritizeMandateRecords orders the mandate batch's records among their
// slots by the rows' rank, so one cycle dispatches them in batch order.
func prioritizeMandateRecords(records []automaticSubmissionRecord, proposals []rpc.TradeProposal) {
	ranks := map[string]int{}
	for _, p := range proposals {
		if p.Bucket == rpc.TradeProposalBucketMandateReduction && p.Mandate != nil && p.Mandate.Rank > 0 {
			ranks[automaticRecordKey(p.Key, p.Revision)] = p.Mandate.Rank
		}
	}
	var slots []int
	var batch []automaticSubmissionRecord
	for i, rec := range records {
		if rec.Bucket == rpc.PreAuthorisedBucketMandateReduction && ranks[automaticRecordKey(rec.Key, rec.Revision)] > 0 {
			slots, batch = append(slots, i), append(batch, rec)
		}
	}
	slices.SortStableFunc(batch, func(a, b automaticSubmissionRecord) int {
		return cmp.Compare(ranks[automaticRecordKey(a.Key, a.Revision)], ranks[automaticRecordKey(b.Key, b.Revision)])
	})
	for i, slot := range slots {
		records[slot] = batch[i]
	}
}

// mandateWaitsForBetterRank holds a due mandate record behind a better-ranked
// row of its batch still inside its veto window, so the decided send order
// binds across clocks and not only within one
// dispatch pass. It delays a row by at most one window past its own clock. A
// better row that was refused, is held behind a hand order or stands more than
// a window away does not hold it: nothing proves that row goes first, and the
// batch must not jam. Nor does a better line that has sold since this row fell
// due: its next tranche is a new clock, and holding behind it would sell one
// line at a time.
func mandateWaitsForBetterRank(rec automaticSubmissionRecord, records []automaticSubmissionRecord, proposals []rpc.TradeProposal, now time.Time, window time.Duration) bool {
	if rec.Bucket != rpc.PreAuthorisedBucketMandateReduction || !now.Before(rec.SubmitAt.Add(window)) {
		return false
	}
	ranks := map[string]int{}
	for _, p := range proposals {
		if p.Bucket == rpc.TradeProposalBucketMandateReduction && p.Mandate != nil && p.Mandate.Rank > 0 {
			ranks[automaticRecordKey(p.Key, p.Revision)] = p.Mandate.Rank
		}
	}
	rank := ranks[automaticRecordKey(rec.Key, rec.Revision)]
	if rank == 0 {
		return false
	}
	return slices.ContainsFunc(records, func(better automaticSubmissionRecord) bool {
		betterRank := ranks[automaticRecordKey(better.Key, better.Revision)]
		return better.Bucket == rpc.PreAuthorisedBucketMandateReduction && betterRank > 0 && betterRank < rank &&
			better.AccountID == rec.AccountID && better.AccountMode == rec.AccountMode &&
			better.pending() && better.HeldAt.IsZero() && !better.ResubmitAt.After(now) &&
			better.SubmitAt.After(now) && !better.SubmitAt.After(now.Add(window)) &&
			!slices.ContainsFunc(records, func(sold automaticSubmissionRecord) bool {
				return sold.Key == better.Key && sold.AccountID == rec.AccountID && sold.AccountMode == rec.AccountMode &&
					sold.State == rpc.TradeProposalAutomaticSubmitted && !sold.SubmittedAt.Before(rec.SubmitAt)
			})
	})
}

// mandateReductionView is the forced reduction in brief for the mandate
// surface: the served batch, how many rows the daemon will place and until
// when the veto runs.
func (s *Server) mandateReductionView() *rpc.MandateReductionView {
	if s == nil || s.engines.tradeProposals == nil {
		return nil
	}
	snap := s.engines.tradeProposals.snapshotForRead(false, false)
	st := snap.MandateReduction
	if st == nil {
		return nil
	}
	view := &rpc.MandateReductionView{State: st.State, Reason: st.Reason, Rows: st.Rows, Withdrawn: st.Withdrawn, Held: st.Held, HoldReason: st.HoldReason}
	if policy, ok := s.engines.tradeProposals.automaticPolicy(); ok {
		view.PreAuthorised = policy.PreAuthorises(rpc.PreAuthorisedBucketMandateReduction)
	}
	for _, p := range snap.Proposals {
		if p.Bucket != rpc.TradeProposalBucketMandateReduction || p.Mandate == nil {
			continue
		}
		order := rpc.MandateReductionOrder{Rank: p.Mandate.Rank, Key: p.Key, Contract: orderbook.DisplayContract(rpc.PositionView{ConID: p.Contract.ConID, Symbol: p.Contract.Symbol,
			SecType: p.Contract.SecType, Expiry: p.Contract.Expiry, Strike: p.Contract.Strike, Right: p.Contract.Right}),
			Action: p.Action, Quantity: p.Quantity, Phase: p.Mandate.Phase, ContributionPct: p.Mandate.ContributionPct, Held: p.Mandate.Held}
		if len(p.Blockers) > 0 {
			order.Blocked = p.Blockers[0].Code
		}
		if a := p.Automatic; a != nil {
			order.Automatic = a.State
			order.NoticeID = a.NoticeID
			switch a.State {
			case rpc.TradeProposalAutomaticPending, rpc.TradeProposalAutomaticDeferred:
				order.SubmitAt = a.SubmitAt
				view.Pending++
				if !a.SubmitAt.IsZero() && (view.VetoUntil.IsZero() || a.SubmitAt.Before(view.VetoUntil)) {
					view.VetoUntil = a.SubmitAt
				}
			case rpc.TradeProposalAutomaticSubmitting:
				// The elapsed window remains visible on this row, but an
				// in-flight order can no longer be vetoed or announced as pending.
				order.SubmitAt = a.SubmitAt
			}
		}
		view.Orders = append(view.Orders, order)
	}
	slices.SortStableFunc(view.Orders, func(a, b rpc.MandateReductionOrder) int { return cmp.Compare(a.Rank, b.Rank) })
	return view
}

// mandateReductionGive is the price a pre-authorised mandate cut gives after
// the open: the queued executor's bounded terms, halfway from
// the mid toward the touch, never beyond 25% from the row's mark, and only
// while the spread is within the line's cap (25% of mid for an option, 2% for
// shares, from the protection policy). Nil for any other row, or a row
// without a mark; the cut then goes at the mid.
func (e *proposalEngine) mandateReductionGive(prop rpc.TradeProposal) *rpc.OrderBoundedLimit {
	if prop.Bucket != rpc.TradeProposalBucketMandateReduction || prop.LimitPrice == nil || !positiveFinite(*prop.LimitPrice) || bookdelta.IsIndexFutureContract(prop.Contract) {
		return nil
	}
	policy, ok := e.automaticPolicy()
	if !ok {
		return nil
	}
	action := strings.ToUpper(strings.TrimSpace(prop.Action))
	return &rpc.OrderBoundedLimit{Concession: queuedConcession, WorstPrice: queuedDefaultWorstPrice(action, *prop.LimitPrice, prop.Contract),
		MaxSpreadPctOfMid: queuedSpreadLimit(policy, prop)}
}

// mandateCheapLegSpreadPct is the spread bound a cheap-leg preview carries:
// any two-sided quote's spread is under 200% of its mid, so the give bound,
// not the spread, decides.
const mandateCheapLegSpreadPct = 200

// mandateCheapLeg prices an option cut the spread cap refused at the bid:
// the preview at
// the touch stands when its give, mid minus the limit for every unit in the
// base currency, is at most cheap_leg_give_pct_of_loss of the loss measure
// the row removes. Nil, with why, sends the cut to the mid: not an option,
// the bound unwritten, a refusal by the worst price, no FX rate, or a give
// above the bound.
func (e *proposalEngine) mandateCheapLeg(ctx context.Context, prop rpc.TradeProposal, given rpc.OrderPreviewParams, refused error) (*rpc.OrderPreviewResult, string) {
	if !previewRefusedWith(refused, previewBoundedSpreadCode) || !strings.EqualFold(prop.Contract.SecType, "OPT") || given.Bounded == nil ||
		prop.Mandate == nil || !(prop.Mandate.LossCutBase > 0) || prop.Mandate.Units <= 0 {
		return nil, ""
	}
	var m *risk.ConstitutionMandate
	if e.server.policies.riskPolicies != nil {
		if c := e.server.policies.riskPolicies.snapshot().policy; c != nil {
			m = c.Mandate
		}
	}
	pct, ok := m.CheapLegGivePct()
	if !ok || !(pct > 0) {
		return nil, ""
	}
	// At the touch the give bound replaces both the spread cap and the
	// worst price: a spread wider than half the mid puts the bid past a
	// worst price 25% from the mark, which would refuse every cheap leg the
	// rule exists for. What still bounds the price is the give itself, at
	// most cheap_leg_give_pct_of_loss of the loss the row removes.
	at, bound := given, *given.Bounded
	bound.Concession, bound.MaxSpreadPctOfMid, bound.WorstPrice = 1, mandateCheapLegSpreadPct, mandateCheapLegWorst(given.Action)
	at.Bounded = &bound
	preview, err := e.server.previewOrder(ctx, at)
	if err != nil {
		return nil, err.Error()
	}
	q, d := preview.Quote, preview.Draft
	if q.Bid == nil || q.Ask == nil || d.Contract.Multiplier <= 0 || d.Quantity <= 0 {
		return nil, "the preview at the bid carries no two-sided quote or multiplier"
	}
	_, rate, _, reason := e.server.fillQuoteFX(ctx, nonEmptyString(d.Contract.Currency, prop.Contract.Currency))
	if rate == nil || !(*rate > 0) {
		return nil, "no exchange rate to measure the give: " + reason
	}
	give := math.Abs((*q.Bid+*q.Ask)/2-d.LimitPrice) * float64(d.Quantity) * float64(d.Contract.Multiplier) * *rate
	removes := prop.Mandate.LossCutBase * min(1, float64(d.Quantity)/float64(prop.Mandate.Units))
	words := fmt.Sprintf("the give %.2f is %.1f%% of the %.2f of the loss measure the cut removes, against %g%%", give, give/removes*100, removes, pct)
	if give > pct/100*removes {
		return nil, words
	}
	return preview, words
}

// mandateCheapLegWorst is the worst price a cheap-leg preview carries: no
// bound of its own, below any bid for a sale and above any ask for a
// purchase.
func mandateCheapLegWorst(action string) float64 {
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return 1e12
	}
	return 1e-6
}

// previewRefusedWith reports a preview refusal carrying the code.
func previewRefusedWith(err error, code string) bool {
	for _, b := range previewFailureBlockers(err) {
		if b.Code == code {
			return true
		}
	}
	return false
}

// mandateGiveRefused reports a preview refused only by the give's own
// bounds: a spread beyond the cap or a limit past the worst price.
func mandateGiveRefused(err error) bool {
	for _, b := range previewFailureBlockers(err) {
		if b.Code == previewBoundedSpreadCode || b.Code == previewBoundedWorstCode {
			return true
		}
	}
	return false
}
