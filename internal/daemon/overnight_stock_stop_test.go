// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// A stock trailing stop is not seeded in the US night session, whatever the
// phase of the stock's last trade, and is seeded in the pre-market, regular
// and after-hours sessions and on a listing the night session does not cover.
func TestStockTrailingStopIsNotSeededInTheNightSession(t *testing.T) {
	newYork, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	at := func(day, hour, minute int) time.Time { return time.Date(2026, 12, day, hour, minute, 0, 0, newYork) }
	usStock := rpc.PositionView{
		Symbol: "SYNA", ConID: 900001, SecType: "STK", Currency: "USD", PrimaryExch: "NASDAQ",
		Quantity: 100, Mark: 200, Bid: new(199.5), Ask: new(200.5), MarketValue: 20000,
		TradePhase: "post_market", // no trade yet tonight: the last one was after hours
	}
	xetraStock := usStock
	xetraStock.Symbol, xetraStock.Currency, xetraStock.PrimaryExch = "SYNE", "EUR", "IBIS"
	stockSpelled := usStock
	stockSpelled.SecType = rpc.SecTypeStock
	etf := usStock
	etf.SecType = "ETF"
	smartEURStock := usStock
	smartEURStock.Symbol, smartEURStock.Currency, smartEURStock.PrimaryExch, smartEURStock.Exchange = "SYNF", "EUR", "", "SMART"

	cases := []struct {
		name    string
		row     rpc.PositionView
		now     time.Time
		blocked bool
	}{
		{"night session, Tuesday 23:00", usStock, at(8, 23, 0), true},
		{"night session, Wednesday 03:59", usStock, at(9, 3, 59), true},
		{"night session opening Sunday 21:00", usStock, at(13, 21, 0), true},
		{"night session, sec type STOCK", stockSpelled, at(8, 23, 0), true},
		{"night session, ETF", etf, at(8, 23, 0), true},
		{"pre-market", usStock, at(9, 8, 0), false},
		{"regular", usStock, at(9, 11, 0), false},
		{"after hours", usStock, at(9, 17, 0), false},
		{"the 20:00 pause", usStock, at(9, 20, 30), false},
		{"Saturday", usStock, at(12, 12, 0), false},
		{"Xetra listing at night", xetraStock, at(8, 23, 0), false},
		{"EUR stock on SMART at night", smartEURStock, at(8, 23, 0), false},
	}
	policy := budgetTestPolicy(rpc.BudgetReductionModeActive, 0, 0)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p, ok := trailingStopStockProposal(policy, rpc.ProtectionPolicyStatus{}, tc.row, rpc.TradeProposalSourceFingerprints{}, tc.now, true, 0.01, 0)
			if !ok {
				t.Fatal("no stock trailing stop row")
			}
			blocked := slices.ContainsFunc(p.Blockers, func(b rpc.TradingBlocker) bool { return b.Code == "overnight_stock_quote" })
			if blocked != tc.blocked {
				t.Fatalf("overnight_stock_quote blocker = %v, want %v (blockers %+v)", blocked, tc.blocked, p.Blockers)
			}
		})
	}
}
