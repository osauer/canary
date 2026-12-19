// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v4/internal/rpc"
)

// Owner decision 2026-12-06 15:12 CET: a hand-placed order that would leave
// a short option uncovered is refused, whatever its size. The rule needs
// quantities, right and expiry only, so a book without Greeks is judged the
// same. An order that leaves the cover standing, or leaves no more uncovered
// than before, is not this rule's.
func TestAHandPlacedOrderNeverUncoversAShortOption(t *testing.T) {
	t.Parallel()
	leg := func(conID int, right, expiry string, qty float64) rpc.PositionView {
		return rpc.PositionView{Symbol: "SYNB", SecType: rpc.SecTypeOption, ConID: conID, Currency: "EUR", Quantity: qty, Multiplier: 100, Expiry: expiry, Strike: 75, Right: right}
	}
	book := func(shares float64, options ...rpc.PositionView) *rpc.PositionsResult {
		pos := deltaTestPositions()
		pos.Stocks = pos.Stocks[1:]
		if shares != 0 {
			pos.Stocks = append(pos.Stocks, rpc.PositionView{Symbol: "SYNB", SecType: rpc.SecTypeStock, ConID: deltaTestStock, Currency: "EUR", Quantity: shares, Multiplier: 1})
		}
		pos.Options = options
		return pos
	}
	sell := func(conID int, right string, qty int) rpc.OrderDraft {
		return deltaTestOptionDraft(conID, right, rpc.OrderActionSell, qty)
	}
	for _, tc := range []struct {
		name    string
		pos     *rpc.PositionsResult
		draft   rpc.OrderDraft
		working map[int]float64 // other working sales, by contract
		want    string
	}{
		{"the long leg of a bear put spread, two contracts, no Greeks on the book",
			book(0, leg(deltaTestLongPuts, "P", "20261218", 2), leg(deltaTestShortPuts, "P", "20261218", -2)),
			sell(deltaTestLongPuts, "P", 2), nil, "would leave 2 short puts on SYNB uncovered"},
		{"one of two long legs", book(0, leg(deltaTestLongPuts, "P", "20261218", 2), leg(deltaTestShortPuts, "P", "20261218", -2)),
			sell(deltaTestLongPuts, "P", 1), nil, "would leave 1 short put on SYNB uncovered"},
		{"the long leg of a call spread", book(0, leg(deltaTestLongCalls, "C", "20261218", 5), leg(deltaTestShortCalls, "C", "20261218", -5)),
			sell(deltaTestLongCalls, "C", 5), nil, "would leave 5 short calls on SYNB uncovered"},
		{"the stock under covered calls", book(1000, leg(deltaTestShortCalls, "C", "20261218", -8)),
			deltaTestStockDraft(rpc.OrderActionSell, 400), nil, "would leave 2 short calls on SYNB uncovered"},
		{"stock sold down to what the calls need", book(1000, leg(deltaTestShortCalls, "C", "20261218", -8)),
			deltaTestStockDraft(rpc.OrderActionSell, 200), nil, ""},
		{"more long legs than short ones: the spare ones sell", book(0, leg(deltaTestLongCalls, "C", "20261218", 12), leg(deltaTestShortCalls, "C", "20261218", -8)),
			sell(deltaTestLongCalls, "C", 4), nil, ""},
		{"a straddle's leg: nothing is sold against it", book(0, leg(deltaTestLongCalls, "C", "20261218", 3), leg(deltaTestLongPuts, "P", "20261218", 3)),
			sell(deltaTestLongCalls, "C", 3), nil, ""},
		{"buying the short leg back", book(0, leg(deltaTestLongPuts, "P", "20261218", 2), leg(deltaTestShortPuts, "P", "20261218", -2)),
			deltaTestOptionDraft(deltaTestShortPuts, "P", rpc.OrderActionBuy, 2), nil, ""},
		{"a long that expires before the short covered nothing, so its sale uncovers nothing",
			book(0, leg(deltaTestLongCalls, "C", "20261120", 8), leg(deltaTestShortCalls, "C", "20261218", -8)),
			sell(deltaTestLongCalls, "C", 8), nil, ""},
		{"a long put while calls are sold against stock", book(800, leg(deltaTestShortCalls, "C", "20261218", -8), leg(deltaTestLongPuts, "P", "20261218", 4)),
			sell(deltaTestLongPuts, "P", 4), nil, ""},
		// Working orders on another contract of the name count as filled.
		{"the long call, while a sale of the shares that also cover the short call is working",
			book(100, leg(deltaTestLongCalls, "C", "20261218", 1), leg(deltaTestShortCalls, "C", "20261218", -1)),
			sell(deltaTestLongCalls, "C", 1), map[int]float64{deltaTestStock: 100}, "would leave 1 short call on SYNB uncovered, counting the orders already working on SYNB"},
		{"the shares, while a sale of the long call is working",
			book(100, leg(deltaTestLongCalls, "C", "20261218", 1), leg(deltaTestShortCalls, "C", "20261218", -1)),
			deltaTestStockDraft(rpc.OrderActionSell, 100), map[int]float64{deltaTestLongCalls: 1}, "would leave 1 short call on SYNB uncovered"},
		{"the same book with nothing working: either cover may go", book(100, leg(deltaTestLongCalls, "C", "20261218", 1), leg(deltaTestShortCalls, "C", "20261218", -1)),
			sell(deltaTestLongCalls, "C", 1), nil, ""},
		{"spare shares sell beside a working sale of spare shares", book(1000, leg(deltaTestShortCalls, "C", "20261218", -8)),
			deltaTestStockDraft(rpc.OrderActionSell, 100), map[int]float64{deltaTestStock: 100}, ""},
		{"spare shares already promised to a working sale", book(1000, leg(deltaTestShortCalls, "C", "20261218", -8)),
			deltaTestStockDraft(rpc.OrderActionSell, 100), map[int]float64{deltaTestStock: 200}, "would leave 1 short call on SYNB uncovered"},
		{"a working sale that already uncovers is not this order's doing", book(0, leg(deltaTestLongCalls, "C", "20261218", 5), leg(deltaTestShortCalls, "C", "20261218", -5), leg(deltaTestLongPuts, "P", "20261218", 3)),
			sell(deltaTestLongPuts, "P", 3), map[int]float64{deltaTestLongCalls: 5}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := uncoveredShortBlocker(tc.pos, deltaTestScope, tc.draft, workingSales(tc.working))
			switch {
			case tc.want == "" && b != nil:
				t.Fatalf("refused: %s", b.Message)
			case tc.want != "" && (b == nil || b.Code != previewUncoveredShortCode || !strings.Contains(b.Message, tc.want) || b.Action == ""):
				t.Fatalf("blocker = %+v, want %q with a next step", b, tc.want)
			}
		})
	}

	// A combo closes both legs at once and is judged by the strategy path.
	combo, _ := deltaTestStrategyDraft(2, deltaTestLeg(deltaTestLongPuts, 1, rpc.OrderActionSell, 2, 2), deltaTestLeg(deltaTestShortPuts, -1, rpc.OrderActionBuy, 2, -2))
	if b := uncoveredShortBlocker(book(0, leg(deltaTestLongPuts, "P", "20261218", 2), leg(deltaTestShortPuts, "P", "20261218", -2)), deltaTestScope, combo, workingSales(nil)); b != nil {
		t.Fatalf("a combo close was refused: %s", b.Message)
	}
	// Positions that are not current, or another account's, cannot show the
	// cover: the sale waits for a current read.
	stale := book(0, leg(deltaTestLongPuts, "P", "20261218", 2), leg(deltaTestShortPuts, "P", "20261218", -2))
	stale.Authority = nil
	if b := uncoveredShortBlocker(stale, deltaTestScope, sell(deltaTestLongPuts, "P", 2), workingSales(nil)); b == nil || !strings.Contains(b.Message, "preview again") {
		t.Fatalf("positions that are not current: %+v, want a refusal that asks for a new preview", b)
	}
	// Open orders that cannot be read cannot show what else is working.
	held := book(0, leg(deltaTestLongCalls, "C", "20261218", 12), leg(deltaTestShortCalls, "C", "20261218", -8))
	if b := uncoveredShortBlocker(held, deltaTestScope, sell(deltaTestLongCalls, "C", 4), protectiveExitInventory{}); b == nil || !strings.Contains(b.Message, "open order") {
		t.Fatalf("unreadable open orders: %+v, want a refusal that asks for a new preview", b)
	}
}

// workingSales is a current open-order inventory with the given remaining
// sale quantities working, by contract.
func workingSales(by map[int]float64) protectiveExitInventory {
	return protectiveExitInventory{Current: true, competing: func(c rpc.ContractParams, action string) float64 {
		if action != rpc.OrderActionSell {
			return 0
		}
		return by[c.ConID]
	}}
}
