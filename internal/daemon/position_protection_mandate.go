// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"math"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A mandate belongs to one owner-signed queue and its resulting broker order.
// Neither an arbitrary existing stop nor a later holding inherits it.
func (s *Server) fullPositionStopMandates(scope stateio.BrokerScope, views []rpc.OrderView) map[string]bool {
	out := map[string]bool{}
	if s == nil || s.engines.tradeProposals == nil {
		return out
	}
	for _, r := range s.engines.tradeProposals.queued.list() {
		if r.State == rpc.QueuedAuthSent && r.OrderRef != "" && ownerQueueProtection(r.Terms) && r.MandateEndedAt.IsZero() &&
			!r.CancelRequested && sameBrokerScope(r.scope(), scope) && queuedRecordProblem(r) == "" {
			for _, v := range views {
				if orderbook.ViewInScope(v, scope) && v.OrderRef == r.OrderRef && v.PreviewTokenID == r.PreviewTokenID &&
					v.ConID == r.Terms.Contract.ConID && v.Action == r.Terms.Action && (r.PermID == 0 || v.PermID == r.PermID) {
					out[r.OrderRef] = true
				}
			}
		}
	}
	return out
}

func (s *Server) fullPositionResizeGranted(view rpc.OrderView, quantity int) bool {
	g := s.brokerWrites.protectiveStopGuardGrant.Load()
	return g != nil && g.Kind == protectiveStopGuardResize && g.OrderRef == view.OrderRef && g.ReservedOrderID == view.ReservedOrderID &&
		g.Quantity == quantity && g.Filled == view.Filled && s.fullPositionStopMandates(s.currentBrokerStateScope(), []rpc.OrderView{view})[view.OrderRef]
}

// stopRestoreGranted reports whether a stop shrunk for a failed sale is being
// brought back to exactly quantity right now.
func (s *Server) stopRestoreGranted(view rpc.OrderView, quantity int) bool {
	g := s.brokerWrites.protectiveStopGuardGrant.Load()
	return g != nil && g.Kind == protectiveStopGuardRestore && g.PlaceTokenID == "" && g.OrderRef == view.OrderRef && g.ReservedOrderID == view.ReservedOrderID &&
		g.Quantity == quantity && g.Filled == view.Filled
}

// stopGrowthGranted reports whether either grant that may enlarge a working
// stop covers this change.
func (s *Server) stopGrowthGranted(view rpc.OrderView, quantity int) bool {
	return s.fullPositionResizeGranted(view, quantity) || s.stopRestoreGranted(view, quantity)
}

// The existing modify validator remains shrink-only. Its only growth
// exceptions are the request-scoped, quantity-only ones: a mandate-backed
// resize, and the return of a stop shrunk for a sale that failed.
func (s *Server) validateModifyDraft(view rpc.OrderView, draft rpc.OrderDraft) error {
	if !s.stopGrowthGranted(view, draft.Quantity) {
		return validateModifyDraft(view, draft)
	}
	g := s.brokerWrites.protectiveStopGuardGrant.Load()
	if !orderbook.TrailSpecsEquivalent(g.Trail, draft.Trail) || view.Trail == nil || draft.Trail.InitialStopPrice < view.Trail.InitialStopPrice {
		return errBadRequest("a stop that grows must keep its current trail")
	}
	unchanged := *draft.Trail
	unchanged.InitialStopPrice = view.Trail.InitialStopPrice
	if !orderbook.TrailSpecsEquivalent(view.Trail, &unchanged) {
		return errBadRequest("a stop that grows cannot change its trail settings")
	}
	view.Remaining = math.Max(view.Remaining, float64(draft.Quantity))
	return validateModifyDraft(view, draft)
}

func (s *Server) validateProtectiveModifyQuantity(view rpc.OrderView, draft rpc.OrderDraft, current float64) error {
	// The guard has just replanned this exact shared-capacity allocation under
	// brokerWriteMu. Preserve that bound rather than expanding to the whole
	// holding. Normal position/inventory authority still reaches the wire guard.
	if view.EntryLink != nil {
		g := s.brokerWrites.protectiveStopGuardGrant.Load()
		if g != nil && g.Kind == protectiveStopGuardShrink && g.OrderRef == view.OrderRef && g.ReservedOrderID == view.ReservedOrderID && g.Quantity == draft.Quantity && g.Filled == view.Filled && g.Position == current && draft.Quantity > 0 && float64(draft.Quantity) <= current {
			return validateModifyDraft(view, draft)
		}
	}
	if s.fullPositionResizeGranted(view, draft.Quantity) {
		if current <= 0 || float64(draft.Quantity) != current {
			return errBadRequest("full-position coverage must equal the current position")
		}
		return nil
	}
	if s.stopRestoreGranted(view, draft.Quantity) {
		if float64(draft.Quantity) > current+1e-9 {
			return errBadRequest("a restored stop cannot sell more than is held")
		}
		return nil
	}
	return validateProtectiveModifyQuantity(view, draft, current)
}

// A complete current flat position terminates the mandate, even while
// trading is frozen. A missing or stale portfolio cannot terminate it.
func (e *proposalEngine) endFlatProtectionQueues(ctx context.Context) {
	if e.server == nil {
		return
	}
	scope := e.currentScope()
	positions, ok := e.server.protectiveStopGuardPositions(ctx, scope)
	if !ok {
		return
	}
	flat := map[string]bool{}
	for _, r := range e.queued.list() {
		if !ownerQueueProtection(r.Terms) || !sameBrokerScope(r.scope(), scope) || !r.MandateEndedAt.IsZero() {
			continue
		}
		qty, err := exactRiskPositionQuantity(positions, r.Terms.Contract)
		if err == nil && qty <= 0 {
			flat[r.Terms.QueueID] = true
		}
	}
	if len(flat) == 0 {
		return
	}
	now := e.clock()
	err := e.queued.update(ctx, now, func(records map[string]*queuedAuthRecord) []queuedAuthEvent {
		var events []queuedAuthEvent
		for id := range flat {
			r := records[id]
			if r == nil || !r.MandateEndedAt.IsZero() {
				continue
			}
			r.MandateEndedAt = now
			attempted := r.OrderRef != "" || r.PreviewTokenID != ""
			if attempted {
				r.CancelRequested = true
			}
			if !attempted && (r.waiting() || r.State == rpc.QueuedAuthPrepared) {
				events = append(events, r.resolve(queuedEventCancelled, rpc.QueuedAuthCancelled, queuedReasonPositionChanged, "the position closed; protection mandate ended", now))
			} else {
				events = append(events, r.note("mandate_ended", r.State, now))
			}
		}
		return events
	})
	if err != nil {
		e.server.warnf("end closed-position protection mandates: %v", err)
	}
}

// The broker modify API expects total quantity, including prior fills. The
// preview and risk checks deliberately approve remaining coverage.
func protectionModifyTotal(remaining int, filled float64) (int, error) {
	if remaining <= 0 || filled < 0 || math.Trunc(filled) != filled || math.IsNaN(filled) || math.IsInf(filled, 0) || filled > 1000000 {
		return 0, errBadRequest("cannot verify filled quantity for protection resize")
	}
	return remaining + int(filled), nil
}
