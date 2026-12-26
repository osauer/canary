// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/mandatebook"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	positionstrategy "github.com/osauer/canary/v5/internal/strategy"
)

// Strategy group orders. The grouping and who owns it are in the strategy
// package doc; the add and open gates are in strategy_add.go.
//
//   - Every operation is one IBKR BAG DAY limit order. Canary never falls
//     back to a sequence of single-leg orders. Only combinations under the
//     guaranteed-route policy (guaranteedUSOptionComboLeg) can be previewed
//     or submitted.
//   - close reverses every remaining leg in the group's ratio. reduce takes
//     whole strategy units; an operation that would distort a leg ratio is
//     refused.
//   - A preview token binds the whole draft (the group's id, revision and
//     position fingerprint, every leg), the account, mode and client, the
//     portfolio and trading-control generations, the quote and the WhatIf.
//     Submit refuses it when any bound value changed. A token is evidence,
//     not authority.
//   - A combination may fill fewer units than asked; that is valid while the
//     legs keep their ratio. Repricing needs a fresh preview. A roll done in
//     TWS is observed as a position change.
//   - The default sold strike's rule numbers live in the opportunity policy's
//     [add].spread table; a file without it uses Canary's default, marked
//     canary_default.

func (s *Server) handleStrategyPreview(ctx context.Context, req *rpc.Request) (*rpc.OrderPreviewResult, error) {
	var p rpc.StrategyPreviewParams
	if err := decodeFor(api.StrategyPreview, req.Params, &p); err != nil {
		return nil, err
	}
	return s.previewStrategyOrder(ctx, p)
}

// strategyPreviewRun carries one multi-leg BAG strategy preview from request
// validation and leg quote collection through risk/mandate evaluation, broker
// WhatIf, token minting, and journal recording.
type strategyPreviewRun struct {
	p                        rpc.StrategyPreviewParams
	status                   rpc.TradingStatus
	tradingControlGeneration uint64

	heldOptions map[int]float64
	opening     bool
	adding      bool
	group       rpc.PositionStrategy
	operation   string
	units       int
	tif         string

	timeout          time.Duration
	previewAuthority *orderPreviewBrokerAuthority
	draftGroup       *rpc.StrategyOrderDraft
	currency         string
	quote            rpc.OrderQuoteSnapshot
	limit            float64
	grossNotional    float64

	now               time.Time
	draft             rpc.OrderDraft
	positionAuthority orderPositionAuthority
	position          rpc.OrderPositionImpact
	notionalAuthority orderNotionalAuthority
	limits            risk.OrderLimitsInForce
	gateWarnings      []rpc.DataWarning
	whatIf            rpc.OrderWhatIfResult

	token     string
	tokenID   string
	expiresAt time.Time
}

func (s *Server) previewStrategyOrder(ctx context.Context, p rpc.StrategyPreviewParams) (*rpc.OrderPreviewResult, error) {
	if s == nil {
		return nil, ErrTradingDisabled
	}
	sp := &strategyPreviewRun{p: p}
	if err := s.strategyPreviewTradingGate(sp); err != nil {
		return nil, err
	}
	if err := s.strategyPreviewTargetGroup(ctx, sp); err != nil {
		return nil, err
	}
	if err := s.strategyPreviewResolveAndQuoteLegs(ctx, sp); err != nil {
		return nil, err
	}
	if err := s.strategyPreviewDraftAndPosition(ctx, sp); err != nil {
		return nil, err
	}
	if err := s.strategyPreviewRiskGates(ctx, sp); err != nil {
		return nil, err
	}
	if err := s.strategyPreviewWhatIfAndPostGates(ctx, sp); err != nil {
		return nil, err
	}
	if err := s.strategyPreviewMintAndRecord(sp); err != nil {
		return nil, err
	}
	return sp.strategyPreviewResult(), nil
}

// strategyPreviewTradingGate reads the trading gate and pins the starting
// trading-control generation before any broker positions or quotes are read.
func (s *Server) strategyPreviewTradingGate(sp *strategyPreviewRun) error {
	s.mu.Lock()
	ep := s.endpoint
	s.mu.Unlock()
	sp.status = s.tradingStatus(ep)
	if sp.status.Mode == config.TradingModeDisabled {
		return fmt.Errorf("%w: set [trading].mode to paper or live before strategy preview", ErrTradingDisabled)
	}
	if sp.status.Blocked {
		return fmt.Errorf("%w: %s", ErrTradingDisabled, firstTradingBlockerMessage(sp.status.Blockers))
	}
	if s.orders.orderTokens == nil {
		return fmt.Errorf("%w: order preview token signer is unavailable", ErrTradingDisabled)
	}
	sp.tradingControlGeneration = sp.status.TradingControlGeneration
	return nil
}

// strategyPreviewTargetGroup reads the current option book, resolves the held
// strategy group (or constructs an opening group), normalizes the operation and
// whole-unit count, and enforces DAY time-in-force.
func (s *Server) strategyPreviewTargetGroup(ctx context.Context, sp *strategyPreviewRun) error {
	positions, err := s.handlePositionsList(ctx, &rpc.Request{})
	if err != nil {
		return err
	}
	sp.heldOptions = make(map[int]float64, len(positions.Options))
	for _, row := range positions.Options {
		if row.ConID > 0 {
			sp.heldOptions[row.ConID] = row.Quantity
		}
	}
	// An open names its two contracts; nothing is held yet, so there is no
	// group to look up (strategy_open.go).
	sp.opening = strings.EqualFold(strings.TrimSpace(sp.p.Operation), rpc.StrategyOperationOpen)
	if sp.opening {
		sp.group, err = strategyOpenGroup(positions, sp.p)
	} else {
		sp.group, err = currentStrategyForPreview(positions.Strategies, sp.p.StrategyID, sp.p.ExpectedRevision)
	}
	if err != nil {
		return err
	}
	sp.operation, sp.units, err = normalizeStrategyOperation(sp.p.Operation, sp.p.Units, sp.group.Units)
	if err != nil {
		return err
	}
	sp.tif = strings.ToUpper(strings.TrimSpace(sp.p.TIF))
	if sp.tif == "" {
		sp.tif = rpc.OrderTIFDay
	}
	if sp.tif != rpc.OrderTIFDay {
		return errBadRequest("a strategy order supports DAY time-in-force only")
	}
	return nil
}

// strategyPreviewResolveAndQuoteLegs pins the current broker session, resolves
// every leg under the guaranteed US option combo route in one shared currency,
// fetches leg quotes, prices the combo, and validates debit-vertical rules on
// opens.
func (s *Server) strategyPreviewResolveAndQuoteLegs(ctx context.Context, sp *strategyPreviewRun) error {
	sp.timeout = orderPreviewTimeout(sp.p.TimeoutMs)
	var err error
	sp.previewAuthority, err = s.captureOrderPreviewBrokerAuthority()
	if err != nil {
		return err
	}
	if sp.previewAuthority == nil {
		return fmt.Errorf("%w: strategy preview requires one current broker session", ErrTradingDisabled)
	}
	sp.draftGroup = &rpc.StrategyOrderDraft{
		StrategyID: sp.group.ID, StrategyRevision: sp.group.Revision,
		PositionFingerprint: sp.group.PositionFingerprint,
		Operation:           sp.operation, Units: sp.units, UnitsBefore: sp.group.Units, UnitsAfter: sp.group.Units - sp.units,
		GuaranteedCombo: true,
		Legs:            make([]rpc.StrategyOrderLeg, 0, len(sp.group.Legs)),
	}
	// An add opens every leg further in the held direction, an open opens
	// every leg from flat; a close or reduction trades every leg back
	// toward flat.
	sp.adding = sp.operation == rpc.StrategyOperationAdd || sp.opening
	if sp.adding {
		sp.draftGroup.UnitsAfter = sp.group.Units + sp.units
	}
	quotes := make([]rpc.OrderQuoteSnapshot, 0, len(sp.group.Legs))
	for _, held := range sp.group.Legs {
		resolved, timeZone, err := s.resolveStrategyLeg(ctx, sp.previewAuthority, held.Contract, min(sp.timeout, previewMinTickTimeout))
		if err != nil {
			return err
		}
		if !guaranteedUSOptionComboLeg(resolved, timeZone) {
			return errBadRequest("this strategy has no broker-guaranteed combo route; Canary can describe it but will not submit it")
		}
		if sp.currency == "" {
			sp.currency = strings.ToUpper(strings.TrimSpace(resolved.Currency))
		} else if !strings.EqualFold(sp.currency, resolved.Currency) {
			return errBadRequest("strategy legs do not share one currency")
		}
		action := rpc.OrderActionSell
		if (held.Ratio < 0) != sp.adding {
			action = rpc.OrderActionBuy
		}
		quantity := orderbook.AbsOrderRatio(held.Ratio) * sp.units
		// The contract as the book holds it: a recorded strategy's leg may
		// sit beside more of the same contract held on its own.
		before := held.Quantity
		if q, ok := sp.heldOptions[held.Contract.ConID]; ok || sp.opening {
			before = q
		}
		after := before
		if action == rpc.OrderActionSell {
			after -= float64(quantity)
		} else {
			after += float64(quantity)
		}
		sp.draftGroup.Legs = append(sp.draftGroup.Legs, rpc.StrategyOrderLeg{
			Contract: resolved, Ratio: held.Ratio, Action: action, Quantity: quantity,
			Before: before, After: after,
		})
		quote, err := s.fetchPreviewQuoteBound(ctx, resolved, sp.timeout, sp.previewAuthority)
		if err != nil {
			return err
		}
		if sp.opening && quote.Bid != nil && quote.Ask != nil && positiveFinite(*quote.Bid) && positiveFinite(*quote.Ask) {
			sp.draftGroup.Legs[len(sp.draftGroup.Legs)-1].Mark = orderprice.Round((*quote.Bid + *quote.Ask) / 2)
		}
		quotes = append(quotes, quote)
	}
	sp.quote, sp.limit, sp.grossNotional, err = strategyPriceQuote(sp.group.Underlying, sp.draftGroup.Legs, quotes, sp.p.LimitPrice)
	if err != nil {
		return err
	}
	if sp.opening {
		if err := validateStrategyOpenVertical(sp.draftGroup, sp.limit); err != nil {
			return refusePreview(errBadRequest(err.Error()), rpc.TradingBlocker{Code: strategyOpenBlockerCode, Message: err.Error(), Action: "Choose a debit vertical: buy the option nearer the money and sell one further out, same expiry, for less than the strike width."})
		}
	}
	if sp.currency == "" {
		return errBadRequest("strategy has incomplete executable leg evidence")
	}
	return nil
}

// strategyPreviewDraftAndPosition builds the BAG DAY limit draft and captures
// bound strategy position authority on the pinned broker session.
func (s *Server) strategyPreviewDraftAndPosition(ctx context.Context, sp *strategyPreviewRun) error {
	sp.now = s.orderNow()
	sp.draft = rpc.OrderDraft{
		Action:   rpc.OrderActionSell,
		Contract: rpc.ContractParams{Symbol: sp.group.Underlying, SecType: "BAG", Exchange: "SMART", Currency: sp.currency},
		Quantity: sp.units, OrderType: rpc.OrderTypeLMT, LimitPrice: sp.limit, TIF: sp.tif,
		Strategy: "group-close", OrderRef: previewOrderRef(sp.now), OpenClose: "C",
		Source: strings.TrimSpace(sp.p.Source), StrategyGroup: sp.draftGroup,
	}
	if sp.adding {
		// Bought as one combination, the limit is the most paid per unit
		// (negative: the least received). A covered add can lose that
		// premium and no more, so the order cap reads it at the limit; any
		// other add keeps the gross premium of its legs (strategy_add.go).
		sp.draft.Action, sp.draft.Strategy, sp.draft.OpenClose = rpc.OrderActionBuy, "group-add", "O"
		if sp.opening {
			sp.draft.Strategy = "group-open"
		}
		sp.grossNotional = strategyAddCapNotional(sp.draft, sp.grossNotional)
	}
	var err error
	sp.positionAuthority, err = s.captureBoundStrategyPositionAuthority(ctx, sp.previewAuthority.connector, sp.previewAuthority.session, sp.status, *sp.draftGroup)
	if err != nil {
		return err
	}
	sp.position = sp.positionAuthority.Impact
	return nil
}

// strategyPreviewRiskGates captures FX notional authority and evaluates the
// shared order-limit, mandate-premium, drawdown-brake, and mandate-budget
// gates before any broker WhatIf is sent.
func (s *Server) strategyPreviewRiskGates(ctx context.Context, sp *strategyPreviewRun) error {
	var err error
	sp.notionalAuthority, err = s.captureOrderNotionalAuthority(ctx, sp.previewAuthority, sp.grossNotional, sp.currency, sp.positionAuthority.BaseCurrency, sp.timeout)
	if err != nil {
		return err
	}
	sp.limits = s.orderLimitsInForceForPreview(ctx, sp.positionAuthority.BaseCurrency)
	exitInventory := s.captureProtectiveExitInventory(ctx, sp.status, sp.draft, sp.position, orderPreviewReplaceTarget{})
	brakeWarnings, mandateWarning, err := s.evaluatePreviewRiskAndMandateGates(ctx, sp.status, sp.draft, sp.draft, sp.position, sp.positionAuthority.BaseCurrency, sp.limits, sp.notionalAuthority, exitInventory, false)
	if err != nil {
		return err
	}
	sp.gateWarnings = brakeWarnings
	if mandateWarning != nil {
		sp.gateWarnings = append(sp.gateWarnings, *mandateWarning)
	}
	return nil
}

// strategyPreviewWhatIfAndPostGates runs the broker WhatIf on the pinned
// session and enforces post-answer session continuity, option-class permissions
// on adds, trading-control generation stability, and staged-order non-overlap.
func (s *Server) strategyPreviewWhatIfAndPostGates(ctx context.Context, sp *strategyPreviewRun) error {
	var err error
	sp.whatIf, err = s.fetchPreviewWhatIfBound(ctx, sp.status, sp.draft, sp.timeout, sp.previewAuthority)
	if err != nil {
		return err
	}
	if !s.orderPreviewBrokerAuthorityCurrent(sp.previewAuthority) {
		return brokerWriteTransactionDriftError()
	}
	if sp.adding {
		// An add opens options, so a recorded denial of the option class
		// refuses it as it refuses a single option bought to open.
		if b := s.brokerPermissionBlocker(sp.draftGroup.Legs[0].Contract); b != nil {
			return refusePreview(errBadRequest(b.Message), *b)
		}
	}
	if _, generation := s.effectiveTradingControlSnapshot(); generation != sp.tradingControlGeneration {
		return fmt.Errorf("%w: trading controls changed during preview; refresh and retry", ErrTradingDisabled)
	}
	// A strategy order is started by a command: refused while a staged order
	// waits on a leg's underlying.
	if err := s.handPlacedStagedRefusal(sp.draft, rpc.OrderTokenScopeStrategy, 0); err != nil {
		return refusePreviewCode(stagedOrderWaitingCode, errBadRequest(err.Error()))
	}
	return nil
}

// strategyPreviewMintAndRecord signs the strategy preview token and appends
// the previewed event to the order journal.
func (s *Server) strategyPreviewMintAndRecord(sp *strategyPreviewRun) error {
	var err error
	sp.token, sp.tokenID, sp.expiresAt, err = s.orders.orderTokens.mint(orderPreviewTokenPayload{
		Scope: rpc.OrderTokenScopeStrategy, Mode: sp.status.Mode, Account: sp.status.Account, Endpoint: sp.status.Endpoint, ClientID: sp.status.ClientID,
		Draft: sp.draft, Quote: sp.quote, Position: sp.position, BrokerSession: sp.previewAuthority.tokenSession(),
		PortfolioGeneration: sp.positionAuthority.Generation, PortfolioAccount: sp.positionAuthority.Health.Account,
		PortfolioEvidenceAt: sp.positionAuthority.EvidenceAt, BaseCurrency: sp.positionAuthority.BaseCurrency,
		BaseCurrencyProvenance:   sp.positionAuthority.BaseCurrencyProvenance,
		TradingControlGeneration: sp.tradingControlGeneration, Notional: sp.grossNotional, NotionalAuthority: sp.notionalAuthority,
		WhatIf: sp.whatIf, WhatIfStatus: sp.whatIf.Status,
	})
	if err != nil {
		return fmt.Errorf("%w: %v", ErrTradingDisabled, err)
	}
	event := strategyPreviewJournalEvent(sp.draft, sp.status, sp.tokenID, sp.now, sp.whatIf)
	if err := s.orders.orderJournal.Append(event); err != nil {
		return fmt.Errorf("%w: append preview journal: %v", ErrTradingDisabled, err)
	}
	return nil
}

func (sp *strategyPreviewRun) strategyPreviewResult() *rpc.OrderPreviewResult {
	warnings := append(sp.gateWarnings, previewWhatIfWarnings(sp.whatIf)...)
	tokenMinted := sp.token != "" && sp.tokenID != ""
	submitEligible := tokenMinted && sp.draftGroup.GuaranteedCombo && sp.whatIf.Status == rpc.OrderWhatIfStatusAccepted && !sp.whatIf.RequiredForSubmit
	return buildOrderPreviewResult(sp.token, sp.tokenID, rpc.OrderTokenScopeStrategy, sp.expiresAt, tokenMinted, submitEligible, sp.status, sp.draft, sp.quote, sp.position, sp.grossNotional, sp.notionalAuthority, sp.limits.CapBase, sp.whatIf, warnings, sp.now)
}

// strategyPriceQuote combines the exact leg observations used for the combo's
// price and risk notional, before a broker WhatIf or preview token is requested.
func strategyPriceQuote(symbol string, legs []rpc.StrategyOrderLeg, quotes []rpc.OrderQuoteSnapshot, explicit *float64) (rpc.OrderQuoteSnapshot, float64, float64, error) {
	var aggregateBid, aggregateAsk, grossNotional float64
	aggregate := rpc.OrderQuoteSnapshot{Symbol: symbol}
	var staleReasons []string
	if len(legs) < 2 || len(legs) != len(quotes) {
		return rpc.OrderQuoteSnapshot{}, 0, 0, errBadRequest("strategy has incomplete executable leg evidence")
	}
	for i, leg := range legs {
		quote := quotes[i]
		if explicit == nil {
			if err := requireFreshPreviewQuote(quote, "strategy automatic limit"); err != nil {
				return rpc.OrderQuoteSnapshot{}, 0, 0, err
			}
			if quote.DataType != rpc.MarketDataLive {
				return rpc.OrderQuoteSnapshot{}, 0, 0, refusePreviewCode(previewQuoteNotLiveCode, errBadRequest("strategy automatic limit requires live bid/ask data for every leg; use --limit for an explicit price"))
			}
		}
		if quote.Bid == nil || quote.Ask == nil || !positiveFinite(*quote.Bid) || !positiveFinite(*quote.Ask) || *quote.Ask < *quote.Bid {
			return rpc.OrderQuoteSnapshot{}, 0, 0, fmt.Errorf("%w: complete bid/ask evidence is unavailable for strategy leg %d", ErrTradingDisabled, leg.Contract.ConID)
		}
		ratio := float64(orderbook.AbsOrderRatio(leg.Ratio))
		if leg.Ratio > 0 {
			aggregateBid += ratio * *quote.Bid
			aggregateAsk += ratio * *quote.Ask
		} else {
			aggregateBid -= ratio * *quote.Ask
			aggregateAsk -= ratio * *quote.Bid
		}
		mid := (*quote.Bid + *quote.Ask) / 2
		grossNotional += float64(leg.Quantity) * mid * float64(orderbook.ContractMultiplier(leg.Contract))
		// The oldest observation bounds a multi-leg quote; one fresh leg must
		// never make an older or qualified leg look current.
		if i == 0 || quote.AsOf.Before(aggregate.AsOf) {
			aggregate.AsOf = quote.AsOf
		}
		if i == 0 || quote.PriceAt.Before(aggregate.PriceAt) {
			aggregate.PriceAt, aggregate.PriceAsOf = quote.PriceAt, quote.PriceAsOf
		}
		if i == 0 {
			aggregate.DataType, aggregate.QuoteQuality = quote.DataType, quote.QuoteQuality
			aggregate.SessionContext = quote.SessionContext
		} else {
			if aggregate.DataType != quote.DataType {
				aggregate.DataType = "mixed"
			}
			if aggregate.QuoteQuality != quote.QuoteQuality {
				aggregate.QuoteQuality = "mixed"
			}
			if quote.SessionContext == nil || aggregate.SessionContext == nil {
				aggregate.SessionContext = nil
			} else if !quote.SessionContext.IsOpen {
				aggregate.SessionContext = quote.SessionContext
			}
		}
		if quote.Stale {
			aggregate.Stale = true
			staleReasons = append(staleReasons, fmt.Sprintf("leg %d: %s", leg.Contract.ConID, quote.StaleReason))
		}
		aggregate.Warnings = append(aggregate.Warnings, quote.Warnings...)
	}
	if !positiveFinite(grossNotional) {
		return rpc.OrderQuoteSnapshot{}, 0, 0, errBadRequest("strategy has incomplete executable leg evidence")
	}
	limit := orderprice.Round((aggregateBid + aggregateAsk) / 2)
	if explicit != nil {
		if math.IsNaN(*explicit) || math.IsInf(*explicit, 0) {
			return rpc.OrderQuoteSnapshot{}, 0, 0, errBadRequest("strategy limit price must be finite")
		}
		limit = orderprice.Round(*explicit)
	}
	midpoint := orderprice.Round((aggregateBid + aggregateAsk) / 2)
	aggregate.StaleReason = strings.Join(staleReasons, "; ")
	aggregate.Bid, aggregate.Ask, aggregate.Midpoint = new(orderprice.Round(aggregateBid)), new(orderprice.Round(aggregateAsk)), &midpoint
	return aggregate, limit, grossNotional, nil
}

func currentStrategyForPreview(groups []rpc.PositionStrategy, id string, expectedRevision int64) (rpc.PositionStrategy, error) {
	id = strings.TrimSpace(id)
	if id == "" || expectedRevision <= 0 {
		return rpc.PositionStrategy{}, errBadRequest("strategy id and expected revision are required")
	}
	for _, group := range groups {
		if group.ID != id {
			continue
		}
		if group.Revision != expectedRevision {
			return rpc.PositionStrategy{}, errBadRequest("strategy changed; list current strategies and preview again")
		}
		if group.Status != rpc.PositionStrategyStatusCurrent || !group.Actionable {
			return rpc.PositionStrategy{}, errBadRequest("strategy is not actionable")
		}
		return group, nil
	}
	return rpc.PositionStrategy{}, errBadRequest("strategy is not present in current positions")
}

func normalizeStrategyOperation(operation string, units, available int) (string, int, error) {
	operation = strings.ToLower(strings.TrimSpace(operation))
	switch operation {
	case rpc.StrategyOperationClose:
		if units != 0 && units != available {
			return "", 0, errBadRequest("close applies to every remaining strategy unit")
		}
		return operation, available, nil
	case rpc.StrategyOperationReduce:
		if units <= 0 || units >= available {
			return "", 0, errBadRequest("reduce units must be positive and leave at least one strategy unit")
		}
		return operation, units, nil
	case rpc.StrategyOperationAdd, rpc.StrategyOperationOpen:
		if units <= 0 {
			return "", 0, errBadRequest(operation + " units must be positive")
		}
		return operation, units, nil
	default:
		return "", 0, errBadRequest("operation must be close, reduce, add or open")
	}
}

func (s *Server) resolveStrategyLeg(ctx context.Context, authority *orderPreviewBrokerAuthority, contract rpc.ContractParams, timeout time.Duration) (rpc.ContractParams, string, error) {
	// The parent is deliberately a SMART guaranteed combo. A portfolio row may
	// name the venue that last valued the leg; that is identity evidence, not
	// permission to turn the group operation into a direct-routed leg.
	contract.Exchange = "SMART"
	resolved, err := authority.connector.ResolveOrderContractForSession(ctx, authority.session, *previewIBKRContract(contract), timeout)
	if err != nil {
		return rpc.ContractParams{}, "", fmt.Errorf("%w: exact strategy leg resolution failed: %v", ErrTradingDisabled, err)
	}
	if err := resolvedOrderPriceUnitRefusal(resolved); err != nil {
		return rpc.ContractParams{}, "", err
	}
	out := contract
	out.ConID, out.Symbol, out.SecType = resolved.Contract.ConID, resolved.Contract.Symbol, resolved.Contract.SecType
	out.Expiry, out.Strike, out.Right = resolved.Contract.Expiry, resolved.Contract.Strike, resolved.Contract.Right
	out.Multiplier, out.Exchange, out.PrimaryExch = resolved.Contract.Multiplier, resolved.Contract.Exchange, resolved.Contract.PrimaryExch
	out.Currency, out.LocalSymbol, out.TradingClass, out.MinTick = resolved.Contract.Currency, resolved.Contract.LocalSymbol, resolved.Contract.TradingClass, resolved.MinTick
	if out.ConID <= 0 || !s.orderPreviewBrokerAuthorityCurrent(authority) {
		return rpc.ContractParams{}, "", brokerWriteTransactionDriftError()
	}
	return out, resolved.TimeZoneID, nil
}

func guaranteedUSOptionComboLeg(contract rpc.ContractParams, timeZone string) bool {
	zone := strings.ToUpper(strings.TrimSpace(timeZone))
	return strings.EqualFold(contract.SecType, "OPT") && strings.EqualFold(contract.Exchange, "SMART") &&
		strings.EqualFold(contract.Currency, "USD") && contract.ConID > 0 && contract.Multiplier == 100 &&
		(zone == "US/EASTERN" || zone == "AMERICA/NEW_YORK")
}

// reconcileJournaledStrategyGroups lays Canary's own order records over the
// grouping inferred from the book. A strategy a Canary combination opened or
// traded is the group its record says, whatever else the name holds: a
// spread opened beside another option of the same underlying, or over a
// contract the book held already, is listed as that spread, and what the
// book holds beyond it is grouped again on its own (an extra bought contract
// a line of its own). A record whose legs no longer form whole units is a
// strategy for review; an open that never filled holds nothing sold and is
// closed (currentKnownVerticalUnits).
func (s *Server) reconcileJournaledStrategyGroups(stocks, options []rpc.PositionView, groups []rpc.PositionStrategy, issues []rpc.StrategyGroupingIssue) ([]rpc.PositionStrategy, []rpc.StrategyGroupingIssue) {
	if s == nil || s.orders.orderJournal == nil {
		return groups, issues
	}
	latest, err := s.strategyLineages()
	if err != nil {
		for i := range groups {
			groups[i].Actionable = false
			groups[i].Status = rpc.PositionStrategyStatusReview
			groups[i].Reason = "Strategy orders are paused until Canary can read its order history."
		}
		return groups, issues
	}
	if len(latest) == 0 {
		return groups, issues
	}
	quantityByConID := make(map[int]float64, len(options))
	for _, option := range options {
		if option.ConID > 0 {
			quantityByConID[option.ConID] = option.Quantity
		}
	}
	ids := slices.Sorted(maps.Keys(latest))
	owned := map[string][]rpc.PositionStrategy{}
	claimed := map[int]float64{}
	for _, id := range ids {
		known := latest[id]
		units, currentLegs, state := currentKnownStrategyUnits(known, quantityByConID)
		if state == knownStrategyClosed {
			continue
		}
		index := -1
		for i := range groups {
			if groups[i].ID == id {
				index = i
				break
			}
		}
		if state == knownStrategyBroken {
			if index >= 0 {
				groups = append(groups[:index], groups[index+1:]...)
			}
			groups = append(groups, rpc.PositionStrategy{
				ID: id, Revision: known.StrategyRevision + 1, Underlying: known.Legs[0].Contract.Symbol,
				Source: rpc.PositionStrategySourceCanary, Status: rpc.PositionStrategyStatusReview,
				Legs: currentLegs, Actionable: false,
				Reason: "The leg quantities no longer match the strategy ratio. Review the broker fills before taking another action.",
			})
			issues = append(issues, rpc.StrategyGroupingIssue{
				Underlying: known.Legs[0].Contract.Symbol, LegCount: len(known.Legs),
				Reason: "leg quantities no longer match the recorded strategy ratio",
			})
			continue
		}
		changed := !sameKnownStrategyBefore(known, quantityByConID)
		// The shape is the record's at its units; the revision is the
		// grouping's while the book is as the record left it.
		group := strategyFromLineage(stocks, id, known, units)
		group.Revision = max(known.StrategyRevision, 1)
		if index >= 0 {
			group.Revision = groups[index].Revision
		}
		if changed {
			group.Revision = known.StrategyRevision + 1
		}
		group.Source, group.Units, group.Reason = rpc.PositionStrategySourceCanary, units, ""
		group.Legs = make([]rpc.PositionStrategyLeg, len(known.Legs))
		for i, leg := range known.Legs {
			group.Legs[i] = rpc.PositionStrategyLeg{Contract: leg.Contract, Quantity: float64(units * leg.Ratio), Ratio: leg.Ratio}
			claimed[leg.Contract.ConID] += float64(units * leg.Ratio)
		}
		underlying := normSym(group.Underlying)
		owned[underlying] = append(owned[underlying], group)
	}
	// Every name a record owns a strategy on is grouped again: the records'
	// strategies, then what the book holds beyond them, inferred as before.
	for _, underlying := range slices.Sorted(maps.Keys(owned)) {
		kept := groups[:0:0]
		for _, g := range groups {
			if normSym(g.Underlying) != underlying || g.Status == rpc.PositionStrategyStatusReview {
				kept = append(kept, g)
			}
		}
		keptIssues := issues[:0:0]
		for _, is := range issues {
			if normSym(is.Underlying) != underlying {
				keptIssues = append(keptIssues, is)
			}
		}
		var rest []rpc.PositionView
		for _, option := range options {
			if normSym(option.Symbol) != underlying {
				continue
			}
			option.Quantity -= claimed[option.ConID]
			if math.Abs(option.Quantity) > 1e-9 {
				rest = append(rest, option)
			}
		}
		inferred, inferredIssues := positionstrategy.InferStrategies(stocks, rest)
		groups = append(append(kept, owned[underlying]...), inferred...)
		issues = append(keptIssues, inferredIssues...)
	}
	return groups, issues
}

// strategyFromLineage is the group a record's legs form at units, named as
// the grouping names that shape.
func strategyFromLineage(stocks []rpc.PositionView, id string, known rpc.StrategyOrderDraft, units int) rpc.PositionStrategy {
	symbol := normSym(known.Legs[0].Contract.Symbol)
	rows := make([]rpc.PositionView, 0, len(known.Legs))
	for _, leg := range known.Legs {
		c := leg.Contract
		rows = append(rows, rpc.PositionView{Symbol: symbol, SecType: "OPT", ConID: c.ConID, Currency: c.Currency, Exchange: c.Exchange, Quantity: float64(units * leg.Ratio),
			Multiplier: orderbook.ContractMultiplier(c), Expiry: c.Expiry, Strike: c.Strike, Right: c.Right, TradingClass: c.TradingClass, LocalSymbol: c.LocalSymbol})
	}
	group := rpc.PositionStrategy{ID: id, Underlying: symbol, Status: rpc.PositionStrategyStatusCurrent, Actionable: true}
	if inferred, _ := positionstrategy.InferStrategies(stocks, rows); len(inferred) == 1 {
		group.Kind, group.Name, group.PositionFingerprint, group.Stock = inferred[0].Kind, inferred[0].Name, inferred[0].PositionFingerprint, inferred[0].Stock
	}
	return group
}

func (s *Server) strategyLineages() (map[string]rpc.StrategyOrderDraft, error) {
	s.orders.strategyLineageMu.Lock()
	defer s.orders.strategyLineageMu.Unlock()
	if !s.orders.strategyLineageLoaded {
		events, err := s.orders.orderJournal.LoadEvents(0)
		if err != nil {
			return nil, err
		}
		s.orders.strategyLineage = make(map[string]rpc.StrategyOrderDraft)
		for _, event := range events {
			if event.Type == orderbook.OrderJournalEventSendAttempted && event.StrategyGroup != nil && event.StrategyGroup.StrategyID != "" && len(event.StrategyGroup.Legs) >= 2 {
				s.orders.strategyLineage[event.StrategyGroup.StrategyID] = *event.StrategyGroup
			}
		}
		s.orders.strategyLineageLoaded = true
	}
	out := make(map[string]rpc.StrategyOrderDraft, len(s.orders.strategyLineage))
	maps.Copy(out, s.orders.strategyLineage)
	return out, nil
}

func (s *Server) rememberStrategyLineage(group *rpc.StrategyOrderDraft) {
	if s == nil || group == nil || group.StrategyID == "" || len(group.Legs) < 2 {
		return
	}
	s.orders.strategyLineageMu.Lock()
	defer s.orders.strategyLineageMu.Unlock()
	if s.orders.strategyLineage == nil {
		s.orders.strategyLineage = make(map[string]rpc.StrategyOrderDraft)
	}
	s.orders.strategyLineage[group.StrategyID] = *group
	// If the cache was not loaded yet, leave the flag false so restart history
	// is merged before this process serves the first position reconciliation.
}

const (
	knownStrategyCurrent = iota
	knownStrategyClosed
	knownStrategyBroken
)

func currentKnownStrategyUnits(known rpc.StrategyOrderDraft, quantities map[int]float64) (int, []rpc.PositionStrategyLeg, int) {
	if units, legs, state, ok := currentKnownVerticalUnits(known, quantities); ok {
		return units, legs, state
	}
	legs := make([]rpc.PositionStrategyLeg, 0, len(known.Legs))
	currentUnits := -1
	allZero := true
	for _, leg := range known.Legs {
		quantity := quantities[leg.Contract.ConID]
		if math.Abs(quantity) > 1e-9 {
			allZero = false
		}
		legs = append(legs, rpc.PositionStrategyLeg{Contract: leg.Contract, Quantity: quantity, Ratio: leg.Ratio})
		if leg.Ratio == 0 {
			return 0, legs, knownStrategyBroken
		}
		units := quantity / float64(leg.Ratio)
		rounded := math.Round(units)
		if units < -1e-9 || math.Abs(units-rounded) > 1e-9 {
			return 0, legs, knownStrategyBroken
		}
		if currentUnits < 0 {
			currentUnits = int(rounded)
		} else if currentUnits != int(rounded) {
			return 0, legs, knownStrategyBroken
		}
	}
	if allZero {
		return 0, legs, knownStrategyClosed
	}
	return currentUnits, legs, knownStrategyCurrent
}

// currentKnownVerticalUnits reads a recorded debit vertical (one bought and
// one sold option, 1:1, the sold one capped by the bought: mandatebook.Covered)
// by its sold leg: its units are the contracts sold, and the bought leg must
// hold at least as many, any more being a line of its own (an open over a
// held contract, a contract bought later alone). A sold leg the bought one
// no longer covers is for review; with none sold the spread is closed. ok is
// false for every other record.
func currentKnownVerticalUnits(known rpc.StrategyOrderDraft, quantities map[int]float64) (int, []rpc.PositionStrategyLeg, int, bool) {
	if len(known.Legs) != 2 || !mandatebook.Covered(&known) {
		return 0, nil, 0, false
	}
	var long, short rpc.StrategyOrderLeg
	for _, leg := range known.Legs {
		switch leg.Ratio {
		case 1:
			long = leg
		case -1:
			short = leg
		default:
			return 0, nil, 0, false
		}
	}
	held := func(leg rpc.StrategyOrderLeg) float64 { return quantities[leg.Contract.ConID] }
	legs := make([]rpc.PositionStrategyLeg, 0, 2)
	for _, leg := range known.Legs {
		legs = append(legs, rpc.PositionStrategyLeg{Contract: leg.Contract, Quantity: held(leg), Ratio: leg.Ratio})
	}
	sold, ok := wholeUnits(-held(short))
	switch {
	case !ok || sold < 0:
		return 0, legs, knownStrategyBroken, true
	case sold == 0:
		return 0, legs, knownStrategyClosed, true
	case held(long) < float64(sold)-1e-9:
		return 0, legs, knownStrategyBroken, true
	}
	return sold, legs, knownStrategyCurrent, true
}

func wholeUnits(v float64) (int, bool) {
	r := math.Round(v)
	return int(r), math.Abs(v-r) <= 1e-9
}

func sameKnownStrategyBefore(known rpc.StrategyOrderDraft, quantities map[int]float64) bool {
	for _, leg := range known.Legs {
		if math.Abs(quantities[leg.Contract.ConID]-leg.Before) > 1e-9 {
			return false
		}
	}
	return true
}

func strategyPreviewJournalEvent(draft rpc.OrderDraft, status rpc.TradingStatus, tokenID string, at time.Time, whatIf rpc.OrderWhatIfResult) orderbook.OrderJournalEvent {
	ev := orderJournalHeaderForDraft(draft, orderbook.OrderJournalEventPreviewed, status, tokenID, at)
	ev.Message = previewWhatIfJournalMessage(whatIf)
	return ev
}
