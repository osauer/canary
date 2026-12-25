// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mandatebook

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/mandate"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// Epsilon is the rounding slack of a comparison between two measured figures.
const Epsilon = 1e-6

// ContractLegID is the mandate leg ID of a contract.
func ContractLegID(conID int) string { return fmt.Sprintf("con:%d", conID) }

// Drift compares the book the verdict measured with the positions
// held now, leg by leg; empty when they agree, else the first differences.
func Drift(in mandate.Input, pos *rpc.PositionsResult, now time.Time) string {
	held, _, _, _ := Legs(pos, in.BaseCurrency, now)
	sum := func(legs []mandate.Leg) (map[string]float64, map[string]string) {
		qty, names := map[string]float64{}, map[string]string{}
		for _, l := range legs {
			qty[l.ID] += l.Quantity
			names[l.ID] = l.Symbol
		}
		return qty, names
	}
	// The verdict splits a holding the owner and a strategy share; the broker
	// holds it whole.
	was, wasNames := sum(MergedLegs(in.Legs))
	is, isNames := sum(held)
	var diffs []string
	for id, q := range was {
		if math.Abs(q-is[id]) > 1e-9 {
			diffs = append(diffs, fmt.Sprintf("%s %g → %g", wasNames[id], q, is[id]))
		}
	}
	for id, q := range is {
		if _, ok := was[id]; !ok && math.Abs(q) > 1e-9 {
			diffs = append(diffs, fmt.Sprintf("%s 0 → %g", isNames[id], q))
		}
	}
	slices.Sort(diffs)
	if len(diffs) > 3 {
		diffs = append(diffs[:3], fmt.Sprintf("%d more", len(diffs)-3))
	}
	return strings.Join(diffs, "; ")
}

// HedgePut is a hedge-listed long put, which stays whatever it measures
// as, in a fresh batch and in one held over from before: the mandate flattens
// to its hedges.
func HedgePut(pol risk.RulebookPolicy, row rpc.PositionView) bool {
	return row.Quantity > 0 && strings.EqualFold(strings.TrimSpace(row.Right), "P") && pol.IsHedgeSymbol(row.Symbol)
}

// Rows indexes the held stock and option rows by leg id.
func Rows(pos *rpc.PositionsResult) map[string]rpc.PositionView {
	out := map[string]rpc.PositionView{}
	if pos == nil {
		return out
	}
	for _, row := range pos.Stocks {
		if rpc.PositionQuotesAsStock(row) {
			if _, seen := out[LegID(row)]; !seen {
				out[LegID(row)] = row
			}
		}
	}
	for _, row := range pos.Options {
		if _, seen := out[LegID(row)]; !seen {
			out[LegID(row)] = row
		}
	}
	return out
}

// MergedLegs sums the verdict's legs per contract, in their order. A
// line the owner and a register entry both hold is split in the verdict
// (strategy_placement.go); the reduction sizes it as one line, its row on
// the position the broker holds, so the entry's units are within its reach,
// and its fill takes the owner's units first, then the entry's (placement
// rule 2, strategy_ledger.go).
func MergedLegs(legs []mandate.Leg) []mandate.Leg {
	index := map[string]int{}
	var out []mandate.Leg
	for _, l := range legs {
		if strings.HasPrefix(l.ID, "sleeve:") {
			if id := LegContract(l.ID); id > 0 {
				l.ID = ContractLegID(id)
			}
		}
		if i, ok := index[l.ID]; ok {
			out[i].Quantity += l.Quantity
			continue
		}
		index[l.ID] = len(out)
		out = append(out, l)
	}
	return out
}

// Legs maps one positions read to the evaluator's legs.
// Bills, bonds and conversions are listed as not modelled; a stale row, a
// row without a price, spot or FX rate, and any other security type are
// reasons for an unknown verdict, named per line.
func Legs(pos *rpc.PositionsResult, base string, now time.Time) (legs []mandate.Leg, notModelled []string, fxNow map[string]float64, reasons []string) {
	fxNow = map[string]float64{}
	noteFX := func(row rpc.PositionView) {
		ccy := wording.Code(row.Currency)
		if ccy == "" || ccy == base {
			return
		}
		if rate, ok := bookdelta.BaseRate(row, base); ok {
			fxNow[ccy] = rate
		}
	}
	legID := LegID
	for _, row := range pos.Stocks {
		secType := strings.ToUpper(strings.TrimSpace(row.SecType))
		switch {
		case secType == "BILL" || secType == "BOND":
			notModelled = append(notModelled, fmt.Sprintf("%s (%s, no equity risk modelled)", row.Symbol, strings.ToLower(secType)))
			continue
		case secType == "CASH":
			notModelled = append(notModelled, fmt.Sprintf("%s (currency conversion)", row.Symbol))
			continue
		case holdings.HasWarning(row.WarningDetails, bookdelta.ZeroValueStockCode):
			notModelled = append(notModelled, fmt.Sprintf("%s (zero-value row, likely inactive)", row.Symbol))
			continue
		}
		if bookdelta.IsIndexFuture(row) {
			// A held Micro S&P future is the hedge's own line: a linear leg at its
			// multiplier under the MES FUT key, moved by the index.
			if row.Stale {
				reasons = append(reasons, fmt.Sprintf("%s has a stale quote (%s)", bookdelta.FutureSymbol(row), nonEmptyString(row.StaleReason, "no reason given")))
			}
			noteFX(row)
			legs = append(legs, mandate.Leg{ID: legID(row), Symbol: bookdelta.FutureSymbol(row), Underlying: mandate.MicroSP500Future, Kind: mandate.KindStock,
				Quantity: row.Quantity, Multiplier: float64(row.Multiplier), Currency: wording.Code(row.Currency), Spot: row.Mark})
			continue
		}
		if !rpc.PositionQuotesAsStock(row) {
			reasons = append(reasons, fmt.Sprintf("%s carries security type %s, which the mandate does not model", row.Symbol, secType))
			continue
		}
		if row.Stale {
			reasons = append(reasons, fmt.Sprintf("%s has a stale quote (%s)", row.Symbol, nonEmptyString(row.StaleReason, "no reason given")))
		}
		noteFX(row)
		legs = append(legs, mandate.Leg{ID: legID(row), Symbol: wording.Code(row.Symbol), Underlying: wording.Code(row.Symbol), Kind: mandate.KindStock,
			Quantity: row.Quantity, Multiplier: 1, Currency: wording.Code(row.Currency), Spot: row.Mark})
	}
	for _, row := range pos.Options {
		if row.Stale {
			reasons = append(reasons, fmt.Sprintf("%s %s %g %s has a stale quote (%s)", row.Symbol, row.Expiry, row.Strike, row.Right, nonEmptyString(row.StaleReason, "no reason given")))
		}
		noteFX(row)
		spot := 0.0
		if row.Underlying != nil && *row.Underlying > 0 {
			spot = *row.Underlying
		} else if row.PrevClose != nil && *row.PrevClose > 0 {
			spot = *row.PrevClose
		}
		leg := mandate.Leg{ID: legID(row), Symbol: fmt.Sprintf("%s %s %g %s", wording.Code(row.Symbol), row.Expiry, row.Strike, strings.ToUpper(row.Right)),
			Underlying: wording.Code(row.Symbol), Kind: mandate.KindOption, Quantity: row.Quantity, Multiplier: float64(bookdelta.OptionMultiplier(row)),
			Currency: wording.Code(row.Currency), Spot: spot, Right: strings.ToUpper(strings.TrimSpace(row.Right)), Strike: row.Strike,
			TimeToExpiryYears: YearsToExpiry(row.Expiry, now), IV: row.IV}
		optionLoss(&leg, row, base)
		fallbackIV(&leg, row)
		legs = append(legs, leg)
	}
	// A bought option a sold one caps counts at what the pair can lose.
	netSpreadLosses(legs, pos.Options, base)
	return legs, notModelled, fxNow, reasons
}

// fallbackIV prices an option the position row carries no volatility
// for at the volatility its own mark implies, tagged as such with the mark's
// time. Before a session's first
// model tick, after a daemon restart or in another market's hours the row has
// none, and one such leg used to leave the whole book unknown. The evaluator
// counts the tag only under the owner's [mandate.iv_fallback]; a mark it
// cannot invert (none, or at or below intrinsic) leaves the leg as it was.
func fallbackIV(leg *mandate.Leg, row rpc.PositionView) {
	if leg.IV != nil || leg.Spot <= 0 || leg.Strike <= 0 || leg.TimeToExpiryYears <= 0 || (leg.Right != "C" && leg.Right != "P") {
		return
	}
	iv, ok := mandate.ImpliedVolatility(leg.Right == "C", row.Mark, leg.Spot, leg.Strike, leg.TimeToExpiryYears)
	if !ok {
		return
	}
	leg.IV, leg.IVSource = &iv, mandate.IVSourceMark
	leg.IVAsOf = row.PriceAt
	if leg.IVAsOf.IsZero() {
		leg.IVAsOf = row.QuotePriceAt
	}
}

// LegID identifies a position row as the evaluator's leg: the exact
// contract id, or the identity fields when the row carries none.
func LegID(row rpc.PositionView) string {
	if row.ConID > 0 {
		return fmt.Sprintf("con:%d", row.ConID)
	}
	return "sym:" + wording.Code(row.Symbol) + ":" + wording.Code(row.Currency) + ":" + row.Expiry + ":" + row.Right + ":" + fmt.Sprint(row.Strike)
}

// YearsToExpiry measures to the close of the expiry day in New York;
// an unreadable expiry reads zero, so the leg prices at intrinsic.
func YearsToExpiry(expiryYMD string, now time.Time) float64 {
	ny := marketcal.NewYork()
	day, err := time.ParseInLocation("20060102", strings.TrimSpace(expiryYMD), ny)
	if err != nil {
		return 0
	}
	close := time.Date(day.Year(), day.Month(), day.Day(), 16, 0, 0, 0, ny)
	return math.Max(0, close.Sub(now).Hours()/24/365)
}

// WithLegs is the input with the given order legs added; a leg
// of a held contract sums with it.
func WithLegs(in mandate.Input, add []mandate.Leg) mandate.Input {
	in.Legs = slices.Concat(in.Legs, add)
	return in
}

// LegContract is the contract id a stock leg's units are of, whichever
// sleeve's leg they are: con:<id>, a split line's sleeve:<sleeve>:con:<id>,
// or an order's con:<id>:owner. Zero for any other id.
func LegContract(legID string) int {
	if _, after, found := strings.CutLast(legID, "con:"); found {
		raw, _, _ := strings.Cut(after, ":")
		if id, err := strconv.Atoi(raw); err == nil && id > 0 {
			return id
		}
	}
	return 0
}

// SleeveLegID is a non-core strategy's own leg in a hypothetical book: its
// units beside the owner's real units of the same contract, which stay the
// owner's (strategy-evaluator.md §5).
func SleeveLegID(sleeve string, conID int) string {
	return "sleeve:" + sleeve + ":" + ContractLegID(conID)
}
