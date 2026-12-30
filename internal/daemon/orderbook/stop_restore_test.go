// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

var restoreAt = time.Date(2026, 9, 21, 14, 0, 0, 0, time.UTC)

// restoreJournal reads events as the journal does. Each gets the scope of the
// stop "s", order 7, or of the sale "x", order 9, by its order reference.
func restoreJournal(events ...OrderJournalEvent) OrderJournalRead {
	all := make([]OrderJournalEvent, 0, len(events))
	for i, ev := range events {
		ev.At = restoreAt.Add(time.Duration(i) * time.Second)
		ev.ClientID, ev.Account, ev.Endpoint, ev.Mode = 15, "DU1", "x", "paper"
		ev.ConID, ev.Symbol, ev.SecType, ev.Action = 101, "SYN", "STK", rpc.OrderActionSell
		if ev.OrderRef == "s" {
			ev.ReservedOrderID, ev.OrderType, ev.TIF = 7, rpc.OrderTypeTRAIL, "GTC"
		} else {
			ev.ReservedOrderID, ev.OrderType, ev.TIF = 9, rpc.OrderTypeLMT, "DAY"
		}
		switch {
		case ev.Type == OrderJournalEventBrokerAcknowledged, ev.Status == "Submitted":
			ev.SendState = OrderSendStateBrokerAcknowledged
		case ev.Status != "":
			ev.SendState = OrderSendStateTerminal
		}
		all = append(all, ev)
	}
	rows := make(OrderJournalRows, len(all))
	for i := range all {
		rows[i] = TimedRow[OrderJournalEvent]{at: all[i].At, Body: &all[i]}
	}
	return OrderJournalRead{Rows: rows, Views: BuildOrderViews(all)}
}

func restoreOf(quantity, left int) StopRestore {
	return StopRestore{At: restoreAt, Account: "DU1", Mode: "paper", ClientID: 15, Held: 100, Left: left, State: StopRestoreWaiting,
		Sale: StopRestoreSale{OrderRef: "x", TokenID: "tok-x", Quantity: 100},
		Stop: StopTerms{OrderRef: "s", OrderID: 7, Contract: rpc.ContractParams{ConID: 101, Symbol: "SYN", SecType: "STK"}, OrderType: rpc.OrderTypeTRAIL, Quantity: quantity,
			Trail: &rpc.OrderTrailSpec{InitialStopPrice: 47.5}}}
}

func stopEvent(kind, status string, quantity, filled float64) OrderJournalEvent {
	return OrderJournalEvent{Type: kind, OrderRef: "s", PreviewTokenID: "tok-s", Status: status, Quantity: quantity, Filled: filled, Remaining: quantity - filled}
}

func saleEvent(kind, status string, filled float64) OrderJournalEvent {
	return OrderJournalEvent{Type: kind, OrderRef: "x", PreviewTokenID: "tok-x", ActionKind: corestore.ActionPlace, Status: status, Quantity: 100, Filled: filled, Remaining: 100 - filled}
}

// What became of the stop decides whether anything is missing. A change the
// broker has not answered is never read as done or as undone.
func TestTheJournalSaysWhatBecameOfAChangedStop(t *testing.T) {
	t.Parallel()
	works := stopEvent(OrderJournalEventBrokerAcknowledged, "Submitted", 60, 0)
	asked := OrderJournalEvent{Type: OrderJournalEventCancelRequested, OrderRef: "s", PreviewTokenID: "tok-s", AttemptID: "c", ActionKind: corestore.ActionCancel}
	failed := func(kind corestore.ActionKind, d ibkrlib.SendDisposition) OrderJournalEvent {
		return OrderJournalEvent{Type: OrderJournalEventSendError, OrderRef: "s", PreviewTokenID: "tok-s", AttemptID: "c", ActionKind: kind, SendDisposition: d}
	}
	for _, tc := range []struct {
		name   string
		left   int
		events []OrderJournalEvent
		want   StopStanding
	}{
		{"no journal of it", 0, nil, StopChanging},
		{"cancel asked, no answer", 0, []OrderJournalEvent{works, asked}, StopChanging},
		{"cancel may have left", 0, []OrderJournalEvent{works, asked, failed(corestore.ActionCancel, ibkrlib.SendDispositionMayHaveWritten)}, StopChanging},
		{"cancel never left", 0, []OrderJournalEvent{works, asked, failed(corestore.ActionCancel, ibkrlib.SendDispositionDefinitelyUnsent)}, StopUnchanged},
		{"cancelled", 0, []OrderJournalEvent{works, asked, stopEvent(OrderJournalEventStatusUpdated, "Cancelled", 60, 0)}, stopChanged},
		{"filled instead", 0, []OrderJournalEvent{works, asked, stopEvent(OrderJournalEventStatusUpdated, "Filled", 60, 60)}, StopSold},
		{"shrunk", 20, []OrderJournalEvent{stopEvent(OrderJournalEventBrokerAcknowledged, "Submitted", 20, 0)}, stopChanged},
		{"cancelled where a shrink was asked", 20, []OrderJournalEvent{works, stopEvent(OrderJournalEventStatusUpdated, "Cancelled", 60, 0)}, StopGone},
	} {
		if got, _ := restoreOf(60, tc.left).Standing(restoreJournal(tc.events...)); got != tc.want {
			t.Errorf("%s: standing %d, want %d", tc.name, got, tc.want)
		}
	}
}

// Only a sale that provably never left or that the broker refused counts as
// failed. One that a person cancelled, or that may still work, does not.
func TestTheJournalSaysWhatBecameOfTheSale(t *testing.T) {
	t.Parallel()
	previewed := saleEvent(OrderJournalEventPreviewed, "", 0)
	attempt := saleEvent(OrderJournalEventSendAttempted, "", 0)
	works := saleEvent(OrderJournalEventBrokerAcknowledged, "Submitted", 0)
	sendError := func(d ibkrlib.SendDisposition) OrderJournalEvent {
		ev := saleEvent(OrderJournalEventSendError, "", 0)
		ev.SendDisposition = d
		return ev
	}
	refusal := saleEvent(OrderJournalEventBrokerError, "", 0)
	refusal.ErrorCode = 201
	asked := saleEvent(OrderJournalEventCancelRequested, "", 0)
	asked.ActionKind = corestore.ActionCancel
	for _, tc := range []struct {
		name   string
		events []OrderJournalEvent
		want   SaleOutcome
		sold   float64
	}{
		{"a journal that does not hold it", nil, SaleUnclear, 0},
		{"previewed, never staged", []OrderJournalEvent{previewed}, saleUnsent, 0},
		{"never left", []OrderJournalEvent{previewed, attempt, sendError(ibkrlib.SendDispositionDefinitelyUnsent)}, saleUnsent, 0},
		{"staged, no outcome", []OrderJournalEvent{previewed, attempt}, SaleUnclear, 0},
		{"may have left", []OrderJournalEvent{previewed, attempt, sendError(ibkrlib.SendDispositionMayHaveWritten)}, SaleUnclear, 0},
		{"works", []OrderJournalEvent{previewed, attempt, works}, SaleWorking, 0},
		{"works, partly filled", []OrderJournalEvent{previewed, attempt, works, saleEvent(OrderJournalEventStatusUpdated, "Submitted", 30)}, SaleWorking, 30},
		{"refused", []OrderJournalEvent{previewed, attempt, works, saleEvent(OrderJournalEventStatusUpdated, "Inactive", 0)}, saleRefused, 0},
		{"refused after a partial fill", []OrderJournalEvent{previewed, attempt, works, saleEvent(OrderJournalEventStatusUpdated, "Submitted", 30), refusal, saleEvent(OrderJournalEventStatusUpdated, "Inactive", 30)}, saleRefused, 30},
		{"cancelled by a person", []OrderJournalEvent{previewed, attempt, works, asked, saleEvent(OrderJournalEventStatusUpdated, "Cancelled", 0)}, SaleOver, 0},
		{"filled", []OrderJournalEvent{previewed, attempt, works, saleEvent(OrderJournalEventStatusUpdated, "Filled", 100)}, SaleSold, 100},
	} {
		got := restoreOf(60, 0).SaleOf(restoreJournal(tc.events...))
		if got.Outcome != tc.want || got.Sold != tc.sold {
			t.Errorf("%s: outcome %d sold %g, want %d and %g", tc.name, got.Outcome, got.Sold, tc.want, tc.sold)
		}
	}
}

// The quantity never exceeds the stop, what is held, or what other sales
// leave; the level is never below the broker's last word.
func TestARestoredStopIsNeverLargerOrLooser(t *testing.T) {
	t.Parallel()
	r := restoreOf(60, 0)
	for _, tc := range []struct {
		held, others float64
		want         int
	}{{100, 0, 60}, {100, 70, 30}, {40, 0, 40}, {40.9, 0, 40}, {0, 0, 0}, {-10, 0, 0}, {50, 60, 0}} {
		if got := r.RestoreQuantity(tc.held, tc.others); got != tc.want {
			t.Errorf("held %g, others %g: %d, want %d", tc.held, tc.others, got, tc.want)
		}
	}
	for _, tc := range []struct{ broker, want float64 }{{0, 47.5}, {46, 47.5}, {49.4, 49.4}} {
		if got := r.Level(rpc.OrderView{Trail: &rpc.OrderTrailSpec{InitialStopPrice: tc.broker}}); got != tc.want {
			t.Errorf("broker at %g: level %g, want %g", tc.broker, got, tc.want)
		}
	}
	if got := restoreOf(60, 20).Missing(0); got != 40 {
		t.Errorf("missing after a shrink to 20: %g, want 40", got)
	}
	if got := restoreOf(60, 0).Missing(70); got != 30 {
		t.Errorf("missing with 30 left of the holding: %g, want 30", got)
	}
}

// The one attempt counts as working only by the broker's word.
func TestTheJournalSaysWhatBecameOfTheAttempt(t *testing.T) {
	t.Parallel()
	r := restoreOf(60, 0)
	r.State, r.OrderRef, r.TokenID, r.Quantity = StopRestoreAttempted, "x", "tok-x", 60
	attempt := saleEvent(OrderJournalEventSendAttempted, "", 0)
	unsent := saleEvent(OrderJournalEventSendError, "", 0)
	unsent.SendDisposition = ibkrlib.SendDispositionDefinitelyUnsent
	acked := saleEvent(OrderJournalEventBrokerAcknowledged, "Submitted", 0)
	for _, tc := range []struct {
		name   string
		events []OrderJournalEvent
		want   RestoreAnswer
	}{
		{"nothing staged", nil, RestoreUnsent},
		{"never left", []OrderJournalEvent{attempt, unsent}, RestoreUnsent},
		{"no outcome", []OrderJournalEvent{attempt}, RestoreUnanswered},
		{"works", []OrderJournalEvent{attempt, acked}, RestoreWorks},
		{"already sold", []OrderJournalEvent{attempt, acked, saleEvent(OrderJournalEventStatusUpdated, "Filled", 100)}, RestoreWorks},
		{"refused", []OrderJournalEvent{attempt, saleEvent(OrderJournalEventStatusUpdated, "Inactive", 0)}, RestoreRefused},
	} {
		if got := r.Answer(restoreJournal(tc.events...)); got != tc.want {
			t.Errorf("%s: answer %d, want %d", tc.name, got, tc.want)
		}
	}
}
