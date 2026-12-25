// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Delta-reducing exit exemption: a tighter order cap must not block exits
// that reduce delta.
//
// The rule, stated once here and in internal-docs/design/risk-policy.md: an
// order passes the notional cap and the option-contract cap of [order_limits]
// when it reduces delta: it only closes or shrinks an existing position (it
// never opens a position, never adds to one, never flips to the other side),
// and it lowers both the absolute net delta of its underlying and the
// absolute net delta of the whole book, measured with the same position
// deltas the daemon's risk verdicts use (bookdelta.DollarDelta ×
// bookdelta.BaseRate: shares × mark for a stock, delta × contracts × multiplier
// × model spot for an option, in base currency, as rule 15's net exposure and
// the portfolio reduce sweep read them). If any delta the test needs is
// unknown or stale, the order does not qualify and the cap applies (fail
// closed); bills, bonds and conversions carry no equity delta and count as
// zero, and so does a stock row Canary marks stale only because it is a
// zero-value row. An exit that would leave a short option uncovered keeps the
// cap (the principle of Canary's own option combos: never leave a short leg
// uncovered): after the order, the underlying's short calls need long shares
// or long calls and its short puts need short shares or long puts, and an
// exit that takes that cover away does not qualify. A hand-placed order that
// would do so is refused outright (order_uncovered_short.go). The order and
// every other working order in its direction on the same contract must
// together stay within the held line, read from the broker's complete
// open-order inventory; without that inventory the cap applies too, so two
// exits of one line cannot both pass and together flip it.
//
// Protection is left out of the book: the
// book's net delta is measured without the hedge-listed long puts
// (mandatebook.HedgePut, the lines the mandate's loss measure leaves out too),
// unless the order sells one of them, which is judged against the whole
// book as before. Index puts sized for the book made it lean short as soon
// as the first calls were sold, and from then every sale of a long call
// raised the whole book's absolute delta and kept the cap: forced cuts went
// five contracts an order and a budget cut sized to the money cap was
// refused at send. The underlying's own test is unchanged and still counts
// its puts. What bounds it: the puts are bought, so the short lean they
// leave can lose no more than their premium, which the premium budget
// counts; a sale of protection itself, and any exit in a book short for
// another reason, keeps today's test.
//
// Every other gate stays as it is: freeze, account and route pins, previews
// and WhatIf, the sell-as-short re-read, origin gating, owner approval, the
// drawdown brake, sell-only and the governor. The protective stock exit
// (protective_exit.go) and the sweep bill (cash_sweep_orders.go) keep their
// own exemptions beside this one: the protective exit also passes the short
// re-read and reads only the open-order inventory, not deltas, so it is not
// a special case of this rule.
//
// What still bounds cost and risk once a delta-reducing exit passes the caps:
// the order can only shrink a line the book already carries, and with every
// other working order in its direction it stays within that line, so its
// worst case is the whole line sent as one order instead of several. The
// preview prices it from a live quote inside the strategy's limit (LMT,
// bounded limit or trail limit; nothing goes out at market), the broker
// WhatIf must accept it, the exact position, this measurement and the
// inventory are read again at admission, and the wire guard re-checks the
// position. Who decides to send it is unchanged by this rule: a hand order,
// a proposal submit and a single reduce are approved per order (device
// confirmation or the human CLI); a portfolio reduce sweep is approved as one
// basket of up to 25 orders; a queued authorisation was signed per order by
// the owner ahead of time; a bucket listed in the protection policy's
// [authority] pre_authorised (trailing_stop, option_loss_exit,
// option_profit_trail, budget_reduction, mandate_reduction) is sent by the daemon after a notice
// and the veto window with no per-order approval, and such a bucket's option exit
// passes the caps in one order, unattended, when it meets every exit
// condition above; the protective stop guard only shrinks or cancels
// Canary's own stock stops. What remains is the price impact of one large
// exit against its limit, bounded by the line, both deltas, the cover rule,
// a limit inside its bounds and, unattended, the veto window; the owner
// accepts it by approving a preview that shows the whole quantity or, for a
// pre-authorised bucket, by listing the bucket.

// shrinksPosition reports whether after is on the same side as before, or
// flat, and smaller in magnitude: a close or a reduction, never an open, an
// increase or a flip.
func shrinksPosition(before, after float64) bool {
	if math.IsNaN(before) || math.IsInf(before, 0) || math.IsNaN(after) || math.IsInf(after, 0) || before == 0 {
		return false
	}
	return before*after >= 0 && math.Abs(after) < math.Abs(before)
}

// deltaReductionCandidate is the shape test that needs no measurement: a
// stock, ETF or option order, or a guaranteed strategy combo of options,
// whose every leg closes or shrinks a held position and none opens, adds or
// flips. Bills, bonds and conversions carry no equity delta and never
// qualify.
func deltaReductionCandidate(draft rpc.OrderDraft, position rpc.OrderPositionImpact) bool {
	if draft.Quantity <= 0 {
		return false
	}
	if group := draft.StrategyGroup; group != nil {
		if !group.GuaranteedCombo || len(group.Legs) < 2 || group.Units <= 0 || group.UnitsAfter < 0 || group.UnitsAfter != group.UnitsBefore-group.Units {
			return false
		}
		for _, leg := range group.Legs {
			if !strings.EqualFold(leg.Contract.SecType, "OPT") || leg.Contract.ConID <= 0 || !shrinksPosition(leg.Before, leg.After) {
				return false
			}
		}
		return true
	}
	if draft.Contract.ConID <= 0 || (!bookdelta.IsStockType(draft.Contract.SecType) && !strings.EqualFold(draft.Contract.SecType, "OPT")) {
		return false
	}
	return isRiskReducing(position.Effect) && shrinksPosition(position.Before, position.After)
}

// deltaReductionChanges lists the quantity changes a candidate order makes:
// its one contract, or every leg of a strategy combo.
func deltaReductionChanges(draft rpc.OrderDraft, position rpc.OrderPositionImpact) []bookdelta.Change {
	if group := draft.StrategyGroup; group != nil {
		out := make([]bookdelta.Change, 0, len(group.Legs))
		for _, leg := range group.Legs {
			out = append(out, bookdelta.Change{ConID: leg.Contract.ConID, Contract: leg.Contract, Action: leg.Action, Before: leg.Before, After: leg.After})
		}
		return out
	}
	return []bookdelta.Change{{ConID: draft.Contract.ConID, Contract: draft.Contract, Action: draft.Action, Before: position.Before, After: position.After}}
}

// deltaReductionCapsBind reports whether the notional cap or the option
// contract cap would refuse the order, so a measurement is worth reading.
func deltaReductionCapsBind(limits risk.OrderLimitsInForce, draft rpc.OrderDraft, notional orderNotionalAuthority) bool {
	if !limits.Complete {
		return false
	}
	if notional.BaseNotional > limits.CapBase {
		return true
	}
	if strings.EqualFold(draft.Contract.SecType, "OPT") && draft.Quantity > limits.MaxOptionContracts {
		return true
	}
	if group := draft.StrategyGroup; group != nil {
		for _, leg := range group.Legs {
			if leg.Quantity > limits.MaxOptionContracts {
				return true
			}
		}
	}
	return false
}

// deltaReductionLegDesc names a held row in a refusal, an option leg as the
// Rulebook describes it (bookdelta.OptionDesc).
func deltaReductionLegDesc(row rpc.PositionView, isOption bool) string {
	if !isOption {
		return "the " + strings.ToUpper(strings.TrimSpace(row.Symbol)) + " stock line"
	}
	return "the " + bookdelta.OptionDesc(row) + " option line"
}

// measureDeltaReduction measures a candidate order's underlying and the whole
// book from one positions read: every held equity and option leg, in base
// currency, with the deltas the daemon's risk verdicts use, in one pass.
// A held index future counts in the book at its contract value. Any line
// that cannot be measured leaves the evidence not current, saying which
// line. The book leaves pol's protection puts out unless the order sells one
// (the rule above).
func measureDeltaReduction(pos *rpc.PositionsResult, scope stateio.BrokerScope, draft rpc.OrderDraft, pol risk.RulebookPolicy) bookdelta.Evidence {
	underlying := strings.ToUpper(strings.TrimSpace(draft.Contract.Symbol))
	ev := bookdelta.Evidence{Underlying: underlying, Legs: map[int]bookdelta.Leg{}, Cover: bookdelta.Coverage{Shares: map[int]float64{}}}
	changes := deltaReductionChanges(draft, rpc.OrderPositionImpact{})
	switch {
	case underlying == "" || len(changes) == 0 || changes[0].ConID <= 0:
		ev.Reason = "the order names no held position"
		return ev
	case pos == nil || !stateio.AccountDataCurrent(pos.Authority):
		ev.Reason = "Canary has no current positions; preview again"
		return ev
	case !strings.EqualFold(strings.TrimSpace(pos.Authority.Scope.AccountID), strings.TrimSpace(scope.Account)) ||
		!strings.EqualFold(strings.TrimSpace(pos.Authority.Scope.AccountMode), strings.TrimSpace(scope.Mode)):
		ev.Reason = "the positions Canary read are not this account's; preview again"
		return ev
	case pos.Portfolio == nil || normCcy(pos.Portfolio.BaseCurrency) == "":
		ev.Reason = "the account base currency is unknown"
		return ev
	}
	ev.BaseCurrency = normCcy(pos.Portfolio.BaseCurrency)
	wanted := make(map[int]struct{}, len(changes))
	for _, change := range changes {
		wanted[change.ConID] = struct{}{}
	}
	sellsProtection := slices.ContainsFunc(pos.Options, func(row rpc.PositionView) bool {
		_, want := wanted[row.ConID]
		return want && mandatebook.HedgePut(pol, row)
	})
	visit := func(row rpc.PositionView, isOption bool) string {
		if row.Quantity == 0 {
			return ""
		}
		base, why := bookdelta.LegBase(row, isOption, ev.BaseCurrency)
		if why != "" {
			return deltaReductionLegDesc(row, isOption) + " " + why
		}
		if isOption && !sellsProtection && mandatebook.HedgePut(pol, row) {
			ev.ProtectionLeftOut += base
		} else {
			ev.BookBefore += base
		}
		if !strings.EqualFold(strings.TrimSpace(row.Symbol), underlying) {
			return ""
		}
		ev.NetBefore += base
		if isOption {
			ev.Cover.Options = append(ev.Cover.Options, bookdelta.CoverLeg{ConID: row.ConID, Right: strings.ToUpper(strings.TrimSpace(row.Right)), Expiry: row.Expiry, Quantity: row.Quantity, Multiplier: float64(bookdelta.OptionMultiplier(row))})
		} else {
			ev.Cover.Shares[row.ConID] += row.Quantity
		}
		if _, want := wanted[row.ConID]; want {
			if _, dup := ev.Legs[row.ConID]; dup {
				return deltaReductionLegDesc(row, isOption) + " appears twice in the positions"
			}
			ev.Legs[row.ConID] = bookdelta.Leg{Quantity: row.Quantity, UnitBase: base / row.Quantity}
		}
		return ""
	}
	for _, row := range pos.Stocks {
		if ibkrlib.IsBillOrBond(row.SecType) || strings.EqualFold(strings.TrimSpace(row.SecType), "CASH") {
			continue // bills, bonds and conversions carry no equity delta
		}
		if !rpc.PositionQuotesAsStock(row) {
			if row.Quantity == 0 {
				continue
			}
			if base, why, ok := bookdelta.IndexFutureBase(row, ev.BaseCurrency); ok && !strings.EqualFold(strings.TrimSpace(row.Symbol), underlying) {
				if why != "" {
					ev.Reason = why
					return ev
				}
				ev.BookBefore += base
				continue
			}
			// Any other future, an index, CFD, fund or warrant row carries
			// delta the daemon does not measure: it keeps the cap and is named.
			ev.Reason = fmt.Sprintf("the %s %s line is not a stock, ETF or option, so Canary has no delta for it",
				strings.ToUpper(strings.TrimSpace(row.Symbol)), strings.ToUpper(strings.TrimSpace(row.SecType)))
			return ev
		}
		if why := visit(row, false); why != "" {
			ev.Reason = why
			return ev
		}
	}
	for _, row := range pos.Options {
		if why := visit(row, true); why != "" {
			ev.Reason = why
			return ev
		}
	}
	for _, change := range changes {
		if _, ok := ev.Legs[change.ConID]; !ok {
			ev.Reason = bookdelta.ContractDesc(change.Contract) + " is not a held position; preview again"
			return ev
		}
	}
	ev.Current = true
	return ev
}

// workingCoverChanges is the underlying's lines as they would stand if every
// other working order that takes cover away filled: a sale out of a long
// line, a buy-back of short shares. No working order that adds cover is
// credited. working reports whether any such order counts; ok is false when
// the open orders cannot be read or a working order's quantity cannot be
// told.
func workingCoverChanges(c bookdelta.Coverage, underlying string, inv protectiveExitInventory) (changes []bookdelta.Change, working, ok bool) {
	if !inv.Current || inv.competing == nil {
		return nil, false, false
	}
	add := func(contract rpc.ContractParams, quantity float64, option bool) bool {
		action := rpc.OrderActionSell
		if quantity < 0 {
			if option {
				return true
			}
			action = rpc.OrderActionBuy
		}
		other := inv.competing(contract, action)
		if math.IsNaN(other) || math.IsInf(other, 0) || other < 0 {
			return false
		}
		if other == 0 {
			return true
		}
		after := quantity - other
		if quantity < 0 {
			after = quantity + other
		}
		if (quantity > 0) != (after > 0) {
			after = 0
		}
		working = true
		changes = append(changes, bookdelta.Change{ConID: contract.ConID, Contract: contract, Action: action, Before: quantity, After: after})
		return true
	}
	for conID, quantity := range c.Shares {
		if quantity != 0 && !add(rpc.ContractParams{ConID: conID, Symbol: underlying, SecType: "STK"}, quantity, false) {
			return nil, false, false
		}
	}
	for _, leg := range c.Options {
		if leg.Quantity != 0 && !add(rpc.ContractParams{ConID: leg.ConID, Symbol: underlying, SecType: "OPT"}, leg.Quantity, true) {
			return nil, false, false
		}
	}
	return changes, working, true
}

// competingExitClause words the refusal when the other working orders in
// the order's direction and this order together exceed the held line:
// "another working order already sells 700 of the 1,000 SYNB shares you
// hold; with this one, more would be sold than you hold. Cancel it first".
// Counts carry thousands separators like the money beside them, and the
// clause never contains "); ", which Desk reads as a sentence break.
func competingExitClause(change bookdelta.Change, other float64) string {
	present, past := "sells", "sold"
	if strings.EqualFold(strings.TrimSpace(change.Action), rpc.OrderActionBuy) {
		present, past = "buys back", "bought back"
	}
	hold := "hold"
	if change.Before < 0 {
		hold = "are short"
	}
	unit := "shares"
	if strings.EqualFold(change.Contract.SecType, "OPT") {
		unit = "contracts"
	}
	line := strings.TrimPrefix(bookdelta.ContractDesc(change.Contract), "the ")
	line = strings.TrimSuffix(strings.TrimSuffix(line, " stock"), " option")
	return fmt.Sprintf("another working order already %s %s of the %s %s %s you %s; with this one, more would be %s than you %s. Cancel it first",
		present, risk.FormatOrderMoney(other, ""), risk.FormatOrderMoney(math.Abs(change.Before), ""), line, unit, hold, past, hold)
}

// deltaReducingExit decides the exemption for one order from its evidence
// and the open-order inventory: whether the order passes the notional and
// option-contract caps and, for a close or reduction that does not, the
// reason the refusal carries. An order that is no close or reduction never
// qualifies and carries no reason.
func deltaReducingExit(draft rpc.OrderDraft, position rpc.OrderPositionImpact, ev bookdelta.Evidence, inv protectiveExitInventory) (bool, string) {
	if !deltaReductionCandidate(draft, position) {
		if bondSaleCandidate(draft, position) {
			// A bill or bond sale keeps the cap: it carries no equity delta,
			// so there is nothing for this rule to measure (the sweep bill
			// exemption, cash_sweep_orders.go, is the one that can apply).
			return false, "; a bill or bond carries no equity delta, so the exemption for delta-reducing exits cannot apply"
		}
		return false, ""
	}
	if ev.Unread {
		return false, "; the order cap did not apply when you previewed this order; preview it again"
	}
	name := strings.ToUpper(strings.TrimSpace(draft.Contract.Symbol))
	if !ev.Current || !strings.EqualFold(ev.Underlying, name) || ev.Legs == nil {
		why := strings.TrimSpace(ev.Reason)
		if why == "" {
			why = "no current measurement"
		}
		return false, fmt.Sprintf("; a close or reduction passes the cap when it lowers the absolute delta of %s and of the whole book, but that delta cannot be measured (%s)", name, why)
	}
	changes := deltaReductionChanges(draft, position)
	// Another working order on the name may sell the cover this order
	// leaves standing; unreadable open orders are refused just below.
	// (An inventory not built from a broker snapshot carries only the
	// order's own line; protectiveExitInventoryFromSnapshot always sets
	// the lookup.)
	working, _, told := workingCoverChanges(ev.Cover, name, inv)
	if inv.Current && inv.competing != nil && !told {
		return false, "; Canary cannot determine how much another working order would trade on " + name + ", so it cannot rule out a short option left uncovered; the cap still applies"
	}
	if ok, why := ev.Judge(name, changes, working); !ok {
		return false, why
	}
	// Two exits of one line, each judged against the same position, would
	// together flip it: this order and every other working order in its
	// direction must stay within the held line.
	if !inv.Current {
		return false, "; Canary cannot read the broker's open orders right now, so it cannot rule out another exit of this line; preview again"
	}
	for _, change := range changes {
		other := inv.otherWorkingSameSide(change.ConID)
		qty := math.Abs(change.After - change.Before)
		if math.IsNaN(other) || math.IsInf(other, 0) || other < 0 {
			return false, "; Canary cannot determine how much another working order would trade on this line, so it cannot rule out an exit beyond the held quantity; the cap still applies"
		}
		if other+qty > math.Abs(change.Before)+1e-9 {
			return false, "; " + competingExitClause(change, other)
		}
	}
	return true, ""
}

// captureDeltaReductionEvidence reads the positions for a close or reduction
// the caps would otherwise refuse and measures its underlying and the book.
// Any other order reads nothing: a non-candidate gets the zero value, a
// candidate the caps admit an Unread value, and neither exempts. A read that
// fails leaves the evidence not current: the cap applies. Preview and
// admission each read; the wire guard reuses the admission reading with the
// re-read position and issues no broker request.
func (s *Server) captureDeltaReductionEvidence(ctx context.Context, status rpc.TradingStatus, draft rpc.OrderDraft, position rpc.OrderPositionImpact, limits risk.OrderLimitsInForce, notional orderNotionalAuthority) bookdelta.Evidence {
	if s == nil || ctx == nil || !deltaReductionCandidate(draft, position) {
		return bookdelta.Evidence{}
	}
	underlying := strings.ToUpper(strings.TrimSpace(draft.Contract.Symbol))
	if !deltaReductionCapsBind(limits, draft, notional) {
		return bookdelta.Evidence{Unread: true, Underlying: underlying}
	}
	readCtx, cancel := requestCtx(ctx, rpc.MethodPositionsList)
	defer cancel()
	var pos *rpc.PositionsResult
	var err error
	if s.testSeams.orderDeltaPositionsForTest != nil {
		pos, err = s.testSeams.orderDeltaPositionsForTest(readCtx)
	} else {
		pos, err = s.handlePositionsList(readCtx, &rpc.Request{})
	}
	if err != nil {
		return bookdelta.Evidence{Underlying: underlying, Reason: "Canary cannot read the positions right now; preview again"}
	}
	return measureDeltaReduction(pos, stateio.RecordScope(status.Broker, status.Account, status.Mode), draft, s.rulebookPolicy())
}

// deltaExitPlan answers the order gate's own question for a planner that
// sizes exits ahead of the send: would this sale or buy-back pass the
// option-contract cap as a delta-reducing exit, once the orders the cycle
// has already sized are filled? The forced reduction sizes by it, so a row
// is never larger than the gate admits (a cut sized past the cap is refused
// at every send) and never held to the contract cap where
// the gate would lift it. A nil plan, positions that are not current and
// any line without a delta admit nothing, and the contract cap then holds.
type deltaExitPlan struct {
	pos *rpc.PositionsResult
	pol risk.RulebookPolicy
	// sold is the base dollar delta the cycle's earlier orders take off
	// each underlying, signed as the change.
	sold map[string]float64
	// soldProtection is the part of sold that sales of hedge-listed long
	// puts take off the book. A row that sells no protection is judged
	// against the book without those puts, so their sale is no part of it.
	soldProtection float64
}

// measure is the gate's evidence and quantity change for an exit of qty of
// row, with the cycle's earlier orders applied.
func (x *deltaExitPlan) measure(row rpc.PositionView, action string, qty int) (bookdelta.Evidence, []bookdelta.Change, bool) {
	if x == nil || x.pos == nil || x.pos.Authority == nil || qty <= 0 {
		return bookdelta.Evidence{}, nil, false
	}
	after := row.Quantity - float64(qty)
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		after = row.Quantity + float64(qty)
	}
	draft := rpc.OrderDraft{Action: action, Quantity: qty,
		Contract: rpc.ContractParams{ConID: row.ConID, Symbol: row.Symbol, SecType: positionWireSecType(row.SecType)}}
	position := rpc.OrderPositionImpact{Before: row.Quantity, After: after, Effect: classifyPositionEffect(row.Quantity, after)}
	if !deltaReductionCandidate(draft, position) {
		return bookdelta.Evidence{}, nil, false
	}
	scope := x.pos.Authority.Scope
	ev := measureDeltaReduction(x.pos, stateio.BrokerScope{Account: scope.AccountID, Mode: scope.AccountMode}, draft, x.pol)
	if !ev.Current {
		return ev, nil, false
	}
	for underlying, change := range x.sold {
		ev.BookBefore += change
		if strings.EqualFold(underlying, ev.Underlying) {
			ev.NetBefore += change
		}
	}
	if !mandatebook.HedgePut(x.pol, row) {
		ev.BookBefore -= x.soldProtection
	}
	return ev, deltaReductionChanges(draft, position), true
}

// admits reports whether the gate's delta test passes an exit of qty of row.
func (x *deltaExitPlan) admits(row rpc.PositionView, action string, qty int) bool {
	ev, changes, ok := x.measure(row, action, qty)
	if !ok {
		return false
	}
	ok, _ = ev.Judge(ev.Underlying, changes, nil)
	return ok
}

// record notes an order the cycle sends, so the next row is judged against
// the book as this one leaves it.
func (x *deltaExitPlan) record(row rpc.PositionView, action string, qty int) {
	ev, changes, ok := x.measure(row, action, qty)
	if !ok {
		return
	}
	if after, failed := ev.NetAfter(changes); failed == nil {
		if x.sold == nil {
			x.sold = map[string]float64{}
		}
		x.sold[ev.Underlying] += after - ev.NetBefore
		if mandatebook.HedgePut(x.pol, row) {
			x.soldProtection += after - ev.NetBefore
		}
	}
}
