// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

var protectiveExitTestScope = stateio.BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}

func protectiveExitTestDraft(secType, orderType string, qty int) rpc.OrderDraft {
	return rpc.OrderDraft{
		Action:    rpc.OrderActionSell,
		Contract:  rpc.ContractParams{ConID: 5001, Symbol: "SYNA", SecType: secType, Exchange: "SMART", Currency: "EUR"},
		Quantity:  qty,
		OrderType: orderType,
		TIF:       rpc.OrderTIFGTC,
	}
}

func protectiveExitTestPosition(before float64, action string, qty int) rpc.OrderPositionImpact {
	delta := float64(qty)
	if action == rpc.OrderActionSell {
		delta = -delta
	}
	return rpc.OrderPositionImpact{Before: before, After: before + delta, Effect: classifyPositionEffect(before, before+delta)}
}

func protectiveExitTestNotional(base float64) orderNotionalAuthority {
	return orderNotionalAuthority{QuoteNotional: base, ContractCurrency: "EUR", BaseNotional: base, BaseCurrency: "EUR",
		BasePerContract: 1, EvidenceAt: time.Date(2026, 10, 5, 15, 0, 0, 0, time.UTC), Source: orderFXSourceIdentity}
}

// The exemption boundary: only a stock/ETF sell stop that sells at most the
// long position, with complete current inventory and no competing sell,
// passes the order cap in force and the apparent-exit short re-read. The cap
// here scales with the book: 5% of NLV 240,000 EUR is 12,000 EUR.
func TestProtectiveStockExitExemptionBoundary(t *testing.T) {
	t.Parallel()
	current := protectiveExitInventory{Current: true}
	cases := []struct {
		name     string
		edit     func(*risk.ConstitutionOrderLimits)
		draft    rpc.OrderDraft
		position rpc.OrderPositionImpact
		notional float64
		inv      protectiveExitInventory
		wantErr  string
	}{
		{name: "whole-position trailing stop passes both gates", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 4000),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4000), notional: 30000, inv: current},
		// A stop that would take the cover from a short option keeps the
		// cap; one that only shrinks a working stop is never held back.
		{name: "whole-position stop on shares under sold calls keeps the cap", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 4000),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4000), notional: 30000,
			inv:     protectiveExitInventory{Current: true, CoverRefusal: "this sale would leave 40 short calls on SYN uncovered"},
			wantErr: "leaves every short option covered, and this sale would leave 40 short calls on SYN uncovered"},
		{name: "a shrink of a working stop passes whatever it covers", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 3000),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 3000), notional: 22500,
			inv: protectiveExitInventory{Current: true, ReducesWorkingStop: true, CoverRefusal: "this sale would leave 40 short calls on SYN uncovered"}},
		{name: "trail limit is a stop", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAILLIMIT, 4000),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4000), notional: 30000, inv: current},
		{name: "ETF stop", draft: protectiveExitTestDraft("ETF", rpc.OrderTypeTRAIL, 300),
			position: protectiveExitTestPosition(300, rpc.OrderActionSell, 300), notional: 25000, inv: current},
		{name: "partial stop with a hand sale that fits", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 2000),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 2000), notional: 15000, inv: protectiveExitInventory{Current: true, OtherWorkingSameSide: 2000}},
		{name: "limit sell keeps the notional cap", draft: protectiveExitTestDraft("STK", rpc.OrderTypeLMT, 4000),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4000), notional: 30000, inv: current, wantErr: "order cap in force 12,000 EUR (5% of NLV 240,000 EUR"},
		// A sale of at most the confirmed long position, of any order type,
		// is admitted whatever else is working and whether or not the
		// open-order inventory can be read (TestHeldLongExitAdmission). Only
		// a sale above the position needs allow_stock_short.
		{name: "small limit sell of a held long passes", draft: protectiveExitTestDraft("STK", rpc.OrderTypeLMT, 10),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 10), notional: 75, inv: current},
		{name: "limit sell beside a competing sell beyond the position is admitted", draft: protectiveExitTestDraft("STK", rpc.OrderTypeLMT, 100),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 100), notional: 750, inv: protectiveExitInventory{Current: true, OtherWorkingSameSide: 3901}},
		{name: "limit sell without the open-order inventory is admitted", draft: protectiveExitTestDraft("STK", rpc.OrderTypeLMT, 10),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 10), notional: 75, inv: protectiveExitInventory{}},
		{name: "limit sell above the position needs allow_stock_short", draft: protectiveExitTestDraft("STK", rpc.OrderTypeLMT, 4001),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4001), notional: 7.5, inv: current, wantErr: "allow_stock_short"},
		{name: "flat position", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 10),
			position: protectiveExitTestPosition(0, rpc.OrderActionSell, 10), notional: 75, inv: current, wantErr: "allow_stock_short"},
		{name: "short position", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 4000),
			position: protectiveExitTestPosition(-50, rpc.OrderActionSell, 4000), notional: 30000, inv: current, wantErr: "order cap in force 12,000 EUR (5% of NLV 240,000 EUR"},
		{name: "quantity above the position", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 4001),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4001), notional: 30007.5, inv: current, wantErr: "order cap in force 12,000 EUR (5% of NLV 240,000 EUR"},
		{name: "another working sell exceeds the position", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 4000),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4000), notional: 30000, inv: protectiveExitInventory{Current: true, OtherWorkingSameSide: 1}, wantErr: "order cap in force 12,000 EUR (5% of NLV 240,000 EUR"},
		{name: "small stop with a competing sell is admitted under the cap", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 100),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 100), notional: 750, inv: protectiveExitInventory{Current: true, OtherWorkingSameSide: 3901}},
		{name: "stale inventory fails closed", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 4000),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4000), notional: 30000, inv: protectiveExitInventory{}, wantErr: "order cap in force 12,000 EUR (5% of NLV 240,000 EUR"},
		{name: "a shrink of a working stop passes despite a hand sale", draft: protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 3000),
			position: protectiveExitTestPosition(3000, rpc.OrderActionSell, 3000), notional: 22500, inv: protectiveExitInventory{Current: true, OtherWorkingSameSide: 1000, ReducesWorkingStop: true}},
		{name: "buy stop is not an exit of a long", draft: func() rpc.OrderDraft {
			d := protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 4000)
			d.Action = rpc.OrderActionBuy
			return d
		}(), position: protectiveExitTestPosition(-4000, rpc.OrderActionBuy, 4000), notional: 30000, inv: current, wantErr: "order cap in force 12,000 EUR (5% of NLV 240,000 EUR"},
		{name: "option sell stop is unaffected", draft: func() rpc.OrderDraft {
			d := protectiveExitTestDraft("OPT", rpc.OrderTypeTRAIL, 5)
			d.Contract.Right, d.Contract.Strike, d.Contract.Expiry, d.Contract.Multiplier = "C", 50, "20261120", 100
			return d
		}(), position: protectiveExitTestPosition(5, rpc.OrderActionSell, 5), notional: 20000, inv: current, wantErr: "order cap in force 12,000 EUR (5% of NLV 240,000 EUR"},
		{name: "option contract cap is unaffected", edit: func(o *risk.ConstitutionOrderLimits) { o.MaxOptionContracts = new(2) }, draft: func() rpc.OrderDraft {
			d := protectiveExitTestDraft("OPT", rpc.OrderTypeTRAIL, 5)
			d.Contract.Right, d.Contract.Strike, d.Contract.Expiry, d.Contract.Multiplier = "C", 50, "20261120", 100
			return d
		}(), position: protectiveExitTestPosition(5, rpc.OrderActionSell, 5), notional: 500, inv: current, wantErr: "max_option_contracts"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			table := testOrderLimitsTable(10000)
			if tc.edit != nil {
				tc.edit(table)
			}
			limits := risk.EvaluateOrderLimits(table, "EUR", risk.OrderLimitsNLV{Base: 240000, AsOf: time.Now()}, nil, "")
			err := validateOrderRiskAuthority(limits, tc.draft, tc.position, protectiveExitTestNotional(tc.notional), "EUR", tc.inv, bookdelta.Evidence{})
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("err = %v, want the protective exit to pass", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want a refusal naming %s", err, tc.wantErr)
			}
		})
	}
}

// If the confirmed position size is 70, one must be able to sell 70. A sell
// of at most the confirmed long position of its exact contract is admitted
// for a stock, ETF, option, bill or bond, whatever else is working on it,
// Canary's own full-position stop and hand orders in TWS included, and
// whether or not the open-order inventory can be read. A sale above the
// position, a flat-position sell and a short open keep allow_stock_short and
// allow_option_sell_to_open. The notional cap (12,000 EUR here) and the
// option contract cap still apply: the table lifts the contract cap to
// isolate the admission.
func TestHeldLongExitAdmission(t *testing.T) {
	t.Parallel()
	call := func(orderType string, qty int) rpc.OrderDraft {
		d := protectiveExitTestDraft("OPT", orderType, qty)
		d.Contract.ConID, d.Contract.Right, d.Contract.Strike, d.Contract.Expiry, d.Contract.Multiplier = 5002, "C", 120, "20261120", 100
		return d
	}
	bond := func(secType string, qty int) rpc.OrderDraft {
		d := protectiveExitTestDraft(secType, rpc.OrderTypeLMT, qty)
		d.Contract.ConID = 5003
		d.Bond = &rpc.OrderBondTerms{Instrument: rpc.OrderBondInstrumentByIdentifier, Maturity: "2027-06-30", FacePerUnit: 1}
		return d
	}
	none := protectiveExitInventory{Current: true}
	cases := []struct {
		name     string
		draft    rpc.OrderDraft
		position rpc.OrderPositionImpact
		notional float64
		inv      protectiveExitInventory
		wantErr  string
	}{
		{name: "70 of 70 held calls with no working orders", draft: call(rpc.OrderTypeLMT, 70),
			position: protectiveExitTestPosition(70, rpc.OrderActionSell, 70), notional: 10500, inv: none},
		{name: "70 of 70 held calls while a full-position stop is working", draft: call(rpc.OrderTypeLMT, 70),
			position: protectiveExitTestPosition(70, rpc.OrderActionSell, 70), notional: 10500, inv: protectiveExitInventory{Current: true, OtherWorkingSameSide: 70}},
		{name: "70 of 70 held calls without the open-order inventory", draft: call(rpc.OrderTypeLMT, 70),
			position: protectiveExitTestPosition(70, rpc.OrderActionSell, 70), notional: 10500, inv: protectiveExitInventory{}},
		{name: "a partial close of the calls beside a hand sale", draft: call(rpc.OrderTypeTRAILLIMIT, 30),
			position: protectiveExitTestPosition(70, rpc.OrderActionSell, 30), notional: 4500, inv: protectiveExitInventory{Current: true, OtherWorkingSameSide: 70}},
		{name: "71 of 70 held calls is a sell-to-open", draft: call(rpc.OrderTypeLMT, 71),
			position: protectiveExitTestPosition(70, rpc.OrderActionSell, 71), notional: 10650, inv: none, wantErr: "allow_option_sell_to_open"},
		{name: "a short option open is still refused", draft: call(rpc.OrderTypeLMT, 5),
			position: protectiveExitTestPosition(0, rpc.OrderActionSell, 5), notional: 750, inv: none, wantErr: "allow_option_sell_to_open"},
		{name: "stock full close while Canary's full-position stop is working", draft: protectiveExitTestDraft("STK", rpc.OrderTypeLMT, 4000),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4000), notional: 10000, inv: protectiveExitInventory{Current: true, OtherWorkingSameSide: 4000}},
		{name: "ETF full close beside a hand sale of the whole line", draft: protectiveExitTestDraft("ETF", rpc.OrderTypeLMT, 300),
			position: protectiveExitTestPosition(300, rpc.OrderActionSell, 300), notional: 9000, inv: protectiveExitInventory{Current: true, OtherWorkingSameSide: 300}},
		{name: "4001 of 4000 shares is a flip", draft: protectiveExitTestDraft("STK", rpc.OrderTypeLMT, 4001),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4001), notional: 10002.5, inv: none, wantErr: "allow_stock_short"},
		{name: "bond sale of the held face beside another working sale", draft: bond("BOND", 10000),
			position: protectiveExitTestPosition(10000, rpc.OrderActionSell, 10000), notional: 9842, inv: protectiveExitInventory{Current: true, OtherWorkingSameSide: 10000}},
		{name: "bill sale of the held face without the open-order inventory", draft: bond("BILL", 10000),
			position: protectiveExitTestPosition(10000, rpc.OrderActionSell, 10000), notional: 9900, inv: protectiveExitInventory{}},
		{name: "bond sale above the held face is a flip", draft: bond("BOND", 10001),
			position: protectiveExitTestPosition(10000, rpc.OrderActionSell, 10001), notional: 9843, inv: none, wantErr: "opens or flips a short"},
		{name: "the notional cap still binds a full close", draft: protectiveExitTestDraft("STK", rpc.OrderTypeLMT, 4000),
			position: protectiveExitTestPosition(4000, rpc.OrderActionSell, 4000), notional: 30000, inv: none, wantErr: "order cap in force 12,000 EUR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			table := testOrderLimitsTable(10000)
			table.MaxOptionContracts = new(100)
			limits := risk.EvaluateOrderLimits(table, "EUR", risk.OrderLimitsNLV{Base: 240000, AsOf: time.Now()}, nil, "")
			err := validateOrderRiskAuthority(limits, tc.draft, tc.position, protectiveExitTestNotional(tc.notional), "EUR", tc.inv, bookdelta.Evidence{})
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("err = %v, want the sale of a held long admitted", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want a refusal naming %s", err, tc.wantErr)
			}
		})
	}
}

// The admission rests on a confirmed position: every position read for an
// order (preview, admission and the wire guard) passes
// confirmedPositionProjection first, and a stale, incomplete or foreign
// projection refuses the order there in plain words before any rule reads
// position.Before.
func TestHeldLongExitNeedsAConfirmedPosition(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 10, 12, 18, 0, 0, 0, time.UTC)
	held := []*ibkrlib.RawPosition{{Account: "DU1234567", Position: 70, Contract: ibkrlib.Contract{ConID: 5002, Symbol: "SYNA", SecType: "OPT", Currency: "EUR"}}}
	cases := []struct {
		name       string
		projection ibkrlib.PortfolioProjectionBinding
		wantErr    string
	}{
		{name: "a current projection confirms the position",
			projection: ibkrlib.PortfolioProjectionBinding{Positions: held, Health: ibkrlib.PortfolioStreamHealth{Account: "DU1234567", InitialCompletedAt: now.Add(-time.Minute)}}},
		{name: "a stale receipt refuses",
			projection: ibkrlib.PortfolioProjectionBinding{Positions: held, Health: ibkrlib.PortfolioStreamHealth{Account: "DU1234567", InitialCompletedAt: now.Add(-portfolioStreamReceiptMaxAge - time.Second)}},
			wantErr:    "current account-scoped portfolio evidence is stale; refresh and preview again"},
		{name: "an incomplete download refuses",
			projection: ibkrlib.PortfolioProjectionBinding{Positions: held, Health: ibkrlib.PortfolioStreamHealth{Account: "DU1234567"}},
			wantErr:    "current account-scoped portfolio evidence is unavailable; refresh and preview again"},
		{name: "a short download refuses",
			projection: ibkrlib.PortfolioProjectionBinding{Positions: held, Health: ibkrlib.PortfolioStreamHealth{Account: "DU1234567", InitialCompletedAt: now.Add(-time.Minute), DownloadShortAt: now.Add(-time.Minute)}},
			wantErr:    "current account-scoped portfolio evidence is unavailable; refresh and preview again"},
		{name: "another account's rows refuse",
			projection: ibkrlib.PortfolioProjectionBinding{Positions: []*ibkrlib.RawPosition{{Account: "DU7654321", Position: 70, Contract: held[0].Contract}}, Health: ibkrlib.PortfolioStreamHealth{Account: "DU1234567", InitialCompletedAt: now.Add(-time.Minute)}},
			wantErr:    "portfolio evidence belongs to another account; refresh and preview again"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := confirmedPositionProjection(protectiveExitTestScope, tc.projection, now)
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("err = %v, want the projection confirmed", err)
			case tc.wantErr != "" && (err == nil || !errors.Is(err, ErrTradingDisabled) || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("err = %v, want a trading-disabled refusal saying %q", err, tc.wantErr)
			}
		})
	}
}

func protectiveExitTestOrder(orderID, permID int, action, orderType string, qty float64) ibkrlib.OrderLifecycleEvent {
	return ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: orderID, PermID: permID, Account: "DU1234567",
		Symbol: "SYNA", SecType: "STK", ConID: 5001, Currency: "EUR", Action: action, OrderType: orderType,
		TotalQuantity: qty, Remaining: qty, Status: "Submitted"}
}

// The inventory counts every other working sell for the exact contract, hand
// orders included, and excludes the replace target, buys, other contracts,
// other accounts and finished orders.
func TestProtectiveExitInventoryCountsCompetingSells(t *testing.T) {
	t.Parallel()
	other := protectiveExitTestOrder(0, 7002, rpc.OrderActionSell, rpc.OrderTypeTRAIL, 400)
	other.ConID, other.Symbol = 5002, "SYNB"
	foreign := protectiveExitTestOrder(0, 7003, rpc.OrderActionSell, rpc.OrderTypeLMT, 900)
	foreign.Account = "DU7654321"
	filled := protectiveExitTestOrder(0, 7004, rpc.OrderActionSell, rpc.OrderTypeLMT, 50)
	filled.Status, filled.Filled, filled.Remaining = "Filled", 50, 0
	snapshot := ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: time.Now(), Orders: []ibkrlib.OrderLifecycleEvent{
		protectiveExitTestOrder(11, 7000, rpc.OrderActionSell, rpc.OrderTypeTRAIL, 4000), // the replace target
		protectiveExitTestOrder(0, 7001, rpc.OrderActionSell, rpc.OrderTypeLMT, 1200),    // a hand sale in TWS
		protectiveExitTestOrder(0, 7005, rpc.OrderActionBuy, rpc.OrderTypeLMT, 300),
		other, foreign, filled,
	}}
	draft := protectiveExitTestDraft("STK", rpc.OrderTypeTRAIL, 2800)
	inv := protectiveExitInventoryFromSnapshot(snapshot, journalInventory{}, protectiveExitTestScope, draft, orderPreviewReplaceTarget{ReservedOrderID: 11, PermID: 7000})
	if !inv.Current || inv.OtherWorkingSameSide != 1200 || !inv.ReducesWorkingStop {
		t.Fatalf("modify inventory = %+v, want current, 1200 competing, a reduction of the working stop", inv)
	}
	place := protectiveExitInventoryFromSnapshot(snapshot, journalInventory{}, protectiveExitTestScope, draft, orderPreviewReplaceTarget{})
	if place.OtherWorkingSameSide != 5200 || place.ReducesWorkingStop {
		t.Fatalf("place inventory = %+v, want 5200 competing and no reduction", place)
	}
}

// The inventory follows the order's direction and class: beside a
// buy-to-close of a short option it counts the other working buys on that
// exact option (a buy without a ConID that names the underlying counts, a
// sell or another option does not), and beside a strategy combo it counts
// per leg in each leg's direction.
func TestProtectiveExitInventoryFollowsTheOrdersDirection(t *testing.T) {
	t.Parallel()
	optionOrder := func(permID int, conID int, action string, qty float64) ibkrlib.OrderLifecycleEvent {
		o := protectiveExitTestOrder(0, permID, action, rpc.OrderTypeLMT, qty)
		o.SecType, o.ConID, o.Symbol, o.Expiry, o.Strike, o.Right = "OPT", conID, "SYNB", "20261218", 75, "P"
		return o
	}
	handBuy := optionOrder(8004, 0, rpc.OrderActionBuy, 1) // a hand order the API reports without a ConID
	snapshot := ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: time.Now(), Orders: []ibkrlib.OrderLifecycleEvent{
		optionOrder(8001, deltaTestShortPuts, rpc.OrderActionBuy, 3),
		optionOrder(8002, deltaTestShortPuts, rpc.OrderActionSell, 2),
		optionOrder(8003, deltaTestLongCalls, rpc.OrderActionBuy, 4),
		handBuy,
	}}
	buyBack := deltaTestOptionDraft(deltaTestShortPuts, "P", rpc.OrderActionBuy, 8)
	inv := protectiveExitInventoryFromSnapshot(snapshot, journalInventory{}, deltaTestScope, buyBack, orderPreviewReplaceTarget{})
	if !inv.Current || inv.OtherWorkingSameSide != 4 || inv.OtherWorkingSameSideByLeg != nil {
		t.Fatalf("buy-back inventory = %+v, want 4 competing buys (3 on the contract, 1 hand order without a ConID)", inv)
	}
	sellCalls := deltaTestOptionDraft(deltaTestLongCalls, "C", rpc.OrderActionSell, 8)
	if inv := protectiveExitInventoryFromSnapshot(snapshot, journalInventory{}, deltaTestScope, sellCalls, orderPreviewReplaceTarget{}); inv.OtherWorkingSameSide != 0 {
		t.Fatalf("sell inventory = %+v, want no competing sells", inv)
	}
	stock := deltaTestStockDraft(rpc.OrderActionBuy, 100)
	if inv := protectiveExitInventoryFromSnapshot(snapshot, journalInventory{}, deltaTestScope, stock, orderPreviewReplaceTarget{}); inv.OtherWorkingSameSide != 0 {
		t.Fatalf("stock inventory = %+v, want option orders not to count against the stock", inv)
	}
	combo, _ := deltaTestStrategyDraft(8, deltaTestLeg(deltaTestLongCalls, 1, rpc.OrderActionSell, 8, 8), deltaTestLeg(deltaTestShortPuts, -1, rpc.OrderActionBuy, 8, -8))
	inv = protectiveExitInventoryFromSnapshot(snapshot, journalInventory{}, deltaTestScope, combo, orderPreviewReplaceTarget{})
	if !inv.Current || inv.OtherWorkingSameSideByLeg[deltaTestLongCalls] != 0 || inv.OtherWorkingSameSideByLeg[deltaTestShortPuts] != 4 ||
		inv.otherWorkingSameSide(deltaTestShortPuts) != 4 {
		t.Fatalf("combo inventory = %+v, want per-leg counts in each leg's direction (calls sold: 0; puts bought back: 3 on the contract plus the hand buy without a ConID)", inv)
	}

	// A working combo with unknown legs cannot establish option capacity:
	// its units do not bound its per-leg quantities. It does not affect stock.
	bag := protectiveExitTestOrder(0, 8005, rpc.OrderActionSell, rpc.OrderTypeLMT, 2)
	bag.SecType, bag.ConID, bag.Symbol = "BAG", 0, "SYNB"
	snapshot.Orders = append(snapshot.Orders, bag)
	if inv := protectiveExitInventoryFromSnapshot(snapshot, journalInventory{}, deltaTestScope, buyBack, orderPreviewReplaceTarget{}); !math.IsNaN(inv.OtherWorkingSameSide) {
		t.Fatalf("buy-back inventory with an unknown combo = %+v, want unproven capacity", inv)
	}
	if inv := protectiveExitInventoryFromSnapshot(snapshot, journalInventory{}, deltaTestScope, sellCalls, orderPreviewReplaceTarget{}); !math.IsNaN(inv.OtherWorkingSameSide) {
		t.Fatalf("sell inventory with an unknown combo = %+v, want unproven capacity", inv)
	}
	if inv := protectiveExitInventoryFromSnapshot(snapshot, journalInventory{}, deltaTestScope, stock, orderPreviewReplaceTarget{}); inv.OtherWorkingSameSide != 0 {
		t.Fatalf("stock inventory with a working combo = %+v, want the combo not to count against the stock", inv)
	}
	if inv := protectiveExitInventoryFromSnapshot(snapshot, journalInventory{}, deltaTestScope, combo, orderPreviewReplaceTarget{}); !math.IsNaN(inv.OtherWorkingSameSideByLeg[deltaTestLongCalls]) || !math.IsNaN(inv.OtherWorkingSameSideByLeg[deltaTestShortPuts]) {
		t.Fatalf("combo inventory with an unknown combo = %+v, want unproven capacity on every leg", inv)
	}
}

func protectiveExitTestRow() rpc.TradeProposal {
	return rpc.TradeProposal{Key: "trailing_stop:synthetic", Revision: "sha256:synthetic", State: rpc.TradeProposalStateGenerated,
		Bucket: rpc.TradeProposalBucketTrailingStop, Symbol: "SYNA", SecType: "STK", Action: rpc.OrderActionSell, Quantity: 4000,
		PositionQuantity: 4000, PositionEffect: rpc.OrderPositionEffectClose, OrderType: rpc.OrderTypeTRAIL, TIF: rpc.OrderTIFGTC,
		Contract: rpc.ContractParams{ConID: 5001, Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "EUR"},
		Trail:    &rpc.OrderTrailSpec{OffsetType: rpc.OrderTrailOffsetPercent, TrailingPercent: new(8.0), InitialStopPrice: 6.9}}
}

// A trailing-stop row no longer reads ready when its placement would be
// refused: a competing hand sale makes it not executable with a plain
// message, an unreadable inventory makes it wait for the broker, and a clean
// inventory leaves it ready.
func TestTrailingStopRowReadinessFollowsTheExemption(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 10, 5, 15, 40, 0, 0, time.UTC)
	cases := []struct {
		name      string
		inventory func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error)
		code      string
		readiness string
		message   string
	}{
		{name: "clean inventory", readiness: rpc.ReadinessReady,
			inventory: func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
				return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: at}, protectiveExitTestScope, nil
			}},
		{name: "hand sale in TWS", code: protectiveExitCompetingSellCode, readiness: rpc.ReadinessNotExecutable, message: "another working sell order already covers 1000",
			inventory: func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
				return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: at, Orders: []ibkrlib.OrderLifecycleEvent{
					protectiveExitTestOrder(0, 7001, rpc.OrderActionSell, rpc.OrderTypeLMT, 1000)}}, protectiveExitTestScope, nil
			}},
		{name: "inventory unavailable", code: protectiveExitInventoryUnavailableCode, readiness: rpc.ReadinessBrokerUnavailable, message: "cannot read the broker's open orders",
			inventory: func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
				return ibkrlib.OpenOrderSnapshot{}, protectiveExitTestScope, errors.New("synthetic outage")
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := readinessPreviewServer(t, t.TempDir(), at)
			srv.testSeams.openOrderInventoryForTest = tc.inventory
			engine := &proposalEngine{server: srv, now: srv.now, scope: func() stateio.BrokerScope { return protectiveExitTestScope }}
			row := protectiveExitTestRow()
			var book protectiveExitBook
			if b, ok := engine.protectiveExitRowBlocker(context.Background(), row, &book); ok {
				proposalBlockWith(&row, []rpc.TradingBlocker{b})
			}
			if tc.code == "" {
				if row.State == rpc.TradeProposalStateBlocked || len(row.Blockers) != 0 {
					t.Fatalf("row = %+v, want it unblocked", row)
				}
			} else if row.State != rpc.TradeProposalStateBlocked || len(row.Blockers) != 1 || row.Blockers[0].Code != tc.code {
				t.Fatalf("row blockers = %+v, want %s", row.Blockers, tc.code)
			}
			r := engine.classifyReadiness(row, row.Blockers, false, readinessSessions{})
			if r.Code != tc.readiness || !strings.Contains(r.Message, tc.message) {
				t.Fatalf("readiness = %+v, want %s naming %q", r, tc.readiness, tc.message)
			}
		})
	}
	// With allow_stock_short the row reads no exemption blocker: the notional
	// cap decides at preview from exact FX evidence.
	if _, ok := protectiveExitProposalBlocker(true, protectiveExitTestRow(), protectiveExitInventory{}); ok {
		t.Fatal("allow_stock_short row must not carry an exemption blocker")
	}
}

// Canary's own journal rows complete the cached snapshot: a combo it placed
// counts only against the legs the journal names (a hand combo against every
// leg); an unpaired open row placed up to journalInventoryMargin before the
// snapshot completed counts, an older one not; and a snapshot row the broker
// already stamped with a PermID pairs with the journal row that has not seen
// it yet, so the order is not counted twice.
func TestProtectiveExitInventoryPairsCanarysOwnRows(t *testing.T) {
	t.Parallel()
	asOf := time.Date(2026, 10, 7, 12, 0, 0, 0, time.UTC)
	view := func(ref string, orderID int, secType, action string, conID int, qty float64, updated time.Time) rpc.OrderView {
		return rpc.OrderView{OrderRef: ref, ReservedOrderID: orderID, ClientID: 31, Account: deltaTestScope.Account, Mode: deltaTestScope.Mode,
			Symbol: "SYNB", SecType: secType, ConID: conID, Action: action, Quantity: qty, Open: true, UpdatedAt: updated}
	}
	buyBack := deltaTestOptionDraft(deltaTestShortPuts, "P", rpc.OrderActionBuy, 8)
	sellCalls := deltaTestOptionDraft(deltaTestLongCalls, "C", rpc.OrderActionSell, 8)
	empty := ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: asOf}

	// A call-spread close Canary placed after the snapshot: its legs are known.
	journal := journalInventory{
		views: []rpc.OrderView{view("combo-calls", 2001, "BAG", rpc.OrderActionSell, 0, 2, asOf.Add(time.Second))},
		legsByRef: map[string]map[int]rpc.StrategyOrderLeg{"combo-calls": {
			deltaTestLongCalls: {Ratio: 1, Action: rpc.OrderActionSell}, deltaTestShortCalls: {Ratio: -1, Action: rpc.OrderActionBuy},
		}},
	}
	if inv := protectiveExitInventoryFromSnapshot(empty, journal, deltaTestScope, buyBack, orderPreviewReplaceTarget{}); inv.OtherWorkingSameSide != 0 {
		t.Fatalf("a put buy-back beside Canary's call-spread close = %+v, want nothing competing", inv)
	}
	if inv := protectiveExitInventoryFromSnapshot(empty, journal, deltaTestScope, sellCalls, orderPreviewReplaceTarget{}); inv.OtherWorkingSameSide != 2 {
		t.Fatalf("a call sale beside Canary's call-spread close = %+v, want its 2 units", inv)
	}

	// An unpaired buy-back placed 5 s before the snapshot completed, inside
	// the flight's budget, counts; one older than the budget does not.
	journal = journalInventory{views: []rpc.OrderView{
		view("buy-recent", 2002, "OPT", rpc.OrderActionBuy, deltaTestShortPuts, 3, asOf.Add(-5*time.Second)),
		view("buy-old", 2003, "OPT", rpc.OrderActionBuy, deltaTestShortPuts, 2, asOf.Add(-journalInventoryMargin-time.Second)),
	}}
	if inv := protectiveExitInventoryFromSnapshot(empty, journal, deltaTestScope, buyBack, orderPreviewReplaceTarget{}); inv.OtherWorkingSameSide != 3 {
		t.Fatalf("unpaired journal rows = %+v, want the recent buy-back (3) counted and the old one not", inv)
	}

	// The broker stamped the row with a PermID the journal has not seen: it
	// pairs by order id and counts once.
	stamped := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 2002, PermID: 9001, ClientIDPresent: true, ClientID: 31, Account: deltaTestScope.Account,
		Symbol: "SYNB", SecType: "OPT", ConID: deltaTestShortPuts, Currency: "EUR", Action: rpc.OrderActionBuy, OrderType: rpc.OrderTypeLMT, TotalQuantity: 3, Remaining: 3, Status: "Submitted"}
	snapshot := ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: asOf, Orders: []ibkrlib.OrderLifecycleEvent{stamped}}
	journal = journalInventory{views: []rpc.OrderView{view("buy-recent", 2002, "OPT", rpc.OrderActionBuy, deltaTestShortPuts, 3, asOf.Add(time.Second))}}
	if inv := protectiveExitInventoryFromSnapshot(snapshot, journal, deltaTestScope, buyBack, orderPreviewReplaceTarget{}); inv.OtherWorkingSameSide != 3 {
		t.Fatalf("a stamped snapshot row with its unstamped journal row = %+v, want counted once (3)", inv)
	}
}

// A snapshot row pairs with a journal row by PermID when both carry one;
// without one, the session order id and client id pair them only for an
// identical intent: the same contract, action and quantity. Session ids
// repeat after a TWS id reset, so a same-id row on another contract or with
// another quantity must not pair with a still-open unacknowledged row.
func TestOpenOrderSnapshotEventMatchesPairsOnlyAnIdenticalIntent(t *testing.T) {
	t.Parallel()
	view := rpc.OrderView{OrderRef: "buy-recent", ReservedOrderID: 2002, ClientID: 31, Symbol: "SYNB", SecType: "OPT", ConID: deltaTestShortPuts, Action: rpc.OrderActionBuy, Quantity: 3}
	row := func(conID int, action string, qty float64) ibkrlib.OrderLifecycleEvent {
		return ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 2002, PermID: 9001, ClientIDPresent: true, ClientID: 31,
			Symbol: "SYNB", SecType: "OPT", ConID: conID, Action: action, TotalQuantity: qty, Remaining: qty}
	}
	if !openOrderSnapshotEventMatches(row(deltaTestShortPuts, rpc.OrderActionBuy, 3), view) {
		t.Fatal("the stamped row with the same contract, action and quantity must pair by order id")
	}
	if openOrderSnapshotEventMatches(row(deltaTestLongCalls, rpc.OrderActionBuy, 3), view) {
		t.Fatal("a same-id row on another contract paired: a reused session id mis-paired an unacknowledged send")
	}
	if openOrderSnapshotEventMatches(row(deltaTestShortPuts, rpc.OrderActionBuy, 4), view) {
		t.Fatal("a same-id row with another quantity paired")
	}
	if openOrderSnapshotEventMatches(row(deltaTestShortPuts, rpc.OrderActionSell, 3), view) {
		t.Fatal("a same-id row in the other direction paired")
	}
	stamped := view
	stamped.PermID = 9001
	if !openOrderSnapshotEventMatches(row(deltaTestLongCalls, rpc.OrderActionSell, 7), stamped) {
		t.Fatal("matching PermIDs must pair whatever the row says")
	}
	bare := row(0, rpc.OrderActionBuy, 3)
	if !openOrderSnapshotEventMatches(bare, view) {
		t.Fatal("a row without a ConID on the same symbol, type, action and quantity must pair")
	}
}

// A stop that buys back a short waits while other buy orders already cover it,
// whoever placed them, and while the broker's orders cannot be read.
func TestAShortsStopWaitsForOrdersThatAlreadyBuyItBack(t *testing.T) {
	at := time.Date(2026, 7, 10, 14, 0, 0, 0, time.UTC)
	inventory := func(orders ...ibkrlib.OrderLifecycleEvent) func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
		return func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
			return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: at, Orders: orders}, protectiveExitTestScope, nil
		}
	}
	for _, tc := range []struct {
		name string
		held float64
		qty  int
		read func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error)
		code string
	}{
		{"nothing else working", -1000, 1000, inventory(), ""},
		{"a fixed stop covers it all", -1000, 1000, inventory(protectiveExitTestOrder(0, 7001, rpc.OrderActionBuy, "STP", 1000)), protectiveExitCompetingBuyCode},
		{"a limit covers part of it", -1000, 1000, inventory(protectiveExitTestOrder(0, 7001, rpc.OrderActionBuy, rpc.OrderTypeLMT, 400)), protectiveExitCompetingBuyCode},
		{"both fit in the short", -1000, 600, inventory(protectiveExitTestOrder(0, 7001, rpc.OrderActionBuy, "STP", 400)), ""},
		{"a sell does not compete", -1000, 1000, inventory(protectiveExitTestOrder(0, 7001, rpc.OrderActionSell, rpc.OrderTypeLMT, 1000)), ""},
		{"the orders cannot be read", -1000, 1000, func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
			return ibkrlib.OpenOrderSnapshot{}, protectiveExitTestScope, errors.New("synthetic outage")
		}, protectiveExitInventoryUnavailableCode},
		{"a long line is not its business", 1000, 1000, inventory(protectiveExitTestOrder(0, 7001, rpc.OrderActionBuy, "STP", 1000)), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := readinessPreviewServer(t, t.TempDir(), at)
			srv.testSeams.openOrderInventoryForTest = tc.read
			engine := &proposalEngine{server: srv, now: srv.now, scope: func() stateio.BrokerScope { return protectiveExitTestScope }}
			row := protectiveExitTestRow()
			row.Action, row.PositionQuantity, row.Quantity = rpc.OrderActionBuy, tc.held, tc.qty
			got := ""
			if blockers := engine.shortStopOrderBlockers(t.Context(), row, true); len(blockers) > 0 {
				got = blockers[0].Code
			}
			if got != tc.code {
				t.Fatalf("blocker %q, want %q", got, tc.code)
			}
		})
	}
}
