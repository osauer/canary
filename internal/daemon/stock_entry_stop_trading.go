// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/fillquotes"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkr "github.com/osauer/canary/v5/pkg/ibkr"
)

func (s *Server) placeProtectedStockAdd(ctx context.Context, p rpc.OrderPlaceParams, payload orderPreviewTokenPayload, binding brokerWriteTransactionBinding, status rpc.TradingStatus) (*rpc.OrderPlaceResult, error) {
	draft := payload.Draft
	if err := validateProtectedAddScope(payload.Scope, draft); err != nil {
		return nil, err
	}
	if s.protectedAddMandateConflict(draft.Contract) {
		return nil, errBadRequest("full-position protection now overlaps the attached stop")
	}
	parentID, err := s.reserveBoundBrokerOrderID(ctx, binding)
	if err != nil {
		return nil, err
	}
	childID, err := s.reserveBoundBrokerOrderID(ctx, binding)
	if err != nil {
		return nil, err
	}
	child := rpc.OrderDraft{Contract: draft.Contract, Action: "SELL", Quantity: draft.Quantity, OrderType: "STP", FixedStopPrice: draft.AttachedStop.Price, TIF: "GTC", TriggerMethod: 2, OrderRef: draft.OrderRef + "-stop", OpenClose: "C", Source: draft.Source, EntryLink: &rpc.StockEntryLink{PairRef: draft.OrderRef, ParentRef: draft.OrderRef, ParentID: parentID, EntryQuantity: draft.Quantity}}
	now := s.orderNow()
	attemptID, err := stateio.RandomTokenID()
	if err != nil {
		return nil, err
	}
	confirm := previewTokenConfirmedEvent(payload, parentID, now, "entry and attached stop confirmed as one pair")
	confirm.AddWarningsAccepted = p.AcceptAddWarnings && len(draft.Add.Plan.Warnings) > 0
	legs := []rpc.OrderDraft{draft, child}
	ids := []int{parentID, childID}
	attempts := []string{attemptID + "-entry", attemptID + "-stop"}
	events := []orderbook.OrderJournalEvent{confirm}
	for i, d := range legs {
		ev := orderJournalEventForDraft(d, orderbook.OrderJournalEventSendAttempted, status, payload.TokenID, ids[i], now)
		ev.AttemptID = attempts[i]
		ev.ActionKind = corestore.ActionPlace
		ev.SendState = orderbook.OrderSendStateSendAttempted
		ev.Origin = normalizedWriteOrigin(p.Origin)
		ev.Message = "paired stock entry/stop transmit attempted"
		if i == 0 {
			attachOrderFeeBound(&ev, payload.WhatIf)
			ev.Quote = fillquotes.QuoteAtEvent(payload.Quote, now)
		}
		events = append(events, ev)
	}
	if err := s.requireBrokerWriteTransactionCurrent(binding); err != nil {
		return nil, err
	}
	// One consumed token and both identities become durable before either frame.
	if err := s.orders.orderJournal.StagePreTransmit(payload.TokenID, payload.AuthorityEpoch, payload.SignerGeneration, childID, corestore.ActionPlace, orderbook.CoreOrderOrigin(p.Origin), events); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrTradingDisabled, err)
	}
	order := previewIBKROrderForStatus(draft, status)
	order.OrderID = parentID
	sendErr := s.submitBoundStockEntryStop(ctx, binding, status, previewIBKRContract(draft.Contract), order, childID, child.OrderRef, child.FixedStopPrice)
	for i, d := range legs {
		var journalErr error
		if sendErr != nil {
			journalErr = s.appendOrderSendError(d, status, payload.TokenID, ids[i], attempts[i], corestore.ActionPlace, sendErr)
		} else {
			journalErr = s.appendOrderSendCompleted(d, status, payload.TokenID, ids[i], attempts[i], corestore.ActionPlace)
		}
		err = errors.Join(err, journalErr)
	}
	if sendErr != nil {
		return nil, errors.Join(sendErr, err)
	}
	if err != nil {
		return nil, ibkr.WithSendDisposition(err, ibkr.SendDispositionMayHaveWritten)
	}
	return &rpc.OrderPlaceResult{Accepted: true, Mode: status.Mode, Account: status.Account, Endpoint: status.Endpoint, ClientID: status.ClientID, OrderRef: draft.OrderRef, PreviewTokenID: payload.TokenID, ReservedOrderID: parentID, AttachedStopOrderID: childID, AttachedStopOrderRef: child.OrderRef, Draft: draft, LifecycleStatus: rpc.OrderLifecyclePendingSubmit, SendState: orderbook.OrderSendStateSendAttempted, Message: "Entry and attached stop sent; awaiting separate broker acknowledgements. Stop remains held until the full entry fills.", AsOf: s.orderNow()}, nil
}

func (s *Server) submitBoundStockEntryStop(ctx context.Context, binding brokerWriteTransactionBinding, status rpc.TradingStatus, c *ibkr.Contract, o *ibkr.RawOrder, childID int, childRef string, stop float64) error {
	return s.runBoundBrokerSend(ctx, "missing order context", true, binding, func(unsent func(error) error) error {
		auth := s.brokerWriteAuthorization(status)
		if !auth.Allowed {
			return unsent(tradingBlockersError(auth.Blockers))
		}
		if binding.connector == nil {
			return unsent(brokerWriteTransactionDriftError())
		}
		guard, release := s.brokerWireGuard(binding, status, false)
		defer release()
		pairGuard := func() error {
			if s.protectedAddMandateConflict(binding.riskDraft.Contract) {
				return fmt.Errorf("full-position mandate overlaps attached stop")
			}
			return guard()
		}
		switch auth.Route {
		case config.TradingModePaper:
			return binding.connector.SubmitPaperStockEntryStopForSessionGuarded(ctx, binding.session, paperGateFromStatus(status), c, o, childID, childRef, stop, pairGuard)
		case config.TradingModeLive:
			return binding.connector.SubmitStockEntryStopForSessionGuarded(ctx, binding.session, c, o, childID, childRef, stop, pairGuard)
		default:
			return unsent(fmt.Errorf("invalid trading route"))
		}
	})
}

// entryWithdrawalStopGrace is how long a stop lets a withdrawal go on until its
// cancel has left, the broker's answer not included. Together with the other
// waits of Server.Stop it stays inside the 10 s the process gives its teardown
// (daemonShutdownGrace in cmd/canary).
const entryWithdrawalStopGrace = 3 * time.Second

// withdrawUnprotectedEntries cancels, through the ordinary gated cancel path,
// each entry whose attached stop the broker refused while the entry itself
// was never acknowledged (orderbook.StockEntryAwaitingWithdrawal). A cancel is allowed
// while trading is frozen; it is sent at most once per entry, and only a
// cancel that provably never left is tried again. A stop that arrives before
// the cancel has left waits for it (entryWithdrawalStopGrace), since no later
// daemon can withdraw the entry (validateReportedOwnOrder).
func (s *Server) withdrawUnprotectedEntries(ctx context.Context) {
	if s == nil || ctx == nil || s.orders.orderJournal == nil || !s.orderBrokerWritesEnabled() {
		return
	}
	ctx, done := pastEnd(ctx, entryWithdrawalStopGrace)
	defer done()
	projection, err := s.loadOrderReadProjection()
	if err != nil {
		return
	}
	views := projection.ViewsAt(s.orderNow())
	for _, parent := range views {
		if orderbook.StockEntryAwaitingWithdrawal(views, parent, projection.Rows.All()) {
			if err := s.withdrawUnprotectedEntry(ctx, parent); err != nil {
				if last, tried := s.orders.withdrawalRefused.Swap(parent.OrderRef, err.Error()); tried && last == err.Error() {
					continue // each pass of the engine tries again; a reason is said once
				}
				s.warnf("protected add: withdraw entry %s after its stop was refused: %v", parent.OrderRef, err)
			} else {
				s.infof("protected add: the broker refused the stop of entry %s; the entry's cancel was sent", parent.OrderRef)
			}
		}
	}
}

func (s *Server) withdrawUnprotectedEntry(ctx context.Context, parent rpc.OrderView) error {
	if err := s.lockBrokerWrites(ctx); err != nil {
		return err
	}
	defer s.brokerWrites.brokerWriteMu.Unlock()
	if err := ctx.Err(); err != nil {
		// Too late to send, so no cancel is recorded either.
		return err
	}
	projection, err := s.loadOrderReadProjection()
	if err != nil {
		return err
	}
	views := projection.ViewsAt(s.orderNow())
	still := false
	for _, v := range views {
		if orderbook.OrderViewKey(v) == orderbook.OrderViewKey(parent) {
			parent, still = v, orderbook.StockEntryAwaitingWithdrawal(views, v, projection.Rows.All())
			break
		}
	}
	if !still {
		return errors.New("the entry no longer waits for withdrawal")
	}
	s.brokerWrites.protectiveStopGuardGrant.Store(&protectiveStopGuardWriteGrant{Kind: protectiveStopGuardCancel, OrderRef: parent.OrderRef, ReservedOrderID: parent.ReservedOrderID})
	defer s.brokerWrites.protectiveStopGuardGrant.Store(nil)
	_, err = s.cancelOrderForAction(ctx, rpc.OrderCancelParams{ID: parent.OrderRef, Origin: rpc.OrderOriginDaemonProtectiveGuard}, corestore.ActionCancel)
	return err
}

// lockBrokerWrites takes brokerWriteMu unless ctx ends first. Another order
// write can hold the lock past the daemon's stop, and no context ends a wait
// on a mutex, so it tries until ctx ends.
func (s *Server) lockBrokerWrites(ctx context.Context) error {
	for !s.brokerWrites.brokerWriteMu.TryLock() {
		select {
		case <-ctx.Done():
			return fmt.Errorf("another order write did not finish: %w", ctx.Err())
		case <-time.After(10 * time.Millisecond):
		}
	}
	return nil
}
