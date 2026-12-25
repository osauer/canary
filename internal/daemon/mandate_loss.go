// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The loss measure's inputs: every bought option counts at today's value, what
// it can still lose; a share line counts at the cash loss to its stop while
// a stop or trail works for it at the broker, and is named as unstopped
// otherwise. A hedge-listed long put is protection: its value is named
// beside the measure and stays out of it (mandateMarkProtection). The
// evaluator sums the figures per leg (mandate.Leg.LossPerUnitBase) and
// judges them against the loss room; nothing here reads the broker on the
// order path.
//
// An option used to count at the higher of the price paid and its value,
// protection included. The loss already taken then counted twice,
// once in the drawdown that shrank the room and again in the measure, and
// the puts' premium alone could exceed the room, so the forced reduction
// sold every call well before the maximum loss. The Rulebook's premium
// budget and the option buy gates keep the price-paid figure
// (risk.PremiumAtRiskLeg): a loss frees no room to buy.

// mandateArmedStop is one working stop or trail on a share line as the
// open-order inventory shows it: the price it triggers at, in the line's
// currency, and the shares it covers.
type mandateArmedStop struct {
	StopPrice float64
	Quantity  float64
}

// mandateOptionPremiumInput maps an option row to the rulebook's leg for
// the premium at risk, as ruledata.Names does: the base value, substituted
// (and so unmeasurable) without an exchange rate, and the price paid, which
// IBKR reports multiplier-inclusive per contract.
func mandateOptionPremiumInput(row rpc.PositionView, base string) risk.LegInput {
	leg := risk.LegInput{Quantity: row.Quantity}
	if row.MarketValueBase != nil {
		leg.MarketValueBase = *row.MarketValueBase
	} else {
		leg.MarketValueBase = row.MarketValue
		leg.MarketValueBaseSource = risk.MarketValueBaseSourceSubstituted
	}
	var fx *float64
	if rate, ok := bookdelta.BaseRate(row, base); ok {
		fx = &rate
	} else if row.MarketValueBase != nil && row.MarketValue != 0 {
		fx = new(*row.MarketValueBase / row.MarketValue)
	}
	if fx != nil && row.AvgCost > 0 {
		leg.CostBasisBase = new(row.AvgCost * math.Abs(row.Quantity) * *fx)
	}
	return leg
}

// mandateOptionLoss fills a bought option's loss per contract from its row:
// its value today. A short leg carries none. A row without a value counts at
// the price paid, since a worthless line and an unmarked one read alike. An
// unmeasurable figure is named on the leg and makes the verdict unknown:
// nothing passes unmeasured.
func mandateOptionLoss(leg *mandate.Leg, row rpc.PositionView, base string) {
	if row.Quantity <= 0 {
		return
	}
	in := mandateOptionPremiumInput(row, base)
	loss, _, ok, why := risk.PremiumAtRiskLeg(in)
	if !ok {
		leg.LossUnknown = why
		return
	}
	if value := math.Abs(in.MarketValueBase); value > 0 {
		loss = value
	}
	leg.LossPerUnitBase = loss / row.Quantity
}

// mandateNetSpreadLosses counts every bought option a sold option of the
// same underlying caps (risk.SpreadPairs, the pairing the premium at risk
// reads) at what the pair can still lose: the bought leg's value less the
// sold leg's, never below nothing, for the contracts paired; its unpaired
// contracts keep their own figure. A held debit vertical then counts at its
// net value, so the measure after an open's fill is what the open was
// admitted at (strategy_add.go), not the bought leg's whole value. The sold
// leg's figure stays zero and a sold leg nothing caps offsets nothing: the
// measure may overstate, never understate.
func mandateNetSpreadLosses(legs []mandate.Leg, rows []rpc.PositionView, base string) {
	byID := make(map[string]int, len(legs))
	for i, l := range legs {
		byID[l.ID] = i
	}
	ny := marketcal.NewYork()
	byName := map[string][]int{}
	inputs := make([]risk.LegInput, len(rows))
	for i, row := range rows {
		in := mandateOptionPremiumInput(row, base)
		in.Right, in.Strike, in.Multiplier = strings.ToUpper(strings.TrimSpace(row.Right)), row.Strike, float64(bookdelta.OptionMultiplier(row))
		in.TradingClass = strings.TrimSpace(row.TradingClass)
		if expiry, err := time.ParseInLocation("20060102", strings.TrimSpace(row.Expiry), ny); err == nil {
			in.Expiry = expiry
		}
		inputs[i] = in
		byName[normSym(row.Symbol)] = append(byName[normSym(row.Symbol)], i)
	}
	for _, idx := range byName {
		if len(idx) < 2 {
			continue
		}
		name := make([]risk.LegInput, len(idx))
		for k, i := range idx {
			name[k] = inputs[i]
		}
		paired, covered := map[int]float64{}, map[int]float64{}
		for _, p := range risk.SpreadPairs(name) {
			long, sold := name[p.Long], name[p.Sold]
			var value float64
			if math.Abs(long.MarketValueBase) > 0 {
				value = math.Abs(long.MarketValueBase)*p.Contracts/long.Quantity - math.Abs(sold.MarketValueBase)*p.Contracts/-sold.Quantity
			} else if long.CostBasisBase != nil && *long.CostBasisBase > 0 {
				// An unmarked long leg falls back to net cost basis so a debit
				// spread cannot disappear from the loss measure as zero.
				longCost := *long.CostBasisBase * p.Contracts / long.Quantity
				soldCredit := 0.0
				if sold.CostBasisBase != nil && *sold.CostBasisBase > 0 {
					soldCredit = *sold.CostBasisBase * p.Contracts / -sold.Quantity
				} else if math.Abs(sold.MarketValueBase) > 0 {
					soldCredit = math.Abs(sold.MarketValueBase) * p.Contracts / -sold.Quantity
				}
				value = longCost - soldCredit
			}
			paired[p.Long] += math.Max(value, 0)
			covered[p.Long] += p.Contracts
		}
		for k, c := range covered {
			li, ok := byID[mandateLegID(rows[idx[k]])]
			if !ok || legs[li].LossUnknown != "" || !(legs[li].Quantity > 0) {
				continue
			}
			l := &legs[li]
			l.LossPerUnitBase = (paired[k] + (l.Quantity-c)*l.LossPerUnitBase) / l.Quantity
		}
	}
}

// mandateMarkProtection marks every hedge-listed long put as protection, the
// puts the forced reduction never sells (mandateHedgePut): the loss measure
// names their value beside it and leaves it out.
func mandateMarkProtection(legs []mandate.Leg, pol risk.RulebookPolicy) {
	for i := range legs {
		l := &legs[i]
		l.Protection = l.Kind == mandate.KindOption && l.Quantity > 0 && l.Right == "P" && pol.IsHedgeSymbol(l.Underlying)
	}
}

// mandateArmedStops reads the stops that bound the held share lines from
// the open-order inventory: every working STP, STP LMT, TRAIL or TRAIL LIMIT
// on the reducing side of a line, keyed by the leg's ID. It returns the
// reason instead when no complete current inventory exists for the scope;
// every share line then reads as unstopped (the measure counts nothing for
// it) and the verdict says so.
func (s *Server) mandateArmedStops(ctx context.Context, pos *rpc.PositionsResult, scope stateio.BrokerScope) (map[string][]mandateArmedStop, string) {
	if s == nil || ctx == nil || pos == nil {
		return nil, "the open orders cannot be read"
	}
	snapshot, inventoryScope, err := s.brokerOpenOrderInventory(ctx, false)
	switch {
	case err != nil:
		return nil, "the open orders cannot be read (" + openOrderInventoryFailure(err) + ")"
	case !sameBrokerScope(inventoryScope, scope):
		return nil, "the open orders belong to another account than the selected one"
	}
	// Attached children require the durable parent-fill/child-activation
	// proof used by protection coverage. An unavailable journal proves no
	// child active; standalone broker stops can still be measured.
	views, _ := s.loadOrderViewList()
	working := brokerWorkingOrders(snapshot, views, scope)
	// An OCA member on another contract, or a non-stop member, can remove
	// this line's protection too. Group the complete inventory before filtering.
	groups := map[string][]brokerWorkingOrder{}
	for _, candidate := range working {
		if group := strings.TrimSpace(candidate.Order.OcaGroup); group != "" {
			groups[group] = append(groups[group], candidate)
		}
	}
	out := map[string][]mandateArmedStop{}
	for _, row := range pos.Stocks {
		if row.Quantity == 0 || row.ConID <= 0 {
			continue
		}
		seen := map[string]bool{}
		for _, candidate := range working {
			var stop mandateArmedStop
			var ok bool
			if group := strings.TrimSpace(candidate.Order.OcaGroup); group != "" {
				if seen[group] {
					continue
				}
				seen[group] = true
				stop, ok = mandateOCAStop(groups[group], row)
			} else if candidate.Order.OcaType == 0 {
				stop, ok = mandateStopForPosition(candidate, row)
			}
			if ok {
				id := mandateLegID(row)
				out[id] = append(out[id], stop)
			}
		}
	}
	return out, ""
}

func mandateStopForPosition(candidate brokerWorkingOrder, row rpc.PositionView) (mandateArmedStop, bool) {
	order := candidate.Order
	if order.ConID != row.ConID || !mandateStopEffective(candidate) || !strings.EqualFold(order.Action, mandateAction(row)) || !mandateConditionalOrder(order.OrderType) {
		return mandateArmedStop{}, false
	}
	stop := mandateArmedStop{StopPrice: mandateStopPrice(order), Quantity: orderbook.BrokerOrderRemaining(order)}
	return stop, positiveFinite(stop.StopPrice) && positiveFinite(stop.Quantity)
}

// mandateOCAStop is the coverage the whole group can prove, not the sum of
// mutually exclusive orders. With block, whichever same-line stop fills can
// cancel or reduce its peers: only the smallest remaining quantity is common
// coverage, and the worst trigger bounds its measured loss. Partial fills do
// not grant the cancelled/reduced peers another full allocation of shares.
// Other contracts, non-stops, unconfirmed members or inconsistent types leave
// no provable stop coverage. Multiple non-blocking members can overfill and
// change the net position, so they cannot prove this line remains protected.
func mandateOCAStop(group []brokerWorkingOrder, row rpc.PositionView) (mandateArmedStop, bool) {
	if len(group) == 0 {
		return mandateArmedStop{}, false
	}
	typ := group[0].Order.OcaType
	if typ < ibkrlib.OcaTypeCancelWithBlock || typ > ibkrlib.OcaTypeReduceNonBlock || len(group) > 1 && typ == ibkrlib.OcaTypeReduceNonBlock {
		return mandateArmedStop{}, false
	}
	var combined mandateArmedStop
	for i, candidate := range group {
		stop, ok := mandateStopForPosition(candidate, row)
		if !ok || candidate.Order.OcaType != typ {
			return mandateArmedStop{}, false
		}
		if i == 0 {
			combined = stop
			continue
		}
		combined.Quantity = min(combined.Quantity, stop.Quantity)
		if row.Quantity > 0 {
			combined.StopPrice = min(combined.StopPrice, stop.StopPrice)
		} else {
			combined.StopPrice = max(combined.StopPrice, stop.StopPrice)
		}
	}
	return combined, true
}

// mandateStopEffective distinguishes executable protection from an order
// retained to block competing orders. A held child is not protection for an
// existing holding, even when its broker status reads PreSubmitted.
func mandateStopEffective(candidate brokerWorkingOrder) bool {
	order := candidate.Order
	if order.Deactivated != nil && *order.Deactivated || strings.TrimSpace(order.WhyHeld) != "" {
		return false
	}
	if order.Status != "Submitted" && order.Status != "PreSubmitted" {
		return false
	}
	view := candidate.Journal
	if order.ParentID != nil && *order.ParentID > 0 || view != nil && view.EntryLink != nil {
		return view != nil && view.EntryLink != nil && view.EntryState == "active" &&
			order.ParentID != nil && *order.ParentID == view.EntryLink.ParentID
	}
	return true
}

// mandateStopPrice is the price a working stop or trail triggers at: the
// trail's current stop price, or a stop's aux price. Zero when the broker
// reports none.
func mandateStopPrice(order ibkrlib.OrderLifecycleEvent) float64 {
	switch strings.ToUpper(strings.TrimSpace(order.OrderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		return order.TrailStopPrice
	}
	return order.AuxPrice
}

// mandateApplyStops sets each share leg's loss per share from the stops
// that cover it: a long line loses the mark less the stop per covered share,
// a short line the stop less the mark, in base currency, and a stop above
// the mark (a long line in profit) loses nothing. A line every stop covers
// is armed; one covered in part counts the covered shares, per covered
// share, and is named as unstopped for the rest. With no inventory (reason set) nothing is armed,
// and the note says why every line reads unstopped.
func mandateApplyStops(legs []mandate.Leg, pos *rpc.PositionsResult, base string, stops map[string][]mandateArmedStop, reason string) (out []mandate.Leg, note string) {
	rows := map[string]rpc.PositionView{}
	for _, row := range pos.Stocks {
		rows[mandateLegID(row)] = row
	}
	out = make([]mandate.Leg, 0, len(legs))
	for _, l := range legs {
		if l.Kind != mandate.KindStock || l.Quantity == 0 {
			out = append(out, l)
			continue
		}
		row, held := rows[l.ID]
		rate, rateOK := bookdelta.BaseRate(row, base)
		// A future's stop counts at contract value per point (its
		// multiplier); a share's at one.
		mult := math.Max(1, l.Multiplier)
		covered, loss := 0.0, 0.0
		for _, st := range stops[l.ID] {
			if !held || !rateOK || !(row.Mark > 0) {
				break
			}
			perShare := row.Mark - st.StopPrice
			if row.Quantity < 0 {
				perShare = st.StopPrice - row.Mark
			}
			q := math.Min(st.Quantity, math.Abs(l.Quantity)-covered)
			if q <= 0 {
				break
			}
			covered += q
			loss += math.Max(0, perShare) * mult * q * rate
		}
		l.StopArmed = covered >= math.Abs(l.Quantity)-1e-9
		switch {
		case l.StopArmed:
			l.LossPerUnitBase = loss / math.Abs(l.Quantity)
		case covered > 0:
			// The loss per covered share, on the covered shares only: a
			// cut sells the uncovered shares first and leaves the stop's
			// loss whole until it reaches them, as the line rebuilt after
			// the fill counts it.
			l.LossPerUnitBase, l.StoppedUnits = loss/covered, covered
		}
		if !l.StopArmed && covered > 0 {
			l.Symbol = fmt.Sprintf("%s (%s of %s shares stopped)", l.Symbol, formatShares(covered), formatShares(math.Abs(l.Quantity)))
		}
		out = append(out, l)
	}
	if reason != "" {
		note = "share stops unread: " + reason + "; every share line counts as unstopped"
	}
	return out, note
}

// formatShares prints a share count without decimals.
func formatShares(v float64) string {
	return fmt.Sprintf("%.0f", v)
}
