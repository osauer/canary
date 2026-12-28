// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// protectiveOCALink is the one-cancels-all membership a sale is sent with,
// and what was done to Canary's own stops to admit it.
type protectiveOCALink struct {
	Group string
	Type  int
	// Changed names each of Canary's own stops that was shrunk or cancelled
	// for the sale, in plain words. Empty when none was touched.
	Changed []string
	// Stops are those stops as they were before.
	Stops []rpc.OrderView
}

// protectiveOCABeforePlace runs after the sale's broker order ID is reserved
// and before it is journaled and sent, under brokerWriteMu: it reads
// Canary's own stops on the contract, links the sale to the one stop whose
// group the broker echoes, or shrinks or cancels the stops that cannot be
// joined and waits for the broker's answer. Any failure refuses the sale
// with the reason; the stops are then as the broker last reported them.
func (s *Server) protectiveOCABeforePlace(ctx context.Context, status rpc.TradingStatus, held float64, draft rpc.OrderDraft) (protectiveOCALink, error) {
	if !protectiveOCACandidate(draft) {
		return protectiveOCALink{}, nil
	}
	views, err := s.loadOrderViewList()
	if err != nil {
		return protectiveOCALink{}, fmt.Errorf("%w: the order journal cannot be read, so Canary cannot rule out its own stop on this line: %v", ErrTradingDisabled, err)
	}
	scope := stateio.RecordScope(status.Broker, status.Account, status.Mode)
	var snapshot *ibkrlib.OpenOrderSnapshot
	readCtx, cancel := context.WithTimeout(ctx, ordersOpenInventoryWait)
	if snap, inventoryScope, err := s.brokerOpenOrderInventory(readCtx, false); err == nil && sameBrokerScope(inventoryScope, scope) {
		snapshot = &snap
	}
	cancel()
	plan := planProtectiveOCA(draft, held, canaryWorkingSellStops(views, snapshot, scope, draft))
	if plan.Refusal == "" && snapshot == nil && len(plan.Steps) > 0 {
		// Without the broker's open orders no stop shows a group, so a stop
		// the sale could have joined would be shrunk or cancelled instead.
		plan.Refusal = fmt.Sprintf("the broker's open orders cannot be read, so Canary cannot tell whether its own stop %s can be linked to the sale %s; the stop is unchanged, retry once open orders read",
			plan.Steps[0].View.OrderRef, draft.OrderRef)
	}
	if plan.Refusal != "" {
		s.recordProtectiveOCADecision("refuse", decisionRefused, status, draft.OrderRef, plan.Refusal)
		return protectiveOCALink{}, fmt.Errorf("%w: %s", ErrTradingDisabled, plan.Refusal)
	}
	link := protectiveOCALink{Group: plan.Group, Type: plan.Type}
	for _, step := range plan.Steps {
		if err := s.protectiveOCAStep(ctx, status, step, draft); err != nil {
			reason := fmt.Sprintf("Canary's own stop %s %v; the sale %s was not sent", step.View.OrderRef, err, draft.OrderRef)
			s.warnf("protective OCA: %s", reason)
			s.recordProtectiveOCADecision("refuse", decisionRefused, status, draft.OrderRef, reason)
			refusal := fmt.Errorf("%w: %s", ErrTradingDisabled, reason)
			if _, moved := errors.AsType[*portfolioMovedError](err); moved {
				refusal = &portfolioMovedError{err: refusal}
			}
			return protectiveOCALink{}, s.protectiveOCAStranded(status, link, draft, refusal)
		}
		change := fmt.Sprintf("%s was cancelled", step.View.OrderRef)
		if step.Kind == protectiveStopGuardShrink {
			change = fmt.Sprintf("%s was shrunk from %.4g to %d", step.View.OrderRef, step.Remaining, step.Target)
		}
		link.Changed, link.Stops = append(link.Changed, change), append(link.Stops, step.View)
	}
	if link.Group != "" {
		reason := fmt.Sprintf("%s is born in its own one-cancels-all group %s", draft.OrderRef, link.Group)
		if len(plan.Stops) == 1 && plan.Stops[0].Group == link.Group {
			reason = fmt.Sprintf("the sale %s joins the one-cancels-all group %s of Canary's own stop %s: the first fill reduces the other at the broker", draft.OrderRef, link.Group, plan.Stops[0].View.OrderRef)
		}
		s.infof("protective OCA: %s", reason)
		s.recordProtectiveOCADecision("link", decisionSent, status, draft.OrderRef, reason)
	}
	return link, nil
}

// protectiveOCAStranded marks a sale that failed after Canary's own stop was
// shrunk or cancelled for it: the holding is left with less protection than
// before and no sale. The stop is not put back, which would be a broker
// write nobody reviewed; the failure says what the holding is left with, in
// the error, the log and the decision log. With no stop changed it returns
// err as it is.
func (s *Server) protectiveOCAStranded(status rpc.TradingStatus, link protectiveOCALink, draft rpc.OrderDraft, err error) error {
	if err == nil || len(link.Changed) == 0 {
		return err
	}
	sale := "was not sent"
	if ibkrlib.SendDispositionOf(err) == ibkrlib.SendDispositionMayHaveWritten {
		sale = "may not have reached the broker"
	}
	reason := fmt.Sprintf("Canary's own stop %s for the sale %s, which %s; the holding now has less protection than before, so check it and place the stop again",
		strings.Join(link.Changed, " and "), draft.OrderRef, sale)
	s.warnf("protective OCA: %s (%v)", reason, err)
	s.recordProtectiveOCADecision("stranded", decisionFailed, status, draft.OrderRef, reason)
	return &stopChangedError{err: err, left: reason}
}

// protectiveOCAStep shrinks or cancels one of Canary's own stops for the
// sale draft through the guard's gated path, then waits for the broker to
// confirm it. The error names what happened to the stop in plain words.
func (s *Server) protectiveOCAStep(ctx context.Context, status rpc.TradingStatus, step protectiveStopGuardStep, draft rpc.OrderDraft) error {
	view := step.View
	s.brokerWrites.protectiveStopGuardGrant.Store(&protectiveStopGuardWriteGrant{Kind: step.Kind, OrderRef: view.OrderRef, ReservedOrderID: view.ReservedOrderID,
		Quantity: step.Target, Trail: orderbook.CloneTrailSpec(view.Trail), Filled: view.Filled})
	defer s.brokerWrites.protectiveStopGuardGrant.Store(nil)
	var err error
	change := "a cancel"
	switch step.Kind {
	case protectiveStopGuardCancel:
		_, err = s.cancelOrderForAction(ctx, rpc.OrderCancelParams{ID: view.OrderRef, Origin: rpc.OrderOriginDaemonProtectiveGuard}, corestore.ActionCancel)
	case protectiveStopGuardShrink:
		change = fmt.Sprintf("a shrink to %d", step.Target)
		var preview *rpc.OrderPreviewResult
		preview, err = s.previewOrder(ctx, protectiveStopGuardShrinkParams(view, step.Target))
		if err == nil && (preview == nil || !preview.SubmitEligible || preview.Draft.Quantity != step.Target) {
			err = errors.New("the shrink preview is not submit-eligible")
		}
		if err == nil {
			_, err = s.modifyOrder(ctx, rpc.OrderModifyParams{ID: view.OrderRef, PreviewToken: preview.PreviewToken, Origin: rpc.OrderOriginDaemonProtectiveGuard})
		}
	default:
		return fmt.Errorf("has an unknown step %q", step.Kind)
	}
	if err != nil {
		s.recordProtectiveOCADecision(step.Kind, decisionFailed, status, view.OrderRef, step.Reason+"; failed: "+err.Error())
		if ibkrlib.SendDispositionOf(err) == ibkrlib.SendDispositionMayHaveWritten {
			return fmt.Errorf("was sent %s that may or may not have reached the broker (%v); wait for the broker's answer and preview again", change, err)
		}
		if step.Kind == protectiveStopGuardCancel {
			return fmt.Errorf("could not be cancelled: %v", err)
		}
		if _, moved := errors.AsType[*portfolioMovedError](err); moved {
			// The change was refused before it was sent, so the stop is as it
			// was, and a reviewed sale may have another turn (placeRefusal).
			return fmt.Errorf("could not be shrunk to %d: %w", step.Target, err)
		}
		return fmt.Errorf("could not be shrunk to %d: %v", step.Target, err)
	}
	s.recordProtectiveOCADecision(step.Kind, decisionSent, status, view.OrderRef, step.Reason)
	wait := cmp.Or(s.testSeams.protectiveOCAConfirmWaitForTest, protectiveOCAConfirmWait)
	if err := s.awaitProtectiveOCAStep(ctx, step, wait); err != nil {
		return err
	}
	s.infof("protective OCA: %s (order %s, for the sale %s)", step.Reason, view.OrderRef, draft.OrderRef)
	return nil
}

// awaitProtectiveOCAStep waits, up to wait, for the journal to show the
// broker's answer to the step: a cancelled or shrunk stop confirms; a stop
// that filled meanwhile, or no answer in time, refuses the sale.
func (s *Server) awaitProtectiveOCAStep(ctx context.Context, step protectiveStopGuardStep, wait time.Duration) error {
	change := "a cancel"
	if step.Kind == protectiveStopGuardShrink {
		change = fmt.Sprintf("a shrink to %d", step.Target)
	}
	deadline := time.Now().Add(wait)
	for {
		views, err := s.loadOrderViewList()
		if err == nil {
			for _, view := range views {
				if view.OrderRef != step.View.OrderRef || view.ReservedOrderID != step.View.ReservedOrderID {
					continue
				}
				switch {
				case view.LifecycleStatus == rpc.OrderLifecycleFilled || (view.Quantity > 0 && view.Filled >= view.Quantity-1e-9):
					return errors.New("filled while the sale was being admitted; preview again from the position as it is now")
				case !view.Open:
					// Cancelled, or gone some other way: nothing competes.
					return nil
				case step.Kind == protectiveStopGuardShrink && view.SendState == orderbook.OrderSendStateBrokerAcknowledged &&
					orderbook.Remaining(view) <= float64(step.Target)+1e-9:
					return nil
				}
				break
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("was sent %s the broker has not confirmed within %s; wait for its answer and preview again", change, wait)
		}
		timer := time.NewTimer(protectiveOCAConfirmPoll)
		select {
		case <-ctx.Done():
			timer.Stop()
			return fmt.Errorf("was sent %s, but the request ended before the broker confirmed it (%v); preview again", change, ctx.Err())
		case <-timer.C:
		}
	}
}

// recordProtectiveOCADecision appends one linking decision to the decision
// log. kind is link, shrink, cancel or refuse; orderRef is the sale's for a
// link or a refusal and the stop's for a shrink or cancel.
func (s *Server) recordProtectiveOCADecision(kind, outcome string, status rpc.TradingStatus, orderRef, reason string) {
	if s == nil || s.orders.decisions == nil {
		return
	}
	ev := decisionEvent{TS: s.orderNow(), Svc: "canary", Event: "protective_oca." + kind, Outcome: outcome,
		Mode: status.Mode, IDs: decisionIDs{OrderRef: orderRef}, Reason: boundedDecisionReason(reason)}
	if err := s.orders.decisions.append(ev); err != nil {
		s.warnf("protective OCA: append %s: %v", decisionLogFile, err)
	}
}
