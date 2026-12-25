// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reduction

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestReducePlanLegIsSizedFromTheMarkAndNeverSubmittable(t *testing.T) {
	row := rpc.PositionView{Symbol: "LONG", SecType: "STOCK", ConID: 1, Currency: "USD", Quantity: 100, Mark: 100, MarketValue: 10000, MarketValueBase: new(9000.0)}
	leg := PlanLeg(Candidate{Row: row, Qty: 25})
	if leg.Action != rpc.OrderActionSell || leg.ReduceQuantity != 25 || leg.Notional != 2500 || leg.NotionalBase == nil || *leg.NotionalBase != 2250 || leg.SubmitEligible || leg.PreviewToken != "" {
		t.Fatalf("plan leg = %+v", leg)
	}
	changes := TradeChanges([]rpc.TradeProposalReduceLeg{leg, {ConID: 3, Action: rpc.OrderActionBuy, ReduceQuantity: 50}, {ConID: 4, ReduceQuantity: 5, Blockers: []rpc.TradingBlocker{{Code: "x"}}}})
	if changes[1] != -25 || changes[3] != 50 || len(changes) != 2 {
		t.Fatalf("changes = %+v, want a sale negative, a buy-back positive, a blocked leg left out", changes)
	}
}
