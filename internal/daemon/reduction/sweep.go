// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reduction

import (
	"fmt"
	"math"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

// minNetDeltaFraction is the materiality floor for net portfolio
// dollar-delta, expressed as a fraction of net liquidation value: below this,
// longs and shorts are considered to roughly offset and there is no dominant
// direction to trim. A fixed dollar figure would be material for a small
// account and noise for a large one, so this scales with NLV when available.
const minNetDeltaFraction = 0.001

// minNetDeltaFloor is the absolute-dollar fallback materiality floor
// used only when net liquidation value is unavailable to scale against.
const minNetDeltaFloor = 100.0

// Candidate is one position the sweep will act on. dollarDelta is
// its signed, base-currency delta-adjusted exposure (same sign as net
// portfolio delta, since opposite-sign rows never become candidates); qty is
// the already-sized reduce quantity; allocatedDollars is the (positive)
// dollar-delta this qty is expected to remove. blockers is set only for a
// disclosure-only row (e.g. delta_unavailable) that carries no qty and will
// never be placed.
type Candidate struct {
	Row              rpc.PositionView
	DollarDelta      float64
	Qty              int
	AllocatedDollars float64
	Blockers         []rpc.TradingBlocker
	// sector and beta are set by a scoped sweep: the facts it selected on.
	sector string
	beta   *float64
}

// materialityFloor scales the net-delta materiality floor off net
// liquidation value when available, falling back to a small fixed-dollar
// floor.
func materialityFloor(pos *rpc.PositionsResult) float64 {
	if pos != nil && pos.Portfolio != nil && pos.Portfolio.NetLiquidationBase != nil && *pos.Portfolio.NetLiquidationBase > 0 {
		return *pos.Portfolio.NetLiquidationBase * minNetDeltaFraction
	}
	return minNetDeltaFloor
}

// NetSweep is the delta-adjusted net sweep. The exposure book's
// net dollar delta (ExposureBook) sets the direction and, times
// percent, the target. Only pos's lines are selected: those whose delta
// shares the net's sign, each sized pro rata to its share of the
// contributing risk. An opposite-sign line is protection and never
// selected, and a share that rounds below one unit is left alone, never
// force-trimmed to hit the target. covered is how many of a stock line's
// shares cover short options; those are never offered.
func NetSweep(pos, exposure *rpc.PositionsResult, percent int, covered func(rpc.PositionView) float64) (cands []Candidate, netDelta float64, netComplete bool, targetDollarDelta float64, blockers []rpc.TradingBlocker) {
	if pos == nil {
		return nil, 0, false, 0, []rpc.TradingBlocker{{Code: "positions_unavailable", Message: "current positions are unavailable", Action: "Retry once the daemon has refreshed positions."}}
	}
	netDelta, netComplete = netDollarDelta(exposure)
	if !netComplete {
		return nil, netDelta, false, 0, []rpc.TradingBlocker{{Code: "net_delta_incomplete", Message: "the full portfolio's net delta is unavailable; a partial book cannot establish which holdings reduce risk", Action: "Refresh positions and wait for current prices, Greeks, and FX before reducing the portfolio."}}
	}
	if math.Abs(netDelta) < materialityFloor(exposure) {
		return nil, netDelta, netComplete, 0, []rpc.TradingBlocker{{Code: "net_delta_immaterial", Message: "longs and shorts roughly offset; there is no dominant net delta direction to trim", Action: "Trim individual holdings instead, or review hedges manually."}}
	}
	netSign := 1.0
	if netDelta < 0 {
		netSign = -1.0
	}
	targetDollarDelta = math.Abs(netDelta) * float64(percent) / 100.0

	baseCcy := ""
	if pos.Portfolio != nil {
		baseCcy = pos.Portfolio.BaseCurrency
	}
	rows := make([]rpc.PositionView, 0, len(pos.Stocks)+len(pos.Options))
	rows = append(rows, pos.Stocks...)
	rows = append(rows, pos.Options...)

	type rawCandidate struct {
		row         rpc.PositionView
		dollarDelta float64 // base currency, signed, matches netSign
	}
	var raw []rawCandidate
	for _, row := range rows {
		if holdings.Defunct(row) {
			cands = append(cands, Candidate{Row: row, Blockers: []rpc.TradingBlocker{{Code: "defunct_holding", Message: fmt.Sprintf("%s has no market and the broker values it at zero, so it carries no exposure to reduce", strings.ToUpper(strings.TrimSpace(row.Symbol))), Action: "Nothing to reduce; reconcile the holding with the broker's records."}}})
			continue
		}
		if row.Stale || !Eligible(row) {
			continue
		}
		// A long option held against a sold one trades with it, as whole
		// units of the strategy (optionexit). It is left out,
		// not listed as a blocked leg: a held spread must never make the
		// bulk reduction of the other lines read as refused. The review
		// names it among the untouched positions.
		if optionexit.SoldAgainstBlocker(pos, row) != nil {
			continue
		}
		if bookdelta.IsStockType(row.SecType) {
			if held := covered(row); held > 0 {
				free := max(0, math.Abs(row.Quantity)-held)
				if free < 1 {
					continue
				}
				if row.Quantity < 0 {
					row.Quantity = -free
				} else {
					row.Quantity = free
				}
			}
		}
		isOption := orderbook.WireSecType(row.SecType) == "OPT"
		dd, ok := bookdelta.DollarDelta(row, isOption)
		if !ok {
			cands = append(cands, Candidate{Row: row, Blockers: []rpc.TradingBlocker{{Code: "delta_unavailable", Message: fmt.Sprintf("%s has no computable delta/spot to size a risk-based trim", strings.ToUpper(strings.TrimSpace(row.Symbol))), Action: "Refresh during market hours so Greeks and the underlying tick are present."}}})
			continue
		}
		rate, ok := bookdelta.BaseRate(row, baseCcy)
		if !ok {
			cands = append(cands, Candidate{Row: row, Blockers: []rpc.TradingBlocker{{Code: "delta_unavailable", Message: fmt.Sprintf("%s has no resolvable FX rate to size a risk-based trim", strings.ToUpper(strings.TrimSpace(row.Symbol))), Action: "Refresh positions; FX data may be temporarily unavailable."}}})
			continue
		}
		ddBase := dd * rate
		sign := 1.0
		if ddBase < 0 {
			sign = -1.0
		}
		if sign != netSign {
			continue // opposite-sign: a protective hedge, structurally excluded
		}
		raw = append(raw, rawCandidate{row: row, dollarDelta: ddBase})
	}

	var total float64
	for _, c := range raw {
		total += math.Abs(c.dollarDelta)
	}
	if total <= 0 {
		return cands, netDelta, netComplete, targetDollarDelta, nil
	}
	for _, c := range raw {
		allocated := targetDollarDelta * (math.Abs(c.dollarDelta) / total)
		allocated = min(allocated, math.Abs(c.dollarDelta)) // shortfall cap: never ask for more than this leg carries
		perUnit := math.Abs(c.dollarDelta) / math.Abs(c.row.Quantity)
		if perUnit <= 0 {
			continue
		}
		qty := int(math.Floor(allocated/perUnit + 1e-9))
		if qty < 1 {
			continue // rounds to nothing; never force-trim to hit the target
		}
		heldAbs, _ := orderbook.CloseQuantity(c.row.Quantity)
		qty = min(qty, heldAbs)
		cands = append(cands, Candidate{Row: c.row, DollarDelta: c.dollarDelta, Qty: qty, AllocatedDollars: float64(qty) * perUnit})
	}
	return cands, netDelta, netComplete, targetDollarDelta, nil
}

// Actionable counts candidates that will become a real
// broker order (qty > 0); disclosure-only delta_unavailable rows never count
// toward the basket leg cap.
func Actionable(cands []Candidate) int {
	n := 0
	for _, c := range cands {
		if c.Qty > 0 {
			n++
		}
	}
	return n
}

// ScopeFacts are the per-underlying facts a scoped sweep selects on:
// beta to the index from the kept mandate verdict, and the GICS sector.
type ScopeFacts struct {
	Betas   map[string]float64
	Sectors map[string]string
}

// ScopedSweep selects and sizes a "longs" or "all" sweep: the
// same share of every selected line, never more than the line, in whole
// units. Unlike the net sweep it does not allocate a delta target.
func ScopedSweep(pos *rpc.PositionsResult, p rpc.TradeProposalReducePortfolioParams, facts ScopeFacts, covered func(rpc.PositionView) float64) (cands []Candidate, kept []rpc.TradeProposalReduceKept) {
	if pos == nil {
		return nil, nil
	}
	baseCcy := ""
	if pos.Portfolio != nil {
		baseCcy = pos.Portfolio.BaseCurrency
	}
	sectors := map[string]bool{}
	for _, sector := range p.Sectors {
		sectors[strings.ToLower(strings.TrimSpace(sector))] = true
	}
	rows := make([]rpc.PositionView, 0, len(pos.Stocks)+len(pos.Options))
	rows = append(rows, pos.Stocks...)
	rows = append(rows, pos.Options...)
	for _, row := range rows {
		symbol := normSym(row.Symbol)
		if holdings.Defunct(row) || !Eligible(row) {
			continue
		}
		block := func(code, msg, action string) {
			cands = append(cands, Candidate{Row: row, Blockers: []rpc.TradingBlocker{{Code: code, Message: msg, Action: action}}})
		}
		isOption := orderbook.WireSecType(row.SecType) == "OPT"
		// A long option held against a sold one trades with it, as whole
		// units of the strategy; left out as in the net sweep
		// (NetSweep).
		if optionexit.SoldAgainstBlocker(pos, row) != nil {
			continue
		}
		if bookdelta.IsStockType(row.SecType) {
			if held := covered(row); held > 0 {
				free := max(0, math.Abs(row.Quantity)-held)
				if free < 1 {
					continue
				}
				if row.Quantity < 0 {
					row.Quantity = -free
				} else {
					row.Quantity = free
				}
			}
		}
		var ddBase float64
		if row.Stale {
			block("position_stale", fmt.Sprintf("%s has no current price to size a trim", symbol), "Refresh positions once the market quotes it.")
			continue
		}
		dd, ok := bookdelta.DollarDelta(row, isOption)
		rate, rateOK := bookdelta.BaseRate(row, baseCcy)
		if !ok || !rateOK {
			block("delta_unavailable", fmt.Sprintf("%s has no computable delta, spot or FX rate to size a trim", symbol), "Refresh during market hours so Greeks, the underlying tick and FX are present.")
			continue
		}
		ddBase = dd * rate
		if p.Mode == rpc.ReduceModeLongs && ddBase <= 0 {
			kept = append(kept, rpc.TradeProposalReduceKept{ConID: row.ConID, Symbol: symbol, Reason: keptShort})
			continue
		}
		var beta *float64
		if p.MinBeta > 0 {
			b, ok := facts.Betas[symbol]
			if !ok {
				block("beta_unavailable", fmt.Sprintf("%s has no measured beta to the index", symbol), "Wait for the mandate's next evaluation, or reduce this line on its own.")
				continue
			}
			beta = &b
			if b < p.MinBeta {
				kept = append(kept, rpc.TradeProposalReduceKept{ConID: row.ConID, Symbol: symbol, Reason: keptOutOfScope})
				continue
			}
		}
		sector := facts.Sectors[symbol]
		if len(sectors) > 0 && !sectors[strings.ToLower(sector)] {
			kept = append(kept, rpc.TradeProposalReduceKept{ConID: row.ConID, Symbol: symbol, Reason: keptOutOfScope})
			continue
		}
		heldAbs, _ := orderbook.CloseQuantity(row.Quantity)
		qty := heldAbs
		if p.Percent < 100 {
			qty = min(int(math.Floor(math.Abs(row.Quantity)*float64(p.Percent)/100+1e-9)), heldAbs)
		}
		if qty < 1 {
			block("percent_too_small", fmt.Sprintf("%d%% of %s rounds to nothing", p.Percent, symbol), "Choose a larger share, or reduce this line on its own.")
			continue
		}
		perUnit := math.Abs(ddBase) / math.Abs(row.Quantity)
		c := Candidate{Row: row, DollarDelta: ddBase, Qty: qty, AllocatedDollars: float64(qty) * perUnit, sector: sector, beta: beta}
		cands = append(cands, c)
	}
	return cands, kept
}
