// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestReduceHoldsCapacityUntilFilledPositionCatchesUp(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, status      string
		filled, remaining float64
	}{
		{"filled", "Filled", 50, 0},
		{"filled_stop", "Filled", 50, 0},
		{"partial", "Submitted", 20, 30},
		{"cancelled_after_partial", "Cancelled", 20, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newReduceTokenRig(t, reduceTestStockRow(100))
			first := r.preview(reduceTestStockConID, 50)
			direct := r.preview(reduceTestStockConID, 100)
			if result := r.submit(first.PreviewToken, "first"); !result.Accepted {
				t.Fatal("first order refused")
			}
			views, _, err := r.srv.loadOrderViews()
			index := slices.IndexFunc(views, func(view rpc.OrderView) bool { return view.PreviewTokenID == first.PreviewTokenID })
			if err != nil || index < 0 {
				t.Fatalf("first order missing from views: err=%v", err)
			}
			event := orderbook.OrderJournalEventFromView(views[index], orderbook.OrderJournalEventStatusUpdated, r.clock())
			event.Status, event.Filled, event.Remaining = tc.status, tc.filled, tc.remaining
			if tc.name == "filled_stop" {
				event.OrderType = "STP"
			}
			if err := r.srv.orders.orderJournal.Append(event); err != nil {
				t.Fatal(err)
			}
			r.srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
				return []*ibkrlib.RawPosition{{Account: r.srv.currentBrokerStateScope().Account, Contract: ibkrlib.Contract{ConID: reduceTestStockConID}, Position: 100 - tc.filled}}, nil
			}
			preview, err := r.srv.tradeProposalReducePreview(t.Context(), rpc.TradeProposalReduceParams{ConID: reduceTestStockConID, Percent: 100})
			if err == nil && preview.Accepted {
				t.Fatalf("stale held100 after %g filled accepted another reduction of %d", tc.filled, preview.ReduceQuantity)
			}
			placed, placeErr := r.srv.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: direct.PreviewToken})
			if placeErr == nil || (placed != nil && placed.Accepted) || len(r.sends()) != 1 {
				t.Fatalf("generic placement bypassed fill coherence: err=%v sends=%d", placeErr, len(r.sends()))
			}
			// The same exact quantity receipt releases capacity after the stream
			// catches up; a partial cancellation releases only its unfilled part.
			r.hold(reduceTestStockConID, 100-tc.filled)
			preview, err = r.srv.tradeProposalReducePreview(t.Context(), rpc.TradeProposalReduceParams{ConID: reduceTestStockConID, Percent: 100})
			want := int(100 - tc.filled - tc.remaining)
			if err != nil || !preview.Accepted || preview.ReduceQuantity != want {
				t.Fatalf("coherent position: err=%v result=%+v, want %d available", err, preview, want)
			}
			placed, placeErr = r.srv.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken})
			if placeErr != nil || placed == nil || !placed.Accepted || len(r.sends()) != 2 || r.sends()[1].TotalQty != want {
				t.Fatalf("caught-up reduction: err=%v sends=%d, want %d sent", placeErr, len(r.sends()), want)
			}
		})
	}
}

// A person sells the line in TWS and it fills while the portfolio stream still
// shows it. The daemon hears that execution alone, with a side and no action. A
// reduction of the same line waits as it does for Canary's own fills, at its
// review and at its send, and goes once the holdings agree. A purchase in TWS
// holds nothing.
func TestReduceWaitsForAHandSaleOfItsLine(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		side  string
		waits bool
	}{{"SLD", true}, {"", true}, {"BOT", false}} {
		t.Run("side "+tc.side, func(t *testing.T) {
			r := newReduceTokenRig(t, reduceTestStockRow(100))
			account := r.srv.currentBrokerStateScope().Account
			reviewed := r.preview(reduceTestStockConID, 100)
			if !r.srv.appendOrderLifecycleEvent(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventExecDetails, RequestID: -1, PermID: 81, ClientIDPresent: true, Account: account, SecType: "STK", ConID: reduceTestStockConID,
				ExecID: "0001.81", ExecTime: "20261204 15:40:02", ExecutionSide: tc.side, Shares: 60, Price: 50, CumQty: 60, AvgFillPrice: 50}) {
				t.Fatal("the execution was not journaled")
			}
			atBroker := 40.0
			r.srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
				return []*ibkrlib.RawPosition{{Account: account, Contract: ibkrlib.Contract{ConID: reduceTestStockConID}, Position: atBroker}}, nil
			}
			preview, err := r.srv.tradeProposalReducePreview(t.Context(), rpc.TradeProposalReduceParams{ConID: reduceTestStockConID, Percent: 100})
			if refused := err != nil || !preview.Accepted; refused != tc.waits {
				t.Fatalf("a review while the line lags: refused %v (%v), want %v", refused, err, tc.waits)
			}
			placed, err := r.srv.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: reviewed.PreviewToken})
			if refused := err != nil || !placed.Accepted; refused != tc.waits || refused == (len(r.sends()) == 1) {
				t.Fatalf("a send while the line lags: refused %v (%v), %d sent, want refused %v", refused, err, len(r.sends()), tc.waits)
			}
			if !tc.waits {
				return
			}
			r.hold(reduceTestStockConID, atBroker)
			if preview, err = r.srv.tradeProposalReducePreview(t.Context(), rpc.TradeProposalReduceParams{ConID: reduceTestStockConID, Percent: 100}); err != nil || !preview.Accepted || preview.ReduceQuantity != int(atBroker) {
				t.Fatalf("once the holdings agree: %+v (%v), want a reduction of %v", preview, err, atBroker)
			}
		})
	}
}

func TestReduceFillDuringSnapshotOrBeforeWireRefuses(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"snapshot", "wire_without_prior_fill"} {
		t.Run(phase, func(t *testing.T) {
			r := newReduceTokenRig(t, reduceTestStockRow(100))
			generation := uint64(1)
			r.srv.testSeams.reduceFillGenerationForTest = func() uint64 { return generation }
			r.srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
				generation++
				return []*ibkrlib.RawPosition{{Account: r.srv.currentBrokerStateScope().Account, Contract: ibkrlib.Contract{ConID: reduceTestStockConID}, Position: 100}}, nil
			}
			preview := r.preview(reduceTestStockConID, 50)
			if phase == "snapshot" {
				scope := r.srv.currentBrokerStateScope()
				if err := r.srv.orders.orderJournal.Append(orderbook.OrderJournalEvent{Type: orderbook.OrderJournalEventSendAttempted, At: r.clock(), OrderRef: "synthetic-prior-fill", PreviewTokenID: "synthetic-prior-token", ReservedOrderID: 301, ClientID: 31, Endpoint: "127.0.0.1:4002", Account: scope.Account, Mode: scope.Mode, ConID: reduceTestStockConID, SecType: "STK", Action: "SELL", OrderType: "LMT", Quantity: 1, Filled: 1, Status: "Filled"}); err != nil {
					t.Fatal(err)
				}
			} else {
				r.srv.testSeams.orderWriteBeforeBrokerSend = func() { generation++ }
			}
			res, err := r.srv.placeOrder(t.Context(), rpc.OrderPlaceParams{PreviewToken: preview.PreviewToken})
			if err == nil || (res != nil && res.Accepted) || len(r.sends()) != 0 {
				t.Fatalf("changed lifecycle frontier: err=%v sends=%d", err, len(r.sends()))
			}
		})
	}
}

func TestReduceFilledComboRequiresExactLegPosition(t *testing.T) {
	t.Parallel()
	r := newReduceTokenRig(t, reduceTestOptionRow(5))
	appendReduceComboReservation(t, r.srv, 3, 1, []rpc.StrategyOrderLeg{{Contract: rpc.ContractParams{ConID: reduceTestOptionConID}, Ratio: -2, Action: rpc.OrderActionSell}})
	r.srv.testSeams.reduceFillSnapshotForTest = func(context.Context, time.Duration) ([]*ibkrlib.RawPosition, error) {
		return []*ibkrlib.RawPosition{{Account: r.srv.currentBrokerStateScope().Account, Contract: ibkrlib.Contract{ConID: reduceTestOptionConID}, Position: 1}}, nil
	}
	res, err := r.srv.tradeProposalReducePreview(t.Context(), rpc.TradeProposalReduceParams{ConID: reduceTestOptionConID, Percent: 100})
	if err == nil && res.Accepted {
		t.Fatalf("combo fill against old held quantity accepted %d more contracts", res.ReduceQuantity)
	}
}
