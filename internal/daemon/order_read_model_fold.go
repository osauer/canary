// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func buildOrderViews(events []orderJournalEvent) []rpc.OrderView {
	aliases := orderJournalKeyAliases(events)
	foldsByKey := map[string]*orderViewFold{}
	for _, ev := range events {
		key := orderJournalCanonicalKey(ev, aliases)
		if key == "" {
			continue
		}
		fold := foldsByKey[key]
		if fold == nil {
			fold = &orderViewFold{attempts: make(map[string]*orderAttemptFold)}
			foldsByKey[key] = fold
		}
		fold.merge(ev)
	}
	views := make([]rpc.OrderView, 0, len(foldsByKey))
	for _, fold := range foldsByKey {
		view, last, attemptUncertain := fold.finish()
		view.LifecycleStatus = mapOrderViewLifecycleStatus(view, last, attemptUncertain)
		view.Open = orderViewIsOpen(view)
		view.ModifyEligible = orderViewModifyEligible(view)
		view.CancelEligible = orderViewCancelEligibleWithAttemptTruth(view, attemptUncertain)
		views = append(views, view)
	}
	deriveStockEntryStates(views, events)
	deriveRefusedStopPairs(views, events)
	sortOrderViews(views)
	return views
}

type orderAttemptFold struct {
	action     corestore.ActionKind
	intent     orderJournalEvent
	before     rpc.OrderView
	beforeLast orderJournalEvent
	seq        int // the attempt's place among the order's attempts
	completed  bool
	resolved   bool
	uncertain  bool
	unsent     bool // proven never to have reached the broker
	refused    bool // answered by a broker rejection
	taken      bool // the order filled after the broker repeated the change's terms
}

type orderViewFold struct {
	view               rpc.OrderView
	last               orderJournalEvent
	attempts           map[string]*orderAttemptFold
	terminal           bool
	definitiveTerminal bool
	worked             bool // the broker has reported the order working
}

func (f *orderViewFold) merge(ev orderJournalEvent) {
	if f == nil {
		return
	}
	if orderEventIsComboLegExecution(ev, f.view) {
		// Evidence about a leg, kept in the order's history. It is not the
		// order's contract, count or end (orderEventIsComboLegExecution),
		// in a journal written today or one written before the leg was told
		// apart.
		return
	}
	// A callback that omits the flag cannot clear explicit deactivation evidence.
	if (ev.Type == orderJournalEventStatusUpdated || ev.Type == orderJournalEventBrokerAcknowledged) && ev.Deactivated == nil {
		ev.Deactivated = cloneBoolPtr(f.view.Deactivated)
		if ev.Deactivated != nil && *ev.Deactivated && !orderLifecycleStatusIsTerminal(mapOrderJournalLifecycleStatus(ev)) {
			ev.SendState = orderSendStateBrokerAcknowledged
		}
	}
	// Older status-only Inactive evidence cannot distinguish a retained order.
	// Only an explicit later openOrder can correct it; actual terminal fills,
	// cancellations and broker errors remain sticky.
	if f.terminal && !f.definitiveTerminal && ev.Type == orderJournalEventBrokerAcknowledged && ev.Deactivated != nil && *ev.Deactivated &&
		strings.EqualFold(f.view.Status, "Inactive") {
		f.terminal = false
	}
	if f.terminal && !orderJournalEventIsTerminal(ev) {
		// Terminal broker evidence is sticky. A delayed local send return or a
		// nonterminal status callback can add audit history, but cannot resurrect
		// the product row.
		return
	}

	if len(f.attempts) > 0 && (ev.Type == orderJournalEventPreviewed || ev.Type == orderJournalEventTokenConfirmed) {
		// Reviewing a change sends nothing: an order already sent keeps its
		// terms until the change is requested.
		terms := f.view
		mergeOrderJournalEventIntoView(&f.view, ev)
		restoreOrderTerms(&f.view, terms)
		f.last = ev
		return
	}

	if orderJournalEventStartsAttempt(ev) {
		attempt := &orderAttemptFold{action: ev.ActionKind, intent: ev, before: f.view, beforeLast: f.last, seq: len(f.attempts)}
		f.attempts[ev.AttemptID] = attempt
		mergeOrderJournalEventIntoView(&f.view, ev)
		f.last = ev
		return
	}

	if ev.AttemptID != "" && (ev.Type == orderJournalEventSendCompleted || ev.Type == orderJournalEventSendError) {
		attempt := f.attempts[ev.AttemptID]
		if attempt == nil {
			// A typed outcome without its staged half is corrupted/incomplete
			// evidence. Keep it conservative instead of guessing an action.
			attempt = &orderAttemptFold{action: ev.ActionKind, before: f.view, beforeLast: f.last, seq: len(f.attempts), uncertain: true}
			f.attempts[ev.AttemptID] = attempt
		}
		if attempt.action != ev.ActionKind {
			attempt.uncertain = true
		}
		if attempt.resolved || f.terminal {
			// A broker acknowledgement or terminal callback can race ahead of the
			// local send return. That stronger evidence dominates late uncertainty.
			return
		}
		if ev.Type == orderJournalEventSendCompleted {
			attempt.completed = true
			if f.last.Type == orderJournalEventBrokerError && (attempt.action == corestore.ActionPlace || attempt.action == corestore.ActionExercise) {
				// The broker answered this send before the local call
				// returned. The return says only that the bytes were written,
				// so the broker's error stays the order's latest word.
				return
			}
			mergeOrderJournalEventIntoView(&f.view, ev)
			f.last = ev
			return
		}
		switch ev.SendDisposition {
		case ibkrlib.SendDispositionDefinitelyUnsent:
			attempt.resolved, attempt.unsent = true, true
			if attempt.action == corestore.ActionPlace || attempt.action == corestore.ActionExercise {
				mergeOrderJournalEventIntoView(&f.view, ev)
				f.view.SendState = orderSendStateTerminal
				f.last = ev
				return
			}
			// A proven-unsent modify/cancel did not alter broker state. Restore
			// exactly the working frontier that existed before this attempt.
			lastMessage := ev.Message
			f.view = attempt.before
			f.last = attempt.beforeLast
			if lastMessage != "" {
				f.view.LastMessage = lastMessage
			}
			return
		case ibkrlib.SendDispositionMayHaveWritten, ibkrlib.SendDispositionUnknown:
			attempt.uncertain = true
		default:
			attempt.uncertain = true
		}
		mergeOrderJournalEventIntoView(&f.view, ev)
		f.last = ev
		return
	}

	if attempt := f.refusedChange(ev); attempt != nil {
		// The broker refused a change or a cancel, not the working order. The
		// order needs a check and stays open, on the terms it had before the
		// change, for what the broker says next.
		terms := f.view
		if attempt.action == corestore.ActionModify && !attempt.refused && !attempt.taken {
			terms = attempt.before
		}
		f.view.LastEvent = attempt.intent.Type
		mergeOrderJournalEventIntoView(&f.view, ev)
		// The journaled error can carry the refused terms.
		restoreOrderTerms(&f.view, terms)
		f.last = ev
		attempt.resolved, attempt.refused = true, true
		return
	}
	if ev.Filled > f.view.Filled {
		for _, attempt := range f.attempts {
			attempt.taken = attempt.taken || attempt.action == corestore.ActionModify && attempt.resolved && !attempt.refused
		}
	}
	mergeOrderJournalEventIntoView(&f.view, ev)
	f.last = ev
	if orderJournalEventIsTerminal(ev) {
		// Once definitive finality was seen, a later Inactive callback cannot
		// turn it into the ambiguous terminal state that retention may correct.
		if ev.Type == orderJournalEventBrokerError || mapOrderJournalLifecycleStatus(ev) != rpc.OrderLifecycleInactive {
			f.definitiveTerminal = true
		}
		f.terminal = true
		for _, attempt := range f.attempts {
			attempt.resolved = true
		}
		return
	}
	switch {
	case ev.Type == orderJournalEventBrokerAcknowledged:
		f.worked = true
	case ev.Type == orderJournalEventStatusUpdated:
		switch mapOrderJournalLifecycleStatus(ev) {
		case rpc.OrderLifecyclePreSubmitted, rpc.OrderLifecycleSubmitted, rpc.OrderLifecyclePartiallyFilled:
			f.worked = true
		}
	}
	if ev.Type == orderJournalEventBrokerAcknowledged {
		f.resolveAttempts(corestore.ActionPlace)
		f.resolveMatchingModifyAttempt(ev)
		return
	}
	if ev.Type == orderJournalEventStatusUpdated && strings.EqualFold(strings.TrimSpace(ev.Status), "PendingCancel") {
		f.resolveAttempts(corestore.ActionCancel, corestore.ActionSmokeCleanup)
	}
}

// refusedChange returns the change or cancel a broker rejection answers: the
// latest one still unanswered for an order the broker had reported working,
// else the latest one sent. The broker can repeat a change's new terms in an
// openOrder and refuse it afterwards, so an acknowledged change counts too. A
// rejection code alone never ends such an order; a final status, a
// cancellation or its absence from the broker's list of open orders does. Any
// other rejection is the order's own.
func (f *orderViewFold) refusedChange(ev orderJournalEvent) *orderAttemptFold {
	if !f.worked || ev.Type != orderJournalEventBrokerError || mapBrokerErrorLifecycleStatus(ev.ErrorCode, ev.Status) != rpc.OrderLifecycleRejected {
		return nil
	}
	var latest *orderAttemptFold
	for _, attempt := range f.attempts {
		switch attempt.action {
		case corestore.ActionModify, corestore.ActionCancel, corestore.ActionSmokeCleanup:
			if attempt.unsent {
				continue
			}
			if latest == nil || attempt.resolved != latest.resolved && !attempt.resolved || attempt.resolved == latest.resolved && attempt.seq > latest.seq {
				latest = attempt
			}
		}
	}
	return latest
}

// restoreOrderTerms puts back an order's terms after an event that named terms
// the order does not have. Fills that arrived in between stay.
func restoreOrderTerms(view *rpc.OrderView, before rpc.OrderView) {
	view.OrderType, view.TIF, view.OpenClose = before.OrderType, before.TIF, before.OpenClose
	view.Quantity, view.LimitPrice, view.FixedStopPrice = before.Quantity, before.LimitPrice, before.FixedStopPrice
	view.Trail = cloneTrailSpec(before.Trail)
	view.TriggerMethod, view.OutsideRTH = before.TriggerMethod, before.OutsideRTH
	view.AdaptivePriority, view.AlgoStrategy, view.AlgoKnown = before.AdaptivePriority, before.AlgoStrategy, before.AlgoKnown
	view.Remaining = max(0, before.Remaining-(view.Filled-before.Filled))
}

func (f *orderViewFold) resolveMatchingModifyAttempt(ack orderJournalEvent) {
	for _, attempt := range f.attempts {
		if attempt.action != corestore.ActionModify || attempt.resolved || !orderModifyAcknowledgementMatches(attempt.intent, ack) {
			continue
		}
		attempt.resolved = true
		attempt.uncertain = false
		// A change sent before this one no longer waits for an answer.
		for _, earlier := range f.attempts {
			if earlier.action == corestore.ActionModify && earlier.seq < attempt.seq {
				earlier.resolved, earlier.uncertain = true, false
			}
		}
	}
}

func orderModifyAcknowledgementMatches(intent, ack orderJournalEvent) bool {
	if intent.Type != orderJournalEventModifyRequested || ack.Type != orderJournalEventBrokerAcknowledged {
		return false
	}
	equalText := func(a, b string) bool {
		return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	if intent.EntryLink != nil && (ack.BrokerParentID == nil || *ack.BrokerParentID != intent.EntryLink.ParentID || intent.FixedStopPrice != ack.FixedStopPrice) {
		return false
	}
	return equalText(intent.Action, ack.Action) &&
		equalText(intent.OrderType, ack.OrderType) &&
		equalText(intent.TIF, ack.TIF) &&
		orderAlgorithmMatches(intent.AdaptivePriority, ack.AdaptivePriority, ack.AlgoStrategy, ack.AlgoKnown) &&
		intent.TriggerMethod == ack.TriggerMethod &&
		intent.OutsideRTH == ack.OutsideRTH &&
		math.Abs(intent.Quantity-ack.Quantity) <= 1e-9 &&
		math.Abs(intent.LimitPrice-ack.LimitPrice) <= 1e-9 &&
		orderModifyAcknowledgementTrailMatches(intent.Trail, ack.Trail)
}

func orderModifyAcknowledgementTrailMatches(intent, ack *rpc.OrderTrailSpec) bool {
	if intent == nil || ack == nil {
		return intent == nil && ack == nil
	}
	return strings.EqualFold(strings.TrimSpace(intent.Basis), strings.TrimSpace(ack.Basis)) &&
		strings.EqualFold(strings.TrimSpace(intent.OffsetType), strings.TrimSpace(ack.OffsetType)) &&
		trailSpecsEquivalent(intent, ack)
}

func (f *orderViewFold) resolveAttempts(actions ...corestore.ActionKind) {
	wanted := make(map[corestore.ActionKind]bool, len(actions))
	for _, action := range actions {
		wanted[action] = true
	}
	for _, attempt := range f.attempts {
		if wanted[attempt.action] {
			attempt.resolved = true
			attempt.uncertain = false
		}
	}
}

func (f *orderViewFold) finish() (rpc.OrderView, orderJournalEvent, bool) {
	if f == nil {
		return rpc.OrderView{}, orderJournalEvent{}, false
	}
	attemptUncertain := false
	if !f.terminal {
		for _, attempt := range f.attempts {
			if attempt.resolved || (attempt.completed && !attempt.uncertain) {
				continue
			}
			// A stage without a correlated local return means the process may have
			// died on either side of the wire call. Explicit may-have/unknown errors
			// are the same conservative product state.
			f.view.SendState = orderSendStateUncertainSend
			attemptUncertain = true
			break
		}
	}
	return f.view, f.last, attemptUncertain
}

func orderJournalEventStartsAttempt(ev orderJournalEvent) bool {
	if ev.AttemptID == "" || ev.ActionKind == "" {
		return false
	}
	switch ev.Type {
	case orderJournalEventSendAttempted:
		return ev.ActionKind == corestore.ActionPlace || ev.ActionKind == corestore.ActionExercise ||
			ev.ActionKind == corestore.ActionPurge || ev.ActionKind == corestore.ActionRestore
	case orderJournalEventModifyRequested:
		return ev.ActionKind == corestore.ActionModify
	case orderJournalEventCancelRequested:
		return ev.ActionKind == corestore.ActionCancel || ev.ActionKind == corestore.ActionSmokeCleanup
	default:
		return false
	}
}

func orderJournalEventIsTerminal(ev orderJournalEvent) bool {
	if ev.Type == orderJournalEventReconciledAbsent {
		return true
	}
	if ev.Type == orderJournalEventBrokerError {
		return orderLifecycleStatusIsTerminal(mapBrokerErrorLifecycleStatus(ev.ErrorCode, ev.Status))
	}
	if ev.Type == orderJournalEventStatusUpdated || ev.Type == orderJournalEventBrokerAcknowledged {
		return orderLifecycleStatusIsTerminal(mapOrderJournalLifecycleStatus(ev))
	}
	return ev.SendState == orderSendStateTerminal
}

func buildOrderEventsByKey(events []orderJournalEvent) orderEventRows {
	aliases := orderJournalKeyAliases(events)
	out := orderEventRows{}
	for _, ev := range events {
		key := orderJournalCanonicalKey(ev, aliases)
		if key == "" {
			continue
		}
		out[key] = appendOrderEventRow(out[key], ev)
	}
	// Input is authoritative event_seq order. Do not reorder callbacks by
	// their untrusted broker timestamp: clock regressions must not rewrite the
	// append-only lifecycle sequence.
	return out
}

// orderJournalEventFromView projects a folded view back into a journal event
// carrying the row's contract, order and routing identity; it does not copy
// PermID, which a caller that needs it sets itself. Lives untagged (not in
// the trading-build file) because the reconcile sweep needs it in read-only
// builds too.
func orderJournalEventFromView(view rpc.OrderView, eventType string, at time.Time) orderJournalEvent {
	return orderJournalEvent{
		AttachedStop: view.AttachedStop, EntryLink: view.EntryLink, FixedStopPrice: view.FixedStopPrice, BrokerParentID: view.BrokerParentID,
		At:               at,
		Type:             eventType,
		OrderRef:         view.OrderRef,
		PreviewTokenID:   view.PreviewTokenID,
		ReservedOrderID:  view.ReservedOrderID,
		ClientID:         view.ClientID,
		Account:          view.Account,
		Endpoint:         view.Endpoint,
		Mode:             view.Mode,
		Source:           view.Source,
		PurgeID:          view.PurgeID,
		LegID:            view.LegID,
		BypassPreview:    view.BypassPreview,
		Symbol:           view.Symbol,
		SecType:          view.SecType,
		ConID:            view.ConID,
		Exchange:         view.Exchange,
		PrimaryExch:      view.PrimaryExch,
		Currency:         view.Currency,
		LocalSymbol:      view.LocalSymbol,
		TradingClass:     view.TradingClass,
		Expiry:           view.Expiry,
		Strike:           view.Strike,
		Right:            view.Right,
		Multiplier:       view.Multiplier,
		Action:           view.Action,
		OrderType:        view.OrderType,
		TIF:              view.TIF,
		AdaptivePriority: view.AdaptivePriority,
		AlgoStrategy:     view.AlgoStrategy,
		AlgoKnown:        view.AlgoKnown,
		Deactivated:      cloneBoolPtr(view.Deactivated),
		TriggerMethod:    view.TriggerMethod,
		OutsideRTH:       view.OutsideRTH,
		Quantity:         view.Quantity,
		LimitPrice:       view.LimitPrice,
		Trail:            cloneTrailSpec(view.Trail),
		OpenClose:        view.OpenClose,
		OCAGroup:         view.OCAGroup,
		OCAType:          view.OCAType,
		Status:           view.Status,
		Filled:           view.Filled,
		Remaining:        view.Remaining,
		AvgFillPrice:     view.AvgFillPrice,
		LastFillPrice:    view.LastFillPrice,
		WhyHeld:          view.WhyHeld,
		MktCapPrice:      view.MktCapPrice,
	}
}

// orderSendAwaitingBrokerMessage is a completed send's note until the
// broker's first lifecycle event for the order.
const orderSendAwaitingBrokerMessage = "broker transport returned after frame flush; waiting for broker lifecycle evidence"

// mergeOrderJournalContractIntoView takes the contract an event names.
func mergeOrderJournalContractIntoView(view *rpc.OrderView, ev orderJournalEvent) {
	if ev.Symbol != "" {
		view.Symbol = ev.Symbol
	}
	if ev.SecType != "" {
		view.SecType = ev.SecType
	}
	if ev.ConID != 0 {
		view.ConID = ev.ConID
	}
	if ev.Exchange != "" {
		view.Exchange = ev.Exchange
	}
	if ev.PrimaryExch != "" {
		view.PrimaryExch = ev.PrimaryExch
	}
	if ev.Currency != "" {
		view.Currency = ev.Currency
	}
	if ev.LocalSymbol != "" {
		view.LocalSymbol = ev.LocalSymbol
	}
	if ev.TradingClass != "" {
		view.TradingClass = ev.TradingClass
	}
	if ev.Expiry != "" {
		view.Expiry = ev.Expiry
	}
	if ev.Strike != 0 {
		view.Strike = ev.Strike
	}
	if ev.Right != "" {
		view.Right = ev.Right
	}
	if ev.Multiplier != 0 {
		view.Multiplier = ev.Multiplier
	}
}

// mergeOrderJournalEventIntoView folds one event into an order's row. An
// event changes only what it reports: an empty or zero field keeps what the
// row already says, but for the few that a broker's report also clears.
// Whether a broker error leaves a working order standing is judged on the
// row as it was, before its state is merged.
func mergeOrderJournalEventIntoView(view *rpc.OrderView, ev orderJournalEvent) {
	mergeOrderJournalLinksIntoView(view, ev)
	preserveWorkingOrderOnBrokerError := brokerErrorShouldPreserveWorkingOrder(*view, ev)
	brokerErrorLifecycleStatus := ""
	if ev.Type == orderJournalEventBrokerError {
		brokerErrorLifecycleStatus = mapBrokerErrorLifecycleStatus(ev.ErrorCode, ev.Status)
	}
	mergeOrderJournalIdentityIntoView(view, ev)
	// A combination's contract is the BAG it was sent as: once the row is
	// one, no later callback renames it. Older journals hold acknowledgements
	// and statuses stamped with a leg's contract.
	if !orderViewIsCombination(*view) {
		mergeOrderJournalContractIntoView(view, ev)
	}
	mergeOrderJournalTermsIntoView(view, ev)
	if ev.Deactivated != nil {
		view.Deactivated = cloneBoolPtr(ev.Deactivated)
	}
	if ev.Status != "" && !preserveWorkingOrderOnBrokerError &&
		(ev.Type != orderJournalEventBrokerError || orderLifecycleStatusIsTerminal(brokerErrorLifecycleStatus)) {
		view.Status = ev.Status
	}
	mergeOrderJournalProgressIntoView(view, ev)
	if ev.Type == orderJournalEventBrokerError {
		mergeOrderJournalBrokerErrorIntoView(view, ev, preserveWorkingOrderOnBrokerError, brokerErrorLifecycleStatus)
	} else {
		view.LastErrorCode = 0
		if ev.SendState != "" {
			view.SendState = ev.SendState
		}
	}
	if ev.Message != "" {
		view.LastMessage = ev.Message
	} else if (ev.Type == orderJournalEventBrokerAcknowledged || ev.Type == orderJournalEventStatusUpdated) && view.LastMessage == orderSendAwaitingBrokerMessage {
		// The broker's own evidence arrived; the send's wait is over.
		view.LastMessage = ""
	}
	// buildOrderViews receives authoritative event_seq order. The last
	// inserted event wins even when its broker timestamp moves backwards.
	view.LastEvent = ev.Type
	if !ev.At.IsZero() {
		view.UpdatedAt = ev.At
	}
}

// mergeOrderJournalLinksIntoView merges what ties the order to others: its
// attached stop or its entry, the broker's parent, and the strategy group it
// was sent as. The first event to name a stop, entry or group keeps it; the
// broker's parent and the stop price follow the latest event.
func mergeOrderJournalLinksIntoView(view *rpc.OrderView, ev orderJournalEvent) {
	if view.AttachedStop == nil && ev.AttachedStop != nil {
		view.AttachedStop = new(*ev.AttachedStop)
	}
	if view.EntryLink == nil && ev.EntryLink != nil {
		view.EntryLink = new(*ev.EntryLink)
	}
	if ev.FixedStopPrice > 0 || (ev.Type == orderJournalEventBrokerAcknowledged && view.EntryLink != nil) {
		view.FixedStopPrice = ev.FixedStopPrice
	}
	if ev.BrokerParentID != nil {
		view.BrokerParentID = new(*ev.BrokerParentID)
	}
	if view.Combination == nil && ev.StrategyGroup != nil {
		view.Combination = orderCombinationFromGroup(ev.StrategyGroup)
	}
}

// mergeOrderJournalIdentityIntoView merges which order the row is and where
// it was sent. Its reference, preview token and origin are the first ones
// journaled; the broker's ids and route follow the latest event.
func mergeOrderJournalIdentityIntoView(view *rpc.OrderView, ev orderJournalEvent) {
	if view.OrderRef == "" {
		view.OrderRef = ev.OrderRef
	}
	if view.PreviewTokenID == "" {
		view.PreviewTokenID = ev.PreviewTokenID
	}
	if ev.ReservedOrderID != 0 {
		view.ReservedOrderID = ev.ReservedOrderID
	}
	if ev.ClientID != 0 {
		view.ClientID = ev.ClientID
	}
	if ev.PermID != 0 {
		view.PermID = ev.PermID
	}
	if ev.Account != "" {
		view.Account = ev.Account
	}
	if ev.Endpoint != "" {
		view.Endpoint = ev.Endpoint
	}
	if ev.Mode != "" {
		view.Mode = ev.Mode
	}
	if ev.Source != "" {
		view.Source = ev.Source
	}
	if view.Origin == "" && orderJournalEventPlacesWithOrigin(ev) {
		view.Origin = orderOriginForRead(ev.Origin)
	}
	if ev.PurgeID != "" {
		view.PurgeID = ev.PurgeID
	}
	if ev.LegID != "" {
		view.LegID = ev.LegID
	}
	if ev.BypassPreview {
		view.BypassPreview = true
	}
}

// mergeOrderJournalTermsIntoView merges the order's own terms: side, type,
// quantity, prices, routing algorithm and group.
func mergeOrderJournalTermsIntoView(view *rpc.OrderView, ev orderJournalEvent) {
	if ev.Action != "" {
		view.Action = ev.Action
	}
	if ev.OrderType != "" {
		view.OrderType = ev.OrderType
	}
	if ev.Type == orderJournalEventPreviewed || ev.Type == orderJournalEventSendAttempted || ev.Type == orderJournalEventModifyRequested {
		view.AdaptivePriority = ev.AdaptivePriority
	}
	if ev.Type == orderJournalEventBrokerAcknowledged {
		view.AlgoStrategy, view.AlgoKnown = ev.AlgoStrategy, ev.AlgoKnown
		if ev.AlgoKnown {
			view.AdaptivePriority = ev.AdaptivePriority
		}
	}
	if ev.TIF != "" {
		view.TIF = ev.TIF
	}
	if ev.TriggerMethod != 0 {
		view.TriggerMethod = ev.TriggerMethod
	}
	if ev.OutsideRTH {
		view.OutsideRTH = true
	}
	if ev.Quantity != 0 {
		view.Quantity = ev.Quantity
	}
	if ev.LimitPrice != 0 {
		view.LimitPrice = ev.LimitPrice
	}
	if ev.Trail != nil {
		view.Trail = cloneTrailSpec(ev.Trail)
	}
	if ev.OpenClose != "" {
		view.OpenClose = ev.OpenClose
	}
	// A one-cancels-all membership is set when the order is sent and never
	// changed by a modify; an event that does not report it (a status or
	// execution callback, a legacy openOrder) cannot clear it.
	if ev.OCAGroup != "" {
		view.OCAGroup, view.OCAType = ev.OCAGroup, ev.OCAType
	}
}

// mergeOrderJournalProgressIntoView merges fills, the remaining quantity and
// why the broker holds the order.
func mergeOrderJournalProgressIntoView(view *rpc.OrderView, ev orderJournalEvent) {
	if ev.Filled != 0 {
		view.Filled = ev.Filled
	}
	if ev.Remaining != 0 || orderJournalEventCarriesZeroRemaining(ev) {
		view.Remaining = ev.Remaining
	}
	if ev.AvgFillPrice != 0 {
		view.AvgFillPrice = ev.AvgFillPrice
	}
	if ev.LastFillPrice != 0 {
		view.LastFillPrice = ev.LastFillPrice
	}
	if ev.WhyHeld != "" || ev.Type == orderJournalEventBrokerAcknowledged || (ev.Type == orderJournalEventStatusUpdated && ev.Status != "Execution") {
		view.WhyHeld = ev.WhyHeld
	}
	if ev.MktCapPrice != 0 {
		view.MktCapPrice = ev.MktCapPrice
	}
}

// mergeOrderJournalBrokerErrorIntoView records a broker error's code and
// what it leaves the send as: ended when the error is terminal, unchanged
// when it is noise on an order the broker had acknowledged, else uncertain.
func mergeOrderJournalBrokerErrorIntoView(view *rpc.OrderView, ev orderJournalEvent, preserveWorking bool, lifecycleStatus string) {
	view.LastErrorCode = ev.ErrorCode
	switch {
	case preserveWorking &&
		lifecycleStatus == rpc.OrderLifecycleUnknownReconcileRequired &&
		view.SendState == orderSendStateBrokerAcknowledged:
		// Nonterminal noise after a modify/cancel attempt does not erase
		// the last broker-confirmed state of the working order.
	case preserveWorking:
		view.SendState = orderSendStateUncertainSend
	case orderLifecycleStatusIsTerminal(lifecycleStatus):
		view.SendState = orderSendStateTerminal
	default:
		view.SendState = orderSendStateUncertainSend
	}
}

func orderJournalEventCarriesZeroRemaining(ev orderJournalEvent) bool {
	if ev.Remaining != 0 {
		return true
	}
	return strings.EqualFold(ev.Status, "Filled") ||
		(strings.EqualFold(ev.Status, "Cancelled") && ev.Filled == ev.Quantity && ev.Quantity > 0)
}

func brokerErrorShouldPreserveWorkingOrder(view rpc.OrderView, ev orderJournalEvent) bool {
	if ev.Type != orderJournalEventBrokerError {
		return false
	}
	switch mapBrokerErrorLifecycleStatus(ev.ErrorCode, ev.Status) {
	case rpc.OrderLifecycleFilled, rpc.OrderLifecycleCancelled, rpc.OrderLifecycleInactive:
		return false
	}
	switch view.LastEvent {
	case orderJournalEventModifyRequested, orderJournalEventCancelRequested:
		return true
	default:
		return false
	}
}

func orderEventFromJournal(ev orderJournalEvent) rpc.OrderEvent {
	return rpc.OrderEvent{
		AttachedStop: ev.AttachedStop, EntryLink: ev.EntryLink, FixedStopPrice: ev.FixedStopPrice, BrokerParentID: ev.BrokerParentID,
		At:               ev.At,
		Type:             ev.Type,
		OrderRef:         ev.OrderRef,
		PreviewTokenID:   ev.PreviewTokenID,
		ReservedOrderID:  ev.ReservedOrderID,
		ClientID:         ev.ClientID,
		PermID:           ev.PermID,
		Account:          ev.Account,
		Endpoint:         ev.Endpoint,
		Mode:             ev.Mode,
		Source:           ev.Source,
		PurgeID:          ev.PurgeID,
		LegID:            ev.LegID,
		BypassPreview:    ev.BypassPreview,
		Symbol:           ev.Symbol,
		SecType:          ev.SecType,
		ConID:            ev.ConID,
		Exchange:         ev.Exchange,
		PrimaryExch:      ev.PrimaryExch,
		Currency:         ev.Currency,
		LocalSymbol:      ev.LocalSymbol,
		TradingClass:     ev.TradingClass,
		Expiry:           ev.Expiry,
		Strike:           ev.Strike,
		Right:            ev.Right,
		Multiplier:       ev.Multiplier,
		Action:           ev.Action,
		OrderType:        ev.OrderType,
		TIF:              ev.TIF,
		AdaptivePriority: ev.AdaptivePriority,
		AlgoStrategy:     ev.AlgoStrategy,
		AlgoKnown:        ev.AlgoKnown,
		Deactivated:      cloneBoolPtr(ev.Deactivated),
		TriggerMethod:    ev.TriggerMethod,
		OutsideRTH:       ev.OutsideRTH,
		Quantity:         ev.Quantity,
		LimitPrice:       ev.LimitPrice,
		Trail:            cloneTrailSpec(ev.Trail),
		OpenClose:        ev.OpenClose,
		Status:           ev.Status,
		LifecycleStatus:  mapOrderJournalLifecycleStatus(ev),
		Filled:           ev.Filled,
		Remaining:        ev.Remaining,
		AvgFillPrice:     ev.AvgFillPrice,
		LastFillPrice:    ev.LastFillPrice,
		WhyHeld:          ev.WhyHeld,
		MktCapPrice:      ev.MktCapPrice,
		ExecID:           ev.ExecID,
		ExecTime:         ev.ExecTime,
		ErrorCode:        ev.ErrorCode,
		SendState:        ev.SendState,
		Message:          ev.Message,
		Origin:           orderOriginForRead(ev.Origin),
	}
}

// orderJournalEventPlacesWithOrigin reports whether ev is the journaled
// place request that fixes an order's origin: the send attempt of a place
// or exercise (and the retired purge and restore actions) carrying the
// request origin. Modify and cancel requests keep their origin on their own
// events and never rewrite who placed the order.
func orderJournalEventPlacesWithOrigin(ev orderJournalEvent) bool {
	if ev.Type != orderJournalEventSendAttempted || ev.Origin == "" {
		return false
	}
	switch ev.ActionKind {
	case "", corestore.ActionPlace, corestore.ActionExercise, corestore.ActionPurge, corestore.ActionRestore:
		return true
	default:
		return false
	}
}

// orderOriginForRead passes a journaled request origin to read surfaces only
// when it is one the write path journals (normalizedWriteOrigin). Anything
// else reads as none instead of being guessed; read surfaces never infer an
// origin a request did not record.
func orderOriginForRead(origin string) string {
	switch origin {
	case rpc.OrderOriginAgent, rpc.OrderOriginHumanTTY, rpc.OrderOriginPairedDevice, rpc.OrderOriginDaemonPreAuthorised, rpc.OrderOriginDaemonOwnerQueued,
		rpc.OrderOriginDaemonProtectiveGuard, rpc.OrderOriginDeskAutomatic:
		return origin
	default:
		return ""
	}
}

func orderJournalEventFromLifecycle(ev ibkrlib.OrderLifecycleEvent, at time.Time) (orderJournalEvent, bool) {
	out := orderJournalEvent{
		BrokerParentID:   ev.ParentID,
		At:               at,
		OrderRef:         ev.OrderRef,
		ReservedOrderID:  ev.OrderID,
		ClientID:         ev.ClientID,
		clientIDPresent:  ev.ClientIDPresent,
		PermID:           ev.PermID,
		Account:          ev.Account,
		Symbol:           ev.Symbol,
		SecType:          ev.SecType,
		ConID:            ev.ConID,
		Exchange:         ev.Exchange,
		Currency:         ev.Currency,
		LocalSymbol:      ev.LocalSymbol,
		TradingClass:     ev.TradingClass,
		Expiry:           ev.Expiry,
		Strike:           ev.Strike,
		Right:            ev.Right,
		Multiplier:       ev.Multiplier,
		Action:           ev.Action,
		OrderType:        ev.OrderType,
		TIF:              ev.TIF,
		AdaptivePriority: ev.AdaptivePriority,
		AlgoStrategy:     ev.AlgoStrategy,
		AlgoKnown:        ev.AlgoKnown,
		Deactivated:      cloneBoolPtr(ev.Deactivated),
		TriggerMethod:    ev.TriggerMethod,
		OutsideRTH:       ev.OutsideRth,
		Quantity:         ev.TotalQuantity,
		LimitPrice:       ev.LimitPrice,
		Trail:            trailSpecFromLifecycle(ev),
		OCAGroup:         ev.OcaGroup,
		OCAType:          ev.OcaType,
		Status:           ev.Status,
		Filled:           ev.Filled,
		Remaining:        ev.Remaining,
		AvgFillPrice:     ev.AvgFillPrice,
		LastFillPrice:    ev.LastFillPrice,
		WhyHeld:          ev.WhyHeld,
		MktCapPrice:      ev.MktCapPrice,
		ExecID:           ev.ExecID,
		ExecTime:         ev.ExecTime,
		ErrorCode:        ev.ErrorCode,
		Message:          ev.Message,
	}
	if ev.OrderType == "STP" && ev.AuxPrice > 0 {
		out.FixedStopPrice = ev.AuxPrice
	}
	switch ev.Type {
	case ibkrlib.OrderLifecycleEventOpenOrder:
		out.Type = orderJournalEventBrokerAcknowledged
		out.SendState = orderSendStateBrokerAcknowledged
		if out.Status == "" {
			out.Status = "Submitted"
		}
	case ibkrlib.OrderLifecycleEventStatus:
		out.Type = orderJournalEventStatusUpdated
		if orderLifecycleStatusIsTerminal(mapBrokerOrderLifecycleWithDeactivation(ev.Status, ev.Filled, ev.Remaining, ev.Deactivated)) {
			out.SendState = orderSendStateTerminal
		} else if brokerOrderStatusIsUncertainPending(ev.Status) {
			out.SendState = orderSendStateUncertainSend
		} else if ev.Status != "" {
			out.SendState = orderSendStateBrokerAcknowledged
		}
	case ibkrlib.OrderLifecycleEventExecDetails:
		out.Type = orderJournalEventStatusUpdated
		out.Status = "Execution"
		out.Filled = ev.CumQty
		out.LastFillPrice = ev.Price
		out.ExecShares = ev.Shares
		out.ExecSide = ev.ExecutionSide
		out.AvgFillPrice = ev.AvgFillPrice
		if out.Quantity > 0 && out.Filled >= out.Quantity-1e-9 {
			out.Status = "Filled"
			out.Remaining = 0
			out.SendState = orderSendStateTerminal
		}
	case ibkrlib.OrderLifecycleEventError:
		out.Type = orderJournalEventBrokerError
		if orderLifecycleStatusIsTerminal(mapBrokerErrorLifecycleStatus(out.ErrorCode, out.Status)) {
			out.SendState = orderSendStateTerminal
		} else {
			out.SendState = orderSendStateUncertainSend
		}
	default:
		return orderJournalEvent{}, false
	}
	return out, out.ReservedOrderID > 0 || out.OrderRef != "" || out.PermID > 0
}

func trailSpecFromLifecycle(ev ibkrlib.OrderLifecycleEvent) *rpc.OrderTrailSpec {
	switch strings.ToUpper(strings.TrimSpace(ev.OrderType)) {
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
	default:
		return nil
	}
	trail := &rpc.OrderTrailSpec{
		Basis:            rpc.OrderTrailBasisInstrumentPrice,
		InitialStopPrice: ev.TrailStopPrice,
	}
	if ev.TrailingPercent > 0 {
		trail.OffsetType = rpc.OrderTrailOffsetPercent
		trail.TrailingPercent = cloneFloat64Ptr(&ev.TrailingPercent)
	} else if ev.AuxPrice > 0 {
		trail.OffsetType = rpc.OrderTrailOffsetAmount
		trail.TrailingAmount = cloneFloat64Ptr(&ev.AuxPrice)
	}
	if ev.LmtPriceOffset > 0 {
		trail.LimitOffset = cloneFloat64Ptr(&ev.LmtPriceOffset)
	}
	if trail.InitialStopPrice <= 0 && trail.TrailingPercent == nil && trail.TrailingAmount == nil && trail.LimitOffset == nil {
		return nil
	}
	return trail
}
