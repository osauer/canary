// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"math"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestCashLedgerFillCutoffUsesConfirmedScopedIncreasesOnly(t *testing.T) {
	now := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	view := rpc.OrderView{OrderRef: "synthetic-fill", Account: scope.Account, Mode: scope.Mode, Filled: 3}
	first, latest := now.Add(-time.Minute), now.Add(-time.Second)
	event := func(at time.Time, filled float64) rpc.OrderEvent {
		return rpc.OrderEvent{Type: orderbook.OrderJournalEventStatusUpdated, Account: scope.Account, Mode: scope.Mode, At: at, Filled: filled, ExecTime: "untrusted broker time"}
	}
	events := []rpc.OrderEvent{event(first, 1), event(latest, 3), event(now, 3), {Type: orderbook.OrderJournalEventCancelRequested, Filled: 3, At: now}}
	foreign := view
	foreign.OrderRef, foreign.Account = "foreign-fill", "DU7654321"
	foreignEvent := event(now, 100)
	foreignEvent.Account = foreign.Account
	got, err := FillCutoff([]rpc.OrderView{view, foreign}, orderbook.OrderRowsForTest(map[string][]rpc.OrderEvent{orderbook.OrderViewKey(view): events, orderbook.OrderViewKey(foreign): {foreignEvent}}), scope, now)
	if err != nil || !got.Equal(latest) {
		t.Fatal("duplicate/bookkeeping/foreign receipt moved the fill frontier", got, err)
	}
	// A new execution/correction can affect cash without raising cumulative
	// quantity. Replayed execution IDs still cannot move the frontier.
	events = append(events, event(now, 3))
	events[len(events)-1].ExecID = "synthetic-execution-correction"
	if got, err := FillCutoff([]rpc.OrderView{view}, orderbook.OrderRowsForTest(map[string][]rpc.OrderEvent{orderbook.OrderViewKey(view): events}), scope, now); err != nil || !got.Equal(now) {
		t.Fatal("new execution correction did not invalidate earlier cash", got, err)
	}
	// Receipt clock regression cannot certify whether retained cash preceded
	// a later inserted fill. Hold instead of weakening the frontier.
	view.Filled = 4
	events = append(events, event(first.Add(time.Second), 4))
	if got, err := FillCutoff([]rpc.OrderView{view}, orderbook.OrderRowsForTest(map[string][]rpc.OrderEvent{orderbook.OrderViewKey(view): events}), scope, now); err == nil || !got.IsZero() {
		t.Fatal("clock regression certified old cash", got, err)
	}
}

func TestCashLedgerFillCutoffRefusesAmbiguousEvidence(t *testing.T) {
	now := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	for _, scenario := range []string{"unbound-scope", "view-account-missing", "view-mode-missing", "view-mode-unknown", "view-account-aggregate", "event-account-missing", "event-mode-missing", "foreign-event", "unstamped", "future", "missing-events", "bookkeeping-only", "nonfinite", "negative", "cumulative-regression", "uncertain-send", "send-not-acknowledged", "unknown-reconciliation"} {
		t.Run(scenario, func(t *testing.T) {
			view := rpc.OrderView{OrderRef: "synthetic-fill", Account: scope.Account, Mode: scope.Mode, Filled: 1}
			ev := rpc.OrderEvent{Type: orderbook.OrderJournalEventStatusUpdated, Account: scope.Account, Mode: scope.Mode, At: now.Add(-time.Second), Filled: 1}
			selected := scope
			events := []rpc.OrderEvent{ev}
			switch scenario {
			case "unbound-scope":
				selected.Mode = "unknown"
			case "view-account-missing":
				view.Account = ""
			case "view-mode-missing":
				view.Mode = ""
			case "view-mode-unknown":
				view.Mode = rpc.AccountModeUnknown
			case "view-account-aggregate":
				view.Account = "All"
			case "event-account-missing":
				events[0].Account = ""
			case "event-mode-missing":
				events[0].Mode = ""
			case "foreign-event":
				events[0].Account = "DU7654321"
			case "unstamped":
				events[0].At = time.Time{}
			case "future":
				events[0].At = now.Add(time.Second)
			case "missing-events":
				events = nil
			case "bookkeeping-only":
				events[0].Type = orderbook.OrderJournalEventReconciledAbsent
			case "nonfinite":
				events[0].Filled = math.Inf(1)
			case "negative":
				events[0].Filled = -1
			case "cumulative-regression":
				events = append(events, ev)
				events[1].Filled = 0.5
			case "uncertain-send":
				view.SendState = orderbook.OrderSendStateUncertainSend
			case "send-not-acknowledged":
				view.SendState = orderbook.OrderSendStateSendAttempted
			case "unknown-reconciliation":
				view.LifecycleStatus = rpc.OrderLifecycleUnknownReconcileRequired
			}
			if at, err := FillCutoff([]rpc.OrderView{view}, orderbook.OrderRowsForTest(map[string][]rpc.OrderEvent{orderbook.OrderViewKey(view): events}), selected, now); err == nil || !at.IsZero() {
				t.Fatal("ambiguous evidence certified old cash", at, err)
			}
		})
	}
}
