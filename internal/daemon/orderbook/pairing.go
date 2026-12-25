// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package orderbook

import (
	"strings"

	"github.com/osauer/canary/v5/internal/rpc"
)

// OrderJournalViewForLifecycleEvent pairs a broker callback with its journal
// row. Rows outside the callback's scope (client ID, account, mode) never
// pair. Within the scope every candidate passes one shared check
// (orderJournalPairingContradicted) before it is accepted, on the callback's
// own socket as across sockets:
//   - With a permanent ID, the row that holds it is the order. More than one
//     holder pairs only with the single one Canary placed (a duplicate born
//     from callbacks alone, as builds before v3.26.1 minted under the new
//     socket, loses to it); otherwise none. A holder on another socket also
//     needs the callback to name its client ID itself.
//   - With a permanent ID no row holds yet (the first acknowledgement), only
//     an openOrder introduces it, to the one open row without a permanent ID
//     in the whole scope that it names by reference (and, across sockets, by
//     order ID with an explicit client ID too); a row it names by order ID
//     alone, or a second candidate, refuses. An orderStatus or execution
//     never introduces a permanent ID (the refuter's second round).
//   - Without a permanent ID only the callback's own socket pairs: by
//     reference, else by order ID with an explicit client ID, never a row
//     whose reference differs.
//
// Error callbacks carry no client ID or permanent ID and never pair across
// sockets; hand orders and other clients' orders are not in the journal.
func OrderJournalViewForLifecycleEvent(ev OrderJournalEvent, views []rpc.OrderView) (rpc.OrderView, bool) {
	scope := make([]rpc.OrderView, 0, len(views))
	for _, view := range views {
		if orderJournalEventScopeMatchesView(ev, view) {
			scope = append(scope, view)
		}
	}
	var view rpc.OrderView
	var ok bool
	switch {
	case ev.PermID != 0:
		view, ok = orderJournalViewForPermID(ev, scope)
	default:
		view, ok = orderJournalViewWithoutPermID(ev, scope)
	}
	if !ok || orderJournalPairingContradicted(ev, view, scope) {
		return rpc.OrderView{}, false
	}
	return view, true
}

func orderJournalViewForPermID(ev OrderJournalEvent, scope []rpc.OrderView) (rpc.OrderView, bool) {
	var holders, placed []rpc.OrderView
	for _, view := range scope {
		if view.PermID != ev.PermID {
			continue
		}
		holders = append(holders, view)
		if orderViewPlacedByCanary(view) {
			placed = append(placed, view)
		}
	}
	if len(holders) > 0 {
		var holder rpc.OrderView
		switch {
		case len(holders) == 1:
			holder = holders[0]
		case len(placed) == 1:
			holder = placed[0]
		default:
			return rpc.OrderView{}, false
		}
		if !orderJournalEventOnViewSocket(ev, holder) && !ev.ClientIDPresent {
			return rpc.OrderView{}, false
		}
		return holder, true
	}
	// No row holds the permanent ID yet. Only the broker's openOrder, which
	// carries the order reference, introduces it, and only to the one open
	// row without a permanent ID that it names by reference: an orderStatus
	// or execution without the reference could be another order of the same
	// client ID behind the same order ID (another app on our client ID, an ID
	// reset), and its fills and cancels would land on Canary's row.
	if ev.Type != OrderJournalEventBrokerAcknowledged || ev.OrderRef == "" {
		return rpc.OrderView{}, false
	}
	var candidates []rpc.OrderView
	for _, view := range scope {
		if view.PermID != 0 || !view.Open || orderJournalRefsDiffer(ev, view) {
			continue
		}
		if orderJournalRefNames(ev, view) || orderJournalOrderIDNames(ev, view) {
			candidates = append(candidates, view)
		}
	}
	if len(candidates) != 1 || !orderJournalRefNames(ev, candidates[0]) {
		return rpc.OrderView{}, false
	}
	view := candidates[0]
	if orderJournalEventOnViewSocket(ev, view) {
		return view, true
	}
	// Across sockets the order ID must agree too, named by the callback's
	// own client ID.
	return view, ev.ClientIDPresent && orderJournalOrderIDNames(ev, view)
}

func orderJournalViewWithoutPermID(ev OrderJournalEvent, scope []rpc.OrderView) (rpc.OrderView, bool) {
	if ev.OrderRef != "" {
		for _, view := range scope {
			if view.OrderRef == ev.OrderRef && orderJournalEventOnViewSocket(ev, view) {
				return view, true
			}
		}
	}
	if ev.ReservedOrderID == 0 || !ev.ClientIDPresent {
		return rpc.OrderView{}, false
	}
	matches := make([]rpc.OrderView, 0, 1)
	openMatches := make([]rpc.OrderView, 0, 1)
	for _, view := range scope {
		if view.ReservedOrderID != ev.ReservedOrderID || !orderJournalEventOnViewSocket(ev, view) || orderJournalRefsDiffer(ev, view) {
			continue
		}
		matches = append(matches, view)
		if view.Open {
			openMatches = append(openMatches, view)
		}
	}
	if len(openMatches) == 1 {
		return openMatches[0], true
	}
	if len(matches) == 1 {
		return matches[0], true
	}
	return rpc.OrderView{}, false
}

// orderJournalPairingContradicted is the check every pairing passes: the
// row's reference, order ID and permanent ID agree with the callback's where
// both carry one, and no other row of the scope carries the callback's
// reference under another permanent ID. That no other row holds the
// callback's permanent ID is structural: orderJournalViewForPermID pairs a
// holder whenever one exists and enriches a row only when none does.
func orderJournalPairingContradicted(ev OrderJournalEvent, view rpc.OrderView, scope []rpc.OrderView) bool {
	if orderJournalRefsDiffer(ev, view) {
		return true
	}
	if ev.PermID != 0 && view.PermID != 0 && ev.PermID != view.PermID {
		return true
	}
	if ev.PermID != 0 && view.PermID == ev.PermID && ev.ReservedOrderID != 0 && view.ReservedOrderID != 0 && ev.ReservedOrderID != view.ReservedOrderID {
		return true
	}
	if ev.PermID == 0 {
		return false
	}
	key := OrderViewKey(view)
	for _, other := range scope {
		if OrderViewKey(other) == key {
			continue
		}
		if ev.OrderRef != "" && other.OrderRef == ev.OrderRef && other.PermID != 0 && other.PermID != ev.PermID {
			return true
		}
	}
	return false
}

func orderJournalEventOnViewSocket(ev OrderJournalEvent, view rpc.OrderView) bool {
	return strings.TrimSpace(ev.Endpoint) == strings.TrimSpace(view.Endpoint)
}

func orderJournalRefsDiffer(ev OrderJournalEvent, view rpc.OrderView) bool {
	return ev.OrderRef != "" && view.OrderRef != "" && ev.OrderRef != view.OrderRef
}

func orderJournalRefNames(ev OrderJournalEvent, view rpc.OrderView) bool {
	return ev.OrderRef != "" && view.OrderRef == ev.OrderRef
}

func orderJournalOrderIDNames(ev OrderJournalEvent, view rpc.OrderView) bool {
	return ev.ReservedOrderID > 0 && view.ReservedOrderID == ev.ReservedOrderID
}

// orderViewPlacedByCanary reports whether the row carries Canary's own
// placement record (a preview token or a bypass-preview flow), not only
// broker callbacks.
func orderViewPlacedByCanary(view rpc.OrderView) bool {
	return strings.TrimSpace(view.PreviewTokenID) != "" || view.BypassPreview
}

// orderJournalEventScopeMatchesView is the order's identity without the
// socket: client ID, account and mode. The socket an order was placed through
// is not part of its identity for a write (validateOrderViewMatchesGate);
// these three are.
func orderJournalEventScopeMatchesView(ev OrderJournalEvent, view rpc.OrderView) bool {
	return ev.ClientID == view.ClientID &&
		strings.EqualFold(strings.TrimSpace(ev.Account), strings.TrimSpace(view.Account)) &&
		strings.EqualFold(strings.TrimSpace(ev.Mode), strings.TrimSpace(view.Mode))
}

func CopyOrderJournalIdentityFromView(ev *OrderJournalEvent, view rpc.OrderView) {
	if ev.EntryLink == nil {
		ev.EntryLink = view.EntryLink
	}
	if ev.AttachedStop == nil {
		ev.AttachedStop = view.AttachedStop
	}
	if ev.FixedStopPrice == 0 && ev.Type != OrderJournalEventBrokerAcknowledged {
		ev.FixedStopPrice = view.FixedStopPrice
	}
	if ev.OrderRef == "" {
		ev.OrderRef = view.OrderRef
	}
	if ev.PreviewTokenID == "" {
		ev.PreviewTokenID = view.PreviewTokenID
	}
	if ev.Source == "" {
		ev.Source = view.Source
	}
	if ev.PurgeID == "" {
		ev.PurgeID = view.PurgeID
	}
	if ev.LegID == "" {
		ev.LegID = view.LegID
	}
	if view.BypassPreview {
		ev.BypassPreview = true
	}
	if ev.Account == "" {
		ev.Account = view.Account
	}
	if ev.Endpoint == "" {
		ev.Endpoint = view.Endpoint
	}
	if ev.Mode == "" {
		ev.Mode = view.Mode
	}
	if !ev.ClientIDPresent {
		ev.ClientID = view.ClientID
		ev.ClientIDPresent = true
	}
	if orderEventIsComboLegExecution(*ev, view) {
		// A leg's execution keeps the leg's own contract and takes nothing
		// of the order's: with the order's quantity beside the leg's
		// cumulative quantity it read as the whole order filled.
		return
	}
	if ev.ConID == 0 {
		ev.ConID = view.ConID
	}
	if ev.OCAGroup == "" {
		// Membership is identity Canary set at send time; a callback that
		// does not report it (status, execution, a legacy openOrder) keeps it.
		ev.OCAGroup, ev.OCAType = view.OCAGroup, view.OCAType
	}
	if ev.Symbol == "" {
		ev.Symbol = view.Symbol
	}
	if ev.SecType == "" {
		ev.SecType = view.SecType
	}
	if ev.Exchange == "" {
		ev.Exchange = view.Exchange
	}
	if ev.PrimaryExch == "" {
		ev.PrimaryExch = view.PrimaryExch
	}
	if ev.Currency == "" {
		ev.Currency = view.Currency
	}
	if ev.LocalSymbol == "" {
		ev.LocalSymbol = view.LocalSymbol
	}
	if ev.TradingClass == "" {
		ev.TradingClass = view.TradingClass
	}
	if ev.Expiry == "" {
		ev.Expiry = view.Expiry
	}
	if ev.Strike == 0 {
		ev.Strike = view.Strike
	}
	if ev.Right == "" {
		ev.Right = view.Right
	}
	if ev.Multiplier == 0 {
		ev.Multiplier = view.Multiplier
	}
	if ev.Type == OrderJournalEventBrokerAcknowledged {
		// openOrder carries the broker's actual mutable order snapshot. Filling
		// absent fields from the locally attempted view would let an incomplete or
		// stale callback falsely acknowledge a modify that IBKR has not reflected.
		return
	}
	if ev.Action == "" {
		ev.Action = view.Action
	}
	if ev.OrderType == "" {
		ev.OrderType = view.OrderType
	}
	if ev.TIF == "" {
		ev.TIF = view.TIF
	}
	if ev.TriggerMethod == 0 {
		ev.TriggerMethod = view.TriggerMethod
	}
	if view.OutsideRTH {
		ev.OutsideRTH = true
	}
	if ev.Quantity == 0 {
		ev.Quantity = view.Quantity
	}
	if ev.LimitPrice == 0 {
		ev.LimitPrice = view.LimitPrice
	}
	if ev.Trail == nil {
		ev.Trail = CloneTrailSpec(view.Trail)
	}
	if ev.OpenClose == "" {
		ev.OpenClose = view.OpenClose
	}
}

func NormalizeOrderLifecycleJournalEvent(ev *OrderJournalEvent) {
	if ev == nil {
		return
	}
	if ev.Type != OrderJournalEventStatusUpdated || !strings.EqualFold(ev.Status, "Execution") {
		return
	}
	if ev.Quantity > 0 && ev.Filled >= ev.Quantity-1e-9 {
		ev.Status = "Filled"
		ev.Remaining = 0
		ev.SendState = OrderSendStateTerminal
		return
	}
	if ev.Remaining > 0 {
		ev.SendState = OrderSendStateBrokerAcknowledged
	}
}
