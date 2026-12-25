// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// The loss measure's inputs: every bought option counts at today's value, what
// it can still lose; a share line counts at the cash loss to its stop while
// a stop or trail works for it at the broker, and is named as unstopped
// otherwise. A hedge-listed long put is protection: its value is named
// beside the measure and stays out of it (MarkProtection). The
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

// ArmedStop is one working stop or trail on a share line as the
// open-order inventory shows it: the price it triggers at, in the line's
// currency, and the shares it covers.
type ArmedStop struct {
	StopPrice float64
	Quantity  float64
}

// PremiumInput maps an option row to the rulebook's leg for
// the premium at risk, as rulefacts.Names does: the base value, substituted
// (and so unmeasurable) without an exchange rate, and the price paid, which
// IBKR reports multiplier-inclusive per contract.
func PremiumInput(row rpc.PositionView, base string) risk.LegInput {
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

// optionLoss fills a bought option's loss per contract from its row:
// its value today. A short leg carries none. A row without a value counts at
// the price paid, since a worthless line and an unmarked one read alike. An
// unmeasurable figure is named on the leg and makes the verdict unknown:
// nothing passes unmeasured.
func optionLoss(leg *mandate.Leg, row rpc.PositionView, base string) {
	if row.Quantity <= 0 {
		return
	}
	in := PremiumInput(row, base)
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

// netSpreadLosses counts every bought option a sold option of the
// same underlying caps (risk.SpreadPairs, the pairing the premium at risk
// reads) at what the pair can still lose: the bought leg's value less the
// sold leg's, never below nothing, for the contracts paired; its unpaired
// contracts keep their own figure. A held debit vertical then counts at its
// net value, so the measure after an open's fill is what the open was
// admitted at (strategy_add.go), not the bought leg's whole value. The sold
// leg's figure stays zero and a sold leg nothing caps offsets nothing: the
// measure may overstate, never understate.
func netSpreadLosses(legs []mandate.Leg, rows []rpc.PositionView, base string) {
	byID := make(map[string]int, len(legs))
	for i, l := range legs {
		byID[l.ID] = i
	}
	ny := marketcal.NewYork()
	byName := map[string][]int{}
	inputs := make([]risk.LegInput, len(rows))
	for i, row := range rows {
		in := PremiumInput(row, base)
		in.Right, in.Strike, in.Multiplier = strings.ToUpper(strings.TrimSpace(row.Right)), row.Strike, float64(bookdelta.OptionMultiplier(row))
		in.TradingClass = strings.TrimSpace(row.TradingClass)
		if expiry, err := time.ParseInLocation("20060102", strings.TrimSpace(row.Expiry), ny); err == nil {
			in.Expiry = expiry
		}
		inputs[i] = in
		byName[wording.Code(row.Symbol)] = append(byName[wording.Code(row.Symbol)], i)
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
			li, ok := byID[LegID(rows[idx[k]])]
			if !ok || legs[li].LossUnknown != "" || !(legs[li].Quantity > 0) {
				continue
			}
			l := &legs[li]
			l.LossPerUnitBase = (paired[k] + (l.Quantity-c)*l.LossPerUnitBase) / l.Quantity
		}
	}
}

// MarkProtection marks every hedge-listed long put as protection, the
// puts the forced reduction never sells (HedgePut): the loss measure
// names their value beside it and leaves it out.
func MarkProtection(legs []mandate.Leg, pol risk.RulebookPolicy) {
	for i := range legs {
		l := &legs[i]
		l.Protection = l.Kind == mandate.KindOption && l.Quantity > 0 && l.Right == "P" && pol.IsHedgeSymbol(l.Underlying)
	}
}

// ApplyStops sets each share leg's loss per share from the stops
// that cover it: a long line loses the mark less the stop per covered share,
// a short line the stop less the mark, in base currency, and a stop above
// the mark (a long line in profit) loses nothing. A line every stop covers
// is armed; one covered in part counts the covered shares, per covered
// share, and is named as unstopped for the rest. With no inventory (reason set)
// nothing is armed, and the note says why every line reads unstopped.
func ApplyStops(legs []mandate.Leg, pos *rpc.PositionsResult, base string, stops map[string][]ArmedStop, reason string) (out []mandate.Leg, note string) {
	rows := map[string]rpc.PositionView{}
	for _, row := range pos.Stocks {
		rows[LegID(row)] = row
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
