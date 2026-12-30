// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"fmt"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/fillquotes"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The stages of placeOrder and modifyOrderStaged, in the order each runs them.

// placeVerifyAndAuthorize authorizes the write transaction, enforces the
// automatic step-grant boundary, verifies the place preview token, and applies
// session-hours, uncovered-short, Add-warning acknowledgement, and trail
// redemption guards before any portfolio or broker write authority is bound.
func (s *Server) placeVerifyAndAuthorize(ctx context.Context, pl *orderPlaceRun) error {
	pl.auth, pl.binding, pl.bindingErr = s.authorizeBrokerWriteTransaction(pl.p.Origin, false)
	if !pl.auth.Allowed {
		return tradingBlockersError(pl.auth.Blockers)
	}
	if err := s.automaticStepGrantRefusesPlace(pl.p.Origin); err != nil {
		return err
	}
	pl.status = pl.auth.Status
	var err error
	pl.payload, err = s.verifyPreviewTokenForPlace(pl.p.PreviewToken)
	if err != nil {
		return err
	}
	if err := s.protectiveStopGuardGrantCoversPlace(pl.p.Origin, pl.payload.TokenID); err != nil {
		return err
	}
	if err := s.outsideHoursRefusal(pl.payload.Draft.Contract, pl.payload.Draft.OrderType, pl.payload.Draft.OutsideRTH, s.orderNow()); err != nil {
		return err
	}
	if err := s.uncoveredShortRefusal(ctx, pl.status, pl.payload.Draft, pl.payload.Position, pl.payload.HandPlaced, orderPreviewReplaceTarget{}); err != nil {
		return err
	}
	if pl.payload.Draft.Add != nil && len(pl.payload.Draft.Add.Plan.Warnings) > 0 && !pl.p.AcceptAddWarnings {
		return fmt.Errorf("%w: acknowledge the reviewed Add warnings before submitting", ErrTradingDisabled)
	}
	if msg := s.trailRedemptionGuard(ctx, pl.payload.Draft); msg != "" {
		return fmt.Errorf("%w: %s", ErrTradingDisabled, msg)
	}
	return nil
}

// placeBindRiskAndSourceContracts binds the preview's risk authority onto the
// exact broker session and enforces the extra reduce-only and index-hedge
// contracts at the common placement boundary.
func (s *Server) placeBindRiskAndSourceContracts(ctx context.Context, pl *orderPlaceRun) error {
	if pl.bindingErr != nil {
		return pl.bindingErr
	}
	if err := s.bindPreviewOrderRiskAuthority(ctx, &pl.binding, pl.status, pl.payload, pl.payload.Draft); err != nil {
		return err
	}
	if pl.payload.Draft.Source == orderbook.SourceReduction {
		fillBinding, err := s.ensureReduceFillCoherence(ctx, []reduceHeldPosition{{pl.payload.Draft.Contract, pl.binding.riskPosition.Before}}, pl.p.TimeoutMs)
		if err != nil {
			return err
		}
		pl.binding.reduceFillEvidence = &fillBinding
		if err := s.earlierTriesUnsent(fillBinding, s.brokerWrites.reduceTries); err != nil {
			return err
		}
		if err := s.validateReduceTokenForPlace(ctx, pl.payload, pl.binding.riskPosition.Before, pl.p.TimeoutMs); err != nil {
			return err
		}
	}
	if pl.payload.Draft.Source == hedgeOrderSource {
		// Admission already proved the complete book against one correlated
		// positions receipt. Keep that stronger proof through the first byte.
		if pl.binding.indexHedge == nil {
			return fmt.Errorf("%w: whole-book hedge authority is unavailable", ErrTradingDisabled)
		}
		pl.binding.reduceFillEvidence = &pl.binding.indexHedge.orders
		if err := s.validateHedgeTokenForPlace(ctx, pl.payload, pl.binding.riskPosition.Before, pl.p.TimeoutMs); err != nil {
			return err
		}
	}
	return nil
}

// placeAfterStopChange holds a reduction to a new fill frontier once the change
// of Canary's own stop for it is confirmed: the broker's answer to that change
// moved the one the sale was bound to. The fill check runs again in full there,
// and so does the look at the leg's earlier tries. The new frontier is taken
// only when every report since the old one was such an answer. A report about
// any other order, or a fill, of the stop too, refuses the sale as it would
// have without a stop.
func (s *Server) placeAfterStopChange(ctx context.Context, pl *orderPlaceRun, reports *orderbook.ReportWatch) error {
	before := *pl.binding.reduceFillEvidence
	fresh, err := s.ensureReduceFillCoherence(ctx, []reduceHeldPosition{{pl.payload.Draft.Contract, pl.binding.riskPosition.Before}}, pl.p.TimeoutMs)
	if err != nil {
		return err
	}
	if err := s.earlierTriesUnsent(fresh, s.brokerWrites.reduceTries); err != nil {
		return err
	}
	// The fill check drained every report up to fresh into the watch.
	same := before
	same.generation = fresh.generation
	if same != fresh || !reports.OnlyAnswers(pl.link.Stops, fresh.generation-before.generation) {
		return s.fillFrontierError(before, fmt.Errorf("%w: the broker reported a fill or another order while Canary's own stop was changed for this sale; preview again", ErrTradingDisabled))
	}
	pl.binding.reduceFillEvidence = &fresh
	return nil
}

// placeReserveLinkAndStage reserves a broker order ID and attempt ID, links or
// shrinks any overlapping protective stop via OCA, and atomically consumes the
// preview token while staging the pre-transmit journal events.
func (s *Server) placeReserveLinkAndStage(ctx context.Context, pl *orderPlaceRun) error {
	if _, retired := s.brokerWrites.reduceRechecked[pl.payload.TokenID]; retired {
		return fmt.Errorf("%w: its leg was checked again on a fresh preview", orderbook.ErrOrderPreviewTokenAlreadyUsed)
	}
	// A sale beside Canary's own stop on the contract is linked to it, or
	// the stop is shrunk first (protective_oca.go); the membership is
	// stamped on the order sent and journaled, never on the signed draft.
	// The order ID and the attempt ID come first: either can fail, and a
	// stop changed for a sale that then cannot be sent protects nothing.
	var err error
	pl.reservedOrderID, err = s.reserveBoundBrokerOrderID(ctx, pl.binding)
	if err != nil {
		return err
	}
	pl.attemptID, err = stateio.RandomTokenID()
	if err != nil {
		return fmt.Errorf("prepare broker place attempt: %w", err)
	}
	reports := &orderbook.ReportWatch{}
	s.orders.stopChangeReports.Store(reports)
	defer s.orders.stopChangeReports.Store(nil)
	reduces := pl.binding.reduceFillEvidence != nil && pl.payload.Draft.Source == orderbook.SourceReduction
	if reduces && !s.reduceFillBindingCurrent(*pl.binding.reduceFillEvidence) {
		// The sale is refused at the wire already: no stop is changed for it.
		return s.fillFrontierError(*pl.binding.reduceFillEvidence, fmt.Errorf("%w: broker fills or session changed before the reduction was sent; preview again", ErrTradingDisabled))
	}
	pl.link, err = s.protectiveOCABeforePlace(ctx, pl.status, pl.binding.riskPosition.Before, pl.payload.Draft, pl.payload.TokenID)
	if err != nil {
		return err
	}
	if reduces && len(pl.link.Changed) > 0 {
		if err := s.placeAfterStopChange(ctx, pl, reports); err != nil {
			return s.protectiveOCAStranded(pl.status, pl.link, pl.payload.Draft, err)
		}
	}
	pl.draft = pl.payload.Draft
	pl.draft.OCAGroup, pl.draft.OCAType = pl.link.Group, pl.link.Type
	now := s.orderNow()
	confirm := previewTokenConfirmedEvent(pl.payload, pl.reservedOrderID, now, fmt.Sprintf("preview token confirmed for %s broker transmit", pl.auth.Route))
	confirm.AddWarningsAccepted = pl.p.AcceptAddWarnings && pl.draft.Add != nil && len(pl.draft.Add.Plan.Warnings) > 0
	attempt := orderJournalEventForDraft(pl.draft, orderbook.OrderJournalEventSendAttempted, pl.status, pl.payload.TokenID, pl.reservedOrderID, now)
	attachOrderFeeBound(&attempt, pl.payload.WhatIf)
	attempt.Quote = fillquotes.QuoteAtEvent(pl.payload.Quote, now)
	attempt.AttemptID = pl.attemptID
	attempt.ActionKind = corestore.ActionPlace
	attempt.SendState = orderbook.OrderSendStateSendAttempted
	attempt.Origin = normalizedWriteOrigin(pl.p.Origin)
	attempt.Message = fmt.Sprintf("%s broker placeOrder transmit attempted", pl.auth.Route)
	if err := s.requireBrokerWriteTransactionCurrent(pl.binding); err != nil {
		return s.protectiveOCAStranded(pl.status, pl.link, pl.draft, err)
	}
	if pl.beforeStage != nil {
		if err := pl.beforeStage(); err != nil {
			return s.protectiveOCAStranded(pl.status, pl.link, pl.draft, fmt.Errorf("%w: %w", ErrTradingDisabled, err))
		}
	}
	if err := s.orders.orderJournal.StagePreTransmit(pl.payload.TokenID, pl.payload.AuthorityEpoch, pl.payload.SignerGeneration, pl.reservedOrderID, corestore.ActionPlace, orderbook.CoreOrderOrigin(pl.p.Origin), []orderbook.OrderJournalEvent{confirm, attempt}); err != nil {
		return s.protectiveOCAStranded(pl.status, pl.link, pl.draft, fmt.Errorf("%w: %w", ErrTradingDisabled, err))
	}
	s.rememberStrategyLineage(pl.draft.StrategyGroup)
	return nil
}

// placeTransmitAndRecord transmits the order under brokerWireGuard, records
// completion or error in the order journal, and returns the placement receipt.
func (s *Server) placeTransmitAndRecord(ctx context.Context, pl *orderPlaceRun) (*rpc.OrderPlaceResult, error) {
	contract := previewIBKRStrategyContract(pl.draft)
	order := previewIBKROrder(pl.draft)
	order.OrderID = pl.reservedOrderID
	order.ClientID = pl.status.ClientID
	order.Account = pl.status.Account
	if err := s.submitBoundConfiguredOrder(ctx, pl.binding, pl.status, contract, order); err != nil {
		if journalErr := s.appendOrderSendError(pl.draft, pl.status, pl.payload.TokenID, pl.reservedOrderID, pl.attemptID, corestore.ActionPlace, err); journalErr != nil {
			err = errors.Join(err, journalErr)
		}
		return nil, &orderTransmitError{err: s.protectiveOCAStranded(pl.status, pl.link, pl.draft, fmt.Errorf("%s order transmit: %w", pl.auth.Route, err))}
	}
	if err := s.appendOrderSendCompleted(pl.draft, pl.status, pl.payload.TokenID, pl.reservedOrderID, pl.attemptID, corestore.ActionPlace); err != nil {
		return nil, &orderTransmitError{err: fmt.Errorf("%s order transmit outcome: %w", pl.auth.Route, ibkrlib.WithSendDisposition(err, ibkrlib.SendDispositionMayHaveWritten))}
	}
	return &rpc.OrderPlaceResult{
		Accepted:        true,
		Mode:            pl.status.Mode,
		Account:         pl.status.Account,
		Endpoint:        pl.status.Endpoint,
		ClientID:        pl.status.ClientID,
		OrderRef:        pl.draft.OrderRef,
		PreviewTokenID:  pl.payload.TokenID,
		ReservedOrderID: pl.reservedOrderID,
		Draft:           pl.payload.Draft,
		OCAGroup:        pl.link.Group,
		OCAType:         pl.link.Type,
		LifecycleStatus: rpc.OrderLifecyclePendingSubmit,
		SendState:       orderbook.OrderSendStateSendAttempted,
		Message:         fmt.Sprintf("%s broker placeOrder transmit attempted; waiting for broker lifecycle callback", pl.auth.Route),
		AsOf:            s.orderNow(),
	}, nil
}

// modifyAuthorizeAndLoadTarget authorizes the write transaction, pins the
// target order's journal sequence before re-reading its authoritative open
// view, and validates modify eligibility and own-order broker reporting.
func (s *Server) modifyAuthorizeAndLoadTarget(md *orderModifyRun) error {
	md.auth, md.binding, md.bindingErr = s.authorizeBrokerWriteTransaction(md.p.Origin, false)
	if !md.auth.Allowed {
		return fmt.Errorf("%w: %s", ErrTradingDisabled, firstTradingBlockerMessage(md.auth.Blockers))
	}
	md.status = md.auth.Status
	view, err := s.openOrderViewForWrite(md.p.ID, md.status)
	if err != nil {
		return err
	}
	// Capture the sequence before the authoritative target read. A fill or
	// any other order event after this point invalidates staging, including
	// callbacks arriving while risk authority is being captured.
	md.expectedOrderEventSeq, err = s.orders.orderJournal.LatestOrderEventSeq(orderbook.OrderJournalEventFromView(view, orderbook.OrderJournalEventModifyRequested, s.orderNow()))
	if err != nil {
		return fmt.Errorf("%w: read modify order authority: %v", ErrTradingDisabled, err)
	}
	md.view, err = s.openOrderViewForWrite(md.p.ID, md.status)
	if err != nil {
		return err
	}
	if md.view.ReservedOrderID <= 0 {
		return errBadRequest("order modify requires a broker order ID")
	}
	if md.view.ConID <= 0 {
		return errBadRequest("order modify requires an exact positive contract identity")
	}
	if !md.view.ModifyEligible {
		return errBadRequest("order is not modify-eligible")
	}
	return validateReportedOwnOrder(s.brokerOrderReportsFor(md.binding), md.view, true)
}

// modifyVerifyPreviewAndGrants verifies the modify preview token against the
// open order view and enforces session hours, uncovered-short protection,
// trail redemption guard, allowed-field rules, protective-stop shrink grants,
// and automatic step grants.
func (s *Server) modifyVerifyPreviewAndGrants(ctx context.Context, md *orderModifyRun) error {
	var err error
	md.payload, err = s.verifyPreviewTokenForModify(md.p.PreviewToken, md.view)
	if err != nil {
		return err
	}
	if err := s.outsideHoursRefusal(modifyContractForView(md.view, md.payload.Draft.Contract), md.payload.Draft.OrderType, md.view.OutsideRTH, s.orderNow()); err != nil {
		return err
	}
	if err := s.uncoveredShortRefusal(ctx, md.status, md.payload.Draft, md.payload.Position, md.payload.HandPlaced, replaceTargetFromView(md.view)); err != nil {
		return err
	}
	if md.payload.Draft.Trail != nil && (md.view.Trail == nil || md.payload.Draft.Trail.InitialStopPrice != md.view.Trail.InitialStopPrice) {
		if msg := s.trailRedemptionGuard(ctx, md.payload.Draft); msg != "" {
			return fmt.Errorf("%w: %s", ErrTradingDisabled, msg)
		}
	}
	if err := s.validateModifyDraft(md.view, md.payload.Draft); err != nil {
		return err
	}
	if err := s.protectiveStopGuardGrantCovers(md.p.Origin, protectiveStopGuardShrink, md.view, md.payload.Draft.Quantity); err != nil {
		return err
	}
	return s.automaticStepGrantCovers(md.p.Origin, md.view, md.payload.Draft)
}

// modifyBindRiskAndWireOrder derives the replacement draft (preserving order
// identity, OutsideRTH, and OCA membership), binds current risk authority,
// verifies close-protective quantity backing, and builds the IBKR wire order.
func (s *Server) modifyBindRiskAndWireOrder(ctx context.Context, md *orderModifyRun) error {
	md.now = s.orderNow()
	var err error
	md.attemptID, err = stateio.RandomTokenID()
	if err != nil {
		return fmt.Errorf("prepare broker modify attempt: %w", err)
	}
	md.modifiedDraft = md.payload.Draft
	md.modifiedDraft.OrderRef = md.view.OrderRef
	md.modifiedDraft.Contract = modifyContractForView(md.view, md.modifiedDraft.Contract)
	md.modifiedDraft.OutsideRTH = md.view.OutsideRTH
	// A modify never changes the order's one-cancels-all membership.
	md.modifiedDraft.OCAGroup, md.modifiedDraft.OCAType = md.view.OCAGroup, md.view.OCAType
	if md.bindingErr != nil {
		return md.bindingErr
	}
	if err := s.bindPreviewOrderRiskAuthority(ctx, &md.binding, md.status, md.payload, md.modifiedDraft); err != nil {
		return err
	}
	// A close-protective modify must remain exactly backed by the same current
	// position authority that is carried to the first-byte guard.
	if orderViewIsCloseProtective(md.view) {
		if err := s.validateProtectiveModifyQuantity(md.view, md.modifiedDraft, md.binding.riskPosition.Before); err != nil {
			return err
		}
	}
	md.contract = previewIBKRStrategyContract(md.modifiedDraft)
	md.order, err = modifyPreviewWhatIfOrder(md.view, md.modifiedDraft, md.status)
	if err != nil {
		return err
	}
	if md.modifiedDraft.EntryLink != nil {
		md.order, err = attachedStockStopModifyOrder(md.view, md.modifiedDraft, md.status)
		if err != nil {
			return err
		}
	}
	return nil
}

// modifyStagePreTransmit runs the caller's durable beforeStage hook once all
// admission checks pass, atomically stages the modify events against
// expectedOrderEventSeq, and pins the staged sequence onto the wire binding.
func (s *Server) modifyStagePreTransmit(md *orderModifyRun) error {
	// The modify's journal events are keyed to the order's own route, the
	// socket it was placed through, so the order keeps one journal row
	// whichever socket the daemon manages it through now.
	md.journalStatus = orderJournalStatusFor(md.view, md.status)
	confirm := previewTokenConfirmedEvent(md.payload, md.view.ReservedOrderID, md.now, fmt.Sprintf("preview token confirmed for %s broker modify", md.auth.Route))
	confirm.OrderRef = md.view.OrderRef
	confirm.Endpoint = md.view.Endpoint
	modify := orderJournalEventForDraft(md.modifiedDraft, orderbook.OrderJournalEventModifyRequested, md.journalStatus, md.payload.TokenID, md.view.ReservedOrderID, md.now)
	modify.Quantity = float64(md.order.TotalQty)
	attachOrderFeeBound(&modify, md.payload.WhatIf)
	modify.AttemptID = md.attemptID
	modify.ActionKind = corestore.ActionModify
	modify.SendState = orderbook.OrderSendStateSendAttempted
	modify.Origin = normalizedWriteOrigin(md.p.Origin)
	modify.Message = fmt.Sprintf("%s broker modify attempted", md.auth.Route)
	if err := s.requireBrokerWriteTransactionCurrent(md.binding); err != nil {
		return err
	}
	if md.beforeStage != nil {
		if err := md.beforeStage(); err != nil {
			return fmt.Errorf("%w: %w", ErrTradingDisabled, err)
		}
	}
	stagedOrderEventSeq, err := s.orders.orderJournal.StageModifyPreTransmit(md.payload.TokenID, md.payload.AuthorityEpoch, md.payload.SignerGeneration, md.view.ReservedOrderID, orderbook.CoreOrderOrigin(md.p.Origin), md.expectedOrderEventSeq, []orderbook.OrderJournalEvent{confirm, modify})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrTradingDisabled, err)
	}
	md.binding.orderID = md.view.ReservedOrderID
	md.binding.orderEventSeq = stagedOrderEventSeq
	md.binding.orderEndpoint = md.view.Endpoint
	return nil
}

// modifyTransmitAndRecord transmits the replacement order under
// brokerWireGuard, records completion or error in the order journal, and
// returns the modification receipt.
func (s *Server) modifyTransmitAndRecord(ctx context.Context, md *orderModifyRun) (*rpc.OrderModifyResult, error) {
	wireDraft := md.modifiedDraft
	wireDraft.Quantity = md.order.TotalQty
	md.order.OrderID = md.view.ReservedOrderID
	md.order.ClientID = md.status.ClientID
	md.order.Account = md.status.Account
	md.order.Changes = orderChangeIdentity(md.view)
	if err := s.submitBoundConfiguredOrder(ctx, md.binding, md.status, md.contract, md.order); err != nil {
		if journalErr := s.appendOrderSendError(wireDraft, md.journalStatus, md.payload.TokenID, md.view.ReservedOrderID, md.attemptID, corestore.ActionModify, err); journalErr != nil {
			err = errors.Join(err, journalErr)
		}
		return nil, fmt.Errorf("%s order modify: %w", md.auth.Route, err)
	}
	if err := s.appendOrderSendCompleted(wireDraft, md.journalStatus, md.payload.TokenID, md.view.ReservedOrderID, md.attemptID, corestore.ActionModify); err != nil {
		return nil, fmt.Errorf("%s order modify outcome: %w", md.auth.Route, ibkrlib.WithSendDisposition(err, ibkrlib.SendDispositionMayHaveWritten))
	}
	return &rpc.OrderModifyResult{
		Accepted:        true,
		Mode:            md.status.Mode,
		Account:         md.status.Account,
		Endpoint:        md.status.Endpoint,
		ClientID:        md.status.ClientID,
		OrderRef:        md.view.OrderRef,
		PreviewTokenID:  md.payload.TokenID,
		ReservedOrderID: md.view.ReservedOrderID,
		Draft:           md.modifiedDraft,
		LifecycleStatus: rpc.OrderLifecycleSubmitted,
		SendState:       orderbook.OrderSendStateSendAttempted,
		Message:         fmt.Sprintf("%s broker modify attempted; waiting for broker lifecycle callback", md.auth.Route),
		AsOf:            s.orderNow(),
	}, nil
}
