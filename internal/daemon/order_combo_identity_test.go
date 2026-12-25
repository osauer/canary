// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A combination order is one order on a BAG contract. The broker reports
// its fills leg by leg: each execution carries the leg's own contract and
// the leg's own cumulative quantity. Those are facts about a leg. The
// order's contract is the combination it was sent as, and how much of it
// has filled is what the broker's order status says in units of the
// combination.

// comboCloseEvents is a sold two-leg combination of two units as Canary
// journals it: sent and acknowledged on a BAG contract with its group.
func comboCloseEvents(now time.Time) (base, sent, ack orderbook.OrderJournalEvent) {
	base = orderbook.OrderJournalEvent{OrderRef: "ord-combo", PreviewTokenID: "tok-combo", ReservedOrderID: 2001, ClientID: 31,
		Account: "DU1234567", Endpoint: "127.0.0.1:4002", Mode: "paper", Symbol: "SYNB", SecType: "BAG", Exchange: "SMART", Currency: "USD",
		LocalSymbol: "strategy-1", Action: rpc.OrderActionSell, OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay, Quantity: 2, LimitPrice: 3.10, OpenClose: "C"}
	sent = base
	sent.At, sent.Type, sent.SendState = now, orderbook.OrderJournalEventSendAttempted, orderbook.OrderSendStateSendAttempted
	sent.StrategyGroup = &rpc.StrategyOrderDraft{StrategyID: "strategy-1", Operation: "close", Units: 2, GuaranteedCombo: true, Legs: []rpc.StrategyOrderLeg{
		{Action: rpc.OrderActionSell, Ratio: 1, Quantity: 2, Before: 2, After: 0, Contract: rpc.ContractParams{ConID: 700120, Symbol: "SYNB", SecType: "OPT", Expiry: "20270205", Strike: 120, Right: "P", Multiplier: 100, Currency: "USD"}},
		{Action: rpc.OrderActionBuy, Ratio: 2, Quantity: 4, Before: -4, After: 0, Contract: rpc.ContractParams{ConID: 700110, Symbol: "SYNB", SecType: "OPT", Expiry: "20270205", Strike: 110, Right: "P", Multiplier: 100, Currency: "USD"}},
	}}
	ack = base
	ack.At, ack.Type, ack.SendState, ack.Status, ack.PermID = now.Add(time.Second), orderbook.OrderJournalEventBrokerAcknowledged, orderbook.OrderSendStateBrokerAcknowledged, "Submitted", 9001
	return base, sent, ack
}

// comboLegExecution is the broker's execution report for the bought-back
// 110 put of one unit: the leg's contract and the leg's cumulative quantity
// (two contracts, the ratio), which equals the order's two units.
func comboLegExecution(now time.Time) ibkrlib.OrderLifecycleEvent {
	return ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventExecDetails, OrderID: 2001, PermID: 9001, ClientID: 31, ClientIDPresent: true,
		OrderRef: "ord-combo", Account: "DU1234567", ConID: 700110, Symbol: "SYNB", SecType: "OPT", Expiry: "20270205", Strike: 110, Right: "P", Multiplier: 100,
		Exchange: "CBOE", Currency: "USD", LocalSymbol: "SYNB  270205P00110000", ExecID: "0001.01", ExecTime: "20261206 15:40:02", ExecutionSide: "BOT",
		Shares: 2, Price: 1.20, CumQty: 2, AvgFillPrice: 1.20}
}

func assertComboIdentity(t *testing.T, when string, view rpc.OrderView) {
	t.Helper()
	if view.SecType != "BAG" || view.ConID != 0 || view.Expiry != "" || view.Strike != 0 || view.Right != "" || view.Multiplier != 0 ||
		view.LocalSymbol != "strategy-1" || view.Exchange != "SMART" || view.Action != rpc.OrderActionSell || view.Quantity != 2 {
		t.Fatalf("%s: the combination order reads as %s %s %s %g %s con %d local %q on %s, %s %g; want the BAG it was sent as",
			when, view.SecType, view.Symbol, view.Expiry, view.Strike, view.Right, view.ConID, view.LocalSymbol, view.Exchange, view.Action, view.Quantity)
	}
	if view.ModifyEligible {
		t.Fatalf("%s: the combination order is offered for a change as if it were a single option", when)
	}
}

// One unit of two fills: the leg executions arrive, then the broker's order
// status. The order stays the BAG it was sent as, is not offered for a
// change, and is half filled, not complete.
func TestComboLegExecutionDoesNotBecomeTheOrder(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 15, 40, 0, 0, time.UTC)
	_, sent, ack := comboCloseEvents(now)
	before := everyReadOf(t, []orderbook.OrderJournalEvent{sent, ack})[0]
	assertComboIdentity(t, "before any fill", before)

	// As the daemon takes it in: the journal event, then the row's identity.
	exec, ok := orderbook.OrderJournalEventFromLifecycle(comboLegExecution(now), now.Add(2*time.Second))
	if !ok {
		t.Fatal("the leg execution made no journal event")
	}
	exec.Endpoint, exec.Mode = before.Endpoint, before.Mode
	orderbook.CopyOrderJournalIdentityFromView(&exec, before)
	orderbook.NormalizeOrderLifecycleJournalEvent(&exec)
	if exec.Status == "Filled" || exec.SendState == orderbook.OrderSendStateTerminal {
		t.Fatalf("the leg's cumulative quantity completed the order at intake: status %s, send state %s", exec.Status, exec.SendState)
	}

	view := everyReadOf(t, []orderbook.OrderJournalEvent{sent, ack, exec})[0]
	assertComboIdentity(t, "after a leg execution", view)
	if !view.Open || view.Filled != 0 || view.AvgFillPrice != 0 || view.LastFillPrice != 0 || view.Status != "Submitted" {
		t.Fatalf("after a leg execution the order reads open %t, filled %g, average %g, last %g, status %s; want open, nothing filled, Submitted",
			view.Open, view.Filled, view.AvgFillPrice, view.LastFillPrice, view.Status)
	}

	// The broker's own count, in units of the combination.
	status, _ := orderbook.OrderJournalEventFromLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventStatus, OrderID: 2001, PermID: 9001, ClientID: 31,
		ClientIDPresent: true, Status: "Submitted", Filled: 1, Remaining: 1, AvgFillPrice: 3.10, LastFillPrice: 3.10}, now.Add(3*time.Second))
	status.Endpoint, status.Mode, status.Account = before.Endpoint, before.Mode, before.Account
	orderbook.CopyOrderJournalIdentityFromView(&status, view)
	view = everyReadOf(t, []orderbook.OrderJournalEvent{sent, ack, exec, status})[0]
	assertComboIdentity(t, "after the broker's status", view)
	if !view.Open || view.Filled != 1 || view.Remaining != 1 || view.AvgFillPrice != 3.10 {
		t.Fatalf("after the broker's status the order reads open %t, filled %g, remaining %g, average %g; want open, 1 of 2 at 3.10",
			view.Open, view.Filled, view.Remaining, view.AvgFillPrice)
	}
}

// A journal written before this fix holds the damage: the leg execution
// marked Filled, and every later callback stamped with the leg's contract
// from the row it had overwritten. Read again, the order is still the BAG,
// and only the broker's status completes it.
func TestComboOrderReadsRightFromAJournalWrittenBeforeTheFix(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 15, 40, 0, 0, time.UTC)
	base, sent, ack := comboCloseEvents(now)
	leg := func(ev *orderbook.OrderJournalEvent) {
		ev.SecType, ev.ConID, ev.Expiry, ev.Strike, ev.Right, ev.Multiplier = "OPT", 700110, "20270205", 110, "P", 100
		ev.Exchange, ev.LocalSymbol = "CBOE", "SYNB  270205P00110000"
	}
	exec := base
	leg(&exec)
	exec.At, exec.Type, exec.PermID = now.Add(2*time.Second), orderbook.OrderJournalEventStatusUpdated, 9001
	exec.Status, exec.SendState, exec.Filled, exec.Remaining = "Filled", orderbook.OrderSendStateTerminal, 2, 0
	exec.ExecID, exec.ExecShares, exec.ExecSide, exec.LastFillPrice, exec.AvgFillPrice = "0001.01", 2, "BOT", 1.20, 1.20

	view := everyReadOf(t, []orderbook.OrderJournalEvent{sent, ack, exec})[0]
	assertComboIdentity(t, "replaying the old leg execution", view)
	if !view.Open || view.Filled != 0 {
		t.Fatalf("the old journal's leg execution still completes the order: open %t, filled %g", view.Open, view.Filled)
	}

	// A later acknowledgement kept its BAG type and took the leg's fields
	// from the overwritten row; a later status took the leg's type too.
	lateAck := ack
	lateAck.At = now.Add(3 * time.Second)
	lateAck.ConID, lateAck.Expiry, lateAck.Strike, lateAck.Right, lateAck.Multiplier, lateAck.LocalSymbol = 700110, "20270205", 110, "P", 100, "SYNB  270205P00110000"
	status := base
	leg(&status)
	status.At, status.Type, status.PermID = now.Add(4*time.Second), orderbook.OrderJournalEventStatusUpdated, 9001
	status.Status, status.SendState, status.Filled, status.Remaining, status.AvgFillPrice = "Filled", orderbook.OrderSendStateTerminal, 2, 0, 3.10
	view = everyReadOf(t, []orderbook.OrderJournalEvent{sent, ack, exec, lateAck, status})[0]
	assertComboIdentity(t, "replaying the old acknowledgement and status", view)
	if view.Open || view.Filled != 2 || view.AvgFillPrice != 3.10 {
		t.Fatalf("the broker's Filled status did not complete the order: open %t, filled %g, average %g", view.Open, view.Filled, view.AvgFillPrice)
	}
}

// A resting close of a combination is checked against the legs it closes,
// not against a stock or option line of its own that does not exist.
func TestRestingComboCloseIsJudgedOnItsLegs(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 15, 40, 0, 0, time.UTC)
	_, sent, ack := comboCloseEvents(now)
	held := func(long, short float64) *rpc.PositionsResult {
		return &rpc.PositionsResult{
			Stocks: []rpc.PositionView{{Symbol: "SYNB", SecType: "STK", ConID: 700001, Quantity: 0}},
			Options: []rpc.PositionView{
				{Symbol: "SYNB", SecType: "OPT", ConID: 700120, Expiry: "20270205", Strike: 120, Right: "P", Quantity: long},
				{Symbol: "SYNB", SecType: "OPT", ConID: 700110, Expiry: "20270205", Strike: 110, Right: "P", Quantity: short},
			}}
	}
	check := func(pos *rpc.PositionsResult) rpc.OrderView {
		views := everyReadOf(t, []orderbook.OrderJournalEvent{sent, ack})
		reconcileFlatPositionProtectiveOrders(views, pos, now)
		return views[0]
	}
	if v := check(held(2, -4)); v.ReconciliationState != "" || v.LifecycleStatus == rpc.OrderLifecycleUnknownReconcileRequired {
		t.Fatalf("a combination close with both legs held in full is flagged %s/%s: %s", v.ReconciliationState, v.ReconciliationKind, v.LastMessage)
	}
	// The guard still stands where a leg is gone: selling the combination
	// would then open the leg it was meant to close.
	if v := check(held(0, -4)); v.ReconciliationState != "position_mismatch" || v.ReconciliationKind != rpc.OrderReconciliationKindShortEntryFull || v.ShortRiskQuantity != 2 {
		t.Fatalf("a combination close whose long leg is gone: %s/%s short risk %g, want position_mismatch/short_entry_full for 2 units", v.ReconciliationState, v.ReconciliationKind, v.ShortRiskQuantity)
	}
	if v := check(held(2, -2)); v.ReconciliationState != "position_mismatch" || v.ReconciliationKind != rpc.OrderReconciliationKindShortEntryExcess || v.ReduceToQuantity != 1 || v.ShortRiskQuantity != 1 {
		t.Fatalf("a combination close with legs for one unit of two: %s/%s reduce to %g, short risk %g; want short_entry_excess, reduce to 1", v.ReconciliationState, v.ReconciliationKind, v.ReduceToQuantity, v.ShortRiskQuantity)
	}
}
