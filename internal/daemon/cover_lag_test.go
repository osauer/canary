// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The cover rule waits for the holdings while they lag a fill on the
// underlying that the daemon knows of, by whatever order: a single line, a
// combination through its legs, a sold call that made a new short, another
// client's execution, or a partly filled order still open at the broker. It
// asks the broker for its positions only then, once for each fill, and an
// underlying without a short option the order could uncover is never asked for.
func TestCoverRuleWaitsForAFillTheHoldingsLag(t *testing.T) {
	const under, longCall, shortCall, longPut = "SYNB", deltaTestLongCalls, deltaTestShortCalls, deltaTestLongPuts
	option := func(conID int, right string, qty float64) rpc.PositionView {
		return rpc.PositionView{Symbol: under, SecType: rpc.SecTypeOption, ConID: conID, Quantity: qty, Multiplier: 100, Expiry: "20261218", Right: right}
	}
	held := func(shares float64, options ...rpc.PositionView) *rpc.PositionsResult {
		return &rpc.PositionsResult{Stocks: []rpc.PositionView{{Symbol: under, SecType: rpc.SecTypeStock, ConID: deltaTestStock, Quantity: shares, Multiplier: 1}}, Options: options}
	}
	leg := func(conID int, action, right string) rpc.StrategyOrderLeg {
		return rpc.StrategyOrderLeg{Contract: rpc.ContractParams{ConID: conID, Symbol: under, SecType: "OPT", Right: right}, Ratio: 1, Action: action}
	}
	order := func(secType, action, right string, conID int, filled float64) *orderbook.OrderJournalEvent {
		return &orderbook.OrderJournalEvent{Symbol: under, SecType: secType, Action: action, Right: right, ConID: conID, Quantity: 1, Filled: filled, OrderRef: "synthetic-order", PreviewTokenID: "synthetic-token"}
	}
	covered := held(100, option(longCall, "C", 1), option(shortCall, "C", -1))
	for _, tc := range []struct {
		name    string
		held    *rpc.PositionsResult
		right   string
		fill    *orderbook.OrderJournalEvent
		combo   []rpc.StrategyOrderLeg
		open    []ibkrlib.OrderLifecycleEvent
		broker  map[int]float64 // what the broker says is held
		waits   bool
		queries int
	}{
		{name: "the shares were sold", held: covered, right: "C", fill: order("STK", "SELL", "", deltaTestStock, 1),
			broker: map[int]float64{longCall: 1, shortCall: -1}, waits: true, queries: 1},
		{name: "a combination sold the long call", held: covered, right: "C", fill: order("BAG", "SELL", "", 0, 1),
			combo: []rpc.StrategyOrderLeg{leg(longCall, "SELL", "C")}, broker: map[int]float64{deltaTestStock: 100, shortCall: -1}, waits: true, queries: 1},
		{name: "a call was sold where none was short", held: held(100), right: "C", fill: order("OPT", "SELL", "C", shortCall, 1),
			broker: map[int]float64{deltaTestStock: 100, shortCall: -1}, waits: true, queries: 1},
		{name: "another client's execution", held: covered, right: "C", fill: &orderbook.OrderJournalEvent{Symbol: under, SecType: "STK", Action: "SELL", ConID: deltaTestStock, Quantity: 100, Filled: 100, PermID: 77},
			broker: map[int]float64{longCall: 1, shortCall: -1}, waits: true, queries: 1},
		{name: "an open order at the broker is partly filled", held: covered, right: "C",
			open:   []ibkrlib.OrderLifecycleEvent{{Symbol: under, SecType: "STK", Action: "SELL", ConID: deltaTestStock, TotalQuantity: 100, Filled: 50, Remaining: 50, PermID: 78}},
			broker: map[int]float64{deltaTestStock: 50, longCall: 1, shortCall: -1}, waits: true, queries: 1},
		{name: "the holdings show the fill", held: covered, right: "C", fill: order("STK", "SELL", "", deltaTestStock, 1),
			broker: map[int]float64{deltaTestStock: 100, longCall: 1, shortCall: -1}, queries: 1},
		{name: "nothing filled", held: covered, right: "C", queries: 0},
		{name: "no short option", held: held(100, option(longCall, "C", 1)), right: "C", fill: order("STK", "SELL", "", deltaTestStock, 1), queries: 0},
		{name: "short calls and the sale of a put", held: held(100, option(longPut, "P", 1), option(shortCall, "C", -1)), right: "P", fill: order("STK", "SELL", "", deltaTestStock, 1), queries: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
			recordPreviewReads(srv)
			scope := srv.currentBrokerStateScope()
			for i := range tc.open {
				tc.open[i].Account = scope.Account
			}
			if ev := tc.fill; ev != nil {
				ev.Type, ev.At, ev.Status, ev.Account, ev.Mode, ev.Endpoint, ev.ClientID = orderbook.OrderJournalEventStatusUpdated, srv.orderNow(), "Filled", scope.Account, scope.Mode, "127.0.0.1:4002", 31
				if ev.PermID == 0 {
					ev.ReservedOrderID = 301
				}
				if tc.combo != nil {
					ev.StrategyGroup = &rpc.StrategyOrderDraft{Units: 1, Legs: tc.combo}
				}
				if err := srv.orders.orderJournal.Append(*ev); err != nil {
					t.Fatal(err)
				}
			}
			queries, broken := 0, false
			srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
				queries++
				if broken {
					return nil, errors.New("no answer")
				}
				var out []*ibkrlib.RawPosition
				for conID, qty := range tc.broker {
					sec := "OPT"
					if conID == deltaTestStock {
						sec = "STK"
					}
					out = append(out, &ibkrlib.RawPosition{Account: scope.Account, Contract: ibkrlib.Contract{ConID: conID, Symbol: under, SecType: sec}, Position: qty})
				}
				return out, nil
			}
			ask := func() error {
				return srv.ensureCoverFillsShown(t.Context(), tc.held, tc.held, under, tc.right, tc.open)
			}
			err := ask()
			if (err != nil) != tc.waits || queries != tc.queries {
				t.Fatalf("answer %v after %d positions requests, want waiting %v after %d", err, queries, tc.waits, tc.queries)
			}
			if tc.waits {
				if !strings.Contains(err.Error(), "filled and the holdings do not show it yet") {
					t.Fatalf("the wait does not say why: %v", err)
				}
				broken = true
				if err := ask(); err == nil || !strings.Contains(err.Error(), "has not confirmed the holdings") {
					t.Fatalf("without the broker's positions: %v, want it to wait", err)
				}
				return
			}
			// An agreement is remembered: the next order asks nothing.
			if err := ask(); err != nil || queries != tc.queries {
				t.Fatalf("asked again: %v after %d positions requests, want none beyond %d", err, queries, tc.queries)
			}
		})
	}
}
