// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"math"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A buy stop can gap beyond its trigger; a trailing limit can ratchet its
// limit. Neither current trigger nor stale limit fields may certify cash
// available for a sweep.
func TestCashSweepWorkingBuysRequireAFixedFiniteLimit(t *testing.T) {
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	for _, tc := range []struct {
		name, orderType  string
		price, remaining float64
		bounded          bool
	}{
		{"fixed limit", "LMT", 10, 100, true},
		{"fixed stop limit", "STP LMT", 10, 100, true},
		{"market with stale limit", "MKT", 10, 100, false},
		{"stop market with trigger", "STP", 0, 100, false},
		{"trailing market with trigger", "TRAIL", 0, 100, false},
		{"trailing limit can move", "TRAIL LIMIT", 10, 100, false},
		{"missing order type", "", 10, 100, false},
		{"nonfinite limit", "LMT", math.Inf(1), 100, false},
		{"nonfinite quantity", "LMT", 10, math.NaN(), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			order := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, Status: "Submitted", Account: scope.Account,
				Action: rpc.OrderActionBuy, SecType: "STK", Currency: "USD", OrderType: tc.orderType,
				TotalQuantity: 100, Remaining: tc.remaining, LimitPrice: tc.price, AuxPrice: 10, TrailStopPrice: 10}
			got := CommitmentsFrom([]ibkrlib.OrderLifecycleEvent{order}, nil, scope)
			if tc.bounded {
				if !strings.Contains(got.Unknown["USD"], "commission") || got.Unknown[""] == "" || got.ByCurrency["USD"] != 1000 {
					t.Fatalf("fixed limit commitment = %+v", got)
				}
				return
			}
			if got.Unknown["USD"] == "" || got.ByCurrency["USD"] != 0 {
				t.Fatalf("unbounded buy counted as available cash: %+v", got)
			}
			in := testInput(map[string]float64{"USD": 60000})
			in.Commitments = got
			plan := PlanFor(testPolicy(rpc.CashSweepModeActive, 1e9), in, testNow())
			if cp := currencyOf(t, plan, "USD"); cp.Status.State != rpc.CashSweepStateSettlementUnknown || cp.Side != "" {
				t.Fatalf("sweep planned with an unbounded buy: %+v", cp)
			}
		})
	}
}

// A working bond buy needs its exact durable terms; currency alone cannot
// prove its accrued interest. Fill estimates remain diagnostic, valued at
// the currency's convention; a bill sale counts as a pending redemption.
func TestCashSweepValuesBondOrdersAndFills(t *testing.T) {
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	orders := []ibkrlib.OrderLifecycleEvent{
		{Type: ibkrlib.OrderLifecycleEventOpenOrder, Account: "DU1234567", SecType: "BOND", Currency: "USD", Action: rpc.OrderActionBuy, OrderType: "LMT", TotalQuantity: 10, Remaining: 10, LimitPrice: 99.5, Status: "Submitted"},
		{Type: ibkrlib.OrderLifecycleEventOpenOrder, Account: "DU1234567", SecType: "BOND", Currency: "EUR", Action: rpc.OrderActionBuy, OrderType: "LMT", TotalQuantity: 5000, Remaining: 5000, LimitPrice: 99.8, Status: "Submitted"},
		{Type: ibkrlib.OrderLifecycleEventOpenOrder, Account: "DU1234567", SecType: "BOND", Currency: "CHF", Action: rpc.OrderActionBuy, OrderType: "LMT", TotalQuantity: 5000, Remaining: 5000, LimitPrice: 99.8, Status: "Submitted"},
	}
	got := CommitmentsFrom(orders, nil, scope)
	if len(got.ByCurrency) != 0 || got.Unknown["CHF"] == "" || !strings.Contains(got.Unknown["USD"], "accrued interest") || !strings.Contains(got.Unknown["EUR"], "accrued interest") || got.Unknown[""] == "" {
		t.Fatalf("commitments = %+v", got)
	}
	now := testNow()
	since := SettlementWindowStart(now)
	view := func(ref, action, ccy string) rpc.OrderView {
		return rpc.OrderView{OrderRef: ref, Account: "DU1234567", Mode: "paper", Symbol: "SYNTHB", SecType: "BOND", Currency: ccy, Action: action}
	}
	views := []rpc.OrderView{view("a", rpc.OrderActionSell, "USD"), view("b", rpc.OrderActionBuy, "CAD")}
	events := map[string][]rpc.OrderEvent{
		orderbook.OrderViewKey(views[0]): {{At: now, Filled: 2, AvgFillPrice: 99.5}},
		orderbook.OrderViewKey(views[1]): {{At: now, Filled: 3000, AvgFillPrice: 99.9}},
	}
	settled := SettlementFrom(views, orderbook.OrderRowsForTest(events), scope, since)
	if len(settled.Unknown) != 0 || math.Abs(settled.SaleProceeds["USD"]-1990) > 1e-9 || math.Abs(settled.EquivalentSales["USD"]-1990) > 1e-9 ||
		math.Abs(settled.PurchaseCosts["CAD"]-2997) > 1e-9 || settled.EquivalentSales["CAD"] != 0 {
		t.Fatalf("settlement = %+v", settled)
	}
}
