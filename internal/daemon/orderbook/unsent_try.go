// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"

// UnsentTry is what the order journal knows of an attempt it proves unsent:
// the reference and client it was previewed under, and the broker order ID it
// reserved, zero when it ended before that.
type UnsentTry struct {
	orderRef          string
	clientID, orderID int
}

// UnsentTryOf returns the attempt of tokenID when the journal proves that no
// byte of it left. The journal must hold the token's preview, which every
// attempt has before its intent: a journal without it does not cover the
// attempt, and its silence proves nothing.
func UnsentTryOf(rows OrderJournalRows, tokenID string) (UnsentTry, bool) {
	outcome, orderID := OrderJournalTryOutcome(rows, tokenID)
	if outcome != OrderSendNone && outcome != OrderSendFailedUnsent {
		return UnsentTry{}, false
	}
	for _, row := range rows {
		if ev := row.Body; ev.Type == OrderJournalEventPreviewed && ev.PreviewTokenID == tokenID && ev.OrderRef != "" {
			return UnsentTry{orderRef: ev.OrderRef, clientID: ev.ClientID, orderID: orderID}, true
		}
	}
	return UnsentTry{}, false
}

// BrokerDoubtsUnsent is why the orders the broker reports contradict the
// journal's proof, "" when they do not: one of them is the attempt itself, or
// an order of the same API client that the journal never staged, so the
// journal is missing sends.
func BrokerDoubtsUnsent(rows OrderJournalRows, try UnsentTry, reported []ibkrlib.OrderLifecycleEvent) string {
	refs, ids := map[string]bool{}, map[int]bool{}
	for _, row := range rows {
		if ev := row.Body; ev.Type == OrderJournalEventSendAttempted {
			refs[ev.OrderRef] = true
			if ev.ClientID == try.clientID {
				ids[ev.ReservedOrderID] = true
			}
		}
	}
	for _, o := range reported {
		own := !o.ClientIDPresent || o.ClientID == try.clientID
		switch {
		case o.WhatIf:
		case o.OrderRef == try.orderRef, own && try.orderID > 0 && o.OrderID == try.orderID:
			return "the broker reports this order"
		case own && !(o.OrderRef != "" && refs[o.OrderRef]) && !(o.OrderID > 0 && ids[o.OrderID]):
			return "the broker reports an order of this connection that the order journal does not hold"
		}
	}
	return ""
}
