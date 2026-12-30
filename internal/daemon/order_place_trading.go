// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const orderWritesAvailable = true

func (s *Server) handleOrderPlace(ctx context.Context, req *rpc.Request) (*rpc.OrderPlaceResult, error) {
	var p rpc.OrderPlaceParams
	if err := decodeFor(api.OrderPlace, req.Params, &p); err != nil {
		return nil, err
	}
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	return s.placeOrder(ctx, p)
}

func (s *Server) handleOrderModify(ctx context.Context, req *rpc.Request) (*rpc.OrderModifyResult, error) {
	var p rpc.OrderModifyParams
	if err := decodeFor(api.OrderModify, req.Params, &p); err != nil {
		return nil, err
	}
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	return s.modifyOrder(ctx, p)
}

func (s *Server) handleOrderCancel(ctx context.Context, req *rpc.Request) (*rpc.OrderCancelResult, error) {
	var p rpc.OrderCancelParams
	if err := decodeFor(api.OrderCancel, req.Params, &p); err != nil {
		return nil, err
	}
	return s.cancelOrder(ctx, p)
}

// orderPlaceRun carries one order placement from token verification and risk
// binding through ID reservation, protective OCA linking, pre-transmit journal
// staging, and guarded wire send.
type orderPlaceRun struct {
	p rpc.OrderPlaceParams
	// beforeStage is the caller's own durable intent (placeOrderStaged).
	beforeStage func() error
	auth        brokerWriteAuthorization
	binding     brokerWriteTransactionBinding
	bindingErr  error
	status      rpc.TradingStatus
	payload     orderPreviewTokenPayload

	reservedOrderID int
	attemptID       string
	link            protectiveOCALink
	draft           rpc.OrderDraft
}

func (s *Server) placeOrder(ctx context.Context, p rpc.OrderPlaceParams) (*rpc.OrderPlaceResult, error) {
	return s.placeOrderStaged(ctx, p, nil)
}

// placeOrderStaged is placeOrder with a caller's own durable intent, as
// modifyOrderStaged is modifyOrder's: beforeStage runs once nothing but the
// staging is left before the send, and its error refuses the order. A sale
// that fails after one of Canary's own stops was changed for it has the stop
// put back before the error returns (restoreStopsAfter).
func (s *Server) placeOrderStaged(ctx context.Context, p rpc.OrderPlaceParams, beforeStage func() error) (*rpc.OrderPlaceResult, error) {
	pl := &orderPlaceRun{p: p, beforeStage: beforeStage}
	if err := s.placeVerifyAndAuthorize(ctx, pl); err != nil {
		return nil, err
	}
	s.readOwnStopsAfresh(ctx, pl.status, pl.payload.Draft)
	if err := s.placeBindRiskAndSourceContracts(ctx, pl); err != nil {
		return nil, err
	}
	if pl.payload.Scope == rpc.OrderTokenScopeProtectedAdd {
		return s.placeProtectedStockAdd(ctx, p, pl.payload, pl.binding, pl.status)
	}
	if err := s.placeReserveLinkAndStage(ctx, pl); err != nil {
		return nil, s.restoreStopsAfter(ctx, pl.payload.TokenID, err)
	}
	res, err := s.placeTransmitAndRecord(ctx, pl)
	if err != nil {
		return nil, s.restoreStopsAfter(ctx, pl.payload.TokenID, err)
	}
	return res, nil
}

// A reduce preview uses the normal place scope. Enforce its extra contract at
// that common write boundary too, so order.place cannot bypass the reduction
// wrapper. The held quantity is the fresh authority bound through first send;
// ordinary held-long exits retain their separate admission policy.
func (s *Server) validateReduceTokenForPlace(ctx context.Context, payload orderPreviewTokenPayload, held float64, timeoutMs int) error {
	draft := payload.Draft
	if (draft.Action == rpc.OrderActionSell && held <= 0) || (draft.Action == rpc.OrderActionBuy && held >= 0) {
		return fmt.Errorf("%w: %s is no longer held on the reviewed reduction side", ErrTradingDisabled, draft.Contract.Symbol)
	}
	committed, blockers := s.reduceCommittedSales(draft.Contract, draft.Action)
	if len(blockers) > 0 {
		return tradingBlockersError(blockers)
	}
	free, blockers := reduceFreeQuantity(held, committed, draft.Contract.Symbol)
	if len(blockers) > 0 {
		return tradingBlockersError(blockers)
	}
	available, _ := orderbook.CloseQuantity(free)
	if draft.Quantity > available {
		return fmt.Errorf("%w: the reviewed reduction of %d exceeds the %d whole units left after Canary's working orders", ErrTradingDisabled, draft.Quantity, available)
	}
	quote, err := s.fetchPreviewQuoteBound(ctx, draft.Contract, orderPreviewTimeout(timeoutMs), nil)
	if err != nil {
		return fmt.Errorf("%w: current reduction quote unavailable: %v", ErrTradingDisabled, err)
	}
	if _, blockers := reducePriceBoundCheck(draft, payload.Quote, quote); len(blockers) > 0 {
		return tradingBlockersError(blockers)
	}
	return nil
}

// validateHedgeTokenForPlace is the hedge sale's contract at the common
// write boundary, so order.place cannot bypass the reduce wrapper: US
// regular hours, Canary's working hedge sales and the contract's held short
// within max_contracts (the reduce wrapper adds the other months), and a
// bid not already below the reviewed limit.
func (s *Server) validateHedgeTokenForPlace(ctx context.Context, payload orderPreviewTokenPayload, held float64, timeoutMs int) error {
	draft := payload.Draft
	if err := s.indexFutureSessionRefusal(s.orderNow()); err != nil {
		return fmt.Errorf("%w: %v", ErrTradingDisabled, err)
	}
	if blockers := s.indexHedgeCapRefusal(draft, max(0, -held)); len(blockers) > 0 {
		return tradingBlockersError(blockers)
	}
	quote, err := s.fetchPreviewQuoteBound(ctx, draft.Contract, orderPreviewTimeout(timeoutMs), nil)
	if err != nil {
		return fmt.Errorf("%w: current hedge quote unavailable: %v", ErrTradingDisabled, err)
	}
	if _, blockers := reducePriceBoundCheck(draft, payload.Quote, quote); len(blockers) > 0 {
		return tradingBlockersError(blockers)
	}
	return nil
}

func (s *Server) modifyOrder(ctx context.Context, p rpc.OrderModifyParams) (*rpc.OrderModifyResult, error) {
	return s.modifyOrderStaged(ctx, p, nil)
}

// orderModifyRun carries one open-order modification from sequence-pinned
// target loading and token/grant checks through risk binding, durable
// pre-transmit journal staging, and guarded wire replacement.
type orderModifyRun struct {
	p           rpc.OrderModifyParams
	beforeStage func() error
	auth        brokerWriteAuthorization
	binding     brokerWriteTransactionBinding
	bindingErr  error
	status      rpc.TradingStatus

	view                  rpc.OrderView
	expectedOrderEventSeq int64
	payload               orderPreviewTokenPayload
	now                   time.Time
	attemptID             string
	modifiedDraft         rpc.OrderDraft
	contract              *ibkrlib.Contract
	order                 *ibkrlib.RawOrder
	journalStatus         rpc.TradingStatus
}

// modifyOrderStaged is modifyOrder with a caller's own durable intent:
// beforeStage runs once every admission check has passed and before the
// modify is journaled or anything reaches the broker, so a caller that must
// act at most once records its attempt there. Its error refuses the modify.
func (s *Server) modifyOrderStaged(ctx context.Context, p rpc.OrderModifyParams, beforeStage func() error) (*rpc.OrderModifyResult, error) {
	md := &orderModifyRun{p: p, beforeStage: beforeStage}
	if err := s.modifyAuthorizeAndLoadTarget(md); err != nil {
		return nil, err
	}
	if err := s.modifyVerifyPreviewAndGrants(ctx, md); err != nil {
		return nil, err
	}
	if err := s.modifyBindRiskAndWireOrder(ctx, md); err != nil {
		return nil, err
	}
	if err := s.modifyStagePreTransmit(md); err != nil {
		return nil, err
	}
	return s.modifyTransmitAndRecord(ctx, md)
}

func (s *Server) cancelOrder(ctx context.Context, p rpc.OrderCancelParams) (*rpc.OrderCancelResult, error) {
	return s.cancelOrderForAction(ctx, p, corestore.ActionCancel)
}

func (s *Server) cancelOrderForAction(ctx context.Context, p rpc.OrderCancelParams, action corestore.ActionKind) (*rpc.OrderCancelResult, error) {
	if action != corestore.ActionCancel && action != corestore.ActionSmokeCleanup {
		return nil, errBadRequest("order cancel action kind is invalid")
	}
	auth, binding, bindingErr := s.authorizeBrokerWriteTransaction(p.Origin, true)
	if !auth.Allowed {
		return nil, fmt.Errorf("%w: %s", ErrTradingDisabled, firstTradingBlockerMessage(auth.Blockers))
	}
	status := auth.Status
	view, err := s.openOrderViewForWrite(p.ID, status)
	if err != nil {
		return nil, err
	}
	if view.ReservedOrderID <= 0 {
		return nil, errBadRequest("order cancel requires a broker order ID")
	}
	if !view.CancelEligible {
		return nil, errBadRequest("order is not cancel-eligible")
	}
	if err := validateReportedOwnOrder(s.brokerOrderReportsFor(binding), view, false); err != nil {
		return nil, err
	}
	if err := s.protectiveStopGuardGrantCovers(p.Origin, protectiveStopGuardCancel, view, 0); err != nil {
		return nil, err
	}
	if err := s.queuedGrantCoversCancel(p.Origin, view); err != nil {
		return nil, err
	}
	if bindingErr != nil {
		return nil, bindingErr
	}

	now := s.orderNow()
	attemptID, err := stateio.RandomTokenID()
	if err != nil {
		return nil, fmt.Errorf("prepare broker cancel attempt: %w", err)
	}
	cancelEvent := orderbook.OrderJournalEventFromView(view, orderbook.OrderJournalEventCancelRequested, now)
	cancelEvent.AttemptID = attemptID
	cancelEvent.ActionKind = action
	// The cancel attempt must not regress the ORDER's transmit state: an
	// empty SendState leaves the merged view at broker_acknowledged, so a
	// missed cancel confirmation keeps the row cancel-retryable instead of
	// wedging it write-ineligible forever (the live PendingCancel/Cancelled
	// broker callbacks still land as usual and take over when they arrive).
	cancelEvent.SendState = ""
	cancelEvent.Origin = normalizedWriteOrigin(p.Origin)
	cancelEvent.Message = fmt.Sprintf("%s broker cancel attempted", auth.Route)
	if err := s.requireBrokerWriteTransactionCurrent(binding); err != nil {
		return nil, err
	}
	if err := s.orders.orderJournal.StagePreTransmit("", "", 0, view.ReservedOrderID, action, orderbook.CoreOrderOrigin(p.Origin), []orderbook.OrderJournalEvent{cancelEvent}); err != nil {
		return nil, fmt.Errorf("%w: append cancel journal: %v", ErrTradingDisabled, err)
	}
	// The cancel's journal events are keyed to the order's own route (the
	// cancel event already carries the view's), as the modify's are.
	journalStatus := orderJournalStatusFor(view, status)
	// The identity check runs again at the send, under the write lock and on
	// the bound socket, so a report that changed since names no other order.
	recheck := func() error { return validateReportedOwnOrder(s.brokerOrderReportsFor(binding), view, false) }
	if err := s.cancelBoundConfiguredOrder(ctx, binding, status, view.ReservedOrderID, recheck); err != nil {
		if journalErr := s.appendOrderSendError(orderDraftFromView(view), journalStatus, view.PreviewTokenID, view.ReservedOrderID, attemptID, action, err); journalErr != nil {
			err = errors.Join(err, journalErr)
		}
		return nil, fmt.Errorf("%s order cancel: %w", auth.Route, err)
	}
	if err := s.appendOrderSendCompleted(orderDraftFromView(view), journalStatus, view.PreviewTokenID, view.ReservedOrderID, attemptID, action); err != nil {
		return nil, fmt.Errorf("%s order cancel outcome: %w", auth.Route, ibkrlib.WithSendDisposition(err, ibkrlib.SendDispositionMayHaveWritten))
	}
	view.LastEvent = orderbook.OrderJournalEventCancelRequested
	view.LifecycleStatus = rpc.OrderLifecyclePendingCancel
	view.Open = true
	view.ModifyEligible = false
	view.CancelEligible = false
	view.LastMessage = cancelEvent.Message
	view.UpdatedAt = now
	return &rpc.OrderCancelResult{
		Accepted:        true,
		Order:           view,
		Status:          view.Status,
		LifecycleStatus: view.LifecycleStatus,
		SendState:       view.SendState,
		Message:         fmt.Sprintf("%s broker cancel attempted; waiting for broker cancellation status", auth.Route),
		AsOf:            s.orderNow(),
	}, nil
}

func (s *Server) reserveBoundBrokerOrderID(ctx context.Context, binding brokerWriteTransactionBinding) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if err := s.requireBrokerWriteTransactionCurrent(binding); err != nil {
		return 0, err
	}
	if s.testSeams.orderReserveBrokerID != nil {
		var id int
		err := s.withBoundBrokerWriteTransaction(binding, func() error {
			var err error
			id, err = s.testSeams.orderReserveBrokerID(ctx)
			return err
		})
		return id, err
	}
	if binding.connector == nil {
		return 0, brokerWriteTransactionDriftError()
	}
	floor, err := s.reservedBrokerOrderIDFloor()
	if err != nil {
		return 0, err
	}
	var id int
	err = s.withBoundBrokerWriteTransaction(binding, func() error {
		if err := ctx.Err(); err != nil {
			return err
		}
		var reserveErr error
		id, reserveErr = binding.connector.ReserveOrderIDForSession(binding.session)
		for reserveErr == nil && id <= floor {
			id, reserveErr = binding.connector.ReserveOrderIDForSession(binding.session)
		}
		return reserveErr
	})
	return id, err
}

func (s *Server) submitBoundConfiguredOrder(ctx context.Context, binding brokerWriteTransactionBinding, status rpc.TradingStatus, contract *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
	return s.runBoundBrokerSend(ctx, "broker order context is nil", true, binding, func(unsent func(error) error) error {
		auth := s.brokerWriteAuthorization(status)
		if !auth.Allowed {
			return unsent(tradingBlockersError(auth.Blockers))
		}
		wireGuard, releaseWireGuard := s.brokerWireGuard(binding, status, false)
		defer releaseWireGuard()
		if s.testSeams.orderPlaceBroker != nil {
			if err := wireGuard(); err != nil {
				return unsent(err)
			}
			return s.testSeams.orderPlaceBroker(ctx, contract, order)
		}
		if binding.connector == nil {
			return unsent(brokerWriteTransactionDriftError())
		}
		switch auth.Route {
		case config.TradingModePaper:
			return binding.connector.SubmitPaperOrderForSessionGuarded(ctx, binding.session, paperGateFromStatus(status), contract, order, wireGuard)
		case config.TradingModeLive:
			return binding.connector.SubmitOrderForSessionGuarded(ctx, binding.session, contract, order, wireGuard)
		default:
			return unsent(fmt.Errorf("%w: trading mode %q is invalid", ErrTradingDisabled, auth.Route))
		}
	})
}

func (s *Server) cancelBoundConfiguredOrder(ctx context.Context, binding brokerWriteTransactionBinding, status rpc.TradingStatus, orderID int, recheck func() error) error {
	return s.runBoundBrokerSend(ctx, "broker cancel context is nil", true, binding, func(unsent func(error) error) error {
		auth := s.brokerWriteAuthorization(status).forCancel()
		if !auth.Allowed {
			return unsent(fmt.Errorf("%w: %s", ErrTradingDisabled, firstTradingBlockerMessage(auth.Blockers)))
		}
		brokerGuard, releaseWireGuard := s.brokerWireGuard(binding, status, true)
		defer releaseWireGuard()
		wireGuard := func() error {
			if err := brokerGuard(); err != nil {
				return err
			}
			if recheck != nil {
				return recheck()
			}
			return nil
		}
		if s.testSeams.orderCancelBroker != nil {
			if err := wireGuard(); err != nil {
				return unsent(err)
			}
			return s.testSeams.orderCancelBroker(ctx, orderID)
		}
		if binding.connector == nil {
			return unsent(brokerWriteTransactionDriftError())
		}
		switch auth.Route {
		case config.TradingModePaper:
			return binding.connector.CancelPaperOrderForSessionGuarded(ctx, binding.session, paperGateFromStatus(status), orderID, wireGuard)
		case config.TradingModeLive:
			return binding.connector.CancelOrderForSessionGuarded(ctx, binding.session, orderID, wireGuard)
		default:
			return unsent(fmt.Errorf("%w: trading mode %q is invalid", ErrTradingDisabled, auth.Route))
		}
	})
}

func (s *Server) verifyPreviewTokenForModify(token string, view rpc.OrderView) (orderPreviewTokenPayload, error) {
	payload, err := s.verifyPreviewTokenForCurrentGate(token)
	if err != nil {
		return orderPreviewTokenPayload{}, err
	}
	if payload.Scope != rpc.OrderTokenScopeModify {
		return orderPreviewTokenPayload{}, fmt.Errorf("%w: preview token scope %q cannot be used for modify", ErrTradingDisabled, payload.Scope)
	}
	if err := requireSubmitEligiblePreviewToken(payload); err != nil {
		return orderPreviewTokenPayload{}, err
	}
	if err := validateModifyPreviewTarget(payload.Replace, view); err != nil {
		return orderPreviewTokenPayload{}, fmt.Errorf("%w: %v", ErrTradingDisabled, err)
	}
	return payload, nil
}

func validateModifyPreviewTarget(target orderPreviewReplaceTarget, view rpc.OrderView) error {
	if !orderbook.StockEntryLinksEqual(target.EntryLink, view.EntryLink) || target.FixedStopPrice != view.FixedStopPrice || target.TriggerMethod != view.TriggerMethod {
		return fmt.Errorf("modify preview target protection terms changed")
	}
	if target.ReservedOrderID <= 0 {
		return fmt.Errorf("modify preview token is not bound to a broker order ID")
	}
	if target.ReservedOrderID != view.ReservedOrderID {
		return fmt.Errorf("modify preview token targets broker order ID %d, current order is %d", target.ReservedOrderID, view.ReservedOrderID)
	}
	if target.ConID <= 0 || view.ConID <= 0 || target.ConID != view.ConID {
		return fmt.Errorf("modify preview token contract identity changed from ConID %d to %d", target.ConID, view.ConID)
	}
	if !modifyTargetContractIdentityMatches(target, view) {
		return fmt.Errorf("modify preview token contract identity changed; preview the replacement again")
	}
	if target.OrderRef != "" && view.OrderRef != "" && target.OrderRef != view.OrderRef {
		return fmt.Errorf("modify preview token targets order ref %s, current order is %s", target.OrderRef, view.OrderRef)
	}
	if target.PermID != 0 && view.PermID != 0 && target.PermID != view.PermID {
		return fmt.Errorf("modify preview token targets permanent ID %d, current order is %d", target.PermID, view.PermID)
	}
	if target.ClientID != 0 && view.ClientID != 0 && target.ClientID != view.ClientID {
		return fmt.Errorf("modify preview token targets client ID %d, current order is %d", target.ClientID, view.ClientID)
	}
	if !strings.EqualFold(target.Account, view.Account) || target.Endpoint != view.Endpoint || !strings.EqualFold(target.Mode, view.Mode) {
		return fmt.Errorf("modify preview token target gate no longer matches current order")
	}
	if target.Status != view.Status || target.LifecycleStatus != view.LifecycleStatus {
		return fmt.Errorf("modify preview token target status changed from %s/%s to %s/%s", target.Status, target.LifecycleStatus, view.Status, view.LifecycleStatus)
	}
	if target.OrderType != "" && view.OrderType != "" && !strings.EqualFold(target.OrderType, view.OrderType) {
		return fmt.Errorf("modify preview token target order type changed from %s to %s", target.OrderType, view.OrderType)
	}
	if target.TIF != "" && view.TIF != "" && !strings.EqualFold(target.TIF, view.TIF) {
		return fmt.Errorf("modify preview token target time-in-force changed from %s to %s", target.TIF, view.TIF)
	}
	if !sameOrderFloat(target.Quantity, view.Quantity) || !sameOrderFloat(target.Filled, view.Filled) || !sameOrderFloat(target.Remaining, view.Remaining) || !sameOrderFloat(target.LimitPrice, view.LimitPrice) {
		return fmt.Errorf("modify preview token target quantities/prices changed; preview the replacement again")
	}
	if !sameOrderTrail(target.Trail, view.Trail) {
		return fmt.Errorf("modify preview token target trail fields changed; preview the replacement again")
	}
	if target.OutsideRTH != view.OutsideRTH {
		return fmt.Errorf("modify preview token target outside_rth changed; preview the replacement again")
	}
	return nil
}

func modifyTargetContractIdentityMatches(target orderPreviewReplaceTarget, view rpc.OrderView) bool {
	equalText := func(a, b string) bool {
		return strings.EqualFold(strings.TrimSpace(a), strings.TrimSpace(b))
	}
	return equalText(target.Symbol, view.Symbol) && equalText(target.SecType, view.SecType) &&
		equalText(target.Exchange, view.Exchange) && equalText(target.PrimaryExch, view.PrimaryExch) &&
		equalText(target.Currency, view.Currency) && equalText(target.LocalSymbol, view.LocalSymbol) &&
		equalText(target.TradingClass, view.TradingClass) && strings.TrimSpace(target.Expiry) == strings.TrimSpace(view.Expiry) &&
		sameOrderFloat(target.Strike, view.Strike) && equalText(target.Right, view.Right) && target.Multiplier == view.Multiplier
}

func sameOrderTrail(a, b *rpc.OrderTrailSpec) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return sameOrderFloat(a.InitialStopPrice, b.InitialStopPrice) &&
		sameOrderFloatPtr(a.TrailingPercent, b.TrailingPercent) &&
		sameOrderFloatPtr(a.TrailingAmount, b.TrailingAmount) &&
		sameOrderFloatPtr(a.LimitOffset, b.LimitOffset)
}

func sameOrderFloatPtr(a, b *float64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return sameOrderFloat(*a, *b)
}

func sameOrderFloat(a, b float64) bool {
	const epsilon = 1e-9
	if a > b {
		return a-b < epsilon
	}
	return b-a < epsilon
}

func paperGateFromStatus(status rpc.TradingStatus) ibkrlib.PaperOrderGate {
	return ibkrlib.PaperOrderGate{
		Mode:     status.Mode,
		Account:  status.Account,
		Endpoint: status.Endpoint,
		Host:     status.GatewayHost,
		Port:     status.GatewayPort,
		ClientID: status.ClientID,
	}
}

func orderJournalEventForDraft(draft rpc.OrderDraft, eventType string, status rpc.TradingStatus, tokenID string, orderID int, at time.Time) orderbook.OrderJournalEvent {
	ev := orderJournalHeaderForDraft(draft, eventType, status, tokenID, at)
	ev.ReservedOrderID = orderID
	ev.AttachedStop = draft.AttachedStop
	ev.EntryLink = draft.EntryLink
	ev.FixedStopPrice = draft.FixedStopPrice
	ev.OCAGroup = draft.OCAGroup
	ev.OCAType = draft.OCAType
	ev.Bond = rpc.CloneOrderBondTerms(draft.Bond)
	return ev
}

func (s *Server) appendOrderSendError(draft rpc.OrderDraft, status rpc.TradingStatus, tokenID string, orderID int, attemptID string, action corestore.ActionKind, sendErr error) error {
	if s == nil || s.orders.orderJournal == nil {
		return fmt.Errorf("order journal is unavailable after broker send error")
	}
	ev := orderJournalEventForDraft(draft, orderbook.OrderJournalEventSendError, status, tokenID, orderID, s.orderNow())
	ev.AttemptID = attemptID
	ev.ActionKind = action
	ev.SendDisposition = ibkrlib.SendDispositionOf(sendErr)
	if ev.SendDisposition == ibkrlib.SendDispositionDefinitelyUnsent {
		ev.SendState = ""
	} else {
		ev.SendState = orderbook.OrderSendStateUncertainSend
	}
	ev.Message = fmt.Sprintf("broker send returned error (%s): %v", ev.SendDisposition, sendErr)
	if err := s.orders.orderJournal.Append(ev); err != nil {
		s.warnf("append order send error: %v", err)
		s.markOrderLifecyclePersistenceUncertain()
		return fmt.Errorf("append correlated broker send error: %w", err)
	}
	return nil
}

func (s *Server) appendOrderSendCompleted(draft rpc.OrderDraft, status rpc.TradingStatus, tokenID string, orderID int, attemptID string, action corestore.ActionKind) error {
	if s == nil || s.orders.orderJournal == nil {
		return fmt.Errorf("order journal is unavailable after broker send return")
	}
	ev := orderJournalEventForDraft(draft, orderbook.OrderJournalEventSendCompleted, status, tokenID, orderID, s.orderNow())
	ev.AttemptID = attemptID
	ev.ActionKind = action
	ev.SendState = orderbook.OrderSendStateSendAttempted
	ev.Message = orderbook.OrderSendAwaitingBrokerMessage
	if err := s.orders.orderJournal.Append(ev); err != nil {
		s.warnf("append order send completion: %v", err)
		s.markOrderLifecyclePersistenceUncertain()
		return fmt.Errorf("append correlated broker send completion: %w", err)
	}
	return nil
}

func orderDraftFromView(view rpc.OrderView) rpc.OrderDraft {
	return rpc.OrderDraft{
		AdaptivePriority: view.AdaptivePriority,
		Action:           view.Action,
		Contract: rpc.ContractParams{
			ConID:        view.ConID,
			Symbol:       view.Symbol,
			SecType:      view.SecType,
			Exchange:     view.Exchange,
			PrimaryExch:  view.PrimaryExch,
			Currency:     view.Currency,
			LocalSymbol:  view.LocalSymbol,
			TradingClass: view.TradingClass,
			Expiry:       view.Expiry,
			Strike:       view.Strike,
			Right:        view.Right,
			Multiplier:   view.Multiplier,
		},
		Quantity:      int(view.Quantity),
		OrderType:     view.OrderType,
		LimitPrice:    view.LimitPrice,
		Trail:         orderbook.CloneTrailSpec(view.Trail),
		TriggerMethod: view.TriggerMethod,
		TIF:           view.TIF,
		OutsideRTH:    view.OutsideRTH,
		OrderRef:      view.OrderRef,
		OpenClose:     view.OpenClose,
		OCAGroup:      view.OCAGroup,
		OCAType:       view.OCAType,
	}
}
