// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package optionexit

import (
	"fmt"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/strategy"
)

func TestUnitsFromBookSkipsPairsResolvedAsIndependent(t *testing.T) {
	pos := &rpc.PositionsResult{Options: []rpc.PositionView{
		unitTestLeg(42, "SPY", "20260918", "P", 100, 2, 300),
		unitTestLeg(43, "SPY", "20261016", "C", 100, 2, 100),
	}}
	pos.Strategies, pos.StrategyIssues = strategy.InferPositionStrategies(pos.Options)
	if len(pos.Strategies) != 1 {
		t.Fatalf("fixture: %+v", pos.StrategyIssues)
	}
	if units := UnitsFromBook(pos, map[int]bool{}, map[string]bool{}); len(units) != 0 {
		t.Fatalf("an independently exit-managed pair became a unit: %+v", units)
	}
	if units := UnitsFromBook(pos, map[int]bool{42: true, 43: true}, map[string]bool{}); len(units) != 1 || len(units[0].Legs) != 2 || units[0].Units != 2 {
		t.Fatalf("a grouped pair was not a unit: %+v", units)
	}
}

func unitTestLeg(conID int, symbol, expiry, right string, strike, quantity, avgCost float64) rpc.PositionView {
	return rpc.PositionView{Symbol: symbol, SecType: "OPTION", ConID: conID, Exchange: "SMART", Currency: "USD",
		LocalSymbol: fmt.Sprintf("%-6s%s%s%08d", symbol, expiry[2:], right, int(strike*1000)), TradingClass: symbol,
		Quantity: quantity, Multiplier: 100, AvgCost: avgCost, Mark: avgCost / 100, MarketValue: quantity * avgCost,
		Expiry: expiry, Strike: strike, Right: right}
}
