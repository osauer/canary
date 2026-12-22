// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"

	"github.com/osauer/canary/v4/internal/broker"
	"github.com/osauer/canary/v4/internal/rpc"
)

// Gaps collects, during one fan-out, the regime inputs the broker
// refused outright, with its refusal (brokerRefusal).
type Gaps struct {
	mu      sync.Mutex
	refused map[string]error
}

// Add records sym's refusal; a nil refusal records nothing.
func (g *Gaps) Add(symbol string, refusal error) {
	if g == nil || refusal == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.refused == nil {
		g.refused = map[string]error{}
	}
	sym := strings.TrimSpace(symbol)
	if _, seen := g.refused[sym]; !seen {
		g.refused[sym] = refusal
	}
}

// List is the refused inputs, sorted.
func (g *Gaps) List() []string {
	if g == nil {
		return nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Sorted(maps.Keys(g.refused))
}

// Refusal returns the broker's refusal for sym, or nil.
func (g *Gaps) Refusal(sym string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.refused[sym]
}

// regimeGapRows says, for each input a broker may refuse, which row it feeds,
// what kind of data it is and the row's name for a reader. The wording is
// owner-approved.
var regimeGapRows = map[string]struct{ scope, kind, row string }{
	"VIX":      {"vix_term_structure", "index quotes", "VIX term structure"},
	"VIX3M":    {"vix_term_structure", "index quotes", "VIX term structure"},
	"USD.JPY":  {"usd_jpy", "currency quotes", "USD/JPY"},
	"HYG":      {"hyg_spy_divergence", "quotes", "HYG/SPY divergence"},
	"SPY":      {"hyg_spy_divergence", "quotes", "HYG/SPY divergence"},
	GammaInput: {"gamma_zero", "option chains", "gamma"},
}

// GammaInput is the gamma row's broker input: the SPX option chain.
const GammaInput = "SPX options"

// GapWarnings names, one warning per row and reason, the inputs the
// broker refused, so a regime that publishes without them says so instead of
// reading as complete.
func GapWarnings(kind broker.Kind, gaps *Gaps) []rpc.RegimeWarning {
	type rowGap struct {
		scope, kind, row, market string
		noRight                  bool
		inputs                   []string
	}
	var groups []*rowGap
	find := func(scope string, noRight bool, market string) *rowGap {
		for _, g := range groups {
			if g.scope == scope && g.noRight == noRight && g.market == market {
				return g
			}
		}
		return nil
	}
	for _, sym := range gaps.List() {
		r, ok := regimeGapRows[sym]
		if !ok {
			continue
		}
		var market string
		right, noRight := errors.AsType[*broker.NoQuoteRightError](gaps.Refusal(sym))
		if noRight {
			market = right.Market
		}
		g := find(r.scope, noRight, market)
		if g == nil {
			g = &rowGap{scope: r.scope, kind: r.kind, row: r.row, market: market, noRight: noRight}
			groups = append(groups, g)
		}
		g.inputs = append(g.inputs, sym)
	}
	slices.SortFunc(groups, func(a, b *rowGap) int { return strings.Compare(a.scope, b.scope) })
	name := BrokerDisplayName(kind)
	out := make([]rpc.RegimeWarning, 0, len(groups))
	for _, g := range groups {
		inputs := strings.Join(g.inputs, " and ")
		w := rpc.RegimeWarning{Scope: g.scope, Severity: "warning"}
		if g.noRight {
			w.Code = "broker_quote_right_missing"
			w.Message = fmt.Sprintf("This %s login has no %s quote right, so %s are missing from this regime.", name, g.market, inputs)
			w.Impact = fmt.Sprintf("The %s row is left out of the verdict, which rests on the other rows.", g.row)
			w.Action = fmt.Sprintf("Add the %s quote right to the %s login; the row returns on the next refresh.", g.market, name)
		} else {
			w.Code = "broker_input_not_supplied"
			w.Message = fmt.Sprintf("%s has no %s, so %s %s missing from this regime.", name, g.kind, inputs, isAre(len(g.inputs)))
			w.Impact = fmt.Sprintf("The %s row is left out of the verdict, which rests on the other rows.", g.row)
			w.Action = fmt.Sprintf("Nothing to fix: %s does not carry this data. On an IBKR account the row is read.", name)
		}
		out = append(out, w)
	}
	return out
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// BrokerDisplayName is the broker's name as a reader knows it.
func BrokerDisplayName(kind broker.Kind) string {
	switch kind.Normalized() {
	case broker.KindOpenD:
		return "OpenD"
	case broker.KindIBKR:
		return "IBKR"
	}
	return string(kind)
}
