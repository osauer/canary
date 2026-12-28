// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"strings"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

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

// OrderJournalTryOutcome is what the journal proves about the one try of
// tokenID, and the broker order ID it reserved. It is stricter than
// OrderJournalSendOutcome, for a caller about to send the same order again
// under another token: anything the broker said about the order, by its token,
// its reference or its order ID and however late, counts as reached, and an
// attempt is unsent only by the transport's own word.
func OrderJournalTryOutcome(rows OrderJournalRows, tokenID string) (outcome OrderSendOutcome, orderID int) {
	if strings.TrimSpace(tokenID) == "" {
		return OrderSendUnclear, 0
	}
	var try OrderJournalEvent
	for _, row := range rows {
		if ev := row.Body; ev.PreviewTokenID == tokenID {
			if try.PreviewTokenID == "" {
				try = *ev
			}
			try.ReservedOrderID = max(try.ReservedOrderID, ev.ReservedOrderID)
		}
	}
	attempted, unsent, began := false, false, false
	for _, row := range rows {
		ev := row.Body
		named := ev.PreviewTokenID == tokenID || try.OrderRef != "" && ev.OrderRef == try.OrderRef ||
			began && try.ReservedOrderID > 0 && ev.ReservedOrderID == try.ReservedOrderID && ev.ClientID == try.ClientID && strings.EqualFold(ev.Account, try.Account)
		if !named {
			continue
		}
		began = true
		switch ev.Type {
		case OrderJournalEventPreviewed, OrderJournalEventTokenConfirmed:
		case OrderJournalEventSendAttempted:
			attempted = true
		case OrderJournalEventSendError:
			if ev.SendDisposition != ibkrlib.SendDispositionDefinitelyUnsent {
				return OrderSendUnclear, try.ReservedOrderID
			}
			unsent = true
		default:
			return OrderSendReached, try.ReservedOrderID
		}
	}
	switch {
	case unsent:
		return OrderSendFailedUnsent, try.ReservedOrderID
	case attempted:
		return OrderSendUnclear, try.ReservedOrderID
	default:
		return OrderSendNone, try.ReservedOrderID
	}
}
