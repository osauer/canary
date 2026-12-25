// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"cmp"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// Covered reports a combination whose every sold contract is
// capped by a bought contract of the same order, by the Rulebook's spread
// rule (risk.PremiumAtRiskLegs): the same kind, expiry day, contract size
// and trading class (two classes of one index settle on different prices),
// the sold strike further out of the money, each bought contract
// capping one sold contract. Such a combination can lose the premium paid
// and no more, and once held its premium at risk is counted at the same net.
// A calendar, a ratio's extra sold contract and a sold leg nearer the money
// are not covered: the rule may refuse a bounded shape (a butterfly's second
// sold contract), never pass an unbounded one.
func Covered(g *rpc.StrategyOrderDraft) bool {
	if g == nil || len(g.Legs) < 2 {
		return false
	}
	// room is what each bought leg can still cap, per unit of the strategy.
	room := make([]int, len(g.Legs))
	bought := false
	for i, leg := range g.Legs {
		right := strings.ToUpper(strings.TrimSpace(leg.Contract.Right))
		if !strings.EqualFold(leg.Contract.SecType, "OPT") || (right != "P" && right != "C") || leg.Contract.Strike <= 0 || strings.TrimSpace(leg.Contract.Expiry) == "" || leg.Ratio == 0 {
			return false
		}
		if leg.Ratio > 0 {
			room[i], bought = leg.Ratio, true
		}
	}
	if !bought {
		return false
	}
	// The sold legs nearest the money are the hardest to cap, so they choose
	// first; any bought leg that caps one of them caps every sold leg
	// further out.
	sold := make([]int, 0, len(g.Legs))
	for i, leg := range g.Legs {
		if leg.Ratio < 0 {
			sold = append(sold, i)
		}
	}
	slices.SortFunc(sold, func(a, b int) int {
		la, lb := g.Legs[a].Contract, g.Legs[b].Contract
		if c := cmp.Compare(strings.ToUpper(la.Right), strings.ToUpper(lb.Right)); c != 0 {
			return c
		}
		if strings.EqualFold(la.Right, "P") {
			return cmp.Compare(lb.Strike, la.Strike)
		}
		return cmp.Compare(la.Strike, lb.Strike)
	})
	for _, j := range sold {
		s := g.Legs[j].Contract
		need := -g.Legs[j].Ratio
		for i, leg := range g.Legs {
			if need == 0 {
				break
			}
			l := leg.Contract
			if room[i] <= 0 || !strings.EqualFold(l.Right, s.Right) || strings.TrimSpace(l.Expiry) != strings.TrimSpace(s.Expiry) || orderbook.ContractMultiplier(l) != orderbook.ContractMultiplier(s) ||
				!strings.EqualFold(strings.TrimSpace(l.TradingClass), strings.TrimSpace(s.TradingClass)) {
				continue
			}
			if strings.EqualFold(s.Right, "P") && !(s.Strike < l.Strike) || strings.EqualFold(s.Right, "C") && !(s.Strike > l.Strike) {
				continue
			}
			take := min(room[i], need)
			room[i] -= take
			need -= take
		}
		if need > 0 {
			return false
		}
	}
	return true
}

// StrategyLegs prices a strategy add as legs of the kept book,
// every leg at the held contract's terms and volatility, so the book is
// measured once with the whole order. A covered add's bought contracts
// share the net premium at the limit as the loss they add; any other add's
// bought contracts keep the held line's value per contract. why names the
// first leg the book cannot price.
func StrategyLegs(g *rpc.StrategyOrderDraft, currency string, netPremium float64, in *mandate.Input) (legs []mandate.Leg, why string) {
	if g == nil {
		return nil, "the order is no strategy add"
	}
	covered := Covered(g)
	boughtContracts := 0.0
	for _, leg := range g.Legs {
		if leg.Ratio > 0 {
			boughtContracts += float64(leg.Quantity)
		}
	}
	netBase := 0.0
	if covered {
		fx := 1.0
		if ccy := wording.Code(currency); ccy != "" && ccy != wording.Code(in.BaseCurrency) {
			fx = in.FXNow[ccy]
			if !(fx > 0) {
				return nil, "no " + in.BaseCurrency + "/" + ccy + " exchange rate for its premium"
			}
		}
		netBase = netPremium * fx
	}
	for _, leg := range g.Legs {
		id := ContractLegID(leg.Contract.ConID)
		var held *mandate.Leg
		for i := range in.Legs {
			if in.Legs[i].ID == id && in.Legs[i].Kind == mandate.KindOption {
				held = &in.Legs[i]
			}
		}
		var add mandate.Leg
		switch {
		case held != nil && held.IV != nil && held.Quantity != 0:
			add = *held
		case g.Operation == rpc.StrategyOperationOpen && leg.Mark > 0:
			// A leg the book does not hold yet is priced as a single option
			// order is, at the volatility its preview midpoint implies.
			priced, ok := OrderLeg(rpc.OrderDraft{Action: leg.Action, Contract: leg.Contract, Quantity: leg.Quantity, LimitPrice: leg.Mark}, in)
			if !ok {
				return nil, "no volatility can be implied for " + bookdelta.ContractDesc(leg.Contract)
			}
			add = priced
		default:
			return nil, "the book carries no volatility for " + bookdelta.ContractDesc(leg.Contract)
		}
		add.Quantity = float64(leg.Quantity)
		if leg.Ratio < 0 {
			add.Quantity = -add.Quantity
		}
		add.LossUnknown = ""
		if covered && leg.Ratio > 0 && boughtContracts > 0 {
			add.LossPerUnitBase = netBase / boughtContracts
		}
		legs = append(legs, add)
	}
	return legs, ""
}

// BoughtPremiumBase is the premium the bought contracts of an add
// put at risk, in base currency: each at the held contract's value today,
// the figure the kept book carries per contract. The premium limits read it
// for an add that is not covered, whose net limit bounds nothing. why names
// the first bought leg the book cannot value; such an order is refused, never
// passed unmeasured.
func BoughtPremiumBase(g *rpc.StrategyOrderDraft, in *mandate.Input) (premium float64, why string) {
	if g == nil || in == nil {
		return 0, "the book carries no value for its legs"
	}
	for _, leg := range g.Legs {
		if leg.Ratio <= 0 {
			continue
		}
		id, value := ContractLegID(leg.Contract.ConID), 0.0
		for i := range in.Legs {
			if in.Legs[i].ID == id && in.Legs[i].Kind == mandate.KindOption && in.Legs[i].Quantity > 0 {
				value = in.Legs[i].LossPerUnitBase
			}
		}
		if !positiveFinite(value) || leg.Quantity <= 0 {
			return 0, "the book carries no value for " + bookdelta.ContractDesc(leg.Contract)
		}
		premium += float64(leg.Quantity) * value
	}
	return premium, ""
}
