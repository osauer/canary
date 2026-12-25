// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

// AppendRows adds the positions the filter keeps to the result, each
// leg type sorted, and returns the contract ids by position key: they stay
// beside the display rows so the daily-P&L lookup is exact.
func AppendRows(res *rpc.PositionsResult, positions []broker.Position, wantSym, wantType string) map[string]int {
	conIDByPositionKey := map[string]int{}

	for _, pos := range positions {
		in := pos.Instrument
		isOpt := in.SecType == "OPT"
		if wantType == "stk" && isOpt {
			continue
		}
		if wantType == "opt" && !isOpt {
			continue
		}
		sym := in.Symbol
		if wantSym != "" && wantSym != strings.ToUpper(sym) {
			continue
		}
		multiplier := RowMultiplier(in.SecType, in.Multiplier)
		conID, _ := in.IDInt()
		view := rpc.PositionView{
			Symbol:        sym,
			SecType:       RowSecType(in.SecType),
			ConID:         conID,
			Exchange:      in.Venue,
			PrimaryExch:   in.Primary,
			Currency:      in.Currency,
			LocalSymbol:   in.LocalSymbol,
			TradingClass:  in.TradingClass,
			Quantity:      pos.Quantity,
			Multiplier:    multiplier,
			AvgCost:       pos.AverageCost,
			Mark:          pos.MarketPrice,
			ValuationMark: pos.MarketPrice,
			// Use broker market value; price × quantity is wrong for bonds.
			MarketValue:   pos.MarketValue,
			UnrealizedPnL: pos.UnrealizedPnL,
			RealizedPnL:   pos.RealizedPnL,
		}
		if isOpt {
			view.Expiry = in.Expiry
			view.Right = in.Right
			view.Strike = in.Strike
			res.Options = append(res.Options, view)
		} else {
			if in.SecType == "FUT" {
				// A future's month names the contract (the hedge's roll
				// reads it); a stock has none.
				view.Expiry = in.Expiry
			}
			res.Stocks = append(res.Stocks, view)
		}
		if conID > 0 {
			conIDByPositionKey[RowKey(view)] = conID
		}
	}
	slices.SortStableFunc(res.Stocks, func(a, b rpc.PositionView) int { return cmp.Compare(a.Symbol, b.Symbol) })
	slices.SortStableFunc(res.Options, func(a, b rpc.PositionView) int {
		if c := cmp.Compare(a.Symbol, b.Symbol); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Expiry, b.Expiry); c != 0 {
			return c
		}
		return cmp.Compare(a.Strike, b.Strike)
	})
	return conIDByPositionKey
}

// RowMultiplier normalises a raw wire multiplier to the per-row
// semantics PositionView reports. Stocks may carry 100 on the wire where the
// wire-shape contract is per-share, so that one case is coerced to 1. The
// coercion is STK-only because a future multiplier of 100 is meaningful.
func RowMultiplier(secType string, raw int) int {
	// Futures have no per-share default: missing contract terms stay unknown.
	if secType == "FUT" || secType == rpc.SecTypeFuture {
		return raw
	}
	multiplier := max(raw, 1)
	if secType == "STK" && multiplier == 100 {
		return 1
	}
	return multiplier
}

// RowSecType maps IBKR's raw SecType codes ("STK", "OPT", "FUT", "IND")
// to the canonical wire values carried on PositionView.SecType.
func RowSecType(raw string) string {
	switch raw {
	case "STK":
		return rpc.SecTypeStock
	case "OPT":
		return rpc.SecTypeOption
	case "FUT":
		return rpc.SecTypeFuture
	case "IND":
		return rpc.SecTypeIndex
	}
	return raw
}

// RowKey produces a stable identifier for a PositionView,
// pointer) without threading those fields through the wire shape. Two
// Every identity field participates and SecType namespaces the key.
func RowKey(v rpc.PositionView) string {
	return fmt.Sprintf("%s|%s|%d|%s|%s|%.4f", v.SecType, v.Symbol, v.ConID, v.Expiry, v.Right, v.Strike)
}
