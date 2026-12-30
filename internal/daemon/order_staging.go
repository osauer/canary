// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/optionroll"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/discover"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Order staging: Canary writes one reviewed order to TWS without the transmit
// flag, where it waits as an untransmitted line until a person transmits or
// deletes it. Nothing reaches the market from Canary. It is served by every
// build, and in the standard build it is on from the start.
//
// What bounds it: the stage-only sender cannot write a transmitting frame
// (pkg/ibkr/stage_order.go); a staging review mints a token of its own scope
// that no placing path accepts; the review runs every check an order preview
// runs (pins, order limits, mandate, broker WhatIf); the freeze refuses it;
// and risk-policy.toml [order_limits] caps how many orders may wait and how
// many may be staged within 24 hours.

const orderStagingRefusedCode = rpc.CodeOrderStagingRefused

// errStagingRefused marks every refusal to stage: the caller reads "not
// staged" and the reason, under the code order_staging_refused.
var errStagingRefused = errors.New("not staged")

// stagedOrderRefreshWait bounds the open-order read a staging status makes.
const stagedOrderRefreshWait = 3 * time.Second

// errOrderStagingOff is the refusal while staging is switched off.
var errOrderStagingOff = fmt.Errorf("%w: order staging is switched off; turn it on with `canary staging on` or the canary_staging tool", errStagingRefused)

// stagingConfig overlays the staging gate on the configuration. Where
// config.toml enables trading, its mode and pins stand and nothing changes.
// Where it does not, the account staging is tied to supplies the pin, the
// mode follows the kind of that account, and the client ID in use is the
// pinned one. The overlay is read only on the staging gate.
func (s *Server) stagingConfig(cfg config.Resolved) config.Resolved {
	if s == nil || s.opendBroker.opend != nil || cfg.Trading.WithDefaults().Mode != config.TradingModeDisabled {
		return cfg
	}
	account := strings.TrimSpace(cfg.Gateway.Account)
	if account == "" {
		account = strings.TrimSpace(s.orders.orderStaging.snapshot().PinAccount)
	}
	if account == "" {
		// Not tied yet: a review reads the account TWS is logged into. The
		// tie is recorded when the first order is staged, never by a review.
		account = strings.TrimSpace(s.connectedGatewayAccount())
	}
	if !stateio.BrokerScopeAccountConcrete(account) {
		return cfg
	}
	switch stateio.AccountMode(0, account) {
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
	if s != nil && s.opendBroker.opend != nil {
		return fmt.Errorf("%w: Canary does not send orders through OpenD", errStagingRefused)
	}
	port := ep.Port
	if port == 0 && s != nil && s.cfg != nil && s.cfg.Gateway.Port != nil {
		port = *s.cfg.Gateway.Port
	}
	if port == 4001 || port == 4002 {
		return fmt.Errorf("%w: Canary is connected to IB Gateway, which has no order window to transmit a staged order from; staging needs TWS", errStagingRefused)
	}
	return nil
}

// stagingStatusForReview returns the trading status a staging review runs
// on. A review ties staging to no account; staging the first order does.
func (s *Server) stagingStatusForReview(ep discover.Endpoint) (rpc.TradingStatus, error) {
	if s == nil || s.orders.orderStaging == nil {
		return rpc.TradingStatus{}, fmt.Errorf("%w: order staging is unavailable", errStagingRefused)
	}
	if s.orders.orderStaging.snapshot().Disabled {
		return rpc.TradingStatus{}, errOrderStagingOff
	}
	if err := s.stagingGatewayRefusal(ep); err != nil {
		return rpc.TradingStatus{}, err
	}
	if err := s.orders.orderStaging.unreadableRefusal(); err != nil {
		return rpc.TradingStatus{}, err
	}
	if err := s.stagingAccountRefusal(); err != nil {
		return rpc.TradingStatus{}, err
	}
	if err := s.stagingReadOnlyRefusal(); err != nil {
		return rpc.TradingStatus{}, err
	}
	status := s.stagingTradingStatus(ep)
	if status.Mode == config.TradingModeDisabled {
		return rpc.TradingStatus{}, fmt.Errorf("%w: staging is not tied to an account yet and TWS has not named one; connect TWS and try again", errStagingRefused)
	}
	return status, nil
}

// stagingReadOnlyRefusal refuses staging while TWS reports its Read-Only
// API setting on: TWS then rejects every order frame, staged ones included.
// A setting TWS has not reported refuses nothing.
func (s *Server) stagingReadOnlyRefusal() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	epoch := s.connectorEpoch
	s.mu.Unlock()
	d, ok := s.gateway.gatewaySetup.get(epoch)
	if !ok || d.State != "observed" || d.Settings == nil || d.Settings.ReadOnly == nil || !*d.Settings.ReadOnly {
		return nil
	}
	return fmt.Errorf("%w: TWS has Read-Only API switched on, so it accepts no order from Canary, not even one that waits for you. To use order staging, untick Read-Only API in TWS under Global Configuration, API, Settings. That setting is yours to weigh: with it off, TWS accepts orders from programs on this computer", errStagingRefused)
}

// stagingAccountRefusal refuses staging while TWS is logged into another
// account than the one staging is tied to. Only a person at a terminal moves
// the tie.
func (s *Server) stagingAccountRefusal() error {
	if s == nil || s.cfg != nil && (s.cfg.Trading.WithDefaults().Mode != config.TradingModeDisabled || strings.TrimSpace(s.cfg.Gateway.Account) != "") {
		return nil
	}
	pin := strings.TrimSpace(s.orders.orderStaging.snapshot().PinAccount)
	connected := strings.TrimSpace(s.connectedGatewayAccount())
	if pin == "" || connected == "" || !accountMismatchesConnected(pin, connected) {
		return nil
	}
	return fmt.Errorf("%w: order staging is tied to another account than the one TWS is logged into now. To stage orders on this account, run `canary staging on` in a terminal yourself; an assistant cannot move the tie", errStagingRefused)
}

// pinStagingAccount ties staging to the connected session's account. It
// keeps an existing tie unless repin is set, and repin is honoured only for
// a person at a terminal: an assistant can tie staging once, at the first
// staged order, and can never move the tie to another account.
func (s *Server) pinStagingAccount(ctx context.Context, origin string, repin bool) error {
	repin = repin && origin == rpc.OrderOriginHumanTTY
	account := strings.TrimSpace(s.connectedGatewayAccount())
	if !stateio.BrokerScopeAccountConcrete(account) {
		return fmt.Errorf("%w: staging is not tied to an account yet and TWS has not named one; connect TWS and try again", errStagingRefused)
	}
	now := s.orderNow()
	_, err := s.orders.orderStaging.update(ctx, func(d *orderStagingData) error {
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
		return fmt.Errorf("%w: record the staging account: %v", errStagingRefused, err)
	}
	return nil
}

// The shapes staging admits: a stock or ETF (STK) or one listed option
// contract (OPT), bought or sold at an explicit limit, or a roll of a held
// long option into a later expiry (BAG, package optionroll) at a net price paid;
// each for the day, in regular hours, standing alone. Everything else is
// placed by the person in TWS: every other combination, trails, attached stops, entry links, strategy
// groups, bonds, FX, futures, Adaptive, OCA groups and orders outside regular
// hours. A sold option that opens a short is admitted only where
// [order_limits].allow_option_sell_to_open allows it, as for a placed order
// (validateOrderRiskAuthority).
//
// What bounds a staged option: the order caps (max_option_contracts and the
// notional cap at quantity x limit x multiplier), the premium limits per name
// and for the book, which count the premium of every staged option buy still
// waiting (addStagedOptionPremium), the sell-to-open permission (off by
// default), the cover rule, the broker's WhatIf, the two staging caps, one
// waiting order per underlying and the person's Transmit in TWS. A buy that
// restores what a staged sale of the same contract sold passes the two
// order caps and the drawdown brake, and nothing else (judgeStagedBuyBack).

// stagedSecType reports whether staging supports a security type, as a
// request names it ("" is a stock).
func stagedSecType(secType string) (option, ok bool) {
	switch strings.ToUpper(strings.TrimSpace(secType)) {
	case "", "STK":
		return false, true
	case "OPT":
		return true, true
	}
	return false, false
}

// validateStageOrderRequest refuses, before any broker work, a request for a
// shape staging does not support.
func validateStageOrderRequest(p rpc.OrderPreviewParams) error {
	option, ok := stagedSecType(p.Contract.SecType)
	if p.Roll != nil {
		if _, _, err := validateRollRequest(p); err != nil {
			return err
		}
		option, ok = false, true
	}
	switch {
	case !ok:
		return errBadRequest("only a stock or ETF (sec_type STK), one option contract (OPT) or a roll of a held long option can be staged; place any other order yourself in TWS")
	case p.LimitPrice == nil || *p.LimitPrice <= 0:
		return errBadRequest("a staged order needs a limit price")
	case p.OrderType != "" && !strings.EqualFold(strings.TrimSpace(p.OrderType), rpc.OrderTypeLMT):
		return errBadRequest("only limit orders can be staged")
	case p.TIF != "" && !strings.EqualFold(strings.TrimSpace(p.TIF), "DAY"):
		return errBadRequest("only day orders can be staged")
	case p.OutsideRTH:
		return errBadRequest("a staged order works in regular hours only")
	case p.Bounded != nil || p.Allowance != nil:
		return errBadRequest("a staged order is staged at the limit given; Canary never picks its price")
	case p.Trail != nil || p.AttachedStop != nil || p.BondOrder != nil || p.FX != nil || strings.TrimSpace(p.AdaptivePriority) != "":
		return errBadRequest("only a plain limit order for a stock, an ETF or one option contract can be staged")
	case option && (strings.TrimSpace(p.Contract.Expiry) == "" || p.Contract.Strike <= 0 || strings.TrimSpace(p.Contract.Right) == ""):
		return errBadRequest("a staged option names its expiry, strike and right")
	case strings.TrimSpace(p.BuyBackOf) != "" && (!option || !strings.EqualFold(strings.TrimSpace(p.Action), rpc.OrderActionBuy)):
		return errBadRequest("only a buy of one option contract can replace a staged sale")
	}
	return nil
}

// validateStageOrderDraft is the same rule on the reviewed draft, the one the
// token signs: a stock or ETF, one exactly resolved option contract, or a
// roll of two, at a limit, for the day, standing alone.
func validateStageOrderDraft(draft rpc.OrderDraft) error {
	c := draft.Contract
	contract := strings.EqualFold(c.SecType, "STK") ||
		strings.EqualFold(c.SecType, "OPT") && c.ConID > 0 && len(strings.TrimSpace(c.Expiry)) == 8 && c.Strike > 0 &&
			(strings.EqualFold(c.Right, "C") || strings.EqualFold(c.Right, "P")) && c.Multiplier > 0
	if draft.Roll != nil {
		if err := optionroll.ValidateDraft(draft); err != nil {
			return errBadRequest("this order cannot be staged as a roll: " + err.Error())
		}
		contract = true
	}
	plain := contract &&
		strings.EqualFold(draft.OrderType, rpc.OrderTypeLMT) && draft.LimitPrice > 0 &&
		strings.EqualFold(draft.TIF, "DAY") && !draft.OutsideRTH && draft.Quantity > 0 &&
		draft.Trail == nil && draft.AttachedStop == nil && draft.EntryLink == nil && draft.StrategyGroup == nil &&
		draft.Bond == nil && draft.FX == nil && draft.AdaptivePriority == "" && draft.OCAGroup == "" && draft.OCAType == 0
	if !plain {
		return errBadRequest("only a plain limit day order for a stock, an ETF, one exactly named option contract or a roll can be staged; place any other order yourself in TWS")
	}
	return nil
}

// stagedOrderRecord is the staging record of a reviewed draft: the order and,
// for an option or a roll, the contracts a person finds waiting in TWS.
func stagedOrderRecord(draft rpc.OrderDraft) rpc.StagedOrder {
	c := draft.Contract
	o := rpc.StagedOrder{Action: draft.Action, Quantity: draft.Quantity, Symbol: c.Symbol, Currency: c.Currency, LimitPrice: draft.LimitPrice, TIF: draft.TIF, ConID: c.ConID}
	if strings.EqualFold(c.SecType, "OPT") {
		o.SecType, o.Expiry, o.Strike = "OPT", c.Expiry, c.Strike
		o.Right, o.TradingClass, o.LocalSymbol, o.Multiplier = strings.ToUpper(c.Right), c.TradingClass, c.LocalSymbol, orderbook.ContractMultiplier(c)
	}
	if draft.Roll != nil {
		o.SecType, o.Multiplier, o.Roll = "BAG", orderbook.ContractMultiplier(c), new(*draft.Roll)
	}
	return o
}

func (s *Server) handleOrderStage(ctx context.Context, req *rpc.Request) (*rpc.OrderStageResult, error) {
	var p rpc.OrderStageParams
	if err := decodeFor(api.OrderStage, req.Params, &p); err != nil {
		return nil, err
	}
	s.brokerWrites.brokerWriteMu.Lock()
	defer s.brokerWrites.brokerWriteMu.Unlock()
	return s.stageOrder(ctx, p)
}

// orderStageRun carries one staged-order request from its gate checks through
// pre-frame slot reservation, untransmitted TWS send, and record completion.
type orderStageRun struct {
	p          rpc.OrderStageParams
	auth       brokerWriteAuthorization
	binding    brokerWriteTransactionBinding
	bindingErr error
	status     rpc.TradingStatus
	payload    orderPreviewTokenPayload
	draft      rpc.OrderDraft

	maxWaiting int
	maxPerDay  int
	now        time.Time
	record     rpc.StagedOrder
	tied       bool
}

// stageOrder writes the order a staging review signed to TWS, untransmitted.
// The caller holds brokerWriteMu.
func (s *Server) stageOrder(ctx context.Context, p rpc.OrderStageParams) (*rpc.OrderStageResult, error) {
	st := &orderStageRun{p: p}
	if err := s.stageCheckGates(st); err != nil {
		return nil, err
	}
	if err := s.stageVerifyPreviewAndDraft(ctx, st); err != nil {
		return nil, err
	}
	if err := s.stageReserveSlot(ctx, st); err != nil {
		return nil, err
	}
	if err := s.stageTransmitUntransmitted(ctx, st); err != nil {
		return nil, err
	}
	return s.stageFinalizeRecord(ctx, st), nil
}

// stageCheckGates verifies that staging is available and enabled, that the
// connected endpoint and account satisfy the staging route rules and are not
// read-only, and that the staging gate authorizes the write origin.
func (s *Server) stageCheckGates(st *orderStageRun) error {
	if s == nil || s.orders.orderStaging == nil {
		return fmt.Errorf("%w: order staging is unavailable", errStagingRefused)
	}
	if s.orders.orderStaging.snapshot().Disabled {
		return errOrderStagingOff
	}
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	if err := s.stagingGatewayRefusal(ep); err != nil {
		return err
	}
	if err := s.stagingAccountRefusal(); err != nil {
		return err
	}
	if err := s.stagingReadOnlyRefusal(); err != nil {
		return err
	}
	st.auth, st.binding, st.bindingErr = s.authorizeBrokerStageTransaction(st.p.Origin)
	if !st.auth.Allowed {
		return tradingBlockersError(st.auth.Blockers)
	}
	st.status = st.auth.Status
	return nil
}

// stageVerifyPreviewAndDraft verifies the signed staging token, stageable
// draft rules, session hours, uncovered-short guard, unacknowledged Add
// warnings refusal, and bound risk authority before any staging slot is taken.
func (s *Server) stageVerifyPreviewAndDraft(ctx context.Context, st *orderStageRun) error {
	var err error
	st.payload, err = s.verifyPreviewTokenForStage(st.p.PreviewToken)
	if err != nil {
		return err
	}
	st.draft = st.payload.Draft
	if err := validateStageOrderDraft(st.draft); err != nil {
		return err
	}
	if err := s.outsideHoursRefusal(st.draft.Contract, st.draft.OrderType, st.draft.OutsideRTH, s.orderNow()); err != nil {
		return err
	}
	if err := s.uncoveredShortRefusal(ctx, st.status, st.draft, st.payload.Position, st.payload.HandPlaced, orderPreviewReplaceTarget{}); err != nil {
		return err
	}
	if st.draft.Add != nil && len(st.draft.Add.Plan.Warnings) > 0 {
		// A placed Add needs its warnings acknowledged by the person; a
		// staged one has nobody to ask before it is written.
		return fmt.Errorf("%w: this buy adds to a position and its review carries warnings; place it yourself in TWS", errStagingRefused)
	}
	if st.bindingErr != nil {
		return st.bindingErr
	}
	return s.bindPreviewOrderRiskAuthority(ctx, &st.binding, st.status, st.payload, st.draft)
}

// stageReserveSlot reads the policy's waiting and 24-hour staging caps and
// atomically reserves the order's slot (tying staging to its account on first
// use when unconfigured) before any wire frame is written.
func (s *Server) stageReserveSlot(ctx context.Context, st *orderStageRun) error {
	var err error
	st.maxWaiting, st.maxPerDay, err = s.stagedOrderCaps()
	if err != nil {
		return fmt.Errorf("%w: %v", errStagingRefused, err)
	}
	st.now = s.orderNow()
	st.record = stagedOrderRecord(st.draft)
	if fee, ok := cashSweepFeeUpper(&rpc.OrderPreviewResult{WhatIf: st.payload.WhatIf}, st.draft.Contract.Currency); ok {
		st.record.FeeUpper = new(fee)
	}
	st.record.OrderRef, st.record.ClientID, st.record.Account, st.record.Mode, st.record.Endpoint = st.draft.OrderRef, st.status.ClientID, st.status.Account, st.status.Mode, st.status.Endpoint
	if st.record.IsOption() && strings.EqualFold(st.draft.Action, rpc.OrderActionSell) {
		// What a later buy-back of this sale restores (judgeStagedBuyBack).
		st.record.PositionBefore = new(st.binding.riskPosition.Before)
	}
	if st.draft.BuyBack != nil {
		st.record.BuyBackOf = st.draft.BuyBack.SaleRef
	}
	st.record.Origin, st.record.StagedAt, st.record.State = normalizedWriteOrigin(st.p.Origin), st.now, rpc.StagedOrderWaiting
	if strings.TrimSpace(st.record.OrderRef) == "" {
		return fmt.Errorf("%w: the reviewed order carries no reference", errStagingRefused)
	}
	// The record is written before the frame: the caps are judged and the
	// slot taken in one stored step, a review can be staged once, and an
	// order that may have reached TWS is never without a record.
	tieHere := s.cfg == nil || s.cfg.Trading.WithDefaults().Mode == config.TradingModeDisabled && strings.TrimSpace(s.cfg.Gateway.Account) == ""
	_, err = s.orders.orderStaging.update(ctx, func(d *orderStagingData) error {
		st.tied = false
		if tieHere && strings.TrimSpace(d.PinAccount) == "" {
			// First use: the order that passed every check ties staging to
			// its account, in the stored step that takes its slot. A request
			// that stages nothing ties nothing.
			if !stateio.BrokerScopeAccountConcrete(st.record.Account) {
				return fmt.Errorf("%w: TWS names no single account to tie staging to", errStagingRefused)
			}
			d.PinAccount, d.PinnedAt, d.PinnedBy = st.record.Account, st.now, st.record.Origin
			st.tied = true
		}
		if d.Disabled {
			return errOrderStagingOff
		}
		for _, o := range d.Orders {
			if o.OrderRef == st.record.OrderRef {
				return fmt.Errorf("%w: this review was already staged; review the order again to stage another", errStagingRefused)
			}
		}
		if waiting, ok := d.waitingFor(st.record.Symbol, st.record.Currency, st.record.Account, st.now); ok {
			return errStagedSameUnderlying(waiting)
		}
		waiting, today := d.counts(st.record.Account, st.now)
		if waiting >= st.maxWaiting {
			return fmt.Errorf("%w: %d staged orders already wait in TWS, the most risk-policy.toml allows (order_limits.max_staged_waiting); transmit or delete them in TWS first. A deleted one stops counting 24 hours after it was staged", errStagingRefused, waiting)
		}
		if today >= st.maxPerDay {
			return fmt.Errorf("%w: %d orders were staged in the last 24 hours, the most risk-policy.toml allows (order_limits.max_staged_per_day)", errStagingRefused, today)
		}
		d.Orders = append(d.Orders, st.record)
		return nil
	})
	return err
}

// stageForgetReservation withdraws a reserved staging slot (and any first-use
// account tie it wrote) only when the send is proven definitely unsent.
func (s *Server) stageForgetReservation(st *orderStageRun) {
	if _, err := s.orders.orderStaging.update(context.Background(), func(d *orderStagingData) error {
		kept := d.Orders[:0]
		for _, o := range d.Orders {
			if o.OrderRef != st.record.OrderRef {
				kept = append(kept, o)
			}
		}
		d.Orders = kept
		if st.tied && d.PinAccount == st.record.Account && d.PinnedAt.Equal(st.now) {
			// The order that tied staging to its account was not sent:
			// the tie it wrote goes with it.
			d.PinAccount, d.PinnedAt, d.PinnedBy = "", time.Time{}, ""
		}
		return nil
	}); err != nil {
		s.warnf("staged order %s: remove unsent record: %v", st.record.OrderRef, err)
	}
}

// stageTransmitUntransmitted sends the order through the stage-only sender.
// Reservations are rolled back only on SendDispositionDefinitelyUnsent; an
// uncertain send retains the record and claimed order ID.
func (s *Server) stageTransmitUntransmitted(ctx context.Context, st *orderStageRun) error {
	if err := s.requireBrokerWriteTransactionCurrent(st.binding); err != nil {
		s.stageForgetReservation(st)
		return err
	}
	contract := previewIBKRStrategyContract(st.draft)
	order := previewIBKROrderForStatus(st.draft, st.status)
	if err := s.sendBoundStagedOrder(ctx, st.binding, st.status, contract, order); err != nil {
		if ibkrlib.SendDispositionOf(err) == ibkrlib.SendDispositionDefinitelyUnsent {
			s.stageForgetReservation(st)
			return fmt.Errorf("the order was not staged: %w", err)
		}
		// The frame may have reached TWS. The record stays, with the order
		// ID the sender claimed, so the order counts against the caps, a
		// later broker report can find it, and the person is told to look.
		if order.OrderID > 0 {
			if _, uerr := s.orders.orderStaging.update(context.Background(), func(d *orderStagingData) error {
				for i, o := range d.Orders {
					if o.OrderRef == st.record.OrderRef {
						d.Orders[i].OrderID = order.OrderID
					}
				}
				return nil
			}); uerr != nil {
				s.warnf("staged order %s: record broker order ID %d: %v", st.record.OrderRef, order.OrderID, uerr)
			}
		}
		return &orderTransmitError{err: fmt.Errorf("the order may have reached TWS; look for an untransmitted %s %s line there before staging it again: %w", st.record.Action, st.record.ContractLabel(), err)}
	}
	st.record.OrderID = order.OrderID
	if order.ClientID != 0 {
		st.record.ClientID = order.ClientID
	}
	return nil
}

// stageFinalizeRecord records the claimed broker order ID and client ID, reads
// the updated waiting and 24-hour counts, and returns the user-facing receipt.
func (s *Server) stageFinalizeRecord(ctx context.Context, st *orderStageRun) *rpc.OrderStageResult {
	ctx, done := toRecordOutcome(ctx)
	defer done()
	data, err := s.orders.orderStaging.update(ctx, func(d *orderStagingData) error {
		for i, o := range d.Orders {
			if o.OrderRef == st.record.OrderRef {
				d.Orders[i].OrderID, d.Orders[i].ClientID = st.record.OrderID, st.record.ClientID
			}
		}
		return nil
	})
	if err != nil {
		s.warnf("staged order %s: record broker order ID %d: %v", st.record.OrderRef, st.record.OrderID, err)
		data = s.orders.orderStaging.snapshot()
	}
	waiting, today := data.counts(st.record.Account, st.now)
	s.infof("order staged untransmitted in TWS: %s %d %s limit %g, order %d, origin %s", st.record.Action, st.record.Quantity, st.record.ContractLabel(), st.record.LimitPrice, st.record.OrderID, st.record.Origin)
	return &rpc.OrderStageResult{
		Staged: true, Order: st.record, Waiting: waiting, Today: today, AsOf: st.now,
		Where: fmt.Sprintf("The order waits in TWS as an untransmitted %s %s line on account %s. Nothing is sent to the market until you press Transmit on that line in TWS; delete the line there to drop it. Canary cannot see or withdraw it while it waits. Canary reviewed it at %s: it is a day order, and transmitted on a later day it works then, at this limit, without a new review.", st.record.Action, st.record.ContractLabel(), st.record.Account, st.now.UTC().Format("2006-01-02 15:04 UTC")),
	}
}

// stagedOrderCaps reads the staging caps from the risk policy in force.
func (s *Server) stagedOrderCaps() (waiting, perDay int, err error) {
	mgr := s.policies.riskPolicies.snapshot()
	if mgr.policy == nil {
		return 0, 0, errors.New("no risk policy is loaded, so no order can be staged (canary policy ensure)")
	}
	return mgr.policy.OrderLimits.StagedOrderCaps()
}

// sendBoundStagedOrder is the staging counterpart of
// submitBoundConfiguredOrder: the same publication check, authorization
// re-read and wire guard, ending in the stage-only sender.
func (s *Server) sendBoundStagedOrder(ctx context.Context, binding brokerWriteTransactionBinding, status rpc.TradingStatus, contract *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
	return s.runBoundBrokerSend(ctx, "broker stage context is nil", false, binding, func(unsent func(error) error) error {
		auth := s.brokerStageAuthorization(status)
		if !auth.Allowed {
			return unsent(tradingBlockersError(auth.Blockers))
		}
		if s.orders.orderStaging.snapshot().Disabled {
			return unsent(errOrderStagingOff)
		}
		wireGuard, releaseWireGuard := s.brokerWireGuard(binding, status, false)
		defer releaseWireGuard()
		if s.testSeams.orderStageBroker != nil {
			if err := wireGuard(); err != nil {
				return unsent(err)
			}
			return s.testSeams.orderStageBroker(ctx, contract, order)
		}
		if binding.connector == nil {
			return unsent(brokerWriteTransactionDriftError())
		}
		return binding.connector.StageOrderForSessionGuarded(ctx, binding.session, contract, order, func() error {
			if err := wireGuard(); err != nil {
				return err
			}
			// The record learns the order ID before the frame is written.
			return s.recordStagedOrderID(order.OrderRef, order.OrderID)
		})
	})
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
	if s == nil || s.orders.orderStaging == nil {
		return
	}
	now, live := s.orderNow(), false
	for _, o := range s.orders.orderStaging.snapshot().Orders {
		if (o.State == rpc.StagedOrderWaiting || o.State == rpc.StagedOrderTransmitted) && now.Sub(o.StagedAt) < stagedOrderFollowFor {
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
	if s == nil || s.orders.orderStaging == nil {
		return nil, fmt.Errorf("%w: order staging is unavailable", errStagingRefused)
	}
	now := s.orderNow()
	origin := normalizedWriteOrigin(p.Origin)
	if _, err := s.orders.orderStaging.update(ctx, func(d *orderStagingData) error {
		if d.Disabled == !p.Enabled {
			return nil
		}
		if p.Enabled && d.SwitchedBy == rpc.OrderOriginHumanTTY && origin != rpc.OrderOriginHumanTTY {
			// A person's off holds: an assistant that could switch staging
			// back on would make the switch no protection at all.
			return fmt.Errorf("%w: order staging was switched off by a person at a terminal; only `canary staging on`, run in a terminal, switches it back on", errStagingRefused)
		}
		d.Disabled, d.SwitchedAt, d.SwitchedBy = !p.Enabled, now, origin
		return nil
	}); err != nil {
		return nil, fmt.Errorf("record the staging switch: %w", err)
	}
	s.infof("order staging switched %s by %s", map[bool]string{true: "on", false: "off"}[p.Enabled], origin)
	if p.Enabled && p.Origin == rpc.OrderOriginHumanTTY && (s.cfg == nil || s.cfg.Trading.WithDefaults().Mode == config.TradingModeDisabled && strings.TrimSpace(s.cfg.Gateway.Account) == "") {
		// A person turning staging on at a terminal ties it to the account
		// TWS is logged into now, moving an earlier tie. Without a session
		// the tie waits for the first staged order. An assistant's switch
		// never touches the tie.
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
	if s == nil || s.orders.orderStaging == nil {
		out.Refusal = "order staging is unavailable"
		return out
	}
	data := s.orders.orderStaging.snapshot()
	// An unreadable record reads as off: the stored switch is unknown.
	out.Enabled = !data.Disabled && s.orders.orderStaging.unreadableRefusal() == nil
	out.Frozen = s.tradingFrozen()
	if w, d, err := s.stagedOrderCaps(); err == nil {
		out.MaxWaiting, out.MaxPerDay = w, d
	}
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	status := s.stagingTradingStatus(ep)
	configured := s.cfg != nil && strings.TrimSpace(s.cfg.Gateway.Account) != ""
	if status.Mode != config.TradingModeDisabled && (configured || data.PinAccount != "") {
		out.Account, out.Mode = status.Account, status.Mode
		out.AccountFrom = "staging"
		if configured {
			out.AccountFrom = "config"
		}
	}
	scopeAccount := out.Account
	if scopeAccount == "" {
		scopeAccount = status.Account
	}
	out.Waiting, out.Today = data.counts(scopeAccount, now)
	out.Orders = data.ordersForAccount(scopeAccount)
	plain := func(err error) string { return strings.TrimPrefix(err.Error(), errStagingRefused.Error()+": ") }
	switch {
	case data.Disabled:
		out.Refusal = "order staging is switched off"
	case s.orders.orderStaging.unreadableRefusal() != nil:
		out.Refusal = plain(s.orders.orderStaging.unreadableRefusal())
	case s.stagingGatewayRefusal(ep) != nil:
		out.Refusal = plain(s.stagingGatewayRefusal(ep))
	case s.stagingAccountRefusal() != nil:
		out.Refusal = plain(s.stagingAccountRefusal())
	case s.stagingReadOnlyRefusal() != nil:
		out.Refusal = plain(s.stagingReadOnlyRefusal())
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

// errStagedSameUnderlying refuses a second staged order on an underlying
// while one waits. A waiting order is in neither the broker's reports nor
// the order journal, so position effect, the cover rule and the WhatIf judge
// each order alone: two sells of one holding would each pass alone and
// together leave the account short, and a call sold against shares a staged
// stock sale is about to sell would read as covered. The key is the
// underlying, so a stock order and any option on the same name exclude each
// other.
func errStagedSameUnderlying(waiting rpc.StagedOrder) error {
	return fmt.Errorf("%w: an order for %s (%s %d) already waits in TWS; transmit or delete it there before staging another order on %s. If you deleted it, run `canary staging clear` in a terminal, or it stops counting 24 hours after it was staged", errStagingRefused, waiting.ContractLabel(), waiting.Action, waiting.Quantity, waiting.Symbol)
}

// stagedRefusalApplies says whether handPlacedStagedRefusal judges an
// order: one a person or an assistant started by a command. That is a
// hand-placed review (order.preview, and the owner queue's hand-authored
// orders), a strategy order (strategy.preview, reached only from the
// `strategies` commands and the spread plan) and a manual reduce (the
// `reduce` commands, single and portfolio). The daemon's own orders are not
// judged: protection, the stop guard's shrinks, mandate cuts and the
// mandate reduction, proposals, exit plans, the index hedge, and the stock
// Add path, which stock-entry admission judges against waiting orders.
func stagedRefusalApplies(handPlaced bool, scope, source string) bool {
	return scope != rpc.OrderTokenScopeStage &&
		(handPlaced || scope == rpc.OrderTokenScopeStrategy || strings.TrimSpace(source) == orderbook.SourceReduction)
}

// stagedOrderWaitingCode marks a hand-placed review refused because a staged
// order waits in TWS on its underlying.
const stagedOrderWaitingCode = "staged_order_waiting"

// handPlacedStagedRefusal refuses an order a person or an assistant starts
// by a command on an underlying while a staged order waits on it (a
// hand-placed review, `canary strategies` and `canary reduce`;
// stagedRefusalApplies). For a
// strategy order every leg's underlying is checked. A waiting order is in neither the broker's reports
// nor the journal, so the placed order's position effect, cover and WhatIf
// would judge it alone: a staged and a placed sale of one holding would each
// read as a close and together open a short. Not judged: a review the daemon
// makes for itself (not hand-placed), a cancel (never reviewed), and a
// modification that does not raise the order's quantity (replaceQty): the
// line it changes was already working when the staged order was reviewed,
// and refusing it could trap the person in a working order they want to
// shrink. An unreadable record refuses: what waits is unknown.
func (s *Server) handPlacedStagedRefusal(draft rpc.OrderDraft, scope string, replaceQty float64) error {
	if s == nil || s.orders.orderStaging == nil || scope == rpc.OrderTokenScopeStage {
		return nil
	}
	if scope == rpc.OrderTokenScopeModify && float64(draft.Quantity) <= replaceQty+1e-9 {
		return nil
	}
	// Every leg's underlying: a strategy order names its legs' contracts.
	underlyings := []rpc.ContractParams{draft.Contract}
	if draft.StrategyGroup != nil {
		for _, leg := range draft.StrategyGroup.Legs {
			underlyings = append(underlyings, leg.Contract)
		}
	}
	if s.orders.orderStaging.unreadableRefusal() != nil {
		return fmt.Errorf("the record of staged orders cannot be read, so Canary cannot tell whether an order it staged waits in TWS on %s; place this order yourself in TWS, or repair the record first", draft.Contract.Symbol)
	}
	data, account, now := s.orders.orderStaging.snapshot(), s.currentBrokerStateScope().Account, s.orderNow()
	for _, c := range underlyings {
		waiting, ok := data.waitingFor(c.Symbol, c.Currency, account, now)
		if !ok {
			continue
		}
		return stagedLineWaitsError(waiting)
	}
	return nil
}

// stagedLineWaitsError names the staged line that waits and what the person
// does about it.
func stagedLineWaitsError(waiting rpc.StagedOrder) error {
	return fmt.Errorf("an order Canary staged for %s (%s %d) already waits in TWS, and Canary cannot see it beside this one; transmit or delete that line in TWS first. If you deleted it, run `canary staging clear` in a terminal, or it stops counting 24 hours after it was staged", waiting.ContractLabel(), waiting.Action, waiting.Quantity)
}

func (s *Server) handleStagingClear(ctx context.Context, req *rpc.Request) (*rpc.StagingStatus, error) {
	var p rpc.StagingClearParams
	if err := decodeFor(api.StagingClear, req.Params, &p); err != nil {
		return nil, err
	}
	return s.clearStagedWaiting(ctx, p)
}

// clearStagedWaiting records that the person deleted the waiting lines in
// TWS, which Canary cannot see. The orders stop counting as waiting; they
// still count toward the 24-hour cap. Only a person at a terminal may say
// so: an assistant that could clear the count could stage past the cap.
func (s *Server) clearStagedWaiting(ctx context.Context, p rpc.StagingClearParams) (*rpc.StagingStatus, error) {
	if s == nil || s.orders.orderStaging == nil {
		return nil, fmt.Errorf("%w: order staging is unavailable", errStagingRefused)
	}
	if p.Origin != rpc.OrderOriginHumanTTY {
		return nil, fmt.Errorf("%w: only a person at a terminal can clear the waiting staged orders (`canary staging clear`)", errStagingRefused)
	}
	now := s.orderNow()
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	scope := stateio.BrokerScope{Account: strings.TrimSpace(s.stagingTradingStatus(ep).Account)}
	if _, err := s.orders.orderStaging.update(ctx, func(d *orderStagingData) error {
		for i, o := range d.Orders {
			if o.State != rpc.StagedOrderWaiting {
				continue
			}
			if stateio.BrokerScopeAccountConcrete(scope.Account) && !brokerScopedAccountMatches(o.Account, scope) {
				continue
			}
			d.Orders[i].State, d.Orders[i].BrokerStatus, d.Orders[i].SeenAt = rpc.StagedOrderEnded, "cleared by you", now
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("record the cleared orders: %w", err)
	}
	s.infof("waiting staged orders cleared by %s", p.Origin)
	return s.stagingStatusView(), nil
}

// A staged buy-back: a sale of a held option was staged, it filled, and the
// same contract is bought again the same day (to realise a loss and stay
// invested). Sale and buy-back together leave the position as it was, so the
// buy is not judged as a fresh addition by three checks: the drawdown brake
// (riskPolicyBrakeFor), and the option contract cap and the notional cap of
// one order (buyBackOrderCaps). What bounds it instead is the quantity the
// named sale filled, the broker's WhatIf and the person's Transmit.
// Every other check judges it as the buy it is, the mandate's holds and
// premium limits among them: riskAddingOrder does not know buy-backs.
//
// The request supplies one thing, the sale's order reference. The rest is
// read from Canary's own staging record, the order journal and the broker's
// open orders, at the review, at admission and at the last check before the
// frame. Every input fails closed: one that is missing, unreadable or in
// disagreement refuses the order. A buy that names a sale is never judged as
// an ordinary addition, which could leave a larger position than before.

// buyBackRefusedCode is the blocker of a review that names a sale the buy
// does not qualify to replace.
const buyBackRefusedCode = "buy_back_refused"

// judgeStagedBuyBack decides whether draft, with position read now, buys back
// what the staged sale saleRef sold. A nil error says it does; otherwise the
// error is the reason in plain words. It asks the broker nothing and is
// served from memory, so the wire guard may call it: the open orders are the
// kept all-client inventory, which is refused when it is not current.
func (s *Server) judgeStagedBuyBack(saleRef string, draft rpc.OrderDraft, position rpc.OrderPositionImpact) (rpc.StagedBuyBack, error) {
	none := rpc.StagedBuyBack{}
	if s == nil || s.orders.orderStaging == nil || s.orders.orderStaging.unreadableRefusal() != nil {
		return none, errors.New("the record of staged orders cannot be read")
	}
	if draft.StrategyGroup != nil || !strings.EqualFold(draft.Action, rpc.OrderActionBuy) || !strings.EqualFold(draft.Contract.SecType, "OPT") || draft.Contract.ConID <= 0 || draft.Quantity <= 0 {
		return none, errors.New("only a buy of one exact option contract can replace a sale")
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return none, errors.New("the account is not known")
	}
	orders := s.orders.orderStaging.snapshot().Orders
	var sale *rpc.StagedOrder
	for i := range orders {
		if orders[i].OrderRef == saleRef && buyBackRecordInScope(orders[i], scope) {
			sale = &orders[i]
		}
	}
	switch {
	case sale == nil:
		return none, errors.New("no order staged on this account carries that reference")
	case !strings.EqualFold(sale.Action, rpc.OrderActionSell) || !sale.IsOption():
		return none, errors.New("the order it names is not a sale of an option")
	case sale.ConID <= 0 || sale.ConID != draft.Contract.ConID:
		return none, fmt.Errorf("the sale was of another contract (%s); only the same strike, expiry and right can be bought back", sale.ContractLabel())
	case sale.StagedAt.IsZero() || !marketcal.USEquityTradeDate(sale.StagedAt).Equal(marketcal.USEquityTradeDate(s.orderNow())):
		return none, errors.New("the sale was staged on another trading day")
	case sale.PositionBefore == nil || !positiveFinite(*sale.PositionBefore):
		return none, errors.New("the position held before the sale was not recorded")
	}
	snapshot, journal, rows, err := s.currentMandateCommitments()
	if err != nil {
		return none, errors.New("the broker's open orders or the order journal cannot be read now")
	}
	if (sale.State != rpc.StagedOrderFilled && sale.State != rpc.StagedOrderEnded) || stagedOrderListedRefs(snapshot.Orders, journal.views)[sale.OrderRef] {
		return none, errors.New("the sale has not finished: it still waits in TWS or works at the broker")
	}
	sold, err := orderbook.StagedOrderFills(rows, *sale)
	if err != nil {
		return none, fmt.Errorf("the quantity the sale filled is not established: %w", err)
	}
	if sold <= 0 {
		return none, errors.New("no fill of the sale is recorded")
	}
	if sold > *sale.PositionBefore+1e-9 {
		return none, errors.New("the sale sold more than was held")
	}

	// Another buy of the contract would restore the position a second time.
	working := protectiveExitInventoryFromSnapshot(snapshot, journal, scope, draft, orderPreviewReplaceTarget{}).OtherWorkingSameSide
	if math.IsNaN(working) || working != 0 {
		return none, errors.New("another buy of this contract is working at the broker, or that cannot be ruled out")
	}
	waiting, err := s.waitingStagedOrders(scope, draft.OrderRef, nil)
	if err != nil {
		return none, err
	}
	for _, o := range waiting {
		if o.Trades(draft.Contract.ConID) && strings.EqualFold(o.Action, rpc.OrderActionBuy) {
			return none, errors.New("another staged buy of this contract waits in TWS")
		}
	}

	// What earlier buy-backs of this sale took. One the broker reported dead
	// took what it filled. Any other took its whole quantity: Canary cannot
	// see a line that a person says was deleted in TWS.
	used, rebought := 0.0, 0.0
	for _, o := range orders {
		if o.BuyBackOf != sale.OrderRef || o.OrderRef == draft.OrderRef || !buyBackRecordInScope(o, scope) {
			continue
		}
		filled, err := orderbook.StagedOrderFills(rows, o)
		if err != nil {
			return none, fmt.Errorf("the quantity an earlier buy-back of this sale filled is not established: %w", err)
		}
		rebought += filled
		if orderbook.StagedOrderReportedDead(o) {
			used += filled
		} else {
			used += max(float64(o.Quantity), filled)
		}
	}
	expected := *sale.PositionBefore - sold + rebought
	if math.IsNaN(position.Before) || math.Abs(position.Before-expected) > 1e-9 || math.Abs(position.After-position.Before-float64(draft.Quantity)) > 1e-9 {
		return none, fmt.Errorf("the position is %g and should be %g after the sale, so something else changed it or it has not caught up", position.Before, expected)
	}
	left := sold - used
	if float64(draft.Quantity) > left+1e-9 {
		return none, fmt.Errorf("the sale filled %g, %g of it can still be bought back and the order is for %d", sold, max(0, left), draft.Quantity)
	}
	return rpc.StagedBuyBack{SaleRef: sale.OrderRef, Sold: sold, Left: left}, nil
}

// buyBackRecordInScope is stricter than the staging caps' account match: a
// record that does not name this account and mode is not this book's.
func buyBackRecordInScope(o rpc.StagedOrder, scope stateio.BrokerScope) bool {
	return strings.TrimSpace(o.Account) != "" && brokerScopedAccountMatches(o.Account, scope) && strings.EqualFold(o.Mode, scope.Mode)
}

// confirmStagedBuyBack is judgeStagedBuyBack after asking the broker for what
// it reads: the open orders of every client and a positions report that must
// agree with the position shown. The returned binding names the order reports
// known at that read; the wire guard refuses when one came since.
func (s *Server) confirmStagedBuyBack(ctx context.Context, saleRef string, draft rpc.OrderDraft, position rpc.OrderPositionImpact) (rpc.StagedBuyBack, *protectionOrderSnapshotBinding, error) {
	if _, _, err := s.brokerOpenOrderInventory(ctx, false); err != nil {
		return rpc.StagedBuyBack{}, nil, errors.New("the broker's open orders cannot be read now")
	}
	binding, unconfirmed := s.ensureOrderFillCoherence(ctx, []reduceHeldPosition{{contract: draft.Contract, quantity: position.Before}}, 0, rpc.OrderActionBuy)
	buyBack, err := s.judgeStagedBuyBack(saleRef, draft, position)
	if err != nil {
		return rpc.StagedBuyBack{}, nil, err
	}
	if unconfirmed != nil {
		return rpc.StagedBuyBack{}, nil, errors.New("the broker's own positions report does not confirm the position yet")
	}
	return buyBack, &binding, nil
}

// stagedBuyBackHolds reports a staged draft whose review found it buys back a
// staged sale, and that this still holds now.
func (s *Server) stagedBuyBackHolds(draft rpc.OrderDraft, position rpc.OrderPositionImpact, stage bool) bool {
	if !stage || draft.BuyBack == nil {
		return false
	}
	_, err := s.judgeStagedBuyBack(draft.BuyBack.SaleRef, draft, position)
	return err == nil
}

// buyBackOrderCaps is limits with the option contract cap and the notional
// cap raised to the order's own quantity and notional for a buy-back that
// holds; the quantity is bounded by what the sale filled. No other limit
// changes, and incomplete limits still refuse.
func (s *Server) buyBackOrderCaps(limits risk.OrderLimitsInForce, notionalBase float64, draft rpc.OrderDraft, position rpc.OrderPositionImpact, stage bool) risk.OrderLimitsInForce {
	if (draft.Quantity > limits.MaxOptionContracts || notionalBase > limits.CapBase) && s.stagedBuyBackHolds(draft, position, stage) {
		limits.MaxOptionContracts = max(limits.MaxOptionContracts, draft.Quantity)
		limits.CapBase = max(limits.CapBase, notionalBase)
	}
	return limits
}

// previewBuyBack marks the draft of a review that names a staged sale as its
// buy-back. One that does not qualify is refused whatever the other limits
// would allow: the caller asked to restore a position, not to add to it.
func (s *Server) previewBuyBack(ctx context.Context, pv *orderPreviewRun) error {
	saleRef := strings.TrimSpace(pv.p.BuyBackOf)
	if saleRef == "" {
		return nil
	}
	buyBack, _, err := s.confirmStagedBuyBack(ctx, saleRef, pv.draft, pv.position)
	if err != nil {
		return refusePreviewCode(buyBackRefusedCode, errBadRequest(fmt.Sprintf("this order is not a buy-back of %s: %v", saleRef, err)))
	}
	pv.draft.BuyBack = &buyBack
	return nil
}

// admitBuyBack confirms again, at admission, a buy-back the review found.
func (s *Server) admitBuyBack(ctx context.Context, ra *riskAuthorityBindRun) error {
	if ra.draft.BuyBack == nil {
		return nil
	}
	if ra.payload.Scope != rpc.OrderTokenScopeStage {
		return fmt.Errorf("%w: only a staged order can buy back a staged sale", ErrTradingDisabled)
	}
	_, binding, err := s.confirmStagedBuyBack(ctx, ra.draft.BuyBack.SaleRef, ra.draft, ra.current.Impact)
	if err != nil {
		return buyBackLapsedError(ra.draft, err)
	}
	ra.binding.reduceFillEvidence = binding
	return nil
}

func buyBackLapsedError(draft rpc.OrderDraft, err error) error {
	return fmt.Errorf("%w: this order was reviewed as a buy-back of %s and no longer is one: %v; review it again", ErrTradingDisabled, draft.BuyBack.SaleRef, err)
}

// rollRefusedCode is the blocker of a review whose two contracts are no roll
// Canary can stage now.
const rollRefusedCode = "roll_refused"

// validateRollRequest checks a roll's request before any broker work and
// returns its two contracts, normalised.
func validateRollRequest(p rpc.OrderPreviewParams) (sell, buy rpc.ContractParams, err error) {
	refuse := func(why string) (rpc.ContractParams, rpc.ContractParams, error) {
		return rpc.ContractParams{}, rpc.ContractParams{}, errBadRequest("not a roll: " + why)
	}
	switch {
	case p.Roll == nil || !strings.EqualFold(strings.TrimSpace(p.Contract.SecType), "BAG") || !strings.EqualFold(strings.TrimSpace(p.Action), rpc.OrderActionBuy):
		return refuse("it is requested as one combination (sec_type BAG), bought, with both options named")
	case strings.TrimSpace(p.BuyBackOf) != "" || p.Add:
		return refuse("it buys back no staged sale and is no stock Add")
	case p.Quantity <= 0:
		return refuse("the number of contracts must be positive")
	case p.LimitPrice == nil || !positiveFinite(*p.LimitPrice):
		return refuse("the limit is the net price paid per share and must be above zero; place a roll at zero or for a credit yourself in TWS")
	}
	for _, c := range []rpc.ContractParams{p.Roll.Sell, p.Roll.Buy} {
		if sec := strings.TrimSpace(c.SecType); sec != "" && !strings.EqualFold(sec, "OPT") {
			return refuse("it sells one option and buys another, and has no other leg")
		}
	}
	if sell, err = normaliseOptionQuoteContract(p.Roll.Sell); err != nil {
		return refuse("the option to sell: " + err.Error())
	}
	if buy, err = normaliseOptionQuoteContract(p.Roll.Buy); err != nil {
		return refuse("the option to buy: " + err.Error())
	}
	if normSym(p.Contract.Symbol) != normSym(sell.Symbol) {
		return refuse("the combination and its options must be on the same underlying")
	}
	if why := optionroll.ContractsRefusal(sell, buy); why != nil {
		return refuse(why.Error())
	}
	return sell, buy, nil
}

// readRollPositions reads what the book holds of both contracts from one
// confirmed portfolio projection. The authority's impact is the sold leg's
// own; every caller replaces it with optionroll.Impact.
func (s *Server) readRollPositions(ctx context.Context, connector *ibkrlib.Connector, session ibkrlib.ConnectorSessionBinding, status rpc.TradingStatus, sell, buy rpc.ContractParams, qty int) (auth orderPositionAuthority, buyHeld float64, err error) {
	auth, err = s.captureBoundOrderPositionAuthority(ctx, connector, session, status, sell, rpc.OrderActionSell, qty)
	if err != nil {
		return auth, 0, err
	}
	if other, ok, err := s.captureTestOrderPositionAuthority(ctx, status, buy, rpc.OrderActionBuy, qty); ok {
		return auth, other.Impact.Before, err
	}
	projection, ok := connector.CapturePortfolioProjectionForSession(session)
	if !ok || projection.Generation != auth.Generation {
		return auth, 0, brokerWriteTransactionDriftError()
	}
	if buyHeld, err = exactRiskPositionQuantity(projection.Positions, buy); err != nil {
		return auth, 0, fmt.Errorf("%w: exact contract position evidence unavailable: %v", ErrTradingDisabled, err)
	}
	return auth, buyHeld, nil
}

// rollPositionsStand refuses when either contract is no longer held as the
// review found it.
func rollPositionsStand(roll rpc.OptionRoll, sellHeld, buyHeld float64) error {
	if !(math.Abs(sellHeld-roll.Sell.Before) <= 1e-9) || !(math.Abs(buyHeld-roll.Buy.Before) <= 1e-9) {
		return fmt.Errorf("%w: the position in one of the roll's options changed after the review; review it again", ErrTradingDisabled)
	}
	return nil
}

// captureBoundRollPositionAuthority re-reads both positions at admission.
func (s *Server) captureBoundRollPositionAuthority(ctx context.Context, connector *ibkrlib.Connector, session ibkrlib.ConnectorSessionBinding, status rpc.TradingStatus, roll rpc.OptionRoll) (orderPositionAuthority, error) {
	auth, buyHeld, err := s.readRollPositions(ctx, connector, session, status, roll.Sell.Contract, roll.Buy.Contract, roll.Sell.Quantity)
	if err != nil {
		return orderPositionAuthority{}, err
	}
	if err := rollPositionsStand(roll, auth.Impact.Before, buyHeld); err != nil {
		return orderPositionAuthority{}, err
	}
	auth.Impact = optionroll.Impact(roll)
	return auth, nil
}

// wireRollImpact is the same read for the last check before the frame, from
// the projection the wire guard already holds.
func wireRollImpact(positions []*ibkrlib.RawPosition, roll rpc.OptionRoll) (rpc.OrderPositionImpact, error) {
	unavailable := func(err error) (rpc.OrderPositionImpact, error) {
		return rpc.OrderPositionImpact{}, fmt.Errorf("%w: exact contract position evidence unavailable: %v", ErrTradingDisabled, err)
	}
	sellHeld, err := exactRiskPositionQuantity(positions, roll.Sell.Contract)
	if err != nil {
		return unavailable(err)
	}
	buyHeld, err := exactRiskPositionQuantity(positions, roll.Buy.Contract)
	if err != nil {
		return unavailable(err)
	}
	return optionroll.Impact(roll), rollPositionsStand(roll, sellHeld, buyHeld)
}

// judgeStagedRoll decides whether draft still is a roll Canary can stage:
// its shape, and no other order on either contract, in either direction, at
// the broker or waiting in TWS. The positions its legs state are the ones the
// caller just read (rollPositionsStand). It asks the broker nothing and is
// served from memory, so the wire guard may call it.
func (s *Server) judgeStagedRoll(draft rpc.OrderDraft) error {
	if err := optionroll.ValidateDraft(draft); err != nil {
		return err
	}
	if s == nil || s.orders.orderStaging == nil {
		return errors.New("the record of staged orders cannot be read")
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return errors.New("the account is not known")
	}
	snapshot, journal, _, err := s.currentMandateCommitments()
	if err != nil {
		return errors.New("the broker's open orders or the order journal cannot be read now")
	}
	waiting, err := s.waitingStagedOrders(scope, draft.OrderRef, nil)
	if err != nil {
		return err
	}
	inventory := protectiveExitInventoryFromSnapshot(snapshot, journal, scope, draft, orderPreviewReplaceTarget{})
	for _, leg := range draft.Roll.Legs() {
		c := leg.Contract
		label := rpc.OptionContractLabel(c.Symbol, c.Expiry, c.Strike, c.Right, c.TradingClass)
		for _, action := range []string{rpc.OrderActionBuy, rpc.OrderActionSell} {
			if working := inventory.competing(c, action); math.IsNaN(working) || working != 0 {
				return fmt.Errorf("another order on %s is working at the broker, or that cannot be ruled out", label)
			}
		}
		for _, o := range waiting {
			if o.Trades(c.ConID) {
				return fmt.Errorf("another staged order on %s waits in TWS", label)
			}
		}
	}
	return nil
}

// confirmStagedRoll is judgeStagedRoll after asking the broker for what it
// reads: the open orders of every client, and a positions report that must
// agree with both positions. The returned binding names the order reports
// known at that read; the wire guard refuses when one came since.
func (s *Server) confirmStagedRoll(ctx context.Context, draft rpc.OrderDraft) (*protectionOrderSnapshotBinding, error) {
	if err := optionroll.ValidateDraft(draft); err != nil {
		return nil, err
	}
	if _, _, err := s.brokerOpenOrderInventory(ctx, false); err != nil {
		return nil, errors.New("the broker's open orders cannot be read now")
	}
	held := []reduceHeldPosition{{contract: draft.Roll.Sell.Contract, quantity: draft.Roll.Sell.Before}, {contract: draft.Roll.Buy.Contract, quantity: draft.Roll.Buy.Before}}
	binding, unconfirmed := s.ensureOrderFillCoherence(ctx, held, 0, rpc.OrderActionBuy)
	if err := s.judgeStagedRoll(draft); err != nil {
		return nil, err
	}
	if unconfirmed != nil {
		return nil, errors.New("the broker's own positions report does not confirm the position yet")
	}
	return &binding, nil
}

// stagedRollPasses reports a staged roll the drawdown brake lets through: it
// still is a roll, and the net price paid fits the notional cap in force. It
// reads the cap itself, so no order of checks can let a larger one pass.
func (s *Server) stagedRollPasses(draft rpc.OrderDraft, limits risk.OrderLimitsInForce, notionalBase float64, stage bool) bool {
	return stage && draft.Roll != nil && limits.Complete && positiveFinite(notionalBase) && notionalBase <= limits.CapBase && s.judgeStagedRoll(draft) == nil
}

// validateRollLimits applies the order limits to a roll: the option contract
// cap to its quantity, which is each leg's, and the notional cap to the net
// price paid. No exemption applies to either.
func validateRollLimits(limits risk.OrderLimitsInForce, draft rpc.OrderDraft, position rpc.OrderPositionImpact, notional orderNotionalAuthority, baseCurrency string) error {
	if err := optionroll.ValidateDraft(draft); err != nil {
		return fmt.Errorf("this order is not a roll: %w", err)
	}
	if !sameOrderPositionImpact(position, optionroll.Impact(*draft.Roll)) {
		return rpc.Defect(errors.New("a roll's position effect does not match its contracts"))
	}
	if paid := float64(draft.Quantity) * float64(draft.Roll.Buy.Contract.Multiplier) * draft.LimitPrice; math.Abs(paid-notional.QuoteNotional) > max(1e-8, paid*1e-9) {
		return rpc.Defect(errors.New("a roll's notional is not its net price paid"))
	}
	if draft.Quantity > limits.MaxOptionContracts {
		return fmt.Errorf("option quantity %d exceeds the option cap in force of %d contracts ([order_limits].max_option_contracts)", draft.Quantity, limits.MaxOptionContracts)
	}
	if notional.BaseNotional > limits.CapBase {
		return fmt.Errorf("order notional %s (the roll's net price paid) exceeds the order cap in force %s", risk.FormatOrderMoney(notional.BaseNotional, baseCurrency), limits.Summary)
	}
	return nil
}

// admitRoll confirms again, at admission, a roll the review found.
func (s *Server) admitRoll(ctx context.Context, ra *riskAuthorityBindRun) error {
	if ra.draft.Roll == nil {
		return nil
	}
	if ra.payload.Scope != rpc.OrderTokenScopeStage {
		return fmt.Errorf("%w: a roll is only ever staged", ErrTradingDisabled)
	}
	binding, err := s.confirmStagedRoll(ctx, ra.draft)
	if err != nil {
		return rollLapsedError(err)
	}
	ra.binding.reduceFillEvidence = binding
	return nil
}

func rollLapsedError(err error) error {
	return fmt.Errorf("%w: this order was reviewed as a roll and no longer is one: %v; review it again", ErrTradingDisabled, err)
}

// previewRoll is the first half of a roll's review: both contracts and
// quotes, the positions, the price and the draft, as previewOrder's stages do
// it for one contract. The gates, the broker's WhatIf and the token are the
// common ones.
func (s *Server) previewRoll(ctx context.Context, pv *orderPreviewRun) error {
	sell, buy, err := validateRollRequest(pv.p)
	if err != nil {
		return err
	}
	pv.contract = buy
	if err := s.previewSessionRefusals(pv); err != nil {
		return err
	}
	pv.timeout = orderPreviewTimeout(pv.p.TimeoutMs)
	if pv.previewAuthority, err = s.captureOrderPreviewBrokerAuthority(); err != nil {
		return previewStageRefusal("gateway_unavailable", err)
	}
	roll := rpc.OptionRoll{
		Sell: rpc.StrategyOrderLeg{Contract: sell, Ratio: -1, Action: rpc.OrderActionSell, Quantity: pv.p.Quantity},
		Buy:  rpc.StrategyOrderLeg{Contract: buy, Ratio: 1, Action: rpc.OrderActionBuy, Quantity: pv.p.Quantity},
	}
	for _, leg := range []*rpc.StrategyOrderLeg{&roll.Sell, &roll.Buy} {
		if err := s.resolveRollLeg(ctx, pv, leg); err != nil {
			return s.previewLostSession(pv, err)
		}
	}
	pv.permissionBinding = s.reduceFillBinding()
	var connector *ibkrlib.Connector
	var session ibkrlib.ConnectorSessionBinding
	if a := pv.previewAuthority; a != nil {
		connector, session = a.connector, a.session
	}
	var buyHeld float64
	pv.positionAuthority, buyHeld, err = s.readRollPositions(ctx, connector, session, pv.status, roll.Sell.Contract, roll.Buy.Contract, pv.p.Quantity)
	if err != nil {
		return s.previewLostSession(pv, previewStageRefusal(previewPositionUnavailableCode, err))
	}
	qty := float64(pv.p.Quantity)
	roll.Sell.Before, roll.Sell.After = pv.positionAuthority.Impact.Before, pv.positionAuthority.Impact.Before-qty
	roll.Buy.Before, roll.Buy.After = buyHeld, buyHeld+qty
	pv.position = optionroll.Impact(roll)
	pv.positionAuthority.Impact = pv.position

	quotes := make([]rpc.OrderQuoteSnapshot, 0, 2)
	for _, leg := range roll.Legs() {
		quote, err := s.fetchPreviewQuoteBound(ctx, leg.Contract, pv.timeout, pv.previewAuthority)
		if err != nil {
			return s.previewLostSession(pv, previewStageRefusal(previewQuoteUnavailableCode, err))
		}
		quotes = append(quotes, quote)
	}
	roll.Sell.Mark, roll.Buy.Mark = rollMark(quotes[0]), rollMark(quotes[1])
	pv.quote, pv.limit, _, err = strategyPriceQuote(roll.Sell.Contract.Symbol, roll.Legs(), quotes, pv.p.LimitPrice)
	if err != nil {
		return previewStageRefusal(previewQuoteUnavailableCode, err)
	}
	if orderprice.Round(*pv.p.LimitPrice) != *pv.p.LimitPrice {
		return errBadRequest("the net price has more decimals than an option can trade at")
	}

	// The combination carries its options' contract size, so that every
	// reading of its value is quantity x size x net price.
	pv.contract = rpc.ContractParams{Symbol: roll.Sell.Contract.Symbol, SecType: "BAG", Exchange: "SMART", Currency: roll.Sell.Contract.Currency, Multiplier: roll.Sell.Contract.Multiplier}
	pv.action, pv.orderType, pv.tif, pv.strategy = rpc.OrderActionBuy, rpc.OrderTypeLMT, rpc.OrderTIFDay, rpc.OrderStrategyExplicitLimit
	pv.notional = qty * pv.limit * float64(orderbook.ContractMultiplier(pv.contract))
	if err := s.previewDraft(pv); err != nil {
		return err
	}
	pv.draft.Roll = &roll
	if _, err := s.confirmStagedRoll(ctx, pv.draft); err != nil {
		return s.previewLostSession(pv, refusePreviewCode(rollRefusedCode, errBadRequest("Canary cannot stage this roll: "+err.Error())))
	}
	return nil
}

// rollMark is a leg's midpoint when reviewed, zero when unknown.
func rollMark(q rpc.OrderQuoteSnapshot) float64 {
	if q.Midpoint == nil {
		return 0
	}
	return *q.Midpoint
}

// resolveRollLeg resolves one leg to its exact contract on the review's
// session and holds it to the route of a guaranteed US option combination,
// which judges each leg alone and allows two expiries.
func (s *Server) resolveRollLeg(ctx context.Context, pv *orderPreviewRun, leg *rpc.StrategyOrderLeg) error {
	timeZone := "US/Eastern"
	var err error
	if pv.previewAuthority == nil {
		// Reached under a test seam only (captureOrderPreviewBrokerAuthority).
		leg.Contract, err = s.resolvePreviewOrderContract(ctx, nil, leg.Contract, pv.timeout)
	} else {
		leg.Contract, timeZone, err = s.resolveStrategyLeg(ctx, pv.previewAuthority, leg.Contract, pv.timeout)
	}
	if err != nil {
		return previewStageRefusal(previewContractUnresolvedCode, err)
	}
	if !guaranteedUSOptionComboLeg(leg.Contract, timeZone) {
		return refusePreviewCode(rollRefusedCode, errBadRequest("Canary stages a roll of US options with 100 shares a contract only; place this one yourself in TWS"))
	}
	return nil
}
