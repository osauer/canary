// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rulefacts

import (
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// EconomicNames removes economic exposure only after exact-contract
// authority has established that a stock-only holding is terminal and
// non-reporting. Identity remains on the row so earnings rules 6-8 can render
// their explicit exemption. Missing, stale, conflicted, or option-bearing
// evidence remains untouched and therefore fails closed in the pure rules.
func EconomicNames(names []risk.NameInput, earnings map[string]risk.EarningsInput) []risk.NameInput {
	var out []risk.NameInput
	for i, name := range names {
		evidence, ok := earnings[strings.ToUpper(name.Symbol)]
		if !ok || !evidence.TerminalNonReporting || evidence.Stale || evidence.Source != "verified_terminal" || evidence.Reason == "" || len(name.Legs) != 0 {
			continue
		}
		if out == nil {
			out = append([]risk.NameInput(nil), names...)
		}
		out[i] = risk.NameInput{
			Symbol:               name.Symbol,
			StockConID:           name.StockConID,
			StockSecType:         name.StockSecType,
			UnderlyingSecType:    name.UnderlyingSecType,
			ExposureBaseComplete: true,
		}
	}
	if out == nil {
		return names
	}
	return out
}

// usListed reports whether a group is quoted in USD on a US venue. A
// venue the broker did not name counts as one; a named one must be.
func usListed(g rpc.PositionGroup) bool {
	row := g.Stock
	if row == nil {
		if len(g.Options) == 0 {
			return false
		}
		row = &g.Options[0]
	}
	if !strings.EqualFold(row.Currency, "USD") {
		return false
	}
	if !row.IsStock() {
		return true
	}
	switch strings.ToUpper(strings.TrimSpace(row.PrimaryExch)) {
	case "", "NYSE", "NASDAQ", "ISLAND", "ARCA", "AMEX", "BATS", "IEX":
		return true
	}
	return false
}

// Names converts the positions snapshot into pure rule inputs. The
// exposure figure is the same DollarDeltaBase the Stress read uses — one
// aggregation, several bars.
func Names(pos *rpc.PositionsResult, pol risk.RulebookPolicy, baseCcy string) []risk.NameInput {
	loc := marketcal.NewYork()
	today := time.Now().In(loc)
	exactStocks, stocksAuthoritative := stocksBySymbol(pos)
	stockLines := stockLinesBySymbol(pos, baseCcy)
	names := make([]risk.NameInput, 0, len(pos.ByUnderlying))
	for _, g := range pos.ByUnderlying {
		n := risk.NameInput{Symbol: g.Underlying}
		if stocksAuthoritative {
			identity, ok := exactStocks[strings.ToUpper(strings.TrimSpace(g.Underlying))]
			if ok && !identity.ambiguous && g.Stock != nil && g.Stock.ConID == identity.conID &&
				sameStockType(g.Stock.SecType, identity.secType) {
				n.StockConID = identity.conID
				n.StockSecType = identity.secType
			}
		} else if g.Stock != nil {
			n.StockConID = g.Stock.ConID
			n.StockSecType = g.Stock.SecType
		}
		if g.Stock != nil {
			// Deliberately outside the equity-identity gate above: this field
			// exists to recognize the non-equity types, which that gate rejects.
			n.UnderlyingSecType = g.Stock.SecType
		}
		n.USListed = usListed(g)
		// ExposureBaseComplete guards rule 1's lower bound: the group sum
		// excludes legs the aggregator couldn't price (delta without spot,
		// markless stock, missing FX) — a bound seeded from a partial sum
		// could overstate, and "proven ≥" must never overstate.
		n.ExposureBaseComplete = g.GroupDollarDeltaBase != nil
		if g.GroupDollarDeltaBase != nil {
			n.ExposureBase = *g.GroupDollarDeltaBase
		}
		if g.GroupMarketValueBase != nil {
			n.MarketValueBase = *g.GroupMarketValueBase
		}
		var stockSpot *float64
		if g.Stock != nil && g.Stock.Quantity != 0 {
			n.HasStockLeg = true
			n.StockDayChangePct = g.Stock.DayChangePct
			// Rule 1 values every held share of the symbol at its mark. The
			// flat stock rows are the share authority; a result built without
			// them falls back to the group's one stock pointer.
			if line, ok := stockLines[strings.ToUpper(strings.TrimSpace(g.Underlying))]; ok {
				n.StockQuantity, n.StockMark, n.StockFXToBase = line.quantity, line.mark, line.fx
			} else {
				n.StockQuantity = g.Stock.Quantity
				if g.Stock.Mark > 0 {
					n.StockMark = g.Stock.Mark
				}
				if rate, ok := bookdelta.BaseRate(*g.Stock, baseCcy); ok {
					n.StockFXToBase = new(rate)
				}
			}
			// The account mark that values the book is good enough to assess
			// an option leg's OTM-ness/extrinsic when the leg's own greeks
			// tick carried no spot (routine off-session). Stale marks are
			// not: nil stays nil rather than valuing against a dead price.
			// Indicative is deliberately NOT gated: it describes the quote
			// enrichment layer, not the account mark, and pre-market — where
			// every stock row is indicative — is exactly when this join
			// earns its keep.
			if g.Stock.Mark > 0 && !g.Stock.Stale {
				stockSpot = new(g.Stock.Mark)
			}
			if g.Stock.Mark <= 0 {
				n.ExposureBaseComplete = false
			}
		}
		for _, o := range g.Options {
			if o.Quantity == 0 {
				continue
			}
			leg := risk.LegInput{
				Desc:       bookdelta.OptionDesc(o),
				Right:      o.Right,
				Strike:     o.Strike,
				Quantity:   o.Quantity,
				Multiplier: float64(max(o.Multiplier, 1)),
				// The pair rules read the class: a sold option of another
				// class caps nothing (risk.spreadCovers).
				TradingClass: o.TradingClass,
				Mark:         o.Mark,
				Underlying:   o.Underlying,
				Delta:        o.Delta,
				Gamma:        o.Gamma,
				HedgeListed:  pol.IsHedgeSymbol(g.Underlying),
			}
			if o.Delta != nil && o.Underlying == nil {
				// The aggregator can't pair this delta with a spot, so the
				// group sum excluded the leg — no lower bound may build on it.
				n.ExposureBaseComplete = false
			}
			if leg.Underlying == nil && stockSpot != nil {
				leg.Underlying = stockSpot
				leg.UnderlyingSource = risk.UnderlyingSourceStockLegMark
			}
			if o.MarketValueBase != nil {
				leg.MarketValueBase = *o.MarketValueBase
			} else {
				// No FX rate for this leg, so the raw contract-currency figure
				// stands in. It is only right when the leg's currency is already
				// the base, and otherwise wrong by the exchange rate — in either
				// direction. Marked so the thresholds that read it can refuse to
				// compare rather than let an understating pair silence them, and
				// no lower bound may be built on it.
				leg.MarketValueBase = o.MarketValue
				leg.MarketValueBaseSource = risk.MarketValueBaseSourceSubstituted
				n.ExposureBaseComplete = false
			}
			// FX path: same-currency is implicitly 1 and non-base uses the
			// gateway rate (bookdelta.BaseRate) — the MV ratio is only a
			// fallback and is undefined on a zero-marked leg, which is
			// exactly the −100% line rule 13 exists to catch.
			if rate, ok := bookdelta.BaseRate(o, baseCcy); ok {
				leg.FXToBase = &rate
			} else if o.MarketValueBase != nil && o.MarketValue != 0 {
				leg.FXToBase = new(*o.MarketValueBase / o.MarketValue)
			}
			// IBKR AvgCost is multiplier-inclusive on options: cost basis is
			// AvgCost × |contracts| × fx, with NO extra multiplier.
			if leg.FXToBase != nil && o.AvgCost > 0 {
				leg.CostBasisBase = new(o.AvgCost * math.Abs(o.Quantity) * *leg.FXToBase)
			}
			if exp, err := time.ParseInLocation("20060102", o.Expiry, loc); err == nil {
				leg.Expiry = exp
				leg.DTE = int(exp.Sub(time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, loc)).Hours() / 24)
			}
			// A substituted leg (MarketValueBase nil) has no FX path, so its
			// extrinsic cannot be converted either: serving the raw
			// contract-currency figure here would feed rule 4's base-currency
			// budget a number wrong by the exchange rate, while the rule's
			// substitution guard sits inside its ExtrinsicBase == nil branch —
			// unreachable for a leg this line filled. Nil routes the leg into
			// that guarded branch, where it is disclosed as uncomputable.
			if extPerShare, ok := risk.OptionExtrinsicPerShare(o.Right, leg.Underlying, o.Strike, o.Mark); ok && o.Quantity > 0 && o.MarketValueBase != nil {
				ext := extPerShare * o.Quantity * leg.Multiplier
				if o.MarketValue != 0 {
					ext *= *o.MarketValueBase / o.MarketValue
				}
				leg.ExtrinsicBase = &ext
			}
			if o.Delta == nil {
				gap := leg.MarketValueBase
				if gap < 0 {
					gap = -gap
				}
				n.GreeksGapNotionalBase += gap
			}
			n.Legs = append(n.Legs, leg)
		}
		if n.HasStockLeg || len(n.Legs) > 0 {
			names = append(names, n)
		}
	}
	return names
}

type stockIdentity struct {
	conID     int
	secType   string
	ambiguous bool
}

// stocksBySymbol uses the ungrouped position rows as identity
// authority. PositionGroup is intentionally symbol-aggregated and has room
// for only one stock pointer, so it cannot prove exact identity when two
// listings share a ticker. A non-nil Stocks slice means the full projection
// was supplied; any missing, malformed, or conflicting identity then stays
// unclassified instead of falling back to the group's overwritten pointer.
func stocksBySymbol(pos *rpc.PositionsResult) (map[string]stockIdentity, bool) {
	if pos == nil || pos.Stocks == nil {
		return nil, false
	}
	identities := make(map[string]stockIdentity, len(pos.Stocks))
	for _, stock := range pos.Stocks {
		symbol := strings.ToUpper(strings.TrimSpace(stock.Symbol))
		secType := strings.ToUpper(strings.TrimSpace(stock.SecType))
		if symbol == "" || stock.ConID <= 0 || !bookdelta.IsStockType(secType) {
			if symbol != "" {
				identity := identities[symbol]
				identity.ambiguous = true
				identities[symbol] = identity
			}
			continue
		}
		secType = "STK"
		identity, exists := identities[symbol]
		if exists && (identity.ambiguous || identity.conID != stock.ConID || identity.secType != secType) {
			identity.ambiguous = true
			identities[symbol] = identity
			continue
		}
		identities[symbol] = stockIdentity{conID: stock.ConID, secType: secType}
	}
	return identities, true
}

func sameStockType(got, want string) bool {
	return bookdelta.IsStockType(got) && bookdelta.IsStockType(want)
}

// IndexSecurityType is the security type of a broad index or index fund the
// book holds only options on.
func IndexSecurityType(symbol string) (string, bool) {
	switch strings.ToUpper(strings.TrimSpace(symbol)) {
	case "SPX", "SPXW":
		return rpc.SecTypeIndex, true
	case "SPY", "QQQ", "IWM":
		return "FUND", true
	default:
		return "", false
	}
}

// stockLine is one symbol's held stock rows summed: the Rulebook nets
// every share of a symbol, while PositionGroup keeps only one stock pointer.
type stockLine struct {
	quantity float64
	mark     float64
	fx       *float64
	row      rpc.PositionView
}

// stockLinesBySymbol sums the stock rows of each symbol in base terms. A
// symbol whose rows carry different FX rates, or any row without one, has no
// FX rate: its value is unmeasured rather than guessed. The mark is the
// share-weighted mark, which values the summed shares exactly.
func stockLinesBySymbol(pos *rpc.PositionsResult, baseCcy string) map[string]stockLine {
	out := map[string]stockLine{}
	if pos == nil {
		return out
	}
	type agg struct {
		qty, value float64
		fx         *float64
		fxConflict bool
		row        rpc.PositionView
		priced     bool
	}
	sums := map[string]*agg{}
	for _, p := range pos.Stocks {
		if p.Quantity == 0 || !bookdelta.IsStockType(p.SecType) {
			continue
		}
		sym := strings.ToUpper(strings.TrimSpace(p.Symbol))
		a := sums[sym]
		if a == nil {
			a = &agg{row: p, priced: true}
			sums[sym] = a
		}
		a.qty += p.Quantity
		if p.Mark <= 0 {
			a.priced = false
		}
		a.value += p.Quantity * p.Mark
		rate, ok := bookdelta.BaseRate(p, baseCcy)
		switch {
		case !ok:
			a.fxConflict = true
		case a.fx == nil:
			a.fx = new(rate)
		case math.Abs(*a.fx-rate) > 1e-9:
			a.fxConflict = true
		}
	}
	for sym, a := range sums {
		line := stockLine{quantity: a.qty, row: a.row}
		if a.priced && a.qty != 0 {
			line.mark = a.value / a.qty
		}
		if !a.fxConflict {
			line.fx = a.fx
		}
		out[sym] = line
	}
	return out
}
