// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/bondfacts"
	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/fillquotes"
	"github.com/osauer/canary/v5/internal/daemon/optionroll"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/daemon/ruleresult"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The stages of previewOrder, in the order it runs them. Each returns the
// refusal that ends the preview, or nil. The order is part of the contract:
// it decides which refusal a caller sees when several apply and which broker
// requests have been made by then.

// previewTradingStatus reads the trading gate the preview runs under: the
// staging gate for a staging review, the trading gate otherwise. It refuses
// a staging review the staging gate does not admit, then when trading is
// disabled, when the gate is blocked (with the gate's own blockers), and when
// no token signer is configured, in that order and before the request itself
// is looked at.
func (s *Server) previewTradingStatus(pv *orderPreviewRun) error {
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	pv.status = s.tradingStatus(ep)
	if pv.p.Stage {
		// A staging review runs on the staging gate: the account staging is
		// tied to stands in where config.toml does not enable trading.
		var err error
		if pv.status, err = s.stagingStatusForReview(ep); err != nil {
			return refusePreviewCode(orderStagingRefusedCode, err)
		}
	}
	if pv.status.Mode == config.TradingModeDisabled {
		return refusePreviewCode("trading_disabled", fmt.Errorf("%w: set [trading].mode to paper or live before order preview", ErrTradingDisabled))
	}
	if pv.status.Blocked {
		return refusePreview(fmt.Errorf("%w: %s", ErrTradingDisabled, firstTradingBlockerMessage(pv.status.Blockers)), pv.status.Blockers...)
	}
	if s.orders.orderTokens == nil {
		return refusePreviewCode(previewTokenUnavailableCode, fmt.Errorf("%w: order preview token signer is unavailable", ErrTradingDisabled))
	}
	// Bound to the same snapshot pv.status was built from: previewMintToken
	// refuses any preview the trading controls changed under.
	pv.tradingControlGeneration = pv.status.TradingControlGeneration
	return nil
}

// previewTokenScope decides what the preview's token may do: place a new
// order, modify the open order ReplaceID names, or stage. A modification is
// refused unless the build can write to the broker and the target is open,
// modify-eligible and has an exact contract ID; pv.replaceView is that
// target. A staging review is refused for a modification and for any shape
// validateStageOrderRequest does not stage. No broker request is made.
func (s *Server) previewTokenScope(pv *orderPreviewRun) error {
	pv.scope = rpc.OrderTokenScopePlace
	replaceID := strings.TrimSpace(pv.p.ReplaceID)
	if replaceID != "" {
		if !pv.status.CanWrite {
			return fmt.Errorf("%w: broker modify is not available", ErrTradingDisabled)
		}
		view, err := s.openOrderViewForWrite(replaceID, pv.status)
		if err != nil {
			return err
		}
		if !view.ModifyEligible {
			return errBadRequest("replacement preview target is not modify-eligible")
		}
		if view.ConID <= 0 {
			return errBadRequest("replacement preview target has no exact positive contract identity")
		}
		pv.scope = rpc.OrderTokenScopeModify
		pv.replaceView = view
	}
	if strings.TrimSpace(pv.p.BuyBackOf) != "" && !pv.p.Stage {
		return errBadRequest("only a staged order can replace a staged sale")
	}
	if pv.p.Roll != nil && !pv.p.Stage {
		return errBadRequest("a roll is only ever staged in TWS")
	}
	if pv.p.Stage {
		if pv.scope != rpc.OrderTokenScopePlace {
			return errBadRequest("a staged order is always a new order; change an existing one in TWS")
		}
		if err := validateStageOrderRequest(pv.p); err != nil {
			return err
		}
		pv.scope = rpc.OrderTokenScopeStage
	}
	return nil
}

// previewRequest validates the request on its own terms and sets the action
// and the contract as asked for: a bond named by identifier, or a normalised
// contract with a positive quantity. Bond and conversion (CASH) terms are
// checked against the security type, and a modification takes its contract
// from the order it replaces. No broker request is made.
func (s *Server) previewRequest(pv *orderPreviewRun) error {
	var err error
	pv.action, err = normalizeOrderAction(pv.p.Action)
	if err != nil {
		return err
	}
	// A bond named by identifier (bond-orders.md) resolves its contract and
	// quantity from the line on the broker session below.
	if pv.p.BondOrder != nil {
		req, err := validatePreviewBondRequest(pv.p, pv.scope == rpc.OrderTokenScopeModify)
		if err != nil {
			return err
		}
		pv.bondRequest = &req
		pv.contract = rpc.ContractParams{SecType: req.secType, Exchange: "SMART", Currency: req.currency}
	} else {
		pv.contract, err = normalizePreviewContract(pv.p.Contract)
		if err != nil {
			return err
		}
		if pv.p.Quantity <= 0 {
			return errBadRequest("quantity must be positive")
		}
	}
	pv.isBond = ibkrlib.IsBillOrBond(pv.contract.SecType)
	if pv.isBond && pv.bondRequest == nil {
		if err := validatePreviewBondParams(pv.p, pv.scope == rpc.OrderTokenScopeModify); err != nil {
			return err
		}
	}
	pv.isFX = strings.EqualFold(pv.contract.SecType, "CASH")
	switch {
	case pv.isFX:
		if err := validatePreviewFXParams(pv.p, pv.scope == rpc.OrderTokenScopeModify); err != nil {
			return err
		}
	case pv.p.FX != nil:
		return errBadRequest("conversion terms apply to a CASH preview only")
	}
	if pv.scope == rpc.OrderTokenScopeModify {
		pv.contract = modifyContractForView(pv.replaceView, pv.contract)
	}
	return nil
}

// previewSessionRefusals refuses, before any broker request, an order its
// market's calendar rules out now: pricing that needs an open session, an
// outside-hours mark the session does not serve, a currency conversion
// outside its window and an index future outside its session. Each rule
// reads the order clock for itself.
func (s *Server) previewSessionRefusals(pv *orderPreviewRun) error {
	if err := s.previewMarketClosedRefusal(pv.contract, pv.p.OrderType, pv.p.Strategy, pv.p.LimitPrice, pv.p.Trail, s.orderNow()); err != nil {
		return err
	}
	if err := s.outsideHoursRefusal(pv.contract, pv.p.OrderType, pv.p.OutsideRTH || (pv.scope == rpc.OrderTokenScopeModify && pv.replaceView.OutsideRTH), s.orderNow()); err != nil {
		return err
	}
	if pv.isFX {
		if err := currencyLevelingSessionRefusal(s.orderNow()); err != nil {
			return err
		}
	}
	pv.isFuture = strings.EqualFold(pv.contract.SecType, "FUT")
	if pv.isFuture {
		if err := s.indexFutureSessionRefusal(s.orderNow()); err != nil {
			return err
		}
	}
	return nil
}

// previewResolveContract pins the broker session the rest of the preview is
// bound to (pv.previewAuthority, nil only under a test seam) and resolves the
// contract on it. A bond also yields its terms, its order rules and, when
// named by identifier, its quantity, and is refused outside its trading
// session; any other contract is judged by the outside-hours rule again, now
// that its listing is known. An unavailable gateway or an unresolved contract
// refuses the preview.
func (s *Server) previewResolveContract(ctx context.Context, pv *orderPreviewRun) error {
	pv.timeout = orderPreviewTimeout(pv.p.TimeoutMs)
	var err error
	pv.previewAuthority, err = s.captureOrderPreviewBrokerAuthority()
	if err != nil {
		return previewStageRefusal("gateway_unavailable", err)
	}
	if pv.isBond {
		var terms rpc.OrderBondTerms
		var session *rpc.BondSession
		if pv.bondRequest != nil {
			var quantity int
			pv.contract, terms, pv.bondRules, session, quantity, err = s.resolvePreviewBondRequest(ctx, pv.previewAuthority, pv.action, *pv.bondRequest, min(pv.timeout, bondline.DetailsWait))
			pv.p.Quantity = quantity
		} else {
			pv.contract, terms, pv.bondRules, session, err = s.resolvePreviewBondContract(ctx, pv.previewAuthority, pv.contract, *pv.p.Bond, min(pv.timeout, bondline.DetailsWait))
		}
		if err != nil {
			return previewStageRefusal(previewContractUnresolvedCode, err)
		}
		if err := bondSessionRefusal(session, s.orderNow()); err != nil {
			return err
		}
		if pv.previewAuthority != nil {
			projection, ok := pv.previewAuthority.connector.CapturePortfolioProjectionForSession(pv.previewAuthority.session)
			if !ok {
				return previewStageRefusal(previewContractUnresolvedCode, brokerSessionChangedError("during bond contract details"))
			}
			pv.contract.Symbol = heldBondSymbol(projection.Positions, pv.contract, terms)
		}
		terms.FaceValue = float64(pv.p.Quantity) * terms.FacePerUnit
		pv.bondTerms = &terms
	} else {
		pv.contract, err = s.resolvePreviewOrderContract(ctx, pv.previewAuthority, pv.contract, pv.timeout)
		if err != nil {
			return previewStageRefusal(previewContractUnresolvedCode, err)
		}
		if err := s.outsideHoursRefusal(pv.contract, pv.p.OrderType, pv.p.OutsideRTH || (pv.scope == rpc.OrderTokenScopeModify && pv.replaceView.OutsideRTH), s.orderNow()); err != nil {
			return err
		}
	}
	if pv.contract.MinTick <= 0 && pv.previewAuthority == nil && !pv.isBond {
		// Socket-free unit seams retain the historical helper. Production uses
		// the min tick returned by the exact session-bound resolver and lets
		// pricing's static grid handle an explicitly omitted broker MinTick.
		pv.contract.MinTick = s.resolveContractMinTick(ctx, pv.contract, previewMinTickTimeout)
	}
	return nil
}

// previewPositionImpact reads what the order does to the held position, on
// the pinned session when there is one, and refuses when positions cannot be
// read: nothing below judges an order whose effect is unknown.
//
// Position impact resolves before the size caps so sell-side apparent exits
// can also pass the worst-case short/STO gates. The notional and option
// quantity caps are applied by validateOrderRiskAuthority, which also
// grants the only exemptions from them. A delta-reducing exit, a
// protective stock exit, a cash-sweep bill up to the sweep's own cap and
// an index future that passes its own rule are exempt from the notional
// cap; only the delta-reducing exit is also exempt from the option
// quantity cap. The two exit exemptions hold only when a current
// all-client open-order snapshot (reqAllOpenOrders) shows this order and
// every other working order in its direction staying within the held
// line.
func (s *Server) previewPositionImpact(ctx context.Context, pv *orderPreviewRun) error {
	var err error
	if pv.previewAuthority != nil {
		pv.positionAuthority, err = s.captureBoundOrderPositionAuthority(ctx, pv.previewAuthority.connector, pv.previewAuthority.session, pv.status, pv.contract, pv.action, pv.p.Quantity)
	} else {
		pv.positionAuthority, err = s.capturePreviewOrderPositionAuthority(ctx, pv.status, pv.contract, pv.action, pv.p.Quantity)
	}
	if err != nil {
		return previewStageRefusal(previewPositionUnavailableCode, err)
	}
	pv.position = pv.positionAuthority.Impact
	return nil
}

// previewOrderTerms settles the order type, time in force and trigger method,
// defaulting each as documented and freezing what a modification inherits
// from its open order. It refuses an unsupported order type, an Adaptive
// request the contract or order type cannot carry, a time in force other
// than DAY (or GTC on a trail), an index future outside its own rule, and a
// future the broker has denied permission for unless the order reduces or
// closes. The two future rules judge the position effect; the others keep
// their place after the position read, so an unreadable position is refused
// before a malformed order type or time in force.
func (s *Server) previewOrderTerms(pv *orderPreviewRun) error {
	pv.orderType = strings.ToUpper(strings.TrimSpace(pv.p.OrderType))
	if pv.orderType == "" {
		pv.orderType = rpc.OrderTypeLMT
	}
	pv.fixedChild = pv.scope == rpc.OrderTokenScopeModify && pv.orderType == "STP" && pv.replaceView.EntryLink != nil && pv.replaceView.EntryState == "active"
	if !supportedOrderType(pv.orderType) && !pv.fixedChild {
		return errBadRequest("order preview supports LMT, TRAIL, and TRAIL LIMIT orders only")
	}
	if pv.p.AdaptivePriority != "" && (pv.orderType != rpc.OrderTypeLMT || !slices.Contains([]string{"Normal", "Patient", "Urgent"}, pv.p.AdaptivePriority)) {
		return errBadRequest("Adaptive requires a limit order and Normal, Patient, or Urgent priority")
	}
	if refusal := adaptiveRefusal(pv.contract); pv.p.AdaptivePriority != "" && refusal != "" {
		return errBadRequest(refusal)
	}
	pv.tif = strings.ToUpper(strings.TrimSpace(pv.p.TIF))
	if pv.tif == "" && pv.scope == rpc.OrderTokenScopeModify {
		// Modify previews freeze TIF to the open order; defaulting to DAY here
		// would reject every GTC protective-trail replacement at the draft gate.
		pv.tif = strings.ToUpper(strings.TrimSpace(pv.replaceView.TIF))
	}
	if pv.tif == "" {
		pv.tif = rpc.OrderTIFDay
	}
	if pv.tif != rpc.OrderTIFDay && !(pv.tif == rpc.OrderTIFGTC && (orderprice.IsTrail(pv.orderType) || pv.fixedChild)) {
		return errBadRequest("order preview supports DAY time-in-force, or GTC for TRAIL and TRAIL LIMIT orders")
	}
	var err error
	pv.triggerMethod, err = previewOrderTriggerMethod(pv.orderType, pv.contract, pv.p.TriggerMethod)
	if err != nil {
		return err
	}
	if pv.scope == rpc.OrderTokenScopeModify && pv.p.TriggerMethod == rpc.OrderTriggerMethodDefault {
		pv.triggerMethod = pv.replaceView.TriggerMethod
	}
	if pv.isFuture {
		if err := indexFuturePreviewRefusal(pv.p, pv.scope, pv.action, pv.orderType, pv.tif, pv.position); err != nil {
			return err
		}
	}
	if pv.isFuture {
		if b := s.brokerPermissionBlocker(pv.contract); b != nil && pv.position.Effect != rpc.OrderPositionEffectReduce && pv.position.Effect != rpc.OrderPositionEffectClose {
			return refusePreview(errBadRequest(b.Message), *b)
		}
	}
	return nil
}

// previewFetchQuote reads the quote the order is priced from: the conversion
// quote for a currency pair, both sides for a limit Canary prices from the
// bid and ask, the standard preview quote otherwise. A quote that does not
// arrive, or is not fit to price from, refuses the preview.
func (s *Server) previewFetchQuote(ctx context.Context, pv *orderPreviewRun) error {
	var err error
	switch {
	case pv.isFX:
		pv.quote, err = s.fetchPreviewFXQuote(ctx, pv.previewAuthority, pv.contract, pv.timeout)
	case !pv.fixedChild && !pv.isBond && previewPricesFromSides(pv.p):
		pv.quote, err = s.fetchPreviewSidesQuote(ctx, pv.contract, pv.timeout, pv.previewAuthority)
	default:
		pv.quote, err = s.fetchPreviewQuoteBound(ctx, pv.contract, pv.timeout, pv.previewAuthority)
	}
	if err != nil {
		return previewStageRefusal(previewQuoteUnavailableCode, err)
	}
	return nil
}

// previewPrice prices the order by its strategy and sets its notional. Exactly
// one strategy applies, chosen in this order: an attached-stop replacement
// (quantity only), a currency conversion, a bond, an allowance limit, the
// request's own limit or trail, a bounded limit. A strategy the order type
// cannot carry, or a price the quote does not support, refuses the preview.
// A bond must also build as a valid bond order, its notional includes the
// accrued-interest bound, and a bond buy is refused on its yield rule.
func (s *Server) previewPrice(pv *orderPreviewRun) error {
	var err error
	var notionalPrice float64
	switch {
	case pv.basis.reviewed != nil:
		pv.strategy, pv.limit = pv.basis.reviewed.Strategy, pv.basis.reviewed.LimitPrice
		pv.allowance, err = reviewedLimitStands(*pv.basis.reviewed, pv.contract, pv.quote)
		notionalPrice = pv.limit
	case pv.fixedChild:
		if pv.p.LimitPrice != nil || pv.p.Trail != nil || pv.p.Bounded != nil || pv.p.Allowance != nil {
			return errBadRequest("attached stop replacement changes quantity only")
		}
		pv.strategy = rpc.OrderStrategyBrokerTrail
		notionalPrice, err = trailQuoteReferencePrice(pv.action, pv.quote)
	case pv.isFX:
		pv.strategy = rpc.OrderStrategyBoundedLimit
		pv.limit, err = fxBoundedLimitPrice(pv.action, pv.contract.MinTick, pv.quote, pv.p.FX.MaxSlippageBP)
		notionalPrice = pv.limit
		pv.fxTerms = rpc.CloneOrderFXTerms(pv.p.FX)
		pv.fxTerms.Bid, pv.fxTerms.Ask = cloneFloat64Ptr(pv.quote.Bid), cloneFloat64Ptr(pv.quote.Ask)
	case pv.isBond:
		pv.strategy = rpc.OrderStrategyPatientLimit
		pv.limit, err = bondPatientLimitPrice(pv.action, pv.contract.MinTick, pv.quote)
		notionalPrice = pv.limit
	case pv.p.Allowance != nil || strings.EqualFold(strings.TrimSpace(pv.p.Strategy), rpc.OrderStrategyAllowanceLimit):
		if pv.orderType != rpc.OrderTypeLMT || pv.p.Trail != nil || pv.p.Bounded != nil {
			err = errBadRequest("allowance-limit strategy prices LMT orders only")
			break
		}
		pv.strategy = rpc.OrderStrategyAllowanceLimit
		var reference float64
		pv.limit, reference, err = allowanceLimitPrice(pv.action, pv.p.Allowance, pv.p.LimitPrice, pv.contract, pv.quote)
		notionalPrice = pv.limit
		if err == nil {
			pv.allowance = &rpc.OrderAllowanceLimit{Pct: pv.p.Allowance.Pct, Reference: reference}
		}
	case pv.p.Bounded == nil && !strings.EqualFold(strings.TrimSpace(pv.p.Strategy), rpc.OrderStrategyBoundedLimit):
		pv.strategy, pv.limit, pv.trail, notionalPrice, err = previewOrderPricing(pv.action, pv.orderType, pv.p.Strategy, pv.p.LimitPrice, pv.p.Trail, pv.contract, pv.quote)
	case pv.orderType != rpc.OrderTypeLMT || pv.p.Trail != nil:
		err = errBadRequest("bounded-limit strategy prices LMT orders only")
	default:
		pv.strategy = rpc.OrderStrategyBoundedLimit
		pv.limit, err = boundedLimitPrice(pv.action, pv.p.Bounded, pv.p.LimitPrice, pv.contract, pv.quote)
		notionalPrice = pv.limit
	}
	if err != nil {
		return err
	}
	pv.notional = float64(pv.p.Quantity) * notionalPrice * float64(orderbook.ContractMultiplier(pv.contract))
	if pv.isBond {
		// Built through the one bond order shape, which refuses a quantity off
		// the line's size grid or a price off its minimum tick.
		if _, _, err := ibkrlib.NewBondLimitOrder(*previewIBKRContract(pv.contract), pv.bondRules, pv.action, pv.p.Quantity, pv.limit); err != nil {
			return refusePreviewCode(previewBondOrderInvalidCode, errBadRequest(err.Error()))
		}
		// A buy named by identifier also pays accrued interest, bounded by
		// one year of coupon (zero on a sweep row and on a sale).
		pv.notional = bondOrderNotional(pv.p.Quantity, pv.bondTerms, pv.limit) + pv.bondTerms.AccruedBound
		if pv.action == rpc.OrderActionBuy {
			if err := bondBuyYieldRefusal(pv.limit, pv.bondTerms, s.orderNow()); err != nil {
				return err
			}
			bondfacts.StateBuyRisk(pv.bondTerms, pv.limit, pv.contract.Currency, s.orderNow())
		}
	}
	return nil
}

// previewDraft stamps the preview's time and builds the draft every later
// stage judges, signs and records. A modification is refused here when the
// draft changes what a modification may not change, or when a protective
// order's new quantity does not match the position.
func (s *Server) previewDraft(pv *orderPreviewRun) error {
	pv.now = time.Now().UTC()
	if s.now != nil {
		pv.now = s.now().UTC()
	}
	pv.draft = rpc.OrderDraft{
		AttachedStop:     pv.p.AttachedStop,
		AdaptivePriority: pv.p.AdaptivePriority,
		Action:           pv.action,
		Contract:         pv.contract,
		Quantity:         pv.p.Quantity,
		OrderType:        pv.orderType,
		LimitPrice:       pv.limit,
		Trail:            pv.trail,
		TriggerMethod:    pv.triggerMethod,
		TIF:              pv.tif,
		OutsideRTH:       pv.p.OutsideRTH,
		Strategy:         pv.strategy,
		OrderRef:         previewOrderRef(pv.now),
		OpenClose:        orderbook.OrderOpenCloseForEffect(pv.position.Effect),
		Source:           strings.TrimSpace(pv.p.Source),
		RegisterEntry:    pv.p.RegisterEntry,
		Bond:             pv.bondTerms,
		FX:               pv.fxTerms,
		Allowance:        pv.allowance,
	}
	if pv.fixedChild {
		pv.draft.EntryLink = pv.replaceView.EntryLink
		pv.draft.FixedStopPrice = pv.replaceView.FixedStopPrice
		pv.draft.OpenClose = "C"
	}
	if pv.scope == rpc.OrderTokenScopeModify {
		if err := s.validateModifyDraft(pv.replaceView, pv.draft); err != nil {
			return err
		}
		// Position-mismatch gate: position.Before is this preview's fresh
		// positions read (the preview already failed closed above if
		// positions were unavailable).
		if err := s.validateProtectiveModifyQuantity(pv.replaceView, pv.draft, pv.position.Before); err != nil {
			return err
		}
	}
	return nil
}

// previewRiskGates applies Canary's own limits, all before the broker is
// asked: the notional in base currency must be known, a hand-placed order
// must not leave a short uncovered, a buy that names a staged sale must buy
// it back, the order limits in force must admit the
// order (with their documented exemptions), the mandate's premium limits
// must be readable and hold, the drawdown brake must not refuse it, and the
// mandate budget must not refuse it. The first that fails wins. The brake's
// and the mandate's warnings are kept for the result.
func (s *Server) previewRiskGates(ctx context.Context, pv *orderPreviewRun) error {
	var err error
	pv.notionalAuthority, err = s.captureOrderNotionalAuthority(ctx, pv.previewAuthority, pv.notional, pv.contract.Currency, pv.positionAuthority.BaseCurrency, pv.timeout)
	if err != nil {
		return previewStageRefusal(previewNotionalUnavailableCode, err)
	}
	var replaceTarget orderPreviewReplaceTarget
	if pv.scope == rpc.OrderTokenScopeModify {
		replaceTarget = replaceTargetFromView(pv.replaceView)
	}
	exitInventory := s.captureProtectiveExitInventory(ctx, pv.status, pv.draft, pv.position, replaceTarget)
	pv.limits = s.orderLimitsInForceForPreview(ctx, pv.positionAuthority.BaseCurrency)
	if err := s.uncoveredShortRefusal(ctx, pv.status, pv.draft, pv.position, pv.p.HandPlaced, replaceTarget); err != nil {
		return err
	}
	if err := s.previewBuyBack(ctx, pv); err != nil {
		return err
	}
	mandateDraft := pv.draft
	if pv.scope == rpc.OrderTokenScopeModify {
		mandateDraft.OrderRef = pv.replaceView.OrderRef
	}
	pv.brakeWarnings, pv.mandateWarning, err = s.evaluatePreviewRiskAndMandateGates(ctx, pv.status, pv.draft, mandateDraft, pv.position, pv.positionAuthority.BaseCurrency, pv.limits, pv.notionalAuthority, exitInventory, pv.scope == rpc.OrderTokenScopeStage)
	return err
}

// evaluatePreviewRiskAndMandateGates runs the common post-limit order risk,
// mandate option-premium, drawdown-brake, and mandate-budget gates shared by
// single-order and strategy-group previews.
func (s *Server) evaluatePreviewRiskAndMandateGates(ctx context.Context, status rpc.TradingStatus, draft, mandateDraft rpc.OrderDraft, position rpc.OrderPositionImpact, baseCurrency string, limits risk.OrderLimitsInForce, notionalAuthority orderNotionalAuthority, exitInventory protectiveExitInventory, staging bool) ([]rpc.DataWarning, *rpc.DataWarning, error) {
	deltaEvidence := s.captureDeltaReductionEvidence(ctx, status, draft, position, limits, notionalAuthority)
	if err := validateOrderRiskAuthority(s.buyBackOrderCaps(limits, notionalAuthority.BaseNotional, draft, position, staging), draft, position, notionalAuthority, baseCurrency, exitInventory, deltaEvidence); err != nil {
		return nil, nil, refusePreview(errBadRequest(err.Error()), orderRiskLimitBlocker(limits, err))
	}
	// Read broker inventory and correlated fill quantities outside the wire lock.
	if _, err := s.prepareMandatePremium(ctx, mandateDraft, position); err != nil {
		return nil, nil, refusePreview(errBadRequest("Mandate premium: "+err.Error()), rpc.TradingBlocker{Code: rpc.MandatePremiumBlockerCode, Message: "Mandate premium: " + err.Error(), Action: "Refresh orders and positions before adding option premium."})
	}
	brake, brakeWarnings := s.riskPolicyBrakeFor(mandateDraft, position, staging, s.stagedRollPasses(draft, limits, notionalAuthority.BaseNotional, staging))
	if brake != nil {
		return nil, nil, refusePreview(errBadRequest(brake.Message), *brake)
	}
	mandateBlocker, mandateWarning := s.mandateBudgetJudgement(mandateDraft, position)
	if mandateBlocker != nil {
		return nil, nil, refusePreview(errBadRequest(mandateBlocker.Message), *mandateBlocker)
	}
	return brakeWarnings, mandateWarning, nil
}

// previewWhatIf asks the broker what the order would do, once: for a
// modification against the open order, otherwise as a new order. It creates
// no order. A request that fails refuses the preview; an answer the broker
// did not accept is kept and judged later. pv.permissionAt is read first so
// the permission evidence is dated before the answer.
func (s *Server) previewWhatIf(ctx context.Context, pv *orderPreviewRun) error {
	pv.permissionAt = s.nowUTC()
	var err error
	if pv.scope == rpc.OrderTokenScopeModify {
		pv.whatIf, err = s.fetchModifyPreviewWhatIfBound(ctx, pv.status, pv.replaceView, pv.draft, pv.timeout, pv.previewAuthority)
	} else {
		pv.whatIf, err = s.fetchPreviewWhatIfBound(ctx, pv.status, pv.draft, pv.timeout, pv.previewAuthority)
	}
	if err != nil {
		return previewStageRefusal(previewWhatIfFailedCode, err)
	}
	return nil
}

// previewBrokerAnswerGates applies the checks that wait for the broker's
// answer. A staging review must be a stageable draft with no staged order
// already waiting on the underlying; a hand-placed order is refused while a
// staged one waits. The broker session must still be the pinned one. The
// answer then updates what Canary knows of the account's trading
// permissions, and a denied permission refuses anything but a reduction or
// close. A bond buy named by identifier is refused when the broker's margin
// figure disagrees with the order's value.
func (s *Server) previewBrokerAnswerGates(ctx context.Context, pv *orderPreviewRun) error {
	if pv.scope == rpc.OrderTokenScopeStage {
		if err := validateStageOrderDraft(pv.draft); err != nil {
			return err
		}
		if waiting, ok := s.orders.orderStaging.snapshot().waitingFor(pv.draft.Contract.Symbol, pv.draft.Contract.Currency, pv.status.Account, s.orderNow()); ok {
			return refusePreviewCode(orderStagingRefusedCode, errStagedSameUnderlying(waiting))
		}
	} else if stagedRefusalApplies(pv.p.HandPlaced, pv.scope, pv.draft.Source) {
		if err := s.handPlacedStagedRefusal(pv.draft, pv.scope, pv.replaceView.Quantity); err != nil {
			return refusePreviewCode(stagedOrderWaitingCode, errBadRequest(err.Error()))
		}
	}
	if pv.previewAuthority != nil && !s.orderPreviewBrokerAuthorityCurrent(pv.previewAuthority) {
		return refusePreviewCode(previewBrokerSessionChangedCode, brokerSessionChangedError("during permission preview"))
	}
	// Non-futures permissions are learned only from requested previews. Let
	// their fresh WhatIf answer replace an old denial before applying it;
	// an inconclusive answer keeps the denial and cannot mint a token.
	// Modification previews supply the same permission evidence; an
	// accepted reduce or close supplies none.
	s.noteBoundBrokerPermissionPreview(ctx, pv.status, pv.draft, pv.positionAuthority, pv.previewAuthority, pv.permissionBinding, pv.whatIf, pv.permissionAt)
	if b := s.brokerPermissionBlocker(optionroll.PermissionContract(pv.draft)); b != nil && pv.position.Effect != rpc.OrderPositionEffectReduce && pv.position.Effect != rpc.OrderPositionEffectClose {
		return refusePreview(errBadRequest(b.Message), *b)
	}
	if pv.bondRequest != nil && pv.action == rpc.OrderActionBuy && pv.whatIf.Status == rpc.OrderWhatIfStatusAccepted {
		// The order unit is an assumption (A5); the broker's own margin figure
		// must agree with the order's value before a token is minted.
		if message, ok := bondWhatIfUnitCheck(pv.whatIf, pv.bondTerms, pv.notional, pv.notionalAuthority.BaseNotional, pv.contract.Currency, pv.positionAuthority.BaseCurrency); !ok {
			return refusePreview(errBadRequest(message), rpc.TradingBlocker{Code: previewBondUnitMismatchCode, Message: message,
				Action: "Do not buy: the bond's order unit may not be what Canary assumes. Keep the preview output for the fix."})
		}
	}
	return nil
}

// previewStockAdd reviews a buy that adds to a stock position, when asked to
// or when the policy requires it, and attaches the review to the draft. It
// refuses an Add on a modification, an Add its review holds, a position that
// changed since it was read, and a staged Add whose review carries warnings.
// An attached stop is accepted only on a new placed Add that passes the
// protected-add check, and turns the token's scope into a protected add.
func (s *Server) previewStockAdd(ctx context.Context, pv *orderPreviewRun) error {
	if pv.p.Add || s.stockAddRequired(pv.draft, pv.position) {
		if pv.scope != rpc.OrderTokenScopePlace && pv.scope != rpc.OrderTokenScopeStage {
			return errBadRequest("An Add order needs a new exact review; modification is not supported")
		}
		evidence, addErr := s.validateStockAddDraft(ctx, pv.draft, pv.whatIf)
		if addErr != nil {
			return refusePreviewCode("stock_add_held", addErr)
		}
		if evidence.input.CurrentQuantity != pv.position.Before {
			return refusePreviewCode("stock_add_changed", fmt.Errorf("position changed while preparing Add"))
		}
		pv.draft.Add = &evidence.review
		if pv.scope == rpc.OrderTokenScopeStage && len(pv.draft.Add.Plan.Warnings) > 0 {
			// A placed Add needs its warnings acknowledged by the person; a
			// staged one has nobody to ask before it is written.
			return refusePreviewCode(orderStagingRefusedCode, fmt.Errorf("%w: this buy adds to a position and its review carries warnings; place it yourself in TWS", errStagingRefused))
		}
	}
	if pv.p.AttachedStop != nil {
		if pv.scope != rpc.OrderTokenScopePlace || pv.draft.Add == nil {
			return errBadRequest("attached stop requires a new stock Add review")
		}
		if err := s.validateProtectedStockAdd(ctx, pv.previewAuthority, pv.draft); err != nil {
			return err
		}
		pv.scope = rpc.OrderTokenScopeProtectedAdd
	}
	return nil
}

// previewRulebookWarnings reads the canonical Rulebook warnings for the draft
// before previewMintToken checks the trading-control generation, so a freeze
// committed while the Rulebook evaluates still refuses the preview without
// minting a token or recording a previewed event. A basket's legs share one
// evaluation; the warnings are always this draft's and this position's own.
func (s *Server) previewRulebookWarnings(ctx context.Context, pv *orderPreviewRun) {
	var rules *rpc.RulesResult
	if pv.basis.rules != nil {
		rules = pv.basis.rules()
	} else {
		rules = s.rulesForPreview(ctx)
	}
	pv.rulebookWarnings = ruleresult.PreviewWarnings(rules, pv.draft, pv.position)
}

// previewMintToken signs the preview. Immediately before, it refuses when the
// broker session is no longer the pinned one or the trading controls changed
// since previewOrder read their generation. The token binds the scope, the account, mode,
// endpoint and client ID, the draft, quote, position, notional and WhatIf
// answer, and the evidence each was judged on.
func (s *Server) previewMintToken(pv *orderPreviewRun) error {
	if pv.previewAuthority != nil && !s.orderPreviewBrokerAuthorityCurrent(pv.previewAuthority) {
		return refusePreviewCode(previewBrokerSessionChangedCode, brokerSessionChangedError("before preview token mint"))
	}
	if _, currentControlGeneration := s.effectiveTradingControlSnapshot(); currentControlGeneration != pv.tradingControlGeneration {
		return refusePreviewCode(tradingControlsChangedBlockerCode, fmt.Errorf("%w: trading controls changed during preview; refresh and retry", ErrTradingDisabled))
	}
	var err error
	pv.token, pv.tokenID, pv.expiresAt, err = s.orders.orderTokens.mint(orderPreviewTokenPayload{
		Scope:                    pv.scope,
		Mode:                     pv.status.Mode,
		Account:                  pv.status.Account,
		Endpoint:                 pv.status.Endpoint,
		ClientID:                 pv.status.ClientID,
		Draft:                    pv.draft,
		Quote:                    pv.quote,
		Position:                 pv.position,
		HandPlaced:               pv.p.HandPlaced,
		BrokerSession:            pv.previewAuthority.tokenSession(),
		PortfolioGeneration:      pv.positionAuthority.Generation,
		PortfolioAccount:         pv.positionAuthority.Health.Account,
		PortfolioEvidenceAt:      pv.positionAuthority.EvidenceAt,
		BaseCurrency:             pv.positionAuthority.BaseCurrency,
		BaseCurrencyProvenance:   pv.positionAuthority.BaseCurrencyProvenance,
		TradingControlGeneration: pv.tradingControlGeneration,
		Notional:                 pv.notional,
		NotionalAuthority:        pv.notionalAuthority,
		WhatIf:                   pv.whatIf,
		WhatIfStatus:             pv.whatIf.Status,
		Replace:                  replaceTargetFromView(pv.replaceView),
	})
	if err != nil {
		return refusePreviewCode(previewTokenUnavailableCode, fmt.Errorf("%w: %v", ErrTradingDisabled, err))
	}
	return nil
}

// previewRecord appends the previewed event to the order journal. A preview
// that cannot be recorded is refused, though its token is already minted: the
// caller never receives it.
func (s *Server) previewRecord(pv *orderPreviewRun) error {
	ev := orderJournalHeaderForDraft(pv.draft, orderbook.OrderJournalEventPreviewed, pv.status, pv.tokenID, pv.now)
	ev.Message = previewWhatIfJournalMessage(pv.whatIf)
	ev.Quote = fillquotes.QuoteAtEvent(pv.quote, pv.now)
	if err := s.orders.orderJournal.Append(ev); err != nil {
		return refusePreviewCode("order_journal_unavailable", fmt.Errorf("%w: append preview journal: %v", ErrTradingDisabled, err))
	}
	return nil
}

func orderJournalHeaderForDraft(draft rpc.OrderDraft, eventType string, status rpc.TradingStatus, tokenID string, at time.Time) orderbook.OrderJournalEvent {
	return orderbook.OrderJournalEvent{
		At:               at,
		Type:             eventType,
		AdaptivePriority: draft.AdaptivePriority,
		Add:              rpc.CloneAddReview(draft.Add),
		OrderRef:         draft.OrderRef,
		PreviewTokenID:   tokenID,
		ClientID:         status.ClientID,
		Account:          status.Account,
		Endpoint:         status.Endpoint,
		Mode:             status.Mode,
		Symbol:           draft.Contract.Symbol,
		SecType:          draft.Contract.SecType,
		ConID:            draft.Contract.ConID,
		Exchange:         draft.Contract.Exchange,
		PrimaryExch:      draft.Contract.PrimaryExch,
		Currency:         draft.Contract.Currency,
		LocalSymbol:      draft.Contract.LocalSymbol,
		TradingClass:     draft.Contract.TradingClass,
		Expiry:           draft.Contract.Expiry,
		Strike:           draft.Contract.Strike,
		Right:            draft.Contract.Right,
		Multiplier:       draft.Contract.Multiplier,
		Action:           draft.Action,
		OrderType:        draft.OrderType,
		TIF:              draft.TIF,
		TriggerMethod:    draft.TriggerMethod,
		OutsideRTH:       draft.OutsideRTH,
		Quantity:         float64(draft.Quantity),
		LimitPrice:       draft.LimitPrice,
		Trail:            orderbook.CloneTrailSpec(draft.Trail),
		OpenClose:        draft.OpenClose,
		StrategyGroup:    draft.StrategyGroup,
		Roll:             draft.Roll,
		Source:           draft.Source,
	}
}

// previewResult assembles what the caller sees. Warnings keep a fixed order:
// the quote's, the Add review's, the broker's WhatIf answer, the
// outside-hours note, the rulebook's, the drawdown brake's, the mandate's. A
// preview is submit-eligible only with a minted token and a WhatIf the
// broker accepted.
func (s *Server) previewResult(pv *orderPreviewRun) *rpc.OrderPreviewResult {
	warnings := append([]rpc.DataWarning{}, pv.quote.Warnings...)
	if pv.draft.Add != nil {
		for _, warning := range pv.draft.Add.Plan.Warnings {
			warnings = append(warnings, rpc.DataWarning{Code: "add_" + warning.Code, Severity: "warning", Message: warning.Message})
		}
	}
	warnings = append(warnings, previewWhatIfWarnings(pv.whatIf)...)
	if pv.p.OutsideRTH {
		warnings = append(warnings, rpc.DataWarning{
			Code:     "outside_rth_requested",
			Severity: "info",
			Message:  "outside_rth=true was explicitly requested. On a US stock the order works before the open and after the close today and ends at 20:00 New York; it is not sent while it would work in the night session.",
		})
	}
	warnings = append(warnings, pv.rulebookWarnings...)
	warnings = append(warnings, pv.brakeWarnings...)
	if pv.mandateWarning != nil {
		warnings = append(warnings, *pv.mandateWarning)
	}
	tokenMinted := pv.token != "" && pv.tokenID != ""
	submitEligible := tokenMinted && pv.whatIf.Status == rpc.OrderWhatIfStatusAccepted && !pv.whatIf.RequiredForSubmit
	return buildOrderPreviewResult(pv.token, pv.tokenID, pv.scope, pv.expiresAt, tokenMinted, submitEligible, pv.status, pv.draft, pv.quote, pv.position, pv.notional, pv.notionalAuthority, pv.limits.CapBase, pv.whatIf, warnings, pv.now)
}

func buildOrderPreviewResult(token, tokenID, scope string, expiresAt time.Time, tokenMinted, submitEligible bool, status rpc.TradingStatus, draft rpc.OrderDraft, quote rpc.OrderQuoteSnapshot, position rpc.OrderPositionImpact, notional float64, notionalAuthority orderNotionalAuthority, maxNotional float64, whatIf rpc.OrderWhatIfResult, warnings []rpc.DataWarning, now time.Time) *rpc.OrderPreviewResult {
	return &rpc.OrderPreviewResult{
		PreviewToken:          token,
		PreviewTokenID:        tokenID,
		PreviewTokenScope:     scope,
		PreviewTokenExpiresAt: expiresAt,
		TokenMinted:           tokenMinted,
		SubmitEligible:        submitEligible,
		Executable:            submitEligible,
		Mode:                  status.Mode,
		Account:               status.Account,
		Endpoint:              status.Endpoint,
		ClientID:              status.ClientID,
		Draft:                 draft,
		Quote:                 quote,
		Position:              position,
		Notional:              notional,
		NotionalCurrency:      notionalAuthority.ContractCurrency,
		NotionalBase:          notionalAuthority.BaseNotional,
		BaseCurrency:          notionalAuthority.BaseCurrency,
		FXRate:                notionalAuthority.BasePerContract,
		FXEvidenceAt:          notionalAuthority.EvidenceAt,
		FXDataType:            notionalAuthority.DataType,
		FXSource:              notionalAuthority.Source,
		MaxNotional:           maxNotional,
		WhatIf:                whatIf,
		Warnings:              warnings,
		AsOf:                  now,
	}
}
