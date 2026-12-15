// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v3/internal/config"
	"github.com/osauer/canary/v3/internal/discover"
	"github.com/osauer/canary/v3/internal/rpc"
	"github.com/osauer/canary/v3/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v3/pkg/ibkr"
)

// Order staging: Canary writes one reviewed order to TWS without the transmit
// flag, where it waits as an untransmitted line until a person transmits or
// deletes it. Nothing reaches the market from Canary. It is served by every
// build (owner instruction 2026-12-15 08:24 CET; in the standard build, on
// from the start, 09:39 CET).
//
// What bounds it: the stage-only sender cannot write a transmitting frame
// (pkg/ibkr/stage_order.go); a staging review mints a token of its own scope
// that no placing path accepts; the review runs every check an order preview
// runs (pins, order limits, mandate, broker WhatIf); the freeze refuses it;
// and risk-policy.toml [order_limits] caps how many orders may wait and how
// many may be staged within 24 hours.

const orderStagingRefusedCode = "order_staging_refused"

// stagedOrderRefreshWait bounds the open-order read a staging status makes.
const stagedOrderRefreshWait = 3 * time.Second

// errOrderStagingOff is the refusal while staging is switched off.
var errOrderStagingOff = fmt.Errorf("%w: order staging is switched off; turn it on with `canary staging on` or the canary_staging tool", ErrTradingDisabled)

// stagingConfig overlays the staging gate on the configuration. Where
// config.toml enables trading, its mode and pins stand and nothing changes.
// Where it does not, the account staging is tied to supplies the pin, the
// mode follows the kind of that account, and the client ID in use is the
// pinned one. The overlay is read only on the staging gate.
func (s *Server) stagingConfig(cfg config.Resolved) config.Resolved {
	if s == nil || s.opend != nil || cfg.Trading.WithDefaults().Mode != config.TradingModeDisabled {
		return cfg
	}
	account := strings.TrimSpace(cfg.Gateway.Account)
	if account == "" {
		account = strings.TrimSpace(s.orderStaging.snapshot().PinAccount)
	}
	if !brokerScopeAccountConcrete(account) {
		return cfg
	}
	switch accountModeForStatus(0, account) {
	case rpc.AccountModePaper:
		cfg.Trading.Mode = config.TradingModePaper
	case rpc.AccountModeLive:
		cfg.Trading.Mode = config.TradingModeLive
	default:
		return cfg
	}
	cfg.Gateway.Account = account
	if cfg.Gateway.ClientID == nil {
		cfg.Gateway.ClientID = new(cfg.Gateway.ClientIDOrDefault())
	}
	return cfg
}

// stagingGatewayRefusal refuses staging where no person could transmit the
// order: OpenD, and IB Gateway, which has no order window.
func (s *Server) stagingGatewayRefusal(ep discover.Endpoint) error {
	if s != nil && s.opend != nil {
		return fmt.Errorf("%w: Canary does not send orders through OpenD", ErrTradingDisabled)
	}
	port := ep.Port
	if port == 0 && s != nil && s.cfg != nil && s.cfg.Gateway.Port != nil {
		port = *s.cfg.Gateway.Port
	}
	if port == 4001 || port == 4002 {
		return fmt.Errorf("%w: Canary is connected to IB Gateway, which has no order window to transmit a staged order from; staging needs TWS", ErrTradingDisabled)
	}
	return nil
}

// stagingStatusForReview returns the trading status a staging review runs on.
// The first review on a configuration that does not enable trading ties
// staging to the account of the connected broker session.
func (s *Server) stagingStatusForReview(ctx context.Context, ep discover.Endpoint, origin string) (rpc.TradingStatus, error) {
	if s == nil || s.orderStaging == nil {
		return rpc.TradingStatus{}, fmt.Errorf("%w: order staging is unavailable", ErrTradingDisabled)
	}
	if s.orderStaging.snapshot().Disabled {
		return rpc.TradingStatus{}, errOrderStagingOff
	}
	if err := s.stagingGatewayRefusal(ep); err != nil {
		return rpc.TradingStatus{}, err
	}
	status := s.stagingTradingStatus(ep)
	if status.Mode != config.TradingModeDisabled {
		return status, nil
	}
	if err := s.pinStagingAccount(ctx, origin, false); err != nil {
		return rpc.TradingStatus{}, err
	}
	return s.stagingTradingStatus(ep), nil
}

// pinStagingAccount ties staging to the connected session's account. It
// keeps an existing tie unless repin is set, which only turning staging on
// does.
func (s *Server) pinStagingAccount(ctx context.Context, origin string, repin bool) error {
	account := strings.TrimSpace(s.connectedGatewayAccount())
	if !brokerScopeAccountConcrete(account) {
		return fmt.Errorf("%w: staging is not tied to an account yet and TWS has not named one; connect TWS and try again", ErrTradingDisabled)
	}
	now := s.orderNow()
	_, err := s.orderStaging.update(ctx, func(d *orderStagingData) error {
		if d.PinAccount != "" && !repin {
			return nil
		}
		if strings.EqualFold(d.PinAccount, account) {
			return nil
		}
		d.PinAccount, d.PinnedAt, d.PinnedBy = account, now, normalizedWriteOrigin(origin)
		return nil
	})
	if err != nil {
		return fmt.Errorf("%w: record the staging account: %v", ErrTradingDisabled, err)
	}
	return nil
}

// validateStageOrderRequest refuses, before any broker work, a request for a
// shape staging does not support.
func validateStageOrderRequest(p rpc.OrderPreviewParams) error {
	switch {
	case p.LimitPrice == nil || *p.LimitPrice <= 0:
		return errBadRequest("a staged order needs a limit price")
	case p.OrderType != "" && !strings.EqualFold(strings.TrimSpace(p.OrderType), rpc.OrderTypeLMT):
		return errBadRequest("only limit orders can be staged")
	case p.TIF != "" && !strings.EqualFold(strings.TrimSpace(p.TIF), "DAY"):
		return errBadRequest("only day orders can be staged")
	case p.OutsideRTH:
		return errBadRequest("a staged order works in regular hours only")
	case p.Trail != nil || p.AttachedStop != nil || p.BondOrder != nil || strings.TrimSpace(p.AdaptivePriority) != "":
		return errBadRequest("only a plain stock or ETF limit order can be staged")
	}
	return nil
}

// validateStageOrderDraft is the same rule on the reviewed draft, the one the
// token signs: a stock or ETF, at a limit, for the day, standing alone.
func validateStageOrderDraft(draft rpc.OrderDraft) error {
	plain := strings.EqualFold(draft.Contract.SecType, "STK") &&
		strings.EqualFold(draft.OrderType, rpc.OrderTypeLMT) && draft.LimitPrice > 0 &&
		strings.EqualFold(draft.TIF, "DAY") && !draft.OutsideRTH && draft.Quantity > 0 &&
		draft.Trail == nil && draft.AttachedStop == nil && draft.EntryLink == nil && draft.StrategyGroup == nil &&
		draft.Bond == nil && draft.FX == nil && draft.AdaptivePriority == "" && draft.OCAGroup == "" && draft.OCAType == 0
	if !plain {
		return errBadRequest("only a plain stock or ETF limit day order can be staged; place any other order yourself in TWS")
	}
	return nil
}

func (s *Server) handleOrderStage(ctx context.Context, req *rpc.Request) (*rpc.OrderStageResult, error) {
	var p rpc.OrderStageParams
	if err := decodeFor(api.OrderStage, req.Params, &p); err != nil {
		return nil, err
	}
	s.brokerWriteMu.Lock()
	defer s.brokerWriteMu.Unlock()
	return s.stageOrder(ctx, p)
}

// stageOrder writes the order a staging review signed to TWS, untransmitted.
// The caller holds brokerWriteMu.
func (s *Server) stageOrder(ctx context.Context, p rpc.OrderStageParams) (*rpc.OrderStageResult, error) {
	if s == nil || s.orderStaging == nil {
		return nil, fmt.Errorf("%w: order staging is unavailable", ErrTradingDisabled)
	}
	if s.orderStaging.snapshot().Disabled {
		return nil, errOrderStagingOff
	}
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	if err := s.stagingGatewayRefusal(ep); err != nil {
		return nil, err
	}
	auth, binding, bindingErr := s.authorizeBrokerStageTransaction(p.Origin)
	if !auth.Allowed {
		return nil, tradingBlockersError(auth.Blockers)
	}
	status := auth.Status
	payload, err := s.verifyPreviewTokenForStage(p.PreviewToken)
	if err != nil {
		return nil, err
	}
	draft := payload.Draft
	if err := validateStageOrderDraft(draft); err != nil {
		return nil, err
	}
	if err := s.outsideHoursRefusal(draft.Contract, draft.OrderType, draft.OutsideRTH, s.orderNow()); err != nil {
		return nil, err
	}
	if err := s.uncoveredShortRefusal(ctx, status, draft, payload.Position, payload.HandPlaced, orderPreviewReplaceTarget{}); err != nil {
		return nil, err
	}
	if draft.Add != nil && len(draft.Add.Plan.Warnings) > 0 {
		// A placed Add needs its warnings acknowledged by the person; a
		// staged one has nobody to ask before it is written.
		return nil, fmt.Errorf("%w: this buy adds to a position and its review carries warnings; place it yourself in TWS", ErrTradingDisabled)
	}
	if bindingErr != nil {
		return nil, bindingErr
	}
	if err := s.bindPreviewOrderRiskAuthority(ctx, &binding, status, payload, draft); err != nil {
		return nil, err
	}
	maxWaiting, maxPerDay, err := s.stagedOrderCaps()
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrTradingDisabled, err)
	}

	now := s.orderNow()
	record := rpc.StagedOrder{
		OrderRef: draft.OrderRef, ClientID: status.ClientID, Account: status.Account, Mode: status.Mode, Endpoint: status.Endpoint,
		Action: draft.Action, Quantity: draft.Quantity, Symbol: draft.Contract.Symbol, Currency: draft.Contract.Currency,
		LimitPrice: draft.LimitPrice, TIF: draft.TIF, Origin: normalizedWriteOrigin(p.Origin), StagedAt: now, State: rpc.StagedOrderWaiting,
	}
	if strings.TrimSpace(record.OrderRef) == "" {
		return nil, fmt.Errorf("%w: the reviewed order carries no reference", ErrTradingDisabled)
	}
	// The record is written before the frame: the caps are judged and the
	// slot taken in one stored step, a review can be staged once, and an
	// order that may have reached TWS is never without a record.
	if _, err := s.orderStaging.update(ctx, func(d *orderStagingData) error {
		if d.Disabled {
			return errOrderStagingOff
		}
		for _, o := range d.Orders {
			if o.OrderRef == record.OrderRef {
				return fmt.Errorf("%w: this review was already staged; review the order again to stage another", ErrTradingDisabled)
			}
		}
		waiting, today := d.counts(now)
		if waiting >= maxWaiting {
			return fmt.Errorf("%w: %d staged orders already wait in TWS, the most risk-policy.toml allows (order_limits.max_staged_waiting); transmit or delete them in TWS first. A deleted one stops counting 24 hours after it was staged", ErrTradingDisabled, waiting)
		}
		if today >= maxPerDay {
			return fmt.Errorf("%w: %d orders were staged in the last 24 hours, the most risk-policy.toml allows (order_limits.max_staged_per_day)", ErrTradingDisabled, today)
		}
		d.Orders = append(d.Orders, record)
		return nil
	}); err != nil {
		return nil, err
	}
	forget := func() {
		if _, err := s.orderStaging.update(context.Background(), func(d *orderStagingData) error {
			kept := d.Orders[:0]
			for _, o := range d.Orders {
				if o.OrderRef != record.OrderRef {
					kept = append(kept, o)
				}
			}
			d.Orders = kept
			return nil
		}); err != nil {
			s.warnf("staged order %s: remove unsent record: %v", record.OrderRef, err)
		}
	}

	if err := s.requireBrokerWriteTransactionCurrent(binding); err != nil {
		forget()
		return nil, err
	}
	contract := previewIBKRStrategyContract(draft)
	order := previewIBKROrderForStatus(draft, status)
	if err := s.sendBoundStagedOrder(ctx, binding, status, contract, order); err != nil {
		if ibkrlib.SendDispositionOf(err) == ibkrlib.SendDispositionDefinitelyUnsent {
			forget()
			return nil, fmt.Errorf("the order was not staged: %w", err)
		}
		// The frame may have reached TWS. The record stays, so the order
		// counts against the caps and the person is told to look.
		return nil, &orderTransmitError{err: fmt.Errorf("the order may have reached TWS; look for an untransmitted %s %s line there before staging it again: %w", record.Action, record.Symbol, err)}
	}
	record.OrderID = order.OrderID
	if order.ClientID != 0 {
		record.ClientID = order.ClientID
	}
	data, err := s.orderStaging.update(ctx, func(d *orderStagingData) error {
		for i, o := range d.Orders {
			if o.OrderRef == record.OrderRef {
				d.Orders[i].OrderID, d.Orders[i].ClientID = record.OrderID, record.ClientID
			}
		}
		return nil
	})
	if err != nil {
		s.warnf("staged order %s: record broker order ID %d: %v", record.OrderRef, record.OrderID, err)
		data = s.orderStaging.snapshot()
	}
	waiting, today := data.counts(now)
	s.infof("order staged untransmitted in TWS: %s %d %s limit %g, order %d, origin %s", record.Action, record.Quantity, record.Symbol, record.LimitPrice, record.OrderID, record.Origin)
	return &rpc.OrderStageResult{
		Staged: true, Order: record, Waiting: waiting, Today: today, AsOf: now,
		Where: fmt.Sprintf("The order waits in TWS as an untransmitted %s %s line on account %s. Nothing is sent to the market until you press Transmit on that line in TWS; delete the line there to drop it. Canary cannot see or withdraw it while it waits.", record.Action, record.Symbol, record.Account),
	}, nil
}

// stagedOrderCaps reads the staging caps from the risk policy in force.
func (s *Server) stagedOrderCaps() (waiting, perDay int, err error) {
	mgr := s.riskPolicies.snapshot()
	if mgr.policy == nil {
		return 0, 0, errors.New("no risk policy is loaded, so no order can be staged (canary policy ensure)")
	}
	return mgr.policy.OrderLimits.StagedOrderCaps()
}

// sendBoundStagedOrder is the staging counterpart of
// submitBoundConfiguredOrder: the same publication check, authorization
// re-read and wire guard, ending in the stage-only sender.
func (s *Server) sendBoundStagedOrder(ctx context.Context, binding brokerWriteTransactionBinding, status rpc.TradingStatus, contract *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
	unsent := func(err error) error {
		return ibkrlib.WithSendDisposition(err, ibkrlib.SendDispositionDefinitelyUnsent)
	}
	if err := ctx.Err(); err != nil {
		return unsent(err)
	}
	entered := false
	err := s.withBoundBrokerWriteTransaction(binding, func() error {
		entered = true
		if err := ctx.Err(); err != nil {
			return unsent(err)
		}
		auth := s.brokerStageAuthorization(status)
		if !auth.Allowed {
			return unsent(tradingBlockersError(auth.Blockers))
		}
		if s.orderStaging.snapshot().Disabled {
			return unsent(errOrderStagingOff)
		}
		wireGuard, releaseWireGuard := s.brokerWireGuard(binding, status, false)
		defer releaseWireGuard()
		if s.orderStageBroker != nil {
			if err := wireGuard(); err != nil {
				return unsent(err)
			}
			return s.orderStageBroker(ctx, contract, order)
		}
		if binding.connector == nil {
			return unsent(brokerWriteTransactionDriftError())
		}
		return binding.connector.StageOrderForSessionGuarded(ctx, binding.session, contract, order, wireGuard)
	})
	if err != nil && !entered {
		return unsent(err)
	}
	return err
}

func (s *Server) handleStagingStatus(ctx context.Context, _ *rpc.Request) (*rpc.StagingStatus, error) {
	s.refreshStagedOrders(ctx)
	return s.stagingStatusView(), nil
}

// refreshStagedOrders asks the broker for its open orders when a staged
// order may have been transmitted since Canary last heard of it. The answer
// reaches the staging record through the order callbacks. It is a read; a
// failure leaves the record as it was.
func (s *Server) refreshStagedOrders(ctx context.Context) {
	if s == nil || s.orderStaging == nil {
		return
	}
	now, live := s.orderNow(), false
	for _, o := range s.orderStaging.snapshot().Orders {
		if (o.State == rpc.StagedOrderWaiting || o.State == rpc.StagedOrderTransmitted) && now.Sub(o.StagedAt) < orderStagingWindow {
			live = true
			break
		}
	}
	if !live {
		return
	}
	s.mu.Lock()
	connector := s.connector
	s.mu.Unlock()
	readCtx, cancel := context.WithTimeout(ctx, stagedOrderRefreshWait)
	defer cancel()
	if _, err := s.snapshotOpenOrdersFrom(readCtx, connector); err != nil {
		s.debugf("staged orders: open-order read: %v", err)
	}
}

func (s *Server) handleStagingSet(ctx context.Context, req *rpc.Request) (*rpc.StagingStatus, error) {
	var p rpc.StagingSetParams
	if err := decodeFor(api.StagingSet, req.Params, &p); err != nil {
		return nil, err
	}
	return s.setStaging(ctx, p)
}

// setStaging turns staging on or off and records who did.
func (s *Server) setStaging(ctx context.Context, p rpc.StagingSetParams) (*rpc.StagingStatus, error) {
	if s == nil || s.orderStaging == nil {
		return nil, fmt.Errorf("%w: order staging is unavailable", ErrTradingDisabled)
	}
	now := s.orderNow()
	origin := normalizedWriteOrigin(p.Origin)
	if _, err := s.orderStaging.update(ctx, func(d *orderStagingData) error {
		if d.Disabled == !p.Enabled {
			return nil
		}
		d.Disabled, d.SwitchedAt, d.SwitchedBy = !p.Enabled, now, origin
		return nil
	}); err != nil {
		return nil, fmt.Errorf("record the staging switch: %w", err)
	}
	s.infof("order staging switched %s by %s", map[bool]string{true: "on", false: "off"}[p.Enabled], origin)
	if p.Enabled && (s.cfg == nil || s.cfg.Trading.WithDefaults().Mode == config.TradingModeDisabled) && (s.cfg == nil || strings.TrimSpace(s.cfg.Gateway.Account) == "") {
		// Turning staging on ties it to the account TWS is logged into now.
		// Without a session the tie waits for the first staged order.
		if err := s.pinStagingAccount(ctx, p.Origin, true); err != nil {
			s.debugf("order staging: account not tied at switch-on: %v", err)
		}
	}
	return s.stagingStatusView(), nil
}

// stagingStatusView is the staging switch, what it is tied to, the caps in
// force and the staged orders, with the one reason no order can be staged now.
func (s *Server) stagingStatusView() *rpc.StagingStatus {
	now := s.orderNow()
	out := &rpc.StagingStatus{AsOf: now}
	if s == nil || s.orderStaging == nil {
		out.Refusal = "order staging is unavailable"
		return out
	}
	data := s.orderStaging.snapshot()
	out.Enabled = !data.Disabled
	out.Waiting, out.Today = data.counts(now)
	out.Orders = data.Orders
	out.Frozen = s.tradingFrozen()
	if w, d, err := s.stagedOrderCaps(); err == nil {
		out.MaxWaiting, out.MaxPerDay = w, d
	}
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	status := s.stagingTradingStatus(ep)
	if status.Mode != config.TradingModeDisabled {
		out.Account, out.Mode = status.Account, status.Mode
		out.AccountFrom = "config"
		if s.cfg == nil || strings.TrimSpace(s.cfg.Gateway.Account) == "" {
			out.AccountFrom = "staging"
		}
	}
	switch {
	case data.Disabled:
		out.Refusal = "order staging is switched off"
	case s.stagingGatewayRefusal(ep) != nil:
		out.Refusal = strings.TrimPrefix(s.stagingGatewayRefusal(ep).Error(), ErrTradingDisabled.Error()+": ")
	case status.Mode == config.TradingModeDisabled:
		// Not a refusal: the first staged order ties staging to the account.
	default:
		if auth := s.brokerStageAuthorization(status); !auth.Allowed {
			out.Refusal = firstTradingBlockerMessage(auth.Blockers)
		} else if _, _, err := s.stagedOrderCaps(); err != nil {
			out.Refusal = err.Error()
		}
	}
	return out
}
