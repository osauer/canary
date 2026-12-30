// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"fmt"
	"iter"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func StockEntryLinksEqual(a, b *rpc.StockEntryLink) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// Derive from the full durable event sequence, including terminal parents.
// Holdings, disappearance from open orders and local send returns prove neither
// a parent fill nor activation of its child.
func deriveStockEntryStates(views []rpc.OrderView, events []OrderJournalEvent) {
	for i := range views {
		child := &views[i]
		if child.EntryLink == nil {
			continue
		}
		child.ModifyEligible = false
		child.EntryState = "relationship_unknown"
		parent, ok := stockEntryParent(views, child)
		if !ok {
			continue
		}
		if child.BrokerParentID == nil {
			if child.SendState == OrderSendStateSendAttempted {
				child.EntryState = "awaiting_broker"
			}
			continue
		}
		proof := stockEntryProofFrom(events, parent, child)
		if !proof.termsAcknowledged {
			continue
		}
		stockEntrySetState(parent, child, proof)
	}
}

// stockEntryParent is the entry order the stop is attached to: the only one
// of its account, client and endpoint the link names, whose attached stop
// the child's own terms match exactly. The broker's parent id, once it has
// named one, must be that order's.
func stockEntryParent(views []rpc.OrderView, child *rpc.OrderView) (*rpc.OrderView, bool) {
	link := child.EntryLink
	var parent *rpc.OrderView
	matches := 0
	for j := range views {
		p := &views[j]
		if p.OrderRef == link.ParentRef && p.ReservedOrderID == link.ParentID && p.Account == child.Account && p.ClientID == child.ClientID && p.Endpoint == child.Endpoint && p.Mode == child.Mode {
			matches++
			parent = p
		}
	}
	if matches != 1 || parent.AttachedStop == nil || link.PairRef != parent.OrderRef || parent.Action != "BUY" || parent.SecType != "STK" || parent.ConID != child.ConID || parent.Currency != child.Currency || parent.Quantity != float64(link.EntryQuantity) || (child.Quantity <= 0 || child.Quantity > float64(link.EntryQuantity)) || child.OrderType != "STP" || child.Action != "SELL" || child.FixedStopPrice != parent.AttachedStop.Price || child.TIF != "GTC" || child.OutsideRTH || child.TriggerMethod != 2 {
		return nil, false
	}
	if child.BrokerParentID != nil && *child.BrokerParentID != link.ParentID {
		return nil, false
	}
	return parent, true
}

// stockEntryProof is what the broker's own events prove about a pair, by
// position in the durable sequence; -1 is not proven.
type stockEntryProof struct {
	// parentFilledAt is the first event with the whole entry filled.
	parentFilledAt int
	// childWorkingAt is the stop's latest status, while that status shows it
	// working under its parent.
	childWorkingAt int
	// termsAcknowledged says the stop's quantity is the entry's, or a smaller
	// one the broker acknowledged.
	termsAcknowledged bool
}

// stockEntryProofFrom reads the pair's proof in event order: a later status
// of the stop replaces an earlier one, and a shrink counts only when its
// acknowledgement follows the exact request.
func stockEntryProofFrom(events []OrderJournalEvent, parent, child *rpc.OrderView) stockEntryProof {
	link := child.EntryLink
	proof := stockEntryProof{parentFilledAt: -1, childWorkingAt: -1, termsAcknowledged: child.Quantity == float64(link.EntryQuantity)}
	var shrinkIntent *OrderJournalEvent
	for n, e := range events {
		if orderJournalKey(e) == OrderViewKey(*child) && e.Type == OrderJournalEventModifyRequested && e.EntryLink != nil && StockEntryLinksEqual(e.EntryLink, link) && e.FixedStopPrice == parent.AttachedStop.Price && e.Quantity == child.Quantity {
			intent := e
			shrinkIntent = &intent
		}
		if shrinkIntent != nil && orderJournalKey(e) == OrderViewKey(*child) && orderModifyAcknowledgementMatches(*shrinkIntent, e) {
			proof.termsAcknowledged = true
		}
		broker := e.Type == OrderJournalEventBrokerAcknowledged || e.Type == OrderJournalEventStatusUpdated
		if !broker {
			continue
		}
		if orderJournalKey(e) == OrderViewKey(*parent) && e.ReservedOrderID == parent.ReservedOrderID && e.Filled >= float64(link.EntryQuantity) {
			if proof.parentFilledAt < 0 {
				proof.parentFilledAt = n
			}
		}
		if orderJournalKey(e) == OrderViewKey(*child) && e.ReservedOrderID == child.ReservedOrderID && e.Status != "Execution" {
			proof.childWorkingAt = -1
			if e.BrokerParentID != nil && *e.BrokerParentID == link.ParentID && (e.Status == "Submitted" || e.Status == "PreSubmitted") && e.WhyHeld == "" && (e.Deactivated == nil || !*e.Deactivated) {
				proof.childWorkingAt = n
			}
		}
	}
	return proof
}

// stockEntrySetState names the stop's state from the proof: held while its
// entry still works, active only when the broker showed it working after the
// whole entry filled, pending until then, terminal once it is closed. Only
// an active stop may be modified.
func stockEntrySetState(parent, child *rpc.OrderView, proof stockEntryProof) {
	link := child.EntryLink
	if proof.parentFilledAt >= 0 && parent.Filled >= float64(link.EntryQuantity) {
		child.EntryState = "activation_pending"
		if proof.childWorkingAt > proof.parentFilledAt && child.Open && (child.LifecycleStatus == rpc.OrderLifecycleSubmitted || child.LifecycleStatus == rpc.OrderLifecyclePreSubmitted || child.LifecycleStatus == rpc.OrderLifecyclePartiallyFilled) && (child.Deactivated == nil || !*child.Deactivated) {
			child.EntryState = "active"
			child.ModifyEligible = orderViewModifyEligible(*child)
		}
		if !child.Open {
			child.EntryState = "terminal"
		}
	} else if parent.Open && (parent.LifecycleStatus == rpc.OrderLifecycleSubmitted || parent.LifecycleStatus == rpc.OrderLifecyclePreSubmitted || parent.LifecycleStatus == rpc.OrderLifecyclePartiallyFilled) && child.Open && strings.EqualFold(child.Status, "PreSubmitted") {
		child.EntryState = "held"
	}
}

// stockEntryRefusedStop is the attached stop of parent that the broker
// refused before any share of it filled, if there is exactly one.
func stockEntryRefusedStop(views []rpc.OrderView, parent rpc.OrderView) (rpc.OrderView, bool) {
	if parent.AttachedStop == nil {
		return rpc.OrderView{}, false
	}
	var found []rpc.OrderView
	for _, child := range views {
		link := child.EntryLink
		if link == nil || link.ParentRef != parent.OrderRef || link.ParentID != parent.ReservedOrderID || child.Account != parent.Account ||
			child.ClientID != parent.ClientID || child.Endpoint != parent.Endpoint || child.Mode != parent.Mode {
			continue
		}
		found = append(found, child)
	}
	if len(found) != 1 {
		return rpc.OrderView{}, false
	}
	child := found[0]
	refused := !child.Open && child.Filled == 0 && (child.LifecycleStatus == rpc.OrderLifecycleRejected || child.LifecycleStatus == rpc.OrderLifecycleInactive)
	return child, refused
}

// StockEntryAwaitingWithdrawal reports an entry whose attached stop the
// broker refused while the broker has never acknowledged the entry itself:
// sent with transmit=false, it can sit untransmitted at the broker, where a
// human could transmit it by hand without its stop. The daemon withdraws
// it, once: an entry whose cancel left or may have left, by the journal's
// events, is never cancelled again, whatever the broker answered. A cancel that
// provably never left counts for nothing. An entry the broker acknowledged
// (working or filled) is not touched.
func StockEntryAwaitingWithdrawal(views []rpc.OrderView, parent rpc.OrderView, events iter.Seq[OrderJournalEvent]) bool {
	if !parent.Open || parent.PermID != 0 || parent.SendState == OrderSendStateBrokerAcknowledged || parent.Filled > 0 ||
		parent.ReservedOrderID <= 0 || parent.LifecycleStatus == rpc.OrderLifecyclePendingCancel {
		return false
	}
	_, refused := stockEntryRefusedStop(views, parent)
	return refused && orderCancelFrame(events, parent) == cancelNotSent
}

// cancelFrame is what the journal proves about the cancels of one order.
type cancelFrame int

const (
	cancelNotSent cancelFrame = iota // none was asked for, or each provably never left
	cancelUnclear                    // one was asked for and may have left
	cancelSent                       // one was written to the broker
)

// orderCancelFrame reads the order's cancels from the journal.
func orderCancelFrame(events iter.Seq[OrderJournalEvent], view rpc.OrderView) cancelFrame {
	return orderChangeFrame(events, view, OrderJournalEventCancelRequested, corestore.ActionCancel, corestore.ActionSmokeCleanup)
}

// orderChangeFrame reads the order's changes of one kind from the journal.
// Each attempt is a request and, by the same attempt ID, the outcome of its
// send.
func orderChangeFrame(events iter.Seq[OrderJournalEvent], view rpc.OrderView, request string, kinds ...corestore.ActionKind) cancelFrame {
	key := OrderViewKey(view)
	attempts := map[string]cancelFrame{}
	for e := range events {
		if orderJournalKey(e) != key {
			continue
		}
		switch {
		case e.Type == request:
			attempts[e.AttemptID] = cancelUnclear
		case !slices.Contains(kinds, e.ActionKind):
		case e.Type == OrderJournalEventSendCompleted:
			attempts[e.AttemptID] = cancelSent
		case e.Type == OrderJournalEventSendError && e.SendDisposition == ibkrlib.SendDispositionDefinitelyUnsent:
			delete(attempts, e.AttemptID)
		}
	}
	frame := cancelNotSent
	for _, attempt := range attempts {
		frame = max(frame, attempt)
	}
	return frame
}

// deriveRefusedStopPairs says on both records of a pair whose stop the
// broker refused what that means for the entry, with the broker's reason:
// withdrawn (only when Canary's cancel for it left), its withdrawal sent or
// unclear, not withdrawn, working without the stop, or filled without it. "Not
// withdrawn" holds for the moment before the cancel leaves and for good when no
// cancel can be sent any more, so it says what may stand in TWS. An entry with
// its own broker verdict (rejected, inactive) keeps it. A later broker event's
// text never hides the sentence, since it is derived from the pair each time.
func deriveRefusedStopPairs(views []rpc.OrderView, events []OrderJournalEvent) {
	for i := range views {
		parent := &views[i]
		child, refused := stockEntryRefusedStop(views, *parent)
		if !refused || parent.LifecycleStatus == rpc.OrderLifecycleRejected || parent.LifecycleStatus == rpc.OrderLifecycleInactive {
			continue
		}
		reason := strings.TrimSpace(child.LastMessage)
		if reason == "" {
			reason = "no reason given"
		}
		cancel := orderCancelFrame(slices.Values(events), *parent)
		var msg string
		switch {
		case parent.Filled > 0:
			msg = fmt.Sprintf("The broker refused the attached stop (%s); the entry filled %g shares that this stop does not protect.", reason, parent.Filled)
		case !parent.Open && (cancel == cancelSent || cancel == cancelUnclear && parent.LifecycleStatus == rpc.OrderLifecycleCancelled):
			msg = fmt.Sprintf("The broker refused the attached stop (%s); the entry was withdrawn.", reason)
		case !parent.Open:
			continue
		case cancel == cancelSent:
			msg = fmt.Sprintf("The broker refused the attached stop (%s); the entry's withdrawal was sent to the broker.", reason)
		case cancel == cancelUnclear:
			msg = fmt.Sprintf("The broker refused the attached stop (%s); the entry's withdrawal may not have reached the broker, so the entry may still stand in TWS, untransmitted and without its stop.", reason)
		case StockEntryAwaitingWithdrawal(views, *parent, slices.Values(events)):
			parent.CancelEligible = true
			msg = fmt.Sprintf("The broker refused the attached stop (%s); the entry has not been withdrawn and may still stand in TWS, untransmitted and without its stop.", reason)
		default:
			msg = fmt.Sprintf("The broker refused the attached stop (%s); the entry is working without it.", reason)
		}
		parent.LastMessage = msg
		for j := range views {
			if OrderViewKey(views[j]) == OrderViewKey(child) {
				views[j].LastMessage = msg
			}
		}
	}
}
