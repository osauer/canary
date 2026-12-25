// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A working combination commits premium only when it buys an option to open,
// and only a covered strategy add has a net limit that bounds it: remaining
// units x limit x multiplier in base currency. Any other opening combination,
// a rate the gate does not hold or a fill the reading may miss refuses, and a
// combination that only buys back sold options commits nothing.
func TestMandatePendingPremiumOfWorkingCombinations(t *testing.T) {
	bought := deltaTestLeg(9101, 1, rpc.OrderActionBuy, 3, 0)
	bought.Contract.Strike = 70
	sold := deltaTestLeg(9102, -1, rpc.OrderActionSell, 3, 0)
	buyBack := deltaTestLeg(9101, 1, rpc.OrderActionBuy, 3, -3)
	for _, tc := range []struct {
		name string
		legs []rpc.StrategyOrderLeg
		edit func(*orderbook.OrderJournalEvent)
		self bool
		want float64
		why  string
	}{
		{name: "covered add at its net limit", legs: []rpc.StrategyOrderLeg{bought, sold}, want: 600},
		{name: "only unfilled units count", legs: []rpc.StrategyOrderLeg{bought, sold}, want: 200,
			edit: func(e *orderbook.OrderJournalEvent) { e.Filled, e.Remaining = 2, 1 }},
		{name: "foreign currency at the gate's rate", legs: []rpc.StrategyOrderLeg{bought, sold}, want: 540,
			edit: func(e *orderbook.OrderJournalEvent) { e.Currency = "USD" }},
		{name: "currency without a rate", legs: []rpc.StrategyOrderLeg{bought, sold}, why: "a working strategy purchase has no bounded premium",
			edit: func(e *orderbook.OrderJournalEvent) { e.Currency = "CHF" }},
		{name: "market order", legs: []rpc.StrategyOrderLeg{bought, sold}, why: "a working strategy purchase has no bounded premium",
			edit: func(e *orderbook.OrderJournalEvent) { e.OrderType = "MKT" }},
		{name: "covered add for nothing", legs: []rpc.StrategyOrderLeg{bought, sold},
			edit: func(e *orderbook.OrderJournalEvent) { e.LimitPrice = 0 }},
		{name: "uncovered legs", legs: []rpc.StrategyOrderLeg{bought}, why: "net limit cannot bound its bought option premiums"},
		{name: "sold combination that opens a bought leg", legs: []rpc.StrategyOrderLeg{bought, sold}, why: "net limit cannot bound its bought option premiums",
			edit: func(e *orderbook.OrderJournalEvent) { e.Action = rpc.OrderActionSell }},
		{name: "buy-back commits nothing", legs: []rpc.StrategyOrderLeg{buyBack}},
		{name: "unknown legs", why: "unknown option premium commitments"},
		{name: "fill after the reading", legs: []rpc.StrategyOrderLeg{bought, sold}, why: "a strategy purchase filled after the premium reading",
			edit: func(e *orderbook.OrderJournalEvent) { e.Filled, e.Remaining, e.At = 1, 2, e.At.Add(time.Hour) }},
		{name: "the order being replaced", legs: []rpc.StrategyOrderLeg{bought, sold}, self: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := mandateTestOverLossServer(t)
			result, kept, _, _ := s.engines.mandateVerdicts.current()
			input := *kept
			input.FXNow = map[string]float64{"USD": 0.9}
			exposure := *result.Exposure
			exposure.AsOf = s.orderNow().Add(time.Second)
			status := s.currentTradingStatus()
			event := orderbook.OrderJournalEvent{Type: orderbook.OrderJournalEventSendAttempted, At: s.orderNow(), OrderRef: "combo", PreviewTokenID: "combo-token", ReservedOrderID: 1002,
				ClientID: status.ClientID, Account: status.Account, Mode: status.Mode, Endpoint: status.Endpoint, Symbol: "SYNB", SecType: "BAG", Currency: "EUR",
				Action: rpc.OrderActionBuy, OrderType: "LMT", LimitPrice: 2, Quantity: 3, Remaining: 3, Status: "Submitted"}
			if tc.legs != nil {
				event.StrategyGroup = &rpc.StrategyOrderDraft{Units: 3, GuaranteedCombo: true, Legs: tc.legs}
			}
			if tc.edit != nil {
				tc.edit(&event)
			}
			if err := s.orders.orderJournal.Append(event); err != nil {
				t.Fatal(err)
			}
			draft := rpc.OrderDraft{Action: "BUY", OrderRef: "next", Quantity: 1, OrderType: "LMT", LimitPrice: 8, Contract: rpc.ContractParams{ConID: 9009, Symbol: "SYNA", SecType: "OPT", Currency: "EUR", Multiplier: 100}}
			if tc.self {
				draft.OrderRef = "combo"
			}
			got, err := s.mandatePendingPremium(draft, &input, &exposure, "EUR")
			if tc.why != "" {
				if err == nil || !strings.Contains(err.Error(), tc.why) {
					t.Fatalf("premium %v err %v, want a refusal naming %q", got, err, tc.why)
				}
				return
			}
			if err != nil || math.Abs(got["SYNB"]-tc.want) > 1e-8 {
				t.Fatalf("premium %v err %v, want %g", got, err, tc.want)
			}
		})
	}
}
