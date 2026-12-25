// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"cmp"
	"math"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// GroupByUnderlying produces one PositionGroup per underlying symbol present
// in stock and option rows; other security types do not anchor an equity group.
func GroupByUnderlying(stocks, options []rpc.PositionView, baseCcy string, netLiquidationBase *float64) []rpc.PositionGroup {
	groups := map[string]*rpc.PositionGroup{}
	getOrInit := func(under string) *rpc.PositionGroup {
		g, ok := groups[under]
		if !ok {
			g = &rpc.PositionGroup{Underlying: under}
			groups[under] = g
		}
		return g
	}
	// A symbol can arrive as more than one equity row — a dual-listed share
	// held in two currencies is the reachable case. PositionGroup.Stock holds
	// one of them for display, so the group's own rows are tracked here and
	// handed to finalizeGroup whole: deriving the base-currency totals
	// from Stock alone counted one row while the raw totals below counted every
	// one, and the undercounted side is what feeds the concentration rule.
	stockRows := map[string][]rpc.PositionView{}
	for i := range stocks {
		s := stocks[i]
		if !rpc.PositionQuotesAsStock(s) {
			continue
		}
		under := strings.ToUpper(s.Symbol)
		g := getOrInit(under)
		stk := s
		g.Stock = &stk
		stockRows[under] = append(stockRows[under], s)
		g.GroupMarketValue += s.MarketValue
		g.GroupUnrealizedPnL += s.UnrealizedPnL
	}
	for i := range options {
		o := options[i]
		g := getOrInit(strings.ToUpper(o.Symbol))
		g.Options = append(g.Options, o)
		g.GroupMarketValue += o.MarketValue
		g.GroupUnrealizedPnL += o.UnrealizedPnL
	}
	out := make([]rpc.PositionGroup, 0, len(groups))
	for under, g := range groups {
		finalizeGroup(g, stockRows[under], baseCcy, netLiquidationBase)
		out = append(out, *g)
	}
	slices.SortStableFunc(out, func(a, b rpc.PositionGroup) int { return cmp.Compare(a.Underlying, b.Underlying) })
	return out
}

type convertedSum struct {
	sum     float64
	any     bool
	missing bool
}

func (s *convertedSum) add(value float64, row rpc.PositionView, baseCcy string) {
	rate, ok := bookdelta.BaseRate(row, baseCcy)
	if !ok {
		s.missing = true
		return
	}
	s.sum += value * rate
	s.any = true
}

func (s convertedSum) ptr() *float64 {
	if !s.any || s.missing {
		return nil
	}
	v := s.sum
	return &v
}

// finalizeGroup derives the group's base-currency totals and delta.
// stockRows is every equity row the group represents, not g.Stock: it
// aggregates all of them even though the display retains one representative.
func finalizeGroup(g *rpc.PositionGroup, stockRows []rpc.PositionView, baseCcy string, netLiquidationBase *float64) {
	if g == nil {
		return
	}
	baseCcy = wording.Code(baseCcy)
	var marketBase, unrealizedBase, dailyBase, dollarDeltaBase convertedSum
	var effectiveDelta, dollarDelta float64
	var haveEffectiveDelta, haveDollarDelta bool
	dollarCcy := ""
	dollarMixed := false

	visit := func(row rpc.PositionView, isOption bool) {
		marketBase.add(row.MarketValue, row, baseCcy)
		unrealizedBase.add(row.UnrealizedPnL, row, baseCcy)
		if row.DailyPnL != nil {
			dailyBase.add(*row.DailyPnL, row, baseCcy)
		}
		if isOption {
			if row.Delta != nil {
				effectiveDelta += *row.Delta * row.Quantity * float64(bookdelta.OptionMultiplier(row))
				haveEffectiveDelta = true
			}
		} else if row.Mark > 0 {
			effectiveDelta += row.Quantity
			haveEffectiveDelta = true
		}
		localDollarDelta, ok := bookdelta.DollarDelta(row, isOption)
		if !ok {
			return
		}
		dollarDelta += localDollarDelta
		haveDollarDelta = true
		dollarDeltaBase.add(localDollarDelta, row, baseCcy)
		ccy := wording.Code(row.Currency)
		if dollarCcy == "" {
			dollarCcy = ccy
		} else if ccy != dollarCcy {
			dollarMixed = true
		}
	}

	for _, row := range stockRows {
		visit(row, false)
	}
	for _, opt := range g.Options {
		visit(opt, true)
	}

	if v := marketBase.ptr(); v != nil {
		g.GroupMarketValueBase = v
		if netLiquidationBase != nil && *netLiquidationBase != 0 {
			pct := *v / *netLiquidationBase * 100
			g.GroupMarketValuePctNLV = &pct
		}
	}
	g.GroupUnrealizedPnLBase = unrealizedBase.ptr()
	g.GroupDailyPnLBase = dailyBase.ptr()
	if haveEffectiveDelta {
		v := effectiveDelta
		g.GroupEffectiveDelta = &v
	}
	if haveDollarDelta {
		v := dollarDelta
		g.GroupDollarDelta = &v
		if dollarMixed {
			g.GroupDollarDeltaCurrency = "MIX"
		} else {
			g.GroupDollarDeltaCurrency = dollarCcy
		}
		g.GroupDollarDeltaBase = dollarDeltaBase.ptr()
	}
}

// exposuresOf projects the groups the aggregator could value in
// the account base currency, and names the ones it could not. A group with no
// base market value is dropped rather than zeroed, so the names are the only
// evidence a consumer has that the returned rows are not the whole book.
func exposuresOf(groups []rpc.PositionGroup, baseCcy string) ([]rpc.UnderlyingExposure, []string) {
	baseCcy = wording.Code(baseCcy)
	out := make([]rpc.UnderlyingExposure, 0, len(groups))
	var unmeasured []string
	for _, g := range groups {
		if g.GroupMarketValueBase == nil {
			unmeasured = append(unmeasured, g.Underlying)
			continue
		}
		out = append(out, rpc.UnderlyingExposure{
			Underlying:        g.Underlying,
			MarketValueBase:   *g.GroupMarketValueBase,
			MarketValuePctNLV: g.GroupMarketValuePctNLV,
			EffectiveDelta:    g.GroupEffectiveDelta,
			DollarDeltaBase:   g.GroupDollarDeltaBase,
			UnrealizedPnLBase: g.GroupUnrealizedPnLBase,
			DailyPnLBase:      g.GroupDailyPnLBase,
			BaseCurrency:      baseCcy,
		})
	}
	slices.SortStableFunc(out, func(a, b rpc.UnderlyingExposure) int {
		if c := cmp.Compare(math.Abs(b.MarketValueBase), math.Abs(a.MarketValueBase)); c != 0 {
			return c
		}
		return cmp.Compare(a.Underlying, b.Underlying)
	})
	slices.Sort(unmeasured)
	return out, unmeasured
}
