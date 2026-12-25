// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestAdaptiveAcknowledgementRejectsDifferentAlgorithm(t *testing.T) {
	intent := OrderJournalEvent{Type: OrderJournalEventModifyRequested, Action: "BUY", OrderType: "LMT", TIF: "DAY", Quantity: 2, LimitPrice: 20}
	ack := intent
	ack.Type = OrderJournalEventBrokerAcknowledged
	ack.AlgoKnown, ack.AlgoStrategy = true, "ArrivalPx"
	if orderModifyAcknowledgementMatches(intent, ack) {
		t.Fatal("different broker algorithm acknowledged plain intent")
	}
}

func TestAdaptiveUnknownAcknowledgementClearsKnownEvidence(t *testing.T) {
	view := rpc.OrderView{AlgoKnown: true, AlgoStrategy: "Adaptive", AdaptivePriority: "Normal"}
	mergeOrderJournalEventIntoView(&view, OrderJournalEvent{Type: OrderJournalEventBrokerAcknowledged})
	if view.AlgoKnown || view.AlgoStrategy != "" {
		t.Fatal("new unknown callback retained old algorithm proof")
	}
	// Retain intended priority so the unknown callback cannot make the order
	// appear safely modifiable as a plain order.
	if view.AdaptivePriority != "Normal" {
		t.Fatal("lost the intended Adaptive identity")
	}
}
