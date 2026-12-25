// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import "strings"

// OrderSendOutcome is what the order journal proves about one preview
// token's broker send.
type OrderSendOutcome int

const (
	// OrderSendNone: the journal holds no attempt, so no frame was sent;
	// the place path stages its attempt before the first frame.
	OrderSendNone OrderSendOutcome = iota
	// OrderSendFailedUnsent: the attempt failed and provably sent nothing.
	OrderSendFailedUnsent
	// OrderSendUnclear: an attempt was staged without a known outcome.
	OrderSendUnclear
	// OrderSendReached: the send completed or the broker answered it.
	OrderSendReached
)

// OrderJournalSendOutcome classifies the send of tokenID from the journal
// events that carry it, with the order reference they name.
func OrderJournalSendOutcome(events []OrderJournalEvent, tokenID string) (OrderSendOutcome, string) {
	if strings.TrimSpace(tokenID) == "" {
		return OrderSendNone, ""
	}
	attempted, orderRef := false, ""
	for _, ev := range events {
		if ev.PreviewTokenID != tokenID {
			continue
		}
		switch ev.Type {
		case OrderJournalEventSendCompleted, OrderJournalEventBrokerAcknowledged, OrderJournalEventStatusUpdated:
			return OrderSendReached, ev.OrderRef
		case OrderJournalEventSendAttempted:
			attempted = true
			if orderRef == "" {
				orderRef = ev.OrderRef
			}
		case OrderJournalEventSendError:
			if ev.SendDisposition == "" || ev.SendDisposition == "definitely_unsent" {
				return OrderSendFailedUnsent, ev.OrderRef
			}
			attempted = true
			if orderRef == "" {
				orderRef = ev.OrderRef
			}
		}
	}
	if attempted {
		return OrderSendUnclear, orderRef
	}
	return OrderSendNone, ""
}
