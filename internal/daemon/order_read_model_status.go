// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func mapOrderJournalLifecycleStatus(ev orderJournalEvent) string {
	if ev.Type == orderJournalEventSendError &&
		ev.SendDisposition == ibkrlib.SendDispositionDefinitelyUnsent &&
		(ev.ActionKind == corestore.ActionPlace || ev.ActionKind == corestore.ActionExercise) {
		return rpc.OrderLifecycleRejected
	}
	if ev.Type == orderJournalEventBrokerError {
		return mapBrokerErrorLifecycleStatus(ev.ErrorCode, ev.Status)
	}
	if ev.Status != "" {
		return mapBrokerOrderLifecycleWithDeactivation(ev.Status, ev.Filled, ev.Remaining, ev.Deactivated)
	}
	if ev.Type == orderJournalEventReconciledAbsent {
		return rpc.OrderLifecycleClosedReconciled
	}
	return lifecycleOfJournalStep(ev.Type, ev.ActionKind, ev.SendState)
}

func mapOrderViewLifecycleStatus(view rpc.OrderView, last orderJournalEvent, attemptUncertain bool) string {
	if last.Type == orderJournalEventReconciledAbsent {
		// A complete broker open-order snapshot did not include this order:
		// like the typed error-135 heal below, broker truth overrides any sticky
		// earlier Status (a stale "PreSubmitted" must not resurrect the row).
		return rpc.OrderLifecycleClosedReconciled
	}
	if last.Type == orderJournalEventBrokerError {
		status := mapBrokerErrorLifecycleStatus(last.ErrorCode, last.Status)
		if status == rpc.OrderLifecycleInactive {
			// Error 135 says the targeted order is not on the broker's books.
			// The fill-vs-cancelled outcome remains unknown, but a stale GTC
			// row must not remain locally open forever.
			return status
		}
		// A rejected modify/cancel request does not prove the already-working
		// order terminal. mergeOrderJournalEventIntoView marks that case
		// uncertain even when the request error itself is allowlisted.
		if view.SendState == orderSendStateUncertainSend {
			return rpc.OrderLifecycleUnknownReconcileRequired
		}
		if orderLifecycleStatusIsTerminal(status) {
			return status
		}
		if view.Status != "" && view.SendState == orderSendStateBrokerAcknowledged {
			return mapBrokerOrderLifecycleWithDeactivation(view.Status, view.Filled, view.Remaining, view.Deactivated)
		}
		return rpc.OrderLifecycleUnknownReconcileRequired
	}
	if last.Type == orderJournalEventSendError &&
		last.SendDisposition == ibkrlib.SendDispositionDefinitelyUnsent &&
		(last.ActionKind == corestore.ActionPlace || last.ActionKind == corestore.ActionExercise) {
		return rpc.OrderLifecycleRejected
	}
	if attemptUncertain {
		return rpc.OrderLifecycleUnknownReconcileRequired
	}
	if last.Type == orderJournalEventSendCompleted &&
		(last.ActionKind == corestore.ActionCancel || last.ActionKind == corestore.ActionSmokeCleanup) {
		return rpc.OrderLifecyclePendingCancel
	}
	if view.Status != "" {
		return mapBrokerOrderLifecycleWithDeactivation(view.Status, view.Filled, view.Remaining, view.Deactivated)
	}
	if view.LastEvent == orderJournalEventBrokerError {
		return rpc.OrderLifecycleUnknownReconcileRequired
	}
	return lifecycleOfJournalStep(view.LastEvent, last.ActionKind, view.SendState)
}

// lifecycleOfJournalStep is the lifecycle a journal event implies when the
// broker has reported no status: what Canary asked for, never more. An event
// it does not know is a preview unless a send is unaccounted for.
func lifecycleOfJournalStep(event string, actionKind corestore.ActionKind, sendState string) string {
	switch event {
	case orderJournalEventPreviewed, orderJournalEventTokenConfirmed:
		return rpc.OrderLifecyclePreviewed
	case orderJournalEventSendAttempted:
		return rpc.OrderLifecyclePendingSubmit
	case orderJournalEventSendCompleted:
		switch actionKind {
		case corestore.ActionCancel, corestore.ActionSmokeCleanup:
			return rpc.OrderLifecyclePendingCancel
		case corestore.ActionModify:
			return rpc.OrderLifecycleSubmitted
		default:
			return rpc.OrderLifecyclePendingSubmit
		}
	case orderJournalEventBrokerAcknowledged, orderJournalEventModifyRequested:
		return rpc.OrderLifecycleSubmitted
	case orderJournalEventCancelRequested:
		return rpc.OrderLifecyclePendingCancel
	case orderJournalEventReconciledUnknown:
		return rpc.OrderLifecycleUnknownReconcileRequired
	default:
		if sendState == orderSendStateUncertainSend {
			return rpc.OrderLifecycleUnknownReconcileRequired
		}
		return rpc.OrderLifecyclePreviewed
	}
}

// mapBrokerErrorLifecycleStatus is the only broker-error terminal classifier.
// ErrorCode and Status are durable typed fields; Message is untrusted audit
// text and deliberately has no path into lifecycle state.
func mapBrokerErrorLifecycleStatus(errorCode int, status string) string {
	// Older journals did not persist ErrorCode. Even an apparently terminal
	// status on such a row may have been derived from free text, so it stays
	// uncertain and is retained through migration.
	if errorCode == 0 {
		return rpc.OrderLifecycleUnknownReconcileRequired
	}
	switch errorCode {
	case 103, 110, 201:
		return rpc.OrderLifecycleRejected
	case 202:
		return rpc.OrderLifecycleCancelled
	case 135:
		return rpc.OrderLifecycleInactive
	case 321:
		// 321 is a generic API-request validation error. Request IDs and
		// broker order IDs can collide, so it cannot prove order terminality.
		return rpc.OrderLifecycleUnknownReconcileRequired
	}
	// Unknown future codes may still carry an explicit broker lifecycle
	// status. Only exact terminal statuses are accepted; pending/unknown
	// values remain reconcile-required.
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "filled":
		return rpc.OrderLifecycleFilled
	case "cancelled", "apicancelled":
		return rpc.OrderLifecycleCancelled
	case "inactive":
		return rpc.OrderLifecycleInactive
	case "rejected":
		return rpc.OrderLifecycleRejected
	default:
		return rpc.OrderLifecycleUnknownReconcileRequired
	}
}

// Deactivation is resumable and must not be conflated with terminal Inactive.
// Explicit fills/cancellations/rejections still settle an order.
func mapBrokerOrderLifecycleWithDeactivation(status string, filled, remaining float64, deactivated *bool) string {
	base := mapBrokerOrderLifecycleStatus(status, filled, remaining)
	if deactivated != nil && *deactivated && (base == rpc.OrderLifecycleInactive || !orderLifecycleStatusIsTerminal(base)) && base != rpc.OrderLifecyclePendingCancel {
		return rpc.OrderLifecycleDeactivated
	}
	return base
}

func mapBrokerOrderLifecycleStatus(status string, filled, remaining float64) string {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "pendingcancel":
		return rpc.OrderLifecyclePendingCancel
	case "pendingsubmit":
		return rpc.OrderLifecyclePendingSubmit
	case "presubmitted":
		return rpc.OrderLifecyclePreSubmitted
	case "apipending":
		return rpc.OrderLifecyclePendingSubmit
	case "submitted":
		if filled > 0 && remaining > 0 {
			return rpc.OrderLifecyclePartiallyFilled
		}
		return rpc.OrderLifecycleSubmitted
	case "filled":
		return rpc.OrderLifecycleFilled
	case "cancelled", "apicancelled":
		return rpc.OrderLifecycleCancelled
	case "inactive":
		return rpc.OrderLifecycleInactive
	case "rejected":
		return rpc.OrderLifecycleRejected
	case "execution":
		return rpc.OrderLifecyclePartiallyFilled
	default:
		if filled > 0 && remaining > 0 {
			return rpc.OrderLifecyclePartiallyFilled
		}
		if filled > 0 && remaining == 0 {
			return rpc.OrderLifecycleFilled
		}
		return rpc.OrderLifecycleUnknownReconcileRequired
	}
}

func brokerOrderStatusIsUncertainPending(status string) bool {
	return strings.EqualFold(strings.TrimSpace(status), "ApiPending")
}

func orderLifecycleStatusIsTerminal(status string) bool {
	switch status {
	case rpc.OrderLifecycleFilled, rpc.OrderLifecycleCancelled, rpc.OrderLifecycleRejected, rpc.OrderLifecycleInactive, rpc.OrderLifecycleExpiredInferred, rpc.OrderLifecycleClosedReconciled:
		return true
	default:
		return false
	}
}

func orderViewIsOpen(view rpc.OrderView) bool {
	if view.SendState == orderSendStateTerminal {
		return false
	}
	if orderLifecycleStatusIsTerminal(view.LifecycleStatus) {
		return false
	}
	switch view.LastEvent {
	case orderJournalEventSendAttempted, orderJournalEventBrokerAcknowledged, orderJournalEventStatusUpdated, orderJournalEventModifyRequested, orderJournalEventCancelRequested, orderJournalEventBrokerError, orderJournalEventReconciledUnknown:
		return true
	default:
		return view.SendState == orderSendStateReserved ||
			view.SendState == orderSendStateSendAttempted ||
			view.SendState == orderSendStateBrokerAcknowledged ||
			view.SendState == orderSendStateUncertainSend
	}
}

func orderViewModifyEligible(view rpc.OrderView) bool {
	if view.AttachedStop != nil || (view.EntryLink != nil && view.EntryState != "active") {
		return false
	}
	if !view.Open ||
		view.ReservedOrderID <= 0 ||
		!orderViewBrokerConfirmedForWrite(view) ||
		view.LifecycleStatus == rpc.OrderLifecyclePendingCancel ||
		(!strings.EqualFold(view.SecType, "STK") && !strings.EqualFold(view.SecType, "OPT")) {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(view.OrderType)) {
	case "STP":
		return view.EntryLink != nil && view.EntryState == "active" && view.TIF == "GTC" && view.TriggerMethod == 2 && !view.OutsideRTH && view.FixedStopPrice > 0 && !math.IsInf(view.FixedStopPrice, 0)
	case rpc.OrderTypeLMT:
		return strings.EqualFold(view.TIF, rpc.OrderTIFDay)
	case rpc.OrderTypeTRAIL, rpc.OrderTypeTRAILLIMIT:
		// Protective trails are amended in place (same broker order ID) so a
		// re-price never opens an unprotected cancel/replace window. The
		// protection policy issues GTC trails when trailing_stop.tif says so,
		// so GTC stays modify-eligible.
		return strings.EqualFold(view.TIF, rpc.OrderTIFDay) || strings.EqualFold(view.TIF, rpc.OrderTIFGTC)
	default:
		return false
	}
}

func orderViewCancelEligibleWithAttemptTruth(view rpc.OrderView, attemptUncertain bool) bool {
	if !view.Open || view.ReservedOrderID <= 0 || view.LifecycleStatus == rpc.OrderLifecyclePendingCancel {
		return false
	}
	if attemptUncertain {
		// An exact positive broker ID is enough to issue the one safe recovery
		// instruction: cancel. It is deliberately not enough to modify.
		return true
	}
	return orderViewBrokerConfirmedForWrite(view)
}

func orderViewBrokerConfirmedForWrite(view rpc.OrderView) bool {
	if view.SendState != orderSendStateBrokerAcknowledged {
		return false
	}
	switch view.LifecycleStatus {
	case rpc.OrderLifecycleSubmitted, rpc.OrderLifecyclePreSubmitted, rpc.OrderLifecyclePartiallyFilled:
		return true
	default:
		return false
	}
}

func orderJournalKey(ev orderJournalEvent) string {
	scope := orderJournalRouteIdentity(ev.Endpoint, ev.ClientID, ev.Account, ev.Mode)
	if ev.OrderRef != "" {
		return scope + "|ref:" + ev.OrderRef
	}
	if ev.ReservedOrderID != 0 {
		return scope + "|order:" + strconv.Itoa(ev.ReservedOrderID)
	}
	if ev.PermID != 0 {
		return scope + "|perm:" + strconv.Itoa(ev.PermID)
	}
	return ""
}

// orderJournalRouteIdentity keeps otherwise identical local references,
// broker order IDs, and permanent IDs isolated by the complete write route.
// Account and mode already compare case-insensitively throughout the order
// model, while endpoint intentionally keeps its exact configured spelling.
func orderJournalRouteIdentity(endpoint string, clientID int, account, mode string) string {
	return strings.TrimSpace(endpoint) + "\x1f" +
		strconv.Itoa(clientID) + "\x1f" +
		strings.ToUpper(strings.TrimSpace(account)) + "\x1f" +
		strings.ToLower(strings.TrimSpace(mode))
}

func orderJournalScopedOrderIDKey(ev orderJournalEvent) string {
	return orderJournalRouteIdentity(ev.Endpoint, ev.ClientID, ev.Account, ev.Mode) + "\x1f" + strconv.Itoa(ev.ReservedOrderID)
}

func orderJournalCanonicalKey(ev orderJournalEvent, aliases map[string]string) string {
	return resolveOrderJournalAlias(orderJournalKey(ev), aliases)
}

func orderJournalKeyAliases(events []orderJournalEvent) map[string]string {
	aliases := map[string]string{}
	// pointers is the reverse of aliases: the keys whose alias is a given
	// key. Merging an event's keys into its canonical key moves only the
	// keys that point at them, so the pass is linear in the journal rather
	// than in journal times aliases (a journal of 50,000 events took seconds
	// on the broker reader, once per order frame).
	pointers := map[string]map[string]struct{}{}
	point := func(key, to string) {
		if prev, ok := aliases[key]; ok {
			if set := pointers[prev]; set != nil {
				delete(set, key)
			}
		}
		aliases[key] = to
		set := pointers[to]
		if set == nil {
			set = map[string]struct{}{}
			pointers[to] = set
		}
		set[key] = struct{}{}
	}
	ambiguousOrderIDs := ambiguousReservedOrderIDs(events)
	prelinkedOrderIDs := reservedOrderIDsWithPrelinkedBrokerOnlyEvents(events)
	for _, ev := range events {
		keys := orderJournalIdentityKeysForAliases(ev, ambiguousOrderIDs, prelinkedOrderIDs)
		if len(keys) == 0 {
			continue
		}

		canonical := ""
		for _, key := range keys {
			if resolved := resolveOrderJournalAlias(key, aliases); resolved != "" {
				canonical = resolved
				break
			}
		}
		if ev.OrderRef != "" {
			canonical = orderJournalRouteIdentity(ev.Endpoint, ev.ClientID, ev.Account, ev.Mode) + "|ref:" + ev.OrderRef
		}
		if canonical == "" {
			canonical = keys[0]
		}
		for _, key := range keys {
			point(key, canonical)
		}
		// Every alias that named one of these keys now names the canonical
		// one, as each did when the pass rewrote the whole map.
		for _, key := range keys {
			if key == canonical {
				continue
			}
			for other := range pointers[key] {
				point(other, canonical)
			}
		}
	}
	for key := range aliases {
		aliases[key] = resolveOrderJournalAlias(key, aliases)
	}
	return aliases
}

func ambiguousReservedOrderIDs(events []orderJournalEvent) map[string]bool {
	refsByOrderID := map[string]map[string]bool{}
	for _, ev := range events {
		if ev.ReservedOrderID == 0 || ev.OrderRef == "" {
			continue
		}
		orderIDKey := orderJournalScopedOrderIDKey(ev)
		refs := refsByOrderID[orderIDKey]
		if refs == nil {
			refs = map[string]bool{}
			refsByOrderID[orderIDKey] = refs
		}
		refs[ev.OrderRef] = true
	}
	out := map[string]bool{}
	for orderIDKey, refs := range refsByOrderID {
		if len(refs) > 1 {
			out[orderIDKey] = true
		}
	}
	return out
}

func reservedOrderIDsWithPrelinkedBrokerOnlyEvents(events []orderJournalEvent) map[string]bool {
	firstRefIndex := map[string]int{}
	for i, ev := range events {
		if ev.ReservedOrderID == 0 || ev.OrderRef == "" {
			continue
		}
		orderIDKey := orderJournalScopedOrderIDKey(ev)
		if _, exists := firstRefIndex[orderIDKey]; !exists {
			firstRefIndex[orderIDKey] = i
		}
	}
	out := map[string]bool{}
	for i, ev := range events {
		if ev.ReservedOrderID == 0 || ev.OrderRef != "" {
			continue
		}
		orderIDKey := orderJournalScopedOrderIDKey(ev)
		refIndex, exists := firstRefIndex[orderIDKey]
		if exists && i < refIndex {
			out[orderIDKey] = true
		}
	}
	return out
}

func orderJournalIdentityKeysForAliases(ev orderJournalEvent, ambiguousOrderIDs, prelinkedOrderIDs map[string]bool) []string {
	keys := make([]string, 0, 3)
	scope := orderJournalRouteIdentity(ev.Endpoint, ev.ClientID, ev.Account, ev.Mode)
	if ev.OrderRef != "" {
		keys = append(keys, scope+"|ref:"+ev.OrderRef)
	}
	orderIDKey := orderJournalScopedOrderIDKey(ev)
	if ev.ReservedOrderID != 0 && !(ev.OrderRef != "" && (ambiguousOrderIDs[orderIDKey] || prelinkedOrderIDs[orderIDKey])) {
		keys = append(keys, scope+"|order:"+strconv.Itoa(ev.ReservedOrderID))
	}
	if ev.PermID != 0 {
		keys = append(keys, scope+"|perm:"+strconv.Itoa(ev.PermID))
	}
	return keys
}

func resolveOrderJournalAlias(key string, aliases map[string]string) string {
	if key == "" {
		return ""
	}
	seen := map[string]bool{}
	for {
		next := aliases[key]
		if next == "" || next == key || seen[key] {
			return key
		}
		seen[key] = true
		key = next
	}
}

func orderViewKey(view rpc.OrderView) string {
	scope := orderJournalRouteIdentity(view.Endpoint, view.ClientID, view.Account, view.Mode)
	if view.OrderRef != "" {
		return scope + "|ref:" + view.OrderRef
	}
	if view.ReservedOrderID != 0 {
		return scope + "|order:" + strconv.Itoa(view.ReservedOrderID)
	}
	if view.PermID != 0 {
		return scope + "|perm:" + strconv.Itoa(view.PermID)
	}
	return ""
}

func orderViewMatchesID(view rpc.OrderView, id string) bool {
	if view.OrderRef == id {
		return true
	}
	if view.ReservedOrderID != 0 && strconv.Itoa(view.ReservedOrderID) == id {
		return true
	}
	return view.PermID != 0 && strconv.Itoa(view.PermID) == id
}

func sortOrderViews(views []rpc.OrderView) {
	slices.SortStableFunc(views, func(a, b rpc.OrderView) int {
		return b.UpdatedAt.Compare(a.UpdatedAt)
	})
}

func (s *Server) orderNow() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

//lint:ignore U1000 used by the trading-tag order placement path
func (s *Server) reservedBrokerOrderIDFloor() (int, error) {
	if s == nil || s.orders.orderJournal == nil {
		return 0, nil
	}
	store, err := s.orders.orderJournal.coreStore()
	if err != nil {
		return 0, err
	}
	floor, err := store.GlobalOrderIDFloor(context.Background())
	return int(floor), err
}

func cloneBoolPtr(value *bool) *bool {
	if value == nil {
		return nil
	}
	return new(*value)
}
