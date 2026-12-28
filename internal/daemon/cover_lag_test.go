// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The cover rule waits for the holdings while they lag a fill on the
// underlying that the daemon knows of, by whatever order: a single line, a
// combination through its legs, a sold call that made a new short, another
// client's execution, or a partly filled order still open at the broker. It
// asks the broker for its positions only then, and an underlying without a
// short option the order could uncover is never asked for.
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
			// The broker's answer may lag the fill as the holdings do. The next
			// order asks again, and waits once the answer shows the fill.
			if err := ask(); err != nil || queries != 2*tc.queries {
				t.Fatalf("asked again: %v after %d positions requests, want %d", err, queries, 2*tc.queries)
			}
			if tc.queries == 0 {
				return
			}
			delete(tc.broker, deltaTestStock)
			if err := ask(); err == nil || !strings.Contains(err.Error(), "filled and the holdings do not show it yet") {
				t.Fatalf("both answers were from before the fill: %v, want the order to wait", err)
			}
		})
	}
}

// Whether a call was sold that the holdings do not show yet is read from the
// order journal. A journal that cannot be read does not say that none was.
func TestCoverRuleWaitsWhenItCannotReadTheFills(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	recordPreviewReads(srv)
	held := &rpc.PositionsResult{Stocks: []rpc.PositionView{{Symbol: "SYNB", SecType: rpc.SecTypeStock, ConID: deltaTestStock, Quantity: 100, Multiplier: 1}}}
	ask := func() error {
		return srv.ensureCoverFillsShown(t.Context(), held, held, "SYNB", "C", nil)
	}
	if err := ask(); err != nil {
		t.Fatalf("with nothing filled: %v", err)
	}
	srv.orders.orderJournal = nil
	if err := ask(); err == nil {
		t.Fatal("a sale of the shares passed without the fills")
	}
}

// A snapshot that only a new broker session can give is not worth another try:
// the refusal of the order, and of a stop's exemption, says what helps instead.
func TestCoverRuleSaysWhenOnlyARestartHelps(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	recordPreviewReads(srv)
	scope := srv.currentBrokerStateScope()
	now := srv.orderNow()
	held := &rpc.PositionsResult{
		Authority: &rpc.AccountDataAuthority{Scope: accountDataScope(scope), Availability: rpc.AccountDataAvailable, Freshness: rpc.AccountDataFreshnessCurrent, AsOf: now},
		Stocks:    []rpc.PositionView{{Symbol: "SYNB", SecType: rpc.SecTypeStock, ConID: deltaTestStock, Quantity: 300, Multiplier: 1}},
		Options:   []rpc.PositionView{{Symbol: "SYNB", SecType: rpc.SecTypeOption, ConID: deltaTestShortCalls, Quantity: -1, Multiplier: 100, Expiry: "20261218", Right: "C"}},
	}
	srv.testSeams.orderDeltaPositionsForTest = func(context.Context) (*rpc.PositionsResult, error) { return held, nil }
	srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
		return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow()}, scope, nil
	}
	if err := srv.orders.orderJournal.Append(orderbook.OrderJournalEvent{Type: orderbook.OrderJournalEventStatusUpdated, At: now, Status: "Filled", Account: scope.Account, Mode: scope.Mode, Endpoint: "127.0.0.1:4002", ClientID: 31,
		ReservedOrderID: 301, OrderRef: "synthetic-order", PreviewTokenID: "synthetic-token", Symbol: "SYNB", SecType: "STK", Action: "SELL", ConID: deltaTestStock, Quantity: 1, Filled: 1}); err != nil {
		t.Fatal(err)
	}
	status := rpc.TradingStatus{Account: scope.Account, Mode: scope.Mode}
	draft := rpc.OrderDraft{Action: "SELL", OrderType: "TRAIL", Quantity: 100, Contract: rpc.ContractParams{ConID: deltaTestStock, Symbol: "SYNB", SecType: "STK", Currency: "USD"}}
	position := rpc.OrderPositionImpact{Before: 300, After: 200, Effect: rpc.OrderPositionEffectReduce}
	for _, tc := range []struct {
		err     error
		restart bool
	}{{errors.New("no answer"), false}, {fmt.Errorf("positions: %w", ibkrlib.ErrPositionsRefreshBlocked), true}} {
		srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) { return nil, tc.err }
		blockers := previewFailureBlockers(srv.uncoveredShortRefusal(t.Context(), status, draft, position, true, orderPreviewReplaceTarget{}))
		if len(blockers) != 1 || blockers[0].Code != previewUncoveredShortCode {
			t.Fatalf("%v: %+v, want the order refused", tc.err, blockers)
		}
		stop := srv.captureProtectiveExitInventory(t.Context(), status, draft, position, orderPreviewReplaceTarget{}).CoverRefusal
		for _, said := range []string{blockers[0].Action, stop} {
			if restart, again := strings.Contains(said, "canary restart"), strings.Contains(strings.ToLower(said), "try again in a moment"); restart != tc.restart || again == tc.restart {
				t.Errorf("%v: %q", tc.err, said)
			}
		}
	}
}

// A fill of an order that is not Canary's reaches the daemon as an execution
// alone: the broker's order frames for it are not the daemon's to journal, and
// an execution names a side, never an action. A call sold in TWS then counts as
// sold before any short call is held, and so does a fill whose side is not
// told; a call bought in TWS, or a put sold, asks for nothing.
func TestCoverRuleKnowsACallSoldInTWS(t *testing.T) {
	const under = "SYNB"
	exec := func(permID, conID int, secType, right, side string) ibkrlib.OrderLifecycleEvent {
		return ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventExecDetails, RequestID: -1, PermID: permID, ClientIDPresent: true, Symbol: under, SecType: secType, ConID: conID, Right: right,
			ExecID: fmt.Sprintf("0001.%d.%d", permID, conID), ExecTime: "20261204 15:40:02", ExecutionSide: side, Shares: 1, Price: 1.2, CumQty: 1, AvgFillPrice: 1.2}
	}
	for _, tc := range []struct {
		name  string
		execs []ibkrlib.OrderLifecycleEvent
		waits bool
	}{
		{"a call sold", []ibkrlib.OrderLifecycleEvent{exec(71, deltaTestShortCalls, "OPT", "C", "SLD")}, true},
		{"a side that is not told", []ibkrlib.OrderLifecycleEvent{exec(71, deltaTestShortCalls, "OPT", "C", "")}, true},
		{"a call bought", []ibkrlib.OrderLifecycleEvent{exec(71, deltaTestShortCalls, "OPT", "C", "BOT")}, false},
		{"a put sold", []ibkrlib.OrderLifecycleEvent{exec(71, deltaTestShortCalls, "OPT", "P", "SLD")}, false},
		// The legs of one order share its permanent ID, and its journal row
		// reads as the leg that came last.
		{"shares bought with a call sold on them", []ibkrlib.OrderLifecycleEvent{exec(72, deltaTestShortCalls, "OPT", "C", "SLD"), exec(72, deltaTestStock, "STK", "", "BOT")}, true},
		{"a combination, its legs not told apart yet", []ibkrlib.OrderLifecycleEvent{exec(73, 28812380, "BAG", "", "BOT")}, true},
		{"one order bought a call, another sold one", []ibkrlib.OrderLifecycleEvent{exec(74, deltaTestLongCalls, "OPT", "C", "BOT"), exec(75, deltaTestShortCalls, "OPT", "C", "SLD")}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
			recordPreviewReads(srv)
			scope := srv.currentBrokerStateScope()
			for _, ev := range tc.execs {
				ev.Account = scope.Account
				if !srv.appendOrderLifecycleEvent(ev) {
					t.Fatal("the execution was not journaled")
				}
			}
			views, _, err := srv.loadOrderViews()
			if err != nil || len(views) == 0 || views[0].Action != "" || views[0].Filled != 1 {
				t.Fatalf("the fill as journaled: %+v (%v), want one without an action", views, err)
			}
			queries := 0
			srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
				queries++
				return []*ibkrlib.RawPosition{
					{Account: scope.Account, Contract: ibkrlib.Contract{ConID: deltaTestStock, Symbol: under, SecType: "STK"}, Position: 100},
					{Account: scope.Account, Contract: ibkrlib.Contract{ConID: deltaTestShortCalls, Symbol: under, SecType: "OPT"}, Position: -1},
				}, nil
			}
			held := &rpc.PositionsResult{Stocks: []rpc.PositionView{{Symbol: under, SecType: rpc.SecTypeStock, ConID: deltaTestStock, Quantity: 100, Multiplier: 1}}}
			err = srv.ensureCoverFillsShown(t.Context(), held, held, under, "C", nil)
			if (err != nil) != tc.waits || (queries == 1) != tc.waits {
				t.Fatalf("a sale of the shares: %v after %d positions requests, want waiting %v", err, queries, tc.waits)
			}
		})
	}
}
