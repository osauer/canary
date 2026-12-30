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

	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/optionroll"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Options at the additions gate:
//
//   - An option buy adds risk within the premium limits: the premium at risk
//     on its name may reach at most option_name_act_pct of NLV with the order,
//     and the book's at most the premium budget's act level of the regime set
//     in force. Either breach refuses the order with the figure, the limit
//     and the name (mandate_premium).
//   - The mandate's additions gate (the loss measure against the loss
//     room, the gap caps and the sleeve allocations) keeps gating stock and ETF
//     additions. For an option buy its judgement, with the 1-day expected
//     shortfall and the beta-adjusted exposure, is computed and shown, and
//     carried on the preview as a warning, never a block; the premium limits
//     count protection.
//   - The holds that bound a loss rather than a volatility stay for every
//     addition: at the maximum loss (no room) nothing adds, and the owner
//     sleeve's drawdown stop keeps the sleeve reduce-only while engaged.
//   - The owner's one-shot override of mandate.vol_target_pct (canary policy
//     override, human-only, journaled, expiring under
//     override.max_duration_hours) lifts the additions gate and the
//     premium limits above for the owner's additions. What
//     still bounds risk meanwhile: the drawdown brake and the no-room hold at
//     the 30% maximum loss, the owner sleeve's stop, every order cap, the
//     device confirmation of every order and the override's expiry
//     (risk.MandateAdditionsOverrideControl).
//   - A put bought to protect shares the book holds is a hedge entry, never
//     an addition (protectivePut).
//
// A short option opened to sell is no option addition here: its loss has no
// premium to bound it, so it stays on the volatility gate as before.

// mandateOptionAddition reports a BUY of an option: the addition the premium
// limits gate. A roll is one, of the net price it pays.
func mandateOptionAddition(draft rpc.OrderDraft) bool {
	return draft.Roll != nil || strings.EqualFold(strings.TrimSpace(draft.Action), rpc.OrderActionBuy) &&
		strings.EqualFold(strings.TrimSpace(draft.Contract.SecType), "OPT")
}

// mandateAdditionsOverride returns the active override of the volatility
// budget's additions gate for the selected account, the latest-expiring one
// when several are active, or nil.
func (s *Server) mandateAdditionsOverride(now time.Time) *rpc.MandateOverrideView {
	if s == nil || s.policies.riskCapital == nil {
		return nil
	}
	var best *rpc.MandateOverrideView
	for _, o := range s.policies.riskCapital.OverridesSnapshotForScope(s.currentBrokerStateScope()) {
		if !o.Active || o.Control != risk.MandateAdditionsOverrideControl || !now.Before(o.ExpiresAt) {
			continue
		}
		if best == nil || o.ExpiresAt.After(best.ExpiresAt) {
			best = &rpc.MandateOverrideView{ID: o.ID, Control: o.Control, Reason: o.Reason, GrantedAt: o.GrantedAt, ExpiresAt: o.ExpiresAt, GrantedFrom: o.GrantedFrom}
		}
	}
	return best
}

// mandateHardHolds are the holds every addition keeps whatever gates it: at
// the maximum loss no sleeve adds, and the owner sleeve's drawdown stop
// holds its sleeve while engaged. Nil when neither holds.
func mandateHardHolds(v *mandate.Verdict, sleeve, ccy, open string) *rpc.TradingBlocker {
	if v == nil {
		return nil
	}
	if v.Capital.Known && !(v.Capital.Room > 0) {
		return &rpc.TradingBlocker{Code: mandateBudgetCode, Message: "Mandate budget: " + mandatebook.StatusSentence(v, ccy) + "; at the maximum loss no sleeve adds." + open,
			Action: "Reduce or close instead; the book goes to its hedges at the maximum loss."}
	}
	if why := riskcapital.MandateOwnerStopHolds(v, sleeve, ccy); why != "" {
		return &rpc.TradingBlocker{Code: mandateBudgetCode, Message: "Mandate budget: " + why + "; this order adds risk." + open,
			Action: fmt.Sprintf("Reduce or close instead; the stop releases when the sleeve's drawdown is back under %g%%. `canary mandate` has the sleeve's drawdown and high-water mark.", v.OwnerStop.ReleasePct)}
	}
	return nil
}

// mandatePremiumGate judges an option buy by the premium limits on the
// exposure the verdict was measured with: the order's premium at its limit
// (contracts × multiplier × limit, in base currency) added to the name's and
// the book's premium at risk. Fails closed: no limit, no exchange rate, no
// NLV or an unmeasured premium refuses the order, never passes it.
func (s *Server) mandatePremiumGate(draft rpc.OrderDraft, result *rpc.MandateRiskResult, input *mandate.Input, ccy, open string) *rpc.TradingBlocker {
	refuse := func(msg, act string) *rpc.TradingBlocker {
		return &rpc.TradingBlocker{Code: rpc.MandatePremiumBlockerCode, Message: "Mandate premium: " + msg + open, Action: act}
	}
	const measure = "`canary mandate` has each name's premium at risk against its cap."
	sym := normSym(draft.Contract.Symbol)
	exposure := result.Exposure
	if exposure == nil {
		return refuse("this option buy cannot be measured: no current positions read carries the book's premium at risk.", "Retry once the positions read is current; "+measure)
	}
	// Holdings belong to the measured exposure, but owner limits and the
	// regime set are mutable authority. Re-read them at every gate, including
	// the final wire guard, without changing the cached exposure.
	if s.policies.rulebookPolicies.ownerFileUnreadable() {
		return refuse("the Rulebook policy file cannot be read, so the premium limits in force are not yours.", "Fix the file `canary rules policy` names; option buys resume at the next reload.")
	}
	policy := s.rulebookPolicy()
	stage, carried := s.rulebookRegimeStage(policy, s.nowUTC())
	nameCapPct := policy.OptionNameActPct
	_, bookCapPct, bookSet := policy.PremiumBudgetInForce(stage.Bucket, carried)
	if !finiteProtectionOptionPolicyValue(nameCapPct) || nameCapPct < 0 || !finiteProtectionOptionPolicyValue(bookCapPct) || bookCapPct < 0 {
		return refuse("the current premium limits cannot be measured.", "Restore a valid Rulebook policy before adding option premium.")
	}
	if exposure.NLVBase == nil || !(*exposure.NLVBase > 0) {
		return refuse("this option buy cannot be measured: "+nonEmptyString(exposure.NLVReason, "net liquidation value is unknown")+".", "Retry once the account has been read; "+measure)
	}
	combination := strategyAdd(draft)
	premium := 0.0
	if combination != nil && !mandatebook.Covered(combination) {
		// The net limit of a combination that is not covered cannot bound
		// what its bought contracts cost, and once held they count in full:
		// they are read at the held contract's value today.
		var why string
		if premium, why = mandatebook.BoughtPremiumBase(combination, input); why != "" {
			return refuse("this strategy add cannot be measured: "+why+".", "Retry once every bought leg of the strategy carries a value; "+measure)
		}
	} else {
		if !(draft.LimitPrice > 0) {
			if combination != nil {
				// A covered combination bought for nothing, or for a credit,
				// puts no premium at risk.
				return nil
			}
			return refuse("this option buy cannot be measured: without a limit there is no premium to bound its loss.", "Buy at a limit; "+measure)
		}
		fx := 1.0
		if c := normCcy(draft.Contract.Currency); c != "" && c != normCcy(ccy) {
			rate, ok := input.FXNow[c]
			if !ok || !(rate > 0) {
				return refuse("this option buy cannot be measured: no "+ccy+"/"+c+" exchange rate for its premium.", "Retry once the rate has been read; "+measure)
			}
			fx = rate
		}
		mult := float64(draft.Contract.Multiplier)
		if mult <= 0 {
			mult = 100
		}
		premium = float64(draft.Quantity) * mult * draft.LimitPrice * fx
		if combination != nil {
			// The whole order's premium, net of what its sold legs bring in.
			premium = strategyAddNetPremium(draft) * fx
		}
	}
	pending, err := s.mandatePendingPremium(draft, input, exposure, ccy)
	if err != nil {
		return refuse("this option buy cannot be measured: "+err.Error()+".", "Refresh the orders and positions reading; "+measure)
	}
	nlv := *exposure.NLVBase
	nameNow := 0.0
	for _, row := range exposure.Names {
		if row.Underlying != sym {
			continue
		}
		if row.PremiumAtRiskBase == nil {
			return refuse("this option buy cannot be measured: the premium at risk in "+sym+" is unknown ("+strings.Join(row.Unknown, "; ")+").", "Retry once every "+sym+" leg carries a value or a price paid; "+measure)
		}
		nameNow = *row.PremiumAtRiskBase
	}
	nameNow += pending[sym]
	nameCap := nameCapPct / 100 * nlv
	if after := nameNow + premium; after > nameCap+mandatebook.Epsilon {
		return refuse(fmt.Sprintf("with this order the premium at risk in %s would be %s, %s of net liquidation %s, over the %s limit for one name (now %s).",
			sym, riskcapital.FormatMoney(after, ccy), mandatePremiumPct(after/nlv*100), riskcapital.FormatMoney(nlv, ccy), mandatePremiumPct(nameCapPct), mandatePremiumPct(nameNow/nlv*100)),
			fmt.Sprintf("Size it smaller: %s has room for %s more premium under the limit. %s", sym, riskcapital.FormatMoney(max(0, nameCap-nameNow), ccy), measure))
	}
	if exposure.Book.PremiumAtRiskBase == nil {
		return refuse("this option buy cannot be measured: the book's premium at risk is unknown ("+strings.Join(exposure.Book.Unknown, "; ")+").", "Retry once every long option carries a value or a price paid; "+measure)
	}
	bookNow := *exposure.Book.PremiumAtRiskBase
	for _, amount := range pending {
		bookNow += amount
	}
	bookCap := bookCapPct / 100 * nlv
	if after := bookNow + premium; after > bookCap+mandatebook.Epsilon {
		set := ""
		if bookSet != "" {
			set = " of the " + bookSet + " set"
		}
		return refuse(fmt.Sprintf("with this order the book's premium at risk would be %s, %s of net liquidation %s, over the %s premium budget%s (now %s).",
			riskcapital.FormatMoney(after, ccy), mandatePremiumPct(after/nlv*100), riskcapital.FormatMoney(nlv, ccy), mandatePremiumPct(bookCapPct), set, mandatePremiumPct(bookNow/nlv*100)),
			fmt.Sprintf("Size it smaller: the book has room for %s more premium under the budget, or sell premium first. %s", riskcapital.FormatMoney(max(0, bookCap-bookNow), ccy), measure))
	}
	return nil
}

// prepareMandatePremium warms the shared broker inventory before admission.
// The final physical-wire guard reads only that receipt and durable journal;
// it must never initiate broker I/O while holding the transport lock.
func (s *Server) prepareMandatePremium(ctx context.Context, draft rpc.OrderDraft, position rpc.OrderPositionImpact) (*protectionOrderSnapshotBinding, error) {
	combination := strategyAdd(draft)
	if s == nil || s.policies.riskPolicies == nil || s.policies.riskCapital == nil || (!mandateOptionAddition(draft) && combination == nil) || orderbook.IsRiskReducing(position.Effect) || !s.policies.riskPolicies.snapshot().policy.MandateActive() {
		return nil, nil
	}
	putCover := strings.EqualFold(draft.Contract.Right, "P") && !s.rulebookPolicy().IsHedgeSymbol(draft.Contract.Symbol)
	if combination != nil {
		// A combination of puts off the hedge list may be protection of
		// shares held, which the receipt below has to cover too.
		_, puts := strategyAddBoughtPuts(combination)
		putCover = puts > 0 && !s.rulebookPolicy().IsHedgeSymbol(draft.Contract.Symbol)
	}
	if !putCover && !s.riskAddingOrder(draft, position) {
		return nil, nil
	}
	snapshot, snapshotScope, err := s.brokerOpenOrderInventory(ctx, false)
	if err != nil {
		return nil, err
	}
	if !sameBrokerScope(snapshotScope, s.currentBrokerStateScope()) || !protectionOrderSnapshotUsable(snapshot, s.orderNow()) {
		return nil, fmt.Errorf("current broker purchase commitments are unavailable")
	}
	_, input, _, _ := s.currentMandateVerdict()
	if input == nil {
		return nil, fmt.Errorf("premium positions are unavailable")
	}
	before := s.reduceFillBinding()
	if _, ok := s.journalOrderViewsForInventory(); !ok {
		return nil, fmt.Errorf("premium fill evidence is unavailable")
	}
	// An external fill may disappear from open orders without entering our
	// journal, before updatePortfolio reflects it. Compare the complete option
	// book and this put's shares with a request-correlated positions receipt;
	// checking only contracts with observed fill callbacks misses that race.
	modeled, err := mandatePremiumModeledHoldings(input, draft, putCover)
	if err != nil {
		return nil, err
	}
	receipt, err := s.orderFillPositionsReceipt(ctx, before, 0)
	if err != nil {
		return nil, err
	}
	if err := mandatePremiumReceiptAgrees(receipt, modeled, before.scope.Account, draft, putCover); err != nil {
		return nil, err
	}
	return &before, nil
}

// mandatePremiumModeledHoldings is what the kept book says is held, by
// contract id: every option and, for a protective put, the shares it covers.
// A line without a usable identity or quantity refuses.
func mandatePremiumModeledHoldings(input *mandate.Input, draft rpc.OrderDraft, putCover bool) (map[int]reduceHeldPosition, error) {
	modeled := map[int]reduceHeldPosition{}
	for _, leg := range input.Legs {
		if leg.Kind != mandate.KindOption && !(putCover && leg.Kind == mandate.KindStock && normSym(leg.Underlying) == normSym(draft.Contract.Symbol)) {
			continue
		}
		id := mandatebook.LegContract(leg.ID)
		if id <= 0 || math.IsNaN(leg.Quantity) || math.IsInf(leg.Quantity, 0) {
			return nil, fmt.Errorf("premium or protection position identity is unknown")
		}
		sec := "STK"
		if leg.Kind == mandate.KindOption {
			sec = "OPT"
		}
		row := modeled[id]
		contract := rpc.ContractParams{ConID: id, Symbol: leg.Underlying, SecType: sec, Currency: leg.Currency}
		if row.contract.ConID != 0 && row.contract != contract {
			return nil, fmt.Errorf("premium or protection position identity conflicts")
		}
		row.contract = contract
		row.quantity += leg.Quantity
		modeled[id] = row
	}
	return modeled, nil
}

// mandatePremiumReceiptAgrees compares the broker's positions receipt with the
// modeled holdings in both directions: a holding on either side that the other
// lacks, or holds in another quantity or identity, refuses.
func mandatePremiumReceiptAgrees(receipt []*ibkrlib.RawPosition, modeled map[int]reduceHeldPosition, account string, draft rpc.OrderDraft, putCover bool) error {
	received := map[int]float64{}
	for _, row := range receipt {
		if row == nil {
			continue
		}
		if strings.TrimSpace(row.Account) == "" && row.Position != 0 {
			return fmt.Errorf("premium positions receipt has unknown account scope")
		}
		if !strings.EqualFold(row.Account, account) {
			continue
		}
		c := row.Contract
		sec, recognized := mandatePremiumReceiptSecType(c.SecType)
		if !recognized && row.Position != 0 {
			return fmt.Errorf("premium positions receipt has unknown security identity")
		}
		prior, known := modeled[c.ConID]
		if !known && sec != "OPT" && !(putCover && normSym(c.Symbol) == normSym(draft.Contract.Symbol) && (sec == "STK" || sec == "ETF")) {
			continue
		}
		if c.ConID <= 0 || math.IsNaN(row.Position) || math.IsInf(row.Position, 0) {
			return fmt.Errorf("premium positions receipt has unknown identity or quantity")
		}
		if _, duplicate := received[c.ConID]; duplicate {
			return fmt.Errorf("premium positions receipt has duplicate contracts")
		}
		if known && (!riskSecTypeConsistent(prior.contract.SecType, sec) || normSym(prior.contract.Symbol) != normSym(c.Symbol) || normCcy(prior.contract.Currency) != normCcy(c.Currency)) {
			return fmt.Errorf("premium positions receipt has conflicting contract identity")
		}
		received[c.ConID] = row.Position
		if math.Abs(prior.quantity-row.Position) > 1e-9 {
			return fmt.Errorf("premium or protection holdings have not caught up with broker fills; wait for positions to agree")
		}
	}
	for id, row := range modeled {
		if math.Abs(received[id]-row.quantity) > 1e-9 {
			return fmt.Errorf("premium or protection holdings have not caught up with broker fills; wait for positions to agree")
		}
	}
	return nil
}

// mandatePremiumReceiptSecType is a receipt row's security type in the wire
// spelling, and whether it is one the premium comparison recognizes.
func mandatePremiumReceiptSecType(secType string) (string, bool) {
	sec := strings.ToUpper(strings.TrimSpace(secType))
	if sec == rpc.SecTypeOption {
		sec = "OPT"
	} else if sec == rpc.SecTypeStock {
		sec = "STK"
	}
	switch sec {
	case "OPT", "STK", "ETF", "FUT", rpc.SecTypeFuture, "FOP", "CASH", "BOND", "BILL", "IND", "CFD":
		return sec, true
	}
	return sec, false
}

// mandatePendingPremium joins all-client working orders to local durable
// intents. An absent broker echo cannot erase an uncertain send. Matched rows
// count once, only unfilled units count, and the authenticated draft reference
// excludes the order being replaced (or the current staged send itself).
func (s *Server) mandatePendingPremium(draft rpc.OrderDraft, input *mandate.Input, exposure *rpc.MandateExposureView, base string) (map[string]float64, error) {
	scope := s.currentBrokerStateScope()
	snapshot, journal, events, err := s.currentMandateCommitments()
	if err != nil {
		return nil, err
	}
	fills := mandatePremiumFillClock(orderbook.JournalEventsOf(events))
	tally := mandatePremiumTally{draftRef: draft.OrderRef, input: input, exposure: exposure, base: base, bySymbol: map[string]float64{}}
	seen := map[int]bool{}
	for _, row := range orderbook.WorkingOrders(snapshot, journal.views, scope) {
		view, filledAt, err := mandateWorkingPurchaseView(row, fills, draft.OrderRef, scope, snapshot.AsOf)
		if err != nil {
			return nil, err
		}
		if err := tally.add(view, orderbook.BrokerOrderRemaining(row.Order), journal.legsOf(row.Journal), filledAt); err != nil {
			return nil, err
		}
		for i := range journal.views {
			if row.Journal == &journal.views[i] {
				seen[i] = true
			}
		}
	}
	for i, view := range journal.views {
		if !orderbook.ViewInScope(view, scope) || seen[i] {
			continue
		}
		// Even a terminal fill must wait for the positions measurement to catch
		// up; otherwise a fast fill releases its reservation before becoming held.
		filledAt := fills[orderbook.OrderViewKey(view)].at
		purchase := strings.EqualFold(view.SecType, "OPT") && strings.EqualFold(view.Action, rpc.OrderActionBuy) || optionroll.SellsHeld(journal.legsOf(&view))
		if purchase && tally.filledAfterReading(view, filledAt) {
			return nil, fmt.Errorf("an option purchase filled after the premium reading")
		}
		if !view.Open {
			continue
		}
		remaining := view.Remaining
		if remaining <= 0 {
			remaining = view.Quantity - view.Filled
		}
		if err := tally.add(view, remaining, journal.legsOf(&view), filledAt); err != nil {
			return nil, err
		}
	}
	if err := s.addStagedOptionPremium(tally.bySymbol, draft, input, scope, base, stagedOrderListedRefs(snapshot.Orders, journal.views)); err != nil {
		return nil, err
	}
	return tally.bySymbol, nil
}

// mandateWorkingPurchaseView is a broker working order under its journal
// identity, with the instant its fills are known from. An option buy whose
// broker terms differ from the journal's is refused, except the order being
// replaced.
func mandateWorkingPurchaseView(row orderbook.WorkingOrder, fills map[string]mandatePremiumFill, draftRef string, scope stateio.BrokerScope, asOf time.Time) (rpc.OrderView, time.Time, error) {
	view := orderbook.UntrackedView(row.Order, scope, asOf)
	filledAt := asOf
	if row.Journal != nil {
		fill := fills[orderbook.OrderViewKey(*row.Journal)]
		if fill.quantity >= view.Filled {
			filledAt = fill.at
		}
		view.OrderRef = row.Journal.OrderRef
		view.UpdatedAt = row.Journal.UpdatedAt
		if strings.EqualFold(view.SecType, "OPT") && strings.EqualFold(view.Action, rpc.OrderActionBuy) && view.OrderRef != draftRef && (view.Quantity != row.Journal.Quantity || view.LimitPrice != row.Journal.LimitPrice || view.OrderType != row.Journal.OrderType) {
			return rpc.OrderView{}, time.Time{}, fmt.Errorf("a modified option purchase has not been reconciled with broker terms")
		}
	}
	return view, filledAt, nil
}

// mandatePremiumTally adds up the premium working purchases commit, by
// underlying in base currency, beside the exposure reading they are judged
// with. Every purchase it cannot bound refuses the whole tally.
type mandatePremiumTally struct {
	draftRef string
	input    *mandate.Input
	exposure *rpc.MandateExposureView
	base     string
	bySymbol map[string]float64
}

// filledAfterReading reports a fill the exposure reading may not hold yet.
func (t mandatePremiumTally) filledAfterReading(view rpc.OrderView, filledAt time.Time) bool {
	return view.Filled > 0 && (filledAt.IsZero() || filledAt.After(t.exposure.AsOf))
}

// baseRate is the view's exchange rate to base currency, zero when unknown.
func (t mandatePremiumTally) baseRate(view rpc.OrderView) float64 {
	if normCcy(view.Currency) != normCcy(t.base) {
		return t.input.FXNow[normCcy(view.Currency)]
	}
	return 1.0
}

// add counts one working order's unfilled premium: a combination by its net
// limit, an option buy by its own, anything else nothing.
func (t mandatePremiumTally) add(view rpc.OrderView, remaining float64, legs map[int]rpc.StrategyOrderLeg, filledAt time.Time) error {
	if strings.EqualFold(view.SecType, "BAG") {
		return t.addCombination(view, remaining, legs, filledAt)
	}
	return t.addOption(view, remaining, filledAt)
}

// addCombination counts a working combination that buys options to open: only
// a covered strategy add and a roll have a net limit that bounds their bought
// legs.
func (t mandatePremiumTally) addCombination(view rpc.OrderView, remaining float64, legs map[int]rpc.StrategyOrderLeg, filledAt time.Time) error {
	if view.OrderRef != "" && view.OrderRef == t.draftRef {
		return nil
	}
	if len(legs) == 0 {
		return fmt.Errorf("a working combination has unknown option premium commitments")
	}
	// A leg bought back toward flat closes a sold option and commits
	// no premium. A leg bought to open does: a covered add commits
	// its net premium at the limit, and any other combination's net
	// limit cannot bound what its bought legs cost.
	group := rpc.StrategyOrderDraft{Operation: rpc.StrategyOperationAdd}
	opens := false
	for _, leg := range legs {
		group.Legs = append(group.Legs, leg)
		if strings.EqualFold(leg.Contract.SecType, "OPT") && strings.EqualFold(leg.Action, rpc.OrderActionBuy) && !shrinksPosition(leg.Before, leg.After) {
			opens = true
		}
	}
	if !opens {
		return nil
	}
	slices.SortFunc(group.Legs, func(a, b rpc.StrategyOrderLeg) int { return cmp.Compare(a.Contract.ConID, b.Contract.ConID) })
	if !strings.EqualFold(view.Action, rpc.OrderActionBuy) || !mandatebook.Covered(&group) && !optionroll.SellsHeld(legs) {
		return fmt.Errorf("a working combination's net limit cannot bound its bought option premiums")
	}
	if t.filledAfterReading(view, filledAt) {
		return fmt.Errorf("a strategy purchase filled after the premium reading")
	}
	limited := strings.ToUpper(strings.TrimSpace(view.OrderType)) == "LMT"
	if limited && !(view.LimitPrice > 0) {
		return nil
	}
	fx := t.baseRate(view)
	amount := remaining * view.LimitPrice * float64(orderbook.ContractMultiplier(group.Legs[0].Contract)) * fx
	if !limited || !positiveFinite(remaining) || !positiveFinite(fx) || !positiveFinite(amount) || normSym(view.Symbol) == "" || !positiveFinite(t.bySymbol[normSym(view.Symbol)]+amount) {
		return fmt.Errorf("a working strategy purchase has no bounded premium")
	}
	t.bySymbol[normSym(view.Symbol)] += amount
	return nil
}

// addOption counts a working option buy: remaining contracts x multiplier x
// limit at the gate's rate.
func (t mandatePremiumTally) addOption(view rpc.OrderView, remaining float64, filledAt time.Time) error {
	if !strings.EqualFold(view.SecType, "OPT") || !strings.EqualFold(view.Action, rpc.OrderActionBuy) {
		return nil
	}
	// A fill after the exposure reading may not yet be in held premium. Do
	// not guess whether it is included or count those units twice.
	if t.filledAfterReading(view, filledAt) {
		return fmt.Errorf("an option purchase filled after the premium reading")
	}
	if view.OrderRef != "" && view.OrderRef == t.draftRef {
		return nil
	}
	orderType := strings.ToUpper(strings.TrimSpace(view.OrderType))
	if (orderType != "LMT" && orderType != "STP LMT") || !positiveFinite(remaining) || !positiveFinite(view.LimitPrice) || view.Multiplier <= 0 || normSym(view.Symbol) == "" || normCcy(view.Currency) == "" {
		return fmt.Errorf("a working option purchase has no bounded premium")
	}
	fx := t.baseRate(view)
	amount := remaining * float64(view.Multiplier) * view.LimitPrice * fx
	if !positiveFinite(fx) || !positiveFinite(amount) || !positiveFinite(t.bySymbol[normSym(view.Symbol)]+amount) {
		return fmt.Errorf("a working option purchase has no finite premium in %s", t.base)
	}
	t.bySymbol[normSym(view.Symbol)] += amount
	return nil
}

// addStagedOptionPremium adds the premium of every staged option buy and roll
// that waits in TWS and nothing else lists (waitingStagedOrders): quantity x
// multiplier x limit (a roll's is its net price paid), in base currency at the gate's rates; no rate refuses.
// An unreadable record leaves the waiting premium unknown: refused.
func (s *Server) addStagedOptionPremium(out map[string]float64, draft rpc.OrderDraft, input *mandate.Input, scope stateio.BrokerScope, base string, listed map[string]bool) error {
	waiting, err := s.waitingStagedOrders(scope, draft.OrderRef, listed)
	if err != nil {
		return err
	}
	for _, o := range waiting {
		if !o.IsOption() && !o.IsRoll() || !strings.EqualFold(strings.TrimSpace(o.Action), rpc.OrderActionBuy) {
			continue
		}
		fx := 1.0
		if c := normCcy(o.Currency); c != normCcy(base) {
			fx = input.FXNow[c]
		}
		amount := float64(o.Quantity) * float64(o.Multiplier) * o.LimitPrice * fx
		sym := normSym(o.Symbol)
		if o.Quantity <= 0 || o.Multiplier <= 0 || sym == "" || !positiveFinite(fx) || !positiveFinite(amount) || !positiveFinite(out[sym]+amount) {
			return fmt.Errorf("a staged option purchase waiting in TWS has no bounded premium in %s", base)
		}
		out[sym] += amount
	}
	return nil
}

type mandatePremiumFill struct {
	quantity float64
	at       time.Time
}

// A modification, cancel request, or repeated broker echo can carry an old
// Filled total with a new event time. Only an increased cumulative fill moves
// this clock. Canonical journal aliases retain the exact account/order identity
// across callbacks and endpoint changes. Correlated position agreement and the
// first-byte lifecycle fence remain the proof that those fills are reflected.
func mandatePremiumFillClock(events []orderbook.OrderJournalEvent) map[string]mandatePremiumFill {
	aliases := orderbook.OrderJournalKeyAliases(events)
	clocks := map[string]mandatePremiumFill{}
	for _, event := range events {
		key := orderbook.OrderJournalCanonicalKey(event, aliases)
		if key == "" {
			continue
		}
		prior := clocks[key]
		if event.Filled > prior.quantity {
			prior.quantity = event.Filled
			if event.At.IsZero() {
				// An undated new fill cannot borrow an older fill's date.
				prior.at = time.Time{}
			} else if event.At.After(prior.at) {
				prior.at = event.At
			}
			clocks[key] = prior
		}
	}
	return clocks
}

// mandateOptionsGateView reads the premium limits for an option buy now:
// refused while the book's premium at risk is at or over its cap or cannot
// be measured, else open, with the volatility gate's refusal as a warning.
func mandateOptionsGateView(res *rpc.MandateRiskResult, vol *rpc.MandateGateView) *rpc.MandateOptionsGateView {
	view := &rpc.MandateOptionsGateView{}
	if vol != nil && vol.RefusesAdditions {
		view.Warning = vol.Reason
	}
	e := res.Exposure
	switch {
	case e == nil:
		view.RefusesAdditions, view.Reason = true, "no current positions read carries the book's premium at risk"
	case e.NLVBase == nil:
		view.RefusesAdditions, view.Reason = true, nonEmptyString(e.NLVReason, "net liquidation value is unknown")
	case e.Book.PremiumAtRiskBase == nil:
		view.RefusesAdditions, view.Reason = true, "the book's premium at risk is unknown: "+strings.Join(e.Book.Unknown, "; ")
	case e.Book.PremiumOver:
		view.RefusesAdditions = true
		view.Reason = fmt.Sprintf("the book's premium at risk %s is %s of net liquidation, at the %s premium budget", riskcapital.FormatMoney(*e.Book.PremiumAtRiskBase, res.Verdict.BaseCurrency), mandatePremiumPct(riskcapital.ValueOrZero(e.Book.PremiumPctNLV)), mandatePremiumPct(e.BookPremiumCapPct))
	}
	return view
}

// mandateOptionWarning carries the volatility gate's refusal on an option
// buy that the premium limits pass.
func mandateOptionWarning(vol *rpc.TradingBlocker) *rpc.DataWarning {
	return &rpc.DataWarning{Code: mandateBudgetCode, Scope: "risk_policy", Severity: "warning",
		Message: strings.TrimSuffix(vol.Message, " Reductions, closes, cancels and hedges stay open.") + " This option buy is judged by the premium limits instead; the volatility budget is its warning.",
		Action:  vol.Action}
}

// mandateOverrideSentence names an active override on the gate view.
func mandateOverrideSentence(o *rpc.MandateOverrideView, v *mandate.Verdict, ccy string) string {
	return fmt.Sprintf("your override of %s lifts the volatility budget and the premium limits until %s (%q); the verdict reads: %s", o.Control, o.ExpiresAt.UTC().Format("2006-01-02 15:04 UTC"), o.Reason, mandatebook.StatusSentence(v, ccy))
}

// mandateOverrideWarning carries an active override on a preview the
// volatility gate or the premium limits would otherwise have refused or
// judged.
func mandateOverrideWarning(o *rpc.MandateOverrideView, v *mandate.Verdict, ccy string) *rpc.DataWarning {
	return &rpc.DataWarning{Code: mandateBudgetCode, Scope: "risk_policy", Severity: "warning",
		Message: "Mandate budget: " + mandateOverrideSentence(o, v, ccy) + ". The maximum loss, the owner sleeve's stop, the order caps and the device confirmation still bind.",
		Action:  "Let the override expire, or revoke it by a policy revision; `canary mandate` has the measurement."}
}
