// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/dailybars"
	"github.com/osauer/canary/v5/internal/daemon/marketevents"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// generateBookWithStrategies is generateBook with a seventh value: every
// other register entry's row status, by id (core_rebalance.go).
func (e *proposalEngine) generateBookWithStrategies(ctx context.Context, policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, scope stateio.BrokerScope, now time.Time) ([]rpc.TradeProposal, []thetaSuppression, []rpc.OptionHedge, *rpc.TradeProposalBudgetStatus, *rpc.TradeProposalMandateStatus, *rpc.TradeProposalCoreStatus, []rpc.TradeProposalCoreStatus) {
	in := proposalBookInputs{policy: policy, status: status, acct: acct, pos: pos, sources: sources, marketEvents: marketEvents, scope: scope, now: now}
	var strategyStatus []rpc.TradeProposalCoreStatus
	var hedges []rpc.OptionHedge
	var out []rpc.TradeProposal
	var suppressions []thetaSuppression
	var budget *rpc.TradeProposalBudgetStatus
	var mandateStatus *rpc.TradeProposalMandateStatus
	var coreStatus *rpc.TradeProposalCoreStatus
	if policy.Buckets.ThetaHygiene.Enabled {
		out, suppressions = e.thetaHygieneRows(in)
	}
	if policy.Buckets.RiskReduction.Enabled {
		out = append(out, e.riskTrimRows(ctx, in)...)
	}
	if policy.Buckets.BudgetReduction.On() {
		rows, st := e.budgetReductionProposals(policy, status, e.resolveBudgetInput(acct, now), acct, pos, sources, marketEvents, scope, now)
		out = append(out, rows...)
		budget = st
	}
	// The mandate's forced reduction needs no bucket table: it runs whenever
	// the risk constitution carries [mandate] (mandate_reduction.go).
	if rows, st := e.mandateReductionProposals(policy, status, e.resolveMandateInput(ctx, policy, pos, scope, now), acct, pos, sources, marketEvents, now); st != nil {
		out = append(out, rows...)
		mandateStatus = st
	}
	// The core sleeve's monthly row needs no bucket table either: it runs
	// whenever the constitution carries [mandate.core] and the core is live
	// (core_rebalance.go).
	if rows, st := e.coreRebalanceProposals(ctx, policy, status, e.resolveCoreInput(ctx, scope, mandateStatus, out, now), sources, now); st != nil {
		out = append(out, rows...)
		coreStatus = st
	}
	// Every other live register entry's month is served the same way, one
	// row per entry and decision at most, after the core's.
	for _, entry := range e.resolveStrategyInputs(ctx, scope, mandateStatus, out, now) {
		if rows, st := e.coreRebalanceProposals(ctx, policy, status, entry, sources, now); st != nil {
			out = append(out, rows...)
			strategyStatus = append(strategyStatus, *st)
		}
	}
	if policy.Buckets.TrailingStop.Enabled {
		if policy.Buckets.TrailingStop.StockETF.Enabled {
			out = append(out, e.stockStopRows(ctx, in)...)
		}
		if policy.Buckets.TrailingStop.Options.Enabled {
			rows, held := e.optionExitRows(ctx, in)
			out, hedges = append(out, rows...), held
		}
	}
	// No row is a single-contract order for a leg of a held strategy,
	// whichever rule raised it (proposal_strategy_legs.go).
	holdStrategyLegs(out, pos, policy, now)
	e.blockUnplaceableRows(ctx, out, pos)
	return out, suppressions, hedges, budget, mandateStatus, coreStatus, strategyStatus
}

// proposalBookInputs is what one refresh generates its rows from: the
// protection policy in force and one read of the account, its positions and
// the market's events. No generator changes it.
type proposalBookInputs struct {
	policy       policyfiles.Protection
	status       rpc.ProtectionPolicyStatus
	acct         *rpc.AccountResult
	pos          *rpc.PositionsResult
	sources      rpc.TradeProposalSourceFingerprints
	marketEvents *rpc.MarketEventsResult
	scope        stateio.BrokerScope
	now          time.Time
}

// thetaHygieneRows raises the theta rows, and records why a decaying option
// raised none.
func (e *proposalEngine) thetaHygieneRows(in proposalBookInputs) ([]rpc.TradeProposal, []thetaSuppression) {
	var out []rpc.TradeProposal
	var suppressions []thetaSuppression
	baseCcy := protectionCoverageBaseCurrency(in.pos)
	for _, row := range in.pos.Options {
		p, ok, supp := thetaProposal(in.policy, in.status, row, in.sources, in.now)
		if ok {
			if rate, rateOK := bookdelta.BaseRate(row, baseCcy); rateOK && p.ThetaPerDay > 0 {
				base := p.ThetaPerDay * rate
				p.ThetaPerDayBase = &base
			}
			enrichProposalPositionContext(&p, row, in.acct)
			applyMarketEventFlagsToProposal(&p, in.marketEvents)
			if !e.isIgnored(in.scope, p.Key) {
				out = append(out, p)
			}
		} else if supp != nil {
			suppressions = append(suppressions, *supp)
		}
	}
	return out, suppressions
}

// riskTrimRows raises the issuer trims and, after them, rule 12's trim of
// over-sized index protection, which shares the bucket
// (proposal_hedge_trim.go).
func (e *proposalEngine) riskTrimRows(ctx context.Context, in proposalBookInputs) []rpc.TradeProposal {
	var out []rpc.TradeProposal
	trims := e.riskReductionProposals(ctx, in.policy, in.status, in.acct, in.pos, in.sources, in.now)
	trims = append(trims, e.hedgeTrimProposals(ctx, in.policy, in.status, in.acct, in.pos, in.sources, in.now)...)
	for _, p := range trims {
		applyMarketEventFlagsToProposal(&p, in.marketEvents)
		if !e.isIgnored(in.scope, p.Key) {
			out = append(out, p)
		}
	}
	return out
}

// stockStopRows raises the trailing stop of every held stock and ETF. A row
// whose shares may cover a pending sold call, or that competes with an order
// already protecting them, is raised blocked, never dropped.
func (e *proposalEngine) stockStopRows(ctx context.Context, in proposalBookInputs) []rpc.TradeProposal {
	var out []rpc.TradeProposal
	pos := in.pos
	stockEnabled := true
	if e != nil && e.server != nil {
		stockEnabled = e.server.stockProtectionEnabled()
	}
	var exitBook protectiveExitBook
	coverPos, coverErr := pos, error(nil)
	if e != nil && e.server != nil {
		coverPos, coverErr = e.server.positionsWithPendingSoldCalls(ctx, pos, in.scope, &exitBook)
		if coverPos == nil {
			coverPos = pos
		}
	}
	for _, row := range pos.Stocks {
		trailSizing := e.stockTrailSizing(ctx, in.policy.Buckets.TrailingStop.StockETF, row, in.now)
		if p, ok := trailingStopStockProposal(in.policy, in.status, row, in.sources, in.now, stockEnabled, e.resolveRowMinTick(row), sharesCoveringShortOptions(coverPos, row), trailSizing); ok {
			enrichProtectiveStopProposal(&p, row, in.acct)
			enrichProposalPositionContext(&p, row, in.acct)
			applyMarketEventFlagsToProposal(&p, in.marketEvents)
			if coverErr != nil {
				proposalBlockWith(&p, []rpc.TradingBlocker{{
					Code:    previewUncoveredShortCode,
					Message: "Canary cannot tell whether these shares cover a pending short call: " + coverErr.Error(),
					Action:  "Refresh open orders and check the staging record before placing a stock stop.",
				}})
			}
			for _, b := range e.duplicateProtectiveBlockers(ctx, p, pos) {
				proposalBlock(&p, b.Code, b.Message)
			}
			if b, ok := e.protectiveExitRowBlocker(ctx, p, &exitBook); ok {
				proposalBlockWith(&p, []rpc.TradingBlocker{b})
			}
			if !e.isIgnored(in.scope, p.Key) {
				out = append(out, p)
			}
		}
	}
	return out
}

// optionExitBook is what every option's exit is judged against: the owner's
// declared intents, which legs belong to a strategy or an ambiguous
// underlying and so exit as one unit, and one measurement of the whole book.
type optionExitBook struct {
	rulebook    risk.RulebookPolicy
	intents     map[int]policyfiles.DirectionalIntent
	legs        map[int]bool
	ambiguous   map[string]bool
	units       []optionExitUnit
	unitCovered map[int]bool
	evidence    optionExitBookEvidence
}

// optionExitRows raises the exits of the held options, single contracts
// first and then units, and returns the ones held as protection, which raise
// no exit.
func (e *proposalEngine) optionExitRows(ctx context.Context, in proposalBookInputs) ([]rpc.TradeProposal, []rpc.OptionHedge) {
	var out []rpc.TradeProposal
	var hedges []rpc.OptionHedge
	book := e.optionExitBookFor(ctx, in)
	for _, row := range in.pos.Options {
		if row.Quantity == 0 || book.unitCovered[row.ConID] {
			continue
		}
		leg := e.optionExitLegFor(in, book, row)
		if leg.purpose == "protection" {
			// Standing protection purpose is not a directional exit task.
			// Missing measurements remain source-health work; they do not
			// turn a retained hedge into a routine owner declaration. The
			// hedge is still a held fact: record it so it is visible.
			hedges = append(hedges, optionHedgeRecord(row, in.pos, book.rulebook, leg.economicRole, book.evidence, in.now))
			continue
		}
		if p, ok := e.optionExitLegProposal(ctx, in, book, leg); ok && !e.isIgnored(in.scope, p.Key) {
			setOptionExitReadiness(&p, leg.evidence.Closed)
			out = append(out, p)
		}
	}
	out = append(out, e.unitExitProposals(ctx, in, book)...)
	return out, hedges
}

// optionExitBookFor reads the exit book once per refresh. The whole-book
// measurement is made only when a unit or an unprotected single contract
// needs it.
func (e *proposalEngine) optionExitBookFor(ctx context.Context, in proposalBookInputs) optionExitBook {
	cfg := in.policy.Buckets.TrailingStop.Options
	book := optionExitBook{intents: directionalOptionIntents(cfg)}
	book.legs, book.ambiguous = optionExitStrategyScope(in.pos, book.intents, in.now)
	book.rulebook = e.rulebookPolicy()
	// Every current strategy and every ambiguous underlying is one unit,
	// evaluated as one position; its legs never raise per-leg questions.
	book.units = optionExitUnitsFromBook(in.pos, book.legs, book.ambiguous)
	book.unitCovered = optionExitUnitCovered(book.units)
	needEvidence := len(book.units) > 0
	for _, row := range in.pos.Options {
		purpose := optionExitPurpose(cfg, row, in.pos, book.legs, book.ambiguous, book.rulebook, in.now)
		if purpose != "unconfirmed" && row.Quantity > 0 && !book.unitCovered[row.ConID] {
			needEvidence = true
			break
		}
	}
	if needEvidence {
		// One complete book per refresh; independent exits and units
		// participate together in the same exposure calculation.
		book.evidence = e.optionExitEvidence(ctx, in.pos, in.now)
	}
	return book
}

// optionExitLeg is one held option as an exit reads it: what it is held for,
// whether it stands alone, and its part of the book's measurement.
type optionExitLeg struct {
	row          rpc.PositionView
	purpose      string
	standalone   bool
	roleAllowed  bool
	economicRole string
	evidence     optionExitBookEvidence
	// measuredDirectional says the book's measurement overruled the standing
	// index-put default.
	measuredDirectional bool
}

// optionExitLegFor settles what an option is held for. The standing
// index-put default is the fallback for an unmeasured role. A complete
// current measurement of the whole book outranks it: a put the book does not
// need as a hedge is a directional position and is managed as one. No owner
// declaration is involved.
func (e *proposalEngine) optionExitLegFor(in proposalBookInputs, book optionExitBook, row rpc.PositionView) optionExitLeg {
	leg := optionExitLeg{row: row}
	leg.purpose = optionExitPurpose(in.policy.Buckets.TrailingStop.Options, row, in.pos, book.legs, book.ambiguous, book.rulebook, in.now)
	leg.standalone = !book.legs[row.ConID] && !book.ambiguous[strings.ToUpper(strings.TrimSpace(row.Symbol))]
	leg.evidence = optionExitEvidenceAt(book.evidence, e.clock())
	leg.roleAllowed, leg.economicRole = optionExitEconomicRole(row, book.rulebook, leg.evidence)
	if book.evidence.Closed && e.optionExitPreviouslyProtection(row.ConID) {
		leg.roleAllowed, leg.economicRole = false, risk.IndexPutRoleProtection
	}
	leg.measuredDirectional = leg.purpose == "protection" && row.Right == "P" && book.rulebook.IsHedgeSymbol(row.Symbol) && leg.roleAllowed && leg.economicRole == risk.IndexPutRoleDirectional
	if leg.measuredDirectional {
		leg.purpose = "directional"
	}
	return leg
}

// optionExitLegProposal evaluates one option against the exit rules and
// writes its row: an exit, or the review work its missing evidence leaves.
// No row when no rule applies.
func (e *proposalEngine) optionExitLegProposal(ctx context.Context, in proposalBookInputs, book optionExitBook, leg optionExitLeg) (rpc.TradeProposal, bool) {
	cfg, row := in.policy.Buckets.TrailingStop.Options, leg.row
	exactRow := optionExitWithoutQuote(row)
	intentCurrent := leg.purpose == "directional"
	// Missing intent still creates review work, without spending a broker
	// quote request on a contract that cannot yet qualify. The evaluator is
	// told so; a quote that was never requested is not reported as a quote
	// failure.
	quoteRequested := intentCurrent && row.Quantity > 0 && !book.evidence.Closed
	quoteFailure := ""
	if quoteRequested {
		exactRow, quoteFailure = e.optionExitExactQuote(ctx, row)
	}
	// The expiry window reads moneyness from this refresh's exact book
	// evidence only, and the profit trail resumes from the high water its
	// last published row carried.
	decision := evaluateOptionExitRow(cfg, exactRow, in.now, optionExitRowContext{
		directionalIntent: intentCurrent, standalone: leg.standalone, roleAllowed: leg.roleAllowed, quoteSkipped: !quoteRequested,
		lossExitPct: book.rulebook.ExitActLossPct, expiryCloseDTE: book.rulebook.RunwayActDTE,
		underlying: optionExitUnderlying(leg.evidence, row.ConID), highWater: e.legHighWater(optionExitTrailKey(row)),
	})
	if decision.Action == "" && len(decision.Blockers) == 0 {
		return rpc.TradeProposal{}, false
	}
	minTick := 0.0
	if decision.Action == risk.OptionExitActionProfitTrail {
		minTick = e.resolveRowMinTick(exactRow)
	}
	p, ok := optionExitProposal(in.policy, in.status, exactRow, in.sources, in.now, decision, leg.economicRole, minTick, book.rulebook)
	if !ok {
		return rpc.TradeProposal{}, false
	}
	leg.explain(&p, cfg, book.intents[row.ConID], quoteFailure, in.now)
	if p.Trail != nil {
		p.ExecutionSemantics = buildProposalExecutionSemantics(p, "bid", decision.ReferencePrice, exactRow.PriceAt)
	}
	enrichProposalPositionContext(&p, exactRow, in.acct)
	applyMarketEventFlagsToProposal(&p, in.marketEvents)
	if decision.Action != "" {
		for _, b := range e.duplicateProtectiveBlockers(ctx, p, in.pos) {
			proposalBlock(&p, b.Code, b.Message)
		}
	}
	return p, true
}

// explain writes on the row what the option is held for and on whose word,
// which evidence it was judged on, and how its exit is managed.
func (leg optionExitLeg) explain(p *rpc.TradeProposal, cfg policyfiles.TrailOption, intent policyfiles.DirectionalIntent, quoteFailure string, now time.Time) {
	directional := leg.purpose == "directional"
	p.OptionExit.Intent = leg.purpose
	if leg.measuredDirectional {
		p.Details = append(p.Details, "Standing policy treats this index put as protection; current complete portfolio evidence classifies it as directional, which applies. Exact-contract quote, risk, and broker-write checks still apply.")
	} else if directional && optionExitIntentState(cfg, leg.row.ConID, now) != "directional" {
		p.Details = append(p.Details, "Standing policy classifies this ordinary long call as directional; exact-contract quote, risk, and broker-write checks still apply.")
	}
	explainOptionExitEconomicBlocker(p, leg.evidence)
	leadWithQuoteReadFailure(p, quoteFailure, cfg)
	if leg.evidence.Fingerprint != "" {
		p.OptionExit.EconomicEvidence = &rpc.OptionExitEconomicEvidence{Scope: leg.evidence.Scope, Fingerprint: leg.evidence.Fingerprint, AsOf: leg.evidence.AsOf, PortfolioGeneration: leg.evidence.Generation, TerminalFingerprint: leg.evidence.TerminalFingerprint}
	}
	p.OptionExit.ExitManagement = "standalone"
	if !leg.standalone {
		p.OptionExit.ExitManagement = "grouped_or_unresolved"
	} else if directional && intent.IndependentExit {
		p.OptionExit.ExitManagement = "independent"
		p.Details = append(p.Details, "Operator-approved independent exit for this exact contract; underlying exposure remains combined for review.")
	}
}

// blockUnplaceableRows blocks the rows an order cannot be placed for now.
// Theta hygiene, issuer trims and budget reductions net against working
// broker orders like the exits and stops. A shadow row never previews, so it
// reads no order evidence. While [order_limits] misses a key the trading
// gate refuses every order preview, so no row reads ready.
func (e *proposalEngine) blockUnplaceableRows(ctx context.Context, out []rpc.TradeProposal, pos *rpc.PositionsResult) {
	for i := range out {
		if proposalIsReduction(out[i]) && !out[i].Shadow {
			proposalBlockWith(&out[i], e.duplicateProtectiveBlockers(ctx, out[i], pos))
		}
	}
	if e != nil && e.server != nil {
		if limits := e.server.orderLimitsInForce(""); !limits.Complete {
			b := orderRiskLimitBlocker(limits, orderLimitsIncompleteError(limits))
			for i := range out {
				if !out[i].Shadow {
					proposalBlockWith(&out[i], []rpc.TradingBlocker{b})
				}
			}
		}
	}
}

// optionHedgeRecord describes one held long option the engine holds as
// protection. A hedge-listed put covers the book and carries the Rulebook's
// whole-book verdict; any other protection leg covers a stock of its own
// underlying, which is structural and needs no measurement.
func optionHedgeRecord(row rpc.PositionView, pos *rpc.PositionsResult, pol risk.RulebookPolicy, economicRole string, evidence optionExitBookEvidence, now time.Time) rpc.OptionHedge {
	secType := positionWireSecType(row.SecType)
	out := rpc.OptionHedge{
		Symbol:            strings.ToUpper(strings.TrimSpace(row.Symbol)),
		SecType:           secType,
		Contract:          proposalContractFromPosition(row, secType),
		Quantity:          row.Quantity,
		Purpose:           "protection",
		Role:              risk.IndexPutRoleProtection,
		RoleEvidence:      rpc.OptionHedgeEvidenceStructural,
		DTE:               optionExitDTE(row, now),
		Mark:              row.Mark,
		MarketValueBase:   cloneFloat64Ptr(row.MarketValueBase),
		MarketValuePctNLV: protectionCoverageMarketValuePct(row, pos),
	}
	if row.Multiplier > 0 && row.AvgCost > 0 {
		out.CostBasisPremium = row.AvgCost / float64(row.Multiplier)
	}
	indexPut := pol.IsHedgeSymbol(row.Symbol) && strings.EqualFold(strings.TrimSpace(row.Right), "P")
	switch {
	case indexPut:
		out.Covers = "book"
		switch {
		// The check is Canary's own work and asks nothing of the owner; the
		// sentence says so in plain words and names the standing rule that
		// applies meanwhile.
		case economicRole == risk.IndexPutRoleProtection:
			out.Role, out.RoleEvidence = risk.IndexPutRoleProtection, rpc.OptionHedgeEvidenceMeasured
			out.Detail = "Standing policy holds this index put as portfolio protection, and Canary's check of the whole book confirms it."
		case evidence.Closed:
			out.Role, out.RoleEvidence = risk.IndexPutRoleUnclassified, rpc.OptionHedgeEvidenceClosedMarket
			out.Detail = "Standing policy holds this index put as portfolio protection. Canary checks the whole book during the options session; the standing rule applies until then."
		default:
			out.Role, out.RoleEvidence = risk.IndexPutRoleUnclassified, rpc.OptionHedgeEvidenceUnmeasured
			out.Detail = "Standing policy holds this index put as portfolio protection. Canary's check of the whole book has not completed"
			if evidence.Failure != "" {
				out.Detail += " (" + evidence.Failure + ")"
			}
			out.Detail += "; the standing rule applies."
		}
	case pol.IsHedgeSymbol(row.Symbol):
		out.Covers = "book"
		out.Detail = "This index option covers a short stock position in the book."
	default:
		out.Covers = out.Symbol
		if strings.EqualFold(strings.TrimSpace(row.Right), "P") {
			out.Detail = "This put covers the long " + out.Symbol + " stock position."
		} else {
			out.Detail = "This call covers the short " + out.Symbol + " stock position."
		}
	}
	return out
}

func (e *proposalEngine) marketEventsSnapshot(ctx context.Context, pos *rpc.PositionsResult) *rpc.MarketEventsResult {
	if e == nil || e.server == nil {
		return nil
	}
	symbols := e.server.canonicalMarketEventSymbols(pos)
	if len(symbols) == 0 {
		return nil
	}
	eventsCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	res := e.server.marketEventsForSymbols(eventsCtx, symbols)
	return &res
}

func (e *proposalEngine) stockTrailSizing(ctx context.Context, cfg policyfiles.TrailAsset, row rpc.PositionView, now time.Time) *rpc.TradeProposalTrailSizing {
	reference, source, refAt := trailingStopReference(row, trailActionForPosition(row.Quantity))
	vol := e.stockTrailVolatility(ctx, row, now)
	return buildStockTrailSizing(cfg, row, reference, source, refAt, vol, now)
}

func trailActionForPosition(qty float64) string {
	if qty < 0 {
		return rpc.OrderActionBuy
	}
	return rpc.OrderActionSell
}

func (e *proposalEngine) stockTrailVolatility(ctx context.Context, row rpc.PositionView, now time.Time) stockTrailVolatility {
	key := stockTrailVolatilityKey(row)
	if key == "" {
		return stockTrailVolatility{MissingReasons: []string{"volatility_symbol_missing"}}
	}
	e.mu.Lock()
	if e.trailVolCache != nil {
		if cached, ok := e.trailVolCache[key]; ok && now.Sub(cached.fetchedAt) < stockTrailVolatilityCacheTTL {
			e.mu.Unlock()
			return cached.value
		}
	}
	e.mu.Unlock()

	value := e.fetchStockTrailVolatility(ctx, row, now)
	e.mu.Lock()
	if e.trailVolCache == nil {
		e.trailVolCache = map[string]cachedStockTrailVolatility{}
	}
	e.trailVolCache[key] = cachedStockTrailVolatility{value: value, fetchedAt: now}
	e.mu.Unlock()
	return value
}

func (e *proposalEngine) fetchStockTrailVolatility(ctx context.Context, row rpc.PositionView, now time.Time) stockTrailVolatility {
	if e == nil || e.server == nil {
		return stockTrailVolatility{MissingReasons: []string{"volatility_daemon_unavailable"}}
	}
	c := e.server.gatewayConnector()
	if c == nil {
		return stockTrailVolatility{MissingReasons: []string{"volatility_gateway_unavailable"}}
	}
	fetchCtx, cancel := context.WithTimeout(ctx, stockTrailVolatilityTimeout)
	defer cancel()
	contractParams := proposalContractFromPosition(row, positionWireSecType(row.SecType))
	contract, _, _, err := normaliseStockQuoteContract(contractParams)
	var bars []ibkrlib.HistoricalBar
	if err == nil {
		bars, err = c.FetchHistoricalDailyBarsWithContract(fetchCtx, contract, stockTrailVolatilityDays, 0)
	}
	if err != nil {
		bars, err = c.FetchHistoricalDailyBars(fetchCtx, row.Symbol, stockTrailVolatilityDays, 0)
	}
	if err != nil {
		return stockTrailVolatility{MissingReasons: []string{"atr_14_unavailable", "history_unavailable"}}
	}
	atr := dailybars.AverageTrueRange(bars, 14)
	latest, ok := dailybars.Latest(bars)
	if atr <= 0 || !ok || latest.Close <= 0 {
		return stockTrailVolatility{MissingReasons: []string{"atr_14_unavailable"}}
	}
	atrPct := atr / latest.Close * 100
	asOf := now
	if !latest.Time.IsZero() {
		asOf = latest.Time
	}
	return stockTrailVolatility{ATR14: &atr, ATRPct: &atrPct, AsOf: asOf}
}

func stockTrailVolatilityKey(row rpc.PositionView) string {
	if row.ConID != 0 {
		return "conid:" + strconv.Itoa(row.ConID)
	}
	symbol := strings.ToUpper(strings.TrimSpace(row.Symbol))
	if symbol == "" {
		return ""
	}
	return strings.Join([]string{
		"symbol",
		symbol,
		strings.ToUpper(strings.TrimSpace(row.Currency)),
		strings.ToUpper(strings.TrimSpace(row.Exchange)),
		strings.ToUpper(strings.TrimSpace(row.LocalSymbol)),
		strings.ToUpper(strings.TrimSpace(row.TradingClass)),
	}, ":")
}

func buildStockTrailSizing(cfg policyfiles.TrailAsset, row rpc.PositionView, reference float64, source string, refAt time.Time, vol stockTrailVolatility, now time.Time) *rpc.TradeProposalTrailSizing {
	fallbackPct := cfg.FallbackPct
	if fallbackPct <= 0 {
		fallbackPct = 10
	}
	sizing := &rpc.TradeProposalTrailSizing{
		Method:            stockTrailSizingMethod,
		Version:           stockTrailSizingVersion,
		ReferenceSource:   source,
		ReferenceAsOf:     refAt,
		PolicyMinPct:      cfg.MinPct,
		PolicyDefaultPct:  cfg.DefaultPct,
		PolicyFallbackPct: fallbackPct,
		PolicyMaxPct:      cfg.MaxPct,
		ATRMultiplier:     new(stockTrailATRMultiplier),
		SpreadMultiplier:  new(stockTrailSpreadMultiplier),
		SpreadPct:         cloneFloat64Ptr(row.SpreadPct),
		MissingReasons:    append([]string(nil), vol.MissingReasons...),
		AsOf:              now,
	}
	if reference > 0 {
		sizing.ReferencePrice = new(reference)
	}
	if vol.ATR14 != nil && vol.ATRPct != nil && *vol.ATRPct > 0 {
		sizing.ATR14 = cloneFloat64Ptr(vol.ATR14)
		sizing.ATRPct = cloneFloat64Ptr(vol.ATRPct)
		sizing.AsOf = nonZeroTime(vol.AsOf, now)
		atrCandidate := *vol.ATRPct * stockTrailATRMultiplier
		sizing.ATRCandidatePct = new(atrCandidate)
	}
	if row.SpreadPct != nil && *row.SpreadPct > 0 {
		spreadFloor := *row.SpreadPct * stockTrailSpreadMultiplier
		sizing.SpreadFloorPct = new(spreadFloor)
	}
	chosen, selected := fallbackPct, "fallback"
	if sizing.ATRCandidatePct != nil {
		chosen, selected = cfg.DefaultPct, "policy_default"
		if *sizing.ATRCandidatePct > chosen {
			chosen, selected = *sizing.ATRCandidatePct, "atr"
		}
	}
	if sizing.SpreadFloorPct != nil && *sizing.SpreadFloorPct > chosen {
		chosen, selected = *sizing.SpreadFloorPct, "spread_floor"
	}
	if chosen < cfg.MinPct {
		chosen = cfg.MinPct
		selected = "policy_min"
	}
	if chosen > cfg.MaxPct {
		chosen = cfg.MaxPct
		sizing.Capped = true
	}
	sizing.ChosenPct = chosen
	sizing.SelectedBy = selected
	sizing.Fallback = selected == "fallback"
	if sizing.Fallback {
		sizing.DataQuality = "fallback"
		if len(sizing.MissingReasons) == 0 {
			sizing.MissingReasons = append(sizing.MissingReasons, "atr_14_unavailable")
		}
	} else if len(sizing.MissingReasons) > 0 {
		sizing.DataQuality = "partial"
	} else {
		sizing.DataQuality = "ok"
	}
	return sizing
}

func nonZeroTime(v, fallback time.Time) time.Time {
	if v.IsZero() {
		return fallback
	}
	return v
}

func (e *proposalEngine) regimeFingerprint(ctx context.Context) (rpc.Fingerprint, bool) {
	if e == nil || e.server == nil {
		return rpc.Fingerprint{}, false
	}
	regimeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	regime, err := e.server.handleRegimeSnapshot(regimeCtx, &rpc.Request{})
	if err != nil || regime == nil {
		return rpc.Fingerprint{}, false
	}
	fp := regime.Fingerprint
	if fp.Key == "" {
		fp = rpc.BuildRegimeFingerprint(regime)
	}
	return fp, fp.Key != ""
}

// thetaSuppression records a near-expiry option that cleared the DTE and dust
// floors but was deliberately NOT turned into a close proposal — almost always
// because it is intrinsic-dominated. It is journaled (not served) so the
// extrinsic floor can be calibrated against real holdings.
type thetaSuppression struct {
	Key     string
	Reason  string
	Message string
}

// thetaProposal evaluates one held option for theta hygiene. It returns at most
// one of: a proposal (ok=true; possibly State=Blocked with a remediation
// blocker) or a suppression record to journal. Theta only erodes EXTRINSIC
// (time) value, so the materiality test is the extrinsic share of the premium —
// not absolute dollar theta, which merely scales with position size and price.
func thetaProposal(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, row rpc.PositionView, sources rpc.TradeProposalSourceFingerprints, now time.Time) (rpc.TradeProposal, bool, *thetaSuppression) {
	if !strings.EqualFold(row.SecType, "OPTION") && !strings.EqualFold(row.SecType, "OPT") || row.Quantity == 0 || row.Theta == nil {
		return rpc.TradeProposal{}, false, nil
	}
	dte, ok := optionDTE(row.Expiry, now)
	if !ok || dte > policy.Buckets.ThetaHygiene.MaxDTE {
		return rpc.TradeProposal{}, false, nil
	}
	mult := float64(max(row.Multiplier, 1))
	qtyAbs := math.Abs(row.Quantity)
	thetaPerDay := math.Abs(*row.Theta * row.Quantity * mult)
	// Dust floor: cheaply skip trivially small positions before the extrinsic
	// math. This is NOT the materiality gate (see protectionThetaPolicy).
	if thetaPerDay < policy.Buckets.ThetaHygiene.MinAbsThetaPerDay {
		return rpc.TradeProposal{}, false, nil
	}

	qty := int(math.Ceil(qtyAbs))
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}

	// Extrinsic decomposition from fields already on the row. If the
	// underlying spot or a usable mark is missing or the row is stale, we
	// cannot separate intrinsic from time value and therefore cannot assert
	// the close is non-destructive. Surface a blocked row with remediation
	// rather than silently dropping what was previously a visible proposal.
	mark := row.Mark
	if mark <= 0 {
		mark = row.ValuationMark
	}
	if row.Underlying == nil || mark <= 0 || row.Stale {
		p := baseProposal(policy, status, sources, now, rpc.TradeProposalBucketThetaHygiene, row, action, qty, rpc.OrderPositionEffectClose, fmt.Sprintf("option expires in %d DTE; time-value at risk is unknown without a fresh quote", dte))
		p.ThetaPerDay = thetaPerDay
		p.Score = thetaPerDay
		p.Details = []string{fmt.Sprintf("dte=%d", dte)}
		p.State = rpc.TradeProposalStateBlocked
		p.Blockers = []rpc.TradingBlocker{{Code: "extrinsic_uncomputable", Message: "underlying spot or option mark is unavailable or stale; refresh during 09:30-16:00 ET so the Greeks and underlying tick are present before assessing theta hygiene"}}
		return p, true, nil
	}

	intrinsicPerShare := risk.OptionIntrinsicPerShare(row.Right, *row.Underlying, row.Strike)
	extrinsicPerShare := mark - intrinsicPerShare
	extrinsicPctOfMark := extrinsicPerShare / mark * 100
	if extrinsicPerShare <= 0 || extrinsicPctOfMark < policy.Buckets.ThetaHygiene.MinExtrinsicPctOfMark {
		// Intrinsic-dominated (or a stale mark sitting below intrinsic).
		// Closing forfeits intrinsic value and delta exposure to "save" a
		// decay that is mostly not at risk; theta hygiene does not apply. This
		// is also the correct outcome for a SHORT option whose extrinsic has
		// already decayed away — there is no time value left to harvest by
		// buying it back. Suppress and journal for floor calibration.
		key := proposalKey(rpc.TradeProposalBucketThetaHygiene, proposalContractFromPosition(row, positionWireSecType(row.SecType)), action)
		msg := fmt.Sprintf("%s suppressed reason=intrinsic_dominated extrinsic_pct=%.1f dte=%d theta_per_day=%.0f qty=%.0f", strings.ToUpper(strings.TrimSpace(row.Symbol)), extrinsicPctOfMark, dte, thetaPerDay, row.Quantity)
		return rpc.TradeProposal{}, false, &thetaSuppression{Key: key, Reason: "intrinsic_dominated", Message: msg}
	}

	// Genuine time-value bleed. Rank by the forfeitable extrinsic dollars over
	// the remaining life — bounded by projected decay so a thin-theta leg
	// cannot out-rank a fast-decaying near-expiry one. Absolute dollar theta is
	// kept only as the rendered headline (counts/CLI/SPA), never as the rank.
	extrinsicTotal := extrinsicPerShare * qtyAbs * mult
	extrinsicAtRisk := math.Min(extrinsicTotal, thetaPerDay*float64(max(dte, 1)))
	thetaPctOfExtrinsic := math.Abs(*row.Theta) / extrinsicPerShare * 100

	p := baseProposal(policy, status, sources, now, rpc.TradeProposalBucketThetaHygiene, row, action, qty, rpc.OrderPositionEffectClose, fmt.Sprintf("%.0f%% of premium is time value decaying into %d DTE; ~$%.0f extrinsic at risk (intrinsic value and delta are unaffected)", extrinsicPctOfMark, dte, extrinsicAtRisk))
	p.ThetaPerDay = thetaPerDay
	p.Score = extrinsicAtRisk
	p.Details = []string{
		fmt.Sprintf("dte=%d", dte),
		fmt.Sprintf("extrinsic_pct=%.0f", extrinsicPctOfMark),
		fmt.Sprintf("extrinsic_at_risk=%.0f", extrinsicAtRisk),
		fmt.Sprintf("theta_pct_extrinsic=%.0f", thetaPctOfExtrinsic),
	}
	// Transaction-cost guard. row.SpreadPct is never populated for option legs
	// (only the stock-quote enrichment path sets it), so compute the spread
	// from the option's own bid/ask: a close that crosses a spread wider than
	// policy can cost more than the extrinsic it would save.
	if spreadPct, ok := optionSpreadPct(row); ok && spreadPct > policy.Buckets.ThetaHygiene.MaxSpreadPctOfMid {
		p.State = rpc.TradeProposalStateBlocked
		p.Blockers = []rpc.TradingBlocker{{Code: "wide_spread", Message: fmt.Sprintf("option spread %.1f%% exceeds policy max %.1f%% of mid; the round-trip exit cost likely exceeds the extrinsic this would save", spreadPct, policy.Buckets.ThetaHygiene.MaxSpreadPctOfMid)}}
	}
	return p, true, nil
}

// optionSpreadPct is the bid/ask spread as a percentage of mid, computed from
// the option leg's own quote. Returns ok=false when the quote is missing or
// crossed/locked.
func optionSpreadPct(row rpc.PositionView) (float64, bool) {
	if row.OptionBid == nil || row.OptionAsk == nil {
		return 0, false
	}
	bid, ask := *row.OptionBid, *row.OptionAsk
	mid := (bid + ask) / 2
	if mid <= 0 || ask < bid {
		return 0, false
	}
	return (ask - bid) / mid * 100, true
}

// stockStopCoverCode blocks a stock stop row whose every share covers a
// short option.
const stockStopCoverCode = "shares_cover_short_options"

func trailingStopStockProposal(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, row rpc.PositionView, sources rpc.TradeProposalSourceFingerprints, now time.Time, stockProtectionEnabled bool, minTick float64, covering float64, sizingInput ...*rpc.TradeProposalTrailSizing) (rpc.TradeProposal, bool) {
	secType := strings.ToUpper(strings.TrimSpace(row.SecType))
	if secType != rpc.SecTypeStock && secType != "STK" && secType != "ETF" || row.Quantity == 0 {
		return rpc.TradeProposal{}, false
	}
	cfg := policy.Buckets.TrailingStop.StockETF
	qty, fractionalRemainder := closeReduceQuantity(row.Quantity)
	if qty == 0 {
		return rpc.TradeProposal{}, false
	}
	// Shares that cover a short option stay out of the stop: sold on a
	// trigger, they would leave the option uncovered. covering comes from
	// sharesCoveringShortOptions; a line it covers whole gets a blocked row
	// that says so instead of no row.
	effect, fullyCovered := rpc.OrderPositionEffectClose, false
	if covering > 0 {
		if free, _ := closeReduceQuantity(math.Abs(row.Quantity) - covering); free >= 1 {
			qty, fractionalRemainder, effect = free, 0, rpc.OrderPositionEffectReduce
		} else {
			fullyCovered = true
		}
	}
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}
	reference, refSource, refAt := trailingStopReference(row, action)
	if reference <= 0 && stockPositionLooksInactive(row) {
		return rpc.TradeProposal{}, false
	}
	sizing := firstStockTrailSizing(sizingInput)
	if sizing == nil {
		sizing = buildStockTrailSizing(cfg, row, reference, refSource, refAt, stockTrailVolatility{MissingReasons: []string{"atr_14_unavailable"}}, now)
	}
	trailPct := cfg.DefaultPct
	if sizing.ChosenPct > 0 {
		trailPct = sizing.ChosenPct
	}
	p := baseProposal(policy, status, sources, now, rpc.TradeProposalBucketTrailingStop, row, action, qty, effect, fmt.Sprintf("broker-side trailing stop at %.1f%% below/above the instrument price", trailPct))
	p.Contract.MinTick = minTick
	if covering > 0 {
		kind := "calls"
		if row.Quantity < 0 {
			kind = "puts"
		}
		if fullyCovered {
			proposalBlock(&p, stockStopCoverCode, fmt.Sprintf("all %.4g shares of %s cover short %s; a stop on them would leave the %s uncovered, so none is proposed", math.Abs(row.Quantity), p.Symbol, kind, kind))
		} else {
			p.Details = append(p.Details, fmt.Sprintf("%.4g of the %.4g shares cover short %s and are left out of this stop; sold on a trigger they would leave the %s uncovered", covering, math.Abs(row.Quantity), kind, kind))
		}
	}
	p.TIF = policy.Buckets.TrailingStop.EffectiveTIF()
	if fractionalRemainder > 0 {
		p.Details = append(p.Details, fmt.Sprintf("fractional %.4g shares stay unprotected under the integer order path", fractionalRemainder))
	}
	applyTrailToProposal(&p, cfg.OrderType, trailPct, reference, action, cfg.LimitOffsetAbs)
	completeTrailSizingFromProposal(sizing, p.Trail)
	p.TrailSizing = sizing
	p.TriggerMethod = rpc.OrderTriggerMethodLast
	p.Score = math.Abs(row.MarketValue)
	p.Details = append(p.Details, trailingStopTrailDetail(trailPct, p.Trail, p.Contract.Currency))
	if detail := trailingStopSizingDetail(p.TrailSizing); detail != "" {
		p.Details = append(p.Details, detail)
	}
	p.Details = append(p.Details, trailingStopTIFDetail(p.TIF, false))
	enrichProtectiveStopProposal(&p, row, nil)
	if !stockProtectionEnabled {
		proposalBlock(&p, "stock_protection_disabled", "stock/ETF protection is disabled in platform settings")
	}
	if reference <= 0 {
		proposalBlock(&p, "missing_reference_price", "stock/ETF trailing stop requires bid/ask or a positive portfolio mark")
	}
	// 23/5 mixed-mark policy: do not seed a stock/ETF trailing stop from a
	// thin overnight quote. The clock decides, not the last trade's phase: a
	// stock that has not traded tonight still carries its after-hours trade
	// while its bid and ask are the night's. The 20:00 pause, weekends and
	// holidays are not the night session and keep the rule they had; outside
	// the calendar Canary holds the phase is unknown and nothing is blocked.
	if overnightUSStock(row, now) {
		proposalBlock(&p, "overnight_stock_quote", "stock/ETF trailing stop is not seeded from an overnight (23/5) quote; wait for regular or extended-hours liquidity")
	}
	if row.SpreadPct != nil && *row.SpreadPct > cfg.MaxSpreadPctOfMid {
		proposalBlock(&p, "wide_spread", fmt.Sprintf("stock/ETF spread %.1f%% exceeds policy max %.1f%% of mid", *row.SpreadPct, cfg.MaxSpreadPctOfMid))
	}
	return p, true
}

func firstStockTrailSizing(in []*rpc.TradeProposalTrailSizing) *rpc.TradeProposalTrailSizing {
	if len(in) == 0 {
		return nil
	}
	return cloneTrailSizing(in[0])
}

// optionExitProposal turns one exact-contract decision into its row. The loss
// exit, the expiry close and the profit take are full DAY patient limit
// closes; the profit trail is a DAY TRAIL LIMIT measured from its high water;
// anything unmeasured or held back is a blocked review row. The Rulebook
// supplies the loss line and the expiry act level.
func optionExitProposal(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, row rpc.PositionView, sources rpc.TradeProposalSourceFingerprints, now time.Time, decision risk.OptionExitDecision, economicRole string, minTick float64, rulebook risk.RulebookPolicy) (rpc.TradeProposal, bool) {
	if !strings.EqualFold(row.SecType, "OPTION") && !strings.EqualFold(row.SecType, "OPT") || row.Quantity == 0 {
		return rpc.TradeProposal{}, false
	}
	cfg := policy.Buckets.TrailingStop.Options
	lossExitPct := rulebook.ExitActLossPct
	dte := optionExitDTE(row, now)
	qty, remainder := 0, 0.0
	if !math.IsNaN(row.Quantity) && !math.IsInf(row.Quantity, 0) {
		qty, remainder = closeReduceQuantity(row.Quantity)
	}
	bucket, reason := rpc.TradeProposalBucketOptionExitReview,
		"option exit needs review; current intent or exact-contract evidence is incomplete"
	switch decision.Action {
	case risk.OptionExitActionLoss:
		bucket = rpc.TradeProposalBucketOptionLossExit
		reason = fmt.Sprintf("fresh executable bid is %.1f%% below cost; Rulebook exits the full directional option at %.1f%% loss", math.Abs(decision.ReturnPct), lossExitPct)
	case risk.OptionExitActionExpiryClose:
		bucket = rpc.TradeProposalBucketOptionExpiryClose
		reason = fmt.Sprintf("in-the-money long option, %d days to expiry; closing avoids exercise at expiry", dte)
	case risk.OptionExitActionProfitTrail:
		bucket = rpc.TradeProposalBucketTrailingStop
		reason = fmt.Sprintf("directional option gained %.1f%% versus cost; profit trail armed at %.1f%%", decision.ReturnPct, cfg.ProfitArmGainPct)
		if decision.HighWater > decision.ReferencePrice {
			reason += fmt.Sprintf(" trails from its high water of %.2f", decision.HighWater)
		}
	case risk.OptionExitActionProfitTake:
		// The take shares the trail's bucket and key, so the next refresh
		// carries the same high water whichever of the two was published.
		bucket = rpc.TradeProposalBucketTrailingStop
		reason = fmt.Sprintf("profit trail from the high water of %.2f was hit", decision.HighWater)
	default:
		if decision.Measured {
			reason = optionExitHeldReason(decision, cfg, dte)
		}
	}
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}
	p := baseProposal(policy, status, sources, now, bucket, row, action, qty, rpc.OrderPositionEffectClose, reason)
	p.Contract.MinTick = minTick
	p.TIF = cfg.EffectiveTIF()
	p.LimitPrice = nil
	p.Score = math.Abs(row.MarketValue)
	p.OptionExit = &rpc.TradeProposalOptionExit{
		Kind: nonEmptyString(decision.Action, "review"), Intent: optionExitIntentState(cfg, row.ConID, now), EconomicRole: economicRole,
		DTE: dte, MinDTE: cfg.MinDTE, ExpiryCloseDTE: rulebook.RunwayActDTE, LossExitPct: lossExitPct, ProfitArmGainPct: cfg.ProfitArmGainPct,
		LockedGainPct: cfg.LockedGainPct, ProfitTrailPct: cfg.DefaultPct, MinTrailPct: cfg.MinPct,
		MaxTrailPct: cfg.MaxPct, MaxSpreadPctOfMid: cfg.MaxSpreadPctOfMid, MinTrailAbs: cfg.MinTrailAbs,
		SpreadMultiple: cfg.SpreadMultiple, Method: "fresh_bid_vs_multiplier_adjusted_cost",
	}
	if positiveFinite(decision.CostPremium) {
		p.OptionExit.CostBasisPremium = cloneFloat64Ptr(&decision.CostPremium)
	}
	if positiveFinite(decision.ReferencePrice) {
		p.OptionExit.ReferencePrice = cloneFloat64Ptr(&decision.ReferencePrice)
		// A held row was measured; only an unmeasured one has no return.
		if decision.Action != "" || decision.Measured {
			p.OptionExit.ReturnPct = cloneFloat64Ptr(&decision.ReturnPct)
		}
	}
	if positiveFinite(decision.Underlying) {
		p.OptionExit.UnderlyingPrice = cloneFloat64Ptr(&decision.Underlying)
	}
	if positiveFinite(decision.HighWater) {
		p.OptionExit.HighWaterPerShare = cloneFloat64Ptr(&decision.HighWater)
	}
	if remainder > 0 || qty <= 0 {
		optionExitBlock(&p, "whole_contract_quantity_required", "option exits require a positive whole-contract position quantity")
	}
	for _, code := range decision.Blockers {
		optionExitBlock(&p, code, optionExitBlockerMessage(code, cfg))
	}
	if decision.Action == "" {
		// A measured row held back by a later rule names that rule; only an
		// unmeasured row reports incomplete evidence.
		if !decision.Measured {
			optionExitBlock(&p, "option_exit_measurement_unavailable", "exact-contract option exit evidence is incomplete; no threshold or order may be inferred")
		}
		p.LimitPrice = nil
		return p, true
	}
	switch decision.Action {
	case risk.OptionExitActionLoss:
		p.Details = append(p.Details,
			fmt.Sprintf("rulebook_loss_exit=%.1f%% from multiplier-adjusted cost on fresh bid", lossExitPct),
			"order=DAY patient midpoint limit; may remain unfilled; no resting loss stop and no overnight loss guarantee")
		return p, true
	case risk.OptionExitActionExpiryClose:
		right := "call"
		if strings.EqualFold(strings.TrimSpace(row.Right), "P") {
			right = "put"
		}
		p.Details = append(p.Details,
			fmt.Sprintf("expiry_close: %s strike %g, underlying %.2f from the exact-contract risk receipt; %d DTE, at or below the Rulebook expiry act level of %d", right, row.Strike, decision.Underlying, dte, rulebook.RunwayActDTE),
			"order=DAY patient midpoint limit; may remain unfilled, and an unfilled in-the-money option can still be exercised at expiry")
		return p, true
	case risk.OptionExitActionProfitTake:
		p.Details = append(p.Details,
			fmt.Sprintf("profit_trail: high_water=%.2f trail=%.2f (%.1f%%) stop=%.2f locks %+.1f%% over cost; the fresh bid %.2f is at or below the stop", decision.HighWater, decision.TrailAmount, decision.TrailPct, decision.InitialStop, decision.InitialLockPct, decision.ReferencePrice),
			"order=DAY patient midpoint limit close, because a broker trail placed now would trigger on arrival; may remain unfilled")
		return p, true
	}

	// The trail's distance, native percentage and initial stop are measured
	// from its high water, the fresh bid unless a higher mark was carried.
	trailRef := decision.HighWater
	if !positiveFinite(trailRef) {
		trailRef = decision.ReferencePrice
	}
	trailAmount := ceilPriceToTick(decision.TrailAmount, trailMinimumTick(p.Contract, trailRef))
	chosenPct := 0.0
	if trailRef > 0 {
		chosenPct = trailAmount / trailRef * 100
	}
	applyNativeTrailPercentToProposal(&p, cfg.OrderType, chosenPct, trailAmount, trailRef, rpc.OrderActionSell, cfg.LimitOffsetAbs)
	initialLockPct := 0.0
	if decision.CostPremium > 0 && p.Trail != nil {
		initialLockPct = (p.Trail.InitialStopPrice/decision.CostPremium - 1) * 100
		p.OptionExit.InitialLockedGainPct = cloneFloat64Ptr(&initialLockPct)
	}
	if p.Trail == nil || !risk.OptionExitLockedGainMet(decision.CostPremium, p.Trail.InitialStopPrice, cfg.LockedGainPct) {
		optionExitBlock(&p, "option_trail_locked_gain_not_met", fmt.Sprintf("rounded initial stop must retain at least %.1f%% over cost; wider spread/tick floors cannot weaken that invariant", cfg.LockedGainPct))
	}
	if !risk.OptionExitTrailPctWithinBounds(trailRef, trailAmount, cfg.MinPct, cfg.MaxPct) {
		optionExitBlock(&p, "option_trail_outside_policy_bounds", fmt.Sprintf("rounded premium trail must stay within the %.1f%% to %.1f%% approved range", cfg.MinPct, cfg.MaxPct))
	}
	referenceSource := "bid"
	if trailRef > decision.ReferencePrice {
		referenceSource = "high_water"
	}
	p.TrailSizing = &rpc.TradeProposalTrailSizing{
		Method: "option-profit-lock-v1", Version: "option-profit-lock-v1", SelectedBy: optionTrailSelectedBy(cfg, decision),
		ReferencePrice: cloneFloat64Ptr(&trailRef), ReferenceSource: referenceSource, ReferenceAsOf: row.PriceAt,
		PolicyMinPct: cfg.MinPct, PolicyDefaultPct: cfg.DefaultPct, PolicyMaxPct: cfg.MaxPct,
		ChosenPct: chosenPct, ChosenAmount: cloneFloat64Ptr(&trailAmount), InitialStopPrice: cloneFloat64Ptr(&p.Trail.InitialStopPrice),
		SpreadPct: cloneFloat64Ptr(&decision.SpreadPctOfMid), SpreadMultiplier: cloneFloat64Ptr(&cfg.SpreadMultiple), AsOf: now,
	}
	p.Details = append(p.Details,
		trailingStopPremiumTrailDetail(chosenPct, p.Trail, p.Contract.Currency),
		fmt.Sprintf("profit_arm=+%.1f%% locked_gain>=+%.1f%% initial=+%.1f%%", cfg.ProfitArmGainPct, cfg.LockedGainPct, initialLockPct),
		trailingStopTIFDetail(p.TIF, true))
	if referenceSource == "high_water" {
		p.Details = append(p.Details, fmt.Sprintf("high_water=%.2f carried from the last published row (fresh bid %.2f); it resets when the cost basis or quantity changes, when a refresh cannot measure this option, and on a daemon restart", trailRef, decision.ReferencePrice))
	}
	return p, true
}

// optionExitHeldReason explains a measured row that a later rule holds back:
// the profit trail below its DTE floor, or an expiry window whose moneyness
// cannot be read.
func optionExitHeldReason(decision risk.OptionExitDecision, cfg policyfiles.TrailOption, dte int) string {
	switch {
	case slices.Contains(decision.Blockers, "option_expiry_underlying_unavailable"):
		return fmt.Sprintf("option is %d days from expiry and its underlying price is unavailable; Canary cannot tell whether it is in the money", dte)
	case slices.Contains(decision.Blockers, "option_exit_min_dte"):
		return fmt.Sprintf("directional option is %+.1f%% versus cost; the profit trail needs at least %d DTE (%d left) while the loss exit still applies until expiry", decision.ReturnPct, cfg.MinDTE, dte)
	default:
		return "option exit needs review; current intent or exact-contract evidence is incomplete"
	}
}

// applyNativeTrailPercentToProposal sends the option profit-lock distance as
// IBKR's broker-managed percentage trail. initialAmount is the exact-tick
// activation distance used to seed and verify the initial stop; it is not sent
// as a second trail field because IBKR requires amount xor percentage.
func applyNativeTrailPercentToProposal(p *rpc.TradeProposal, orderType string, pct, initialAmount, reference float64, action string, limitOffset float64) {
	if p == nil {
		return
	}
	p.OrderType = strings.ToUpper(strings.TrimSpace(orderType))
	p.Trail = &rpc.OrderTrailSpec{
		Basis:            rpc.OrderTrailBasisInstrumentPrice,
		OffsetType:       rpc.OrderTrailOffsetPercent,
		TrailingPercent:  cloneFloat64Ptr(&pct),
		InitialStopPrice: trailingStopInitialPriceForContract(action, reference, initialAmount, p.Contract),
	}
	if strings.EqualFold(p.OrderType, rpc.OrderTypeTRAILLIMIT) && limitOffset > 0 {
		p.Trail.LimitOffset = cloneFloat64Ptr(&limitOffset)
	}
	p.LimitPrice = nil
}

func applyTrailToProposal(p *rpc.TradeProposal, orderType string, pct, reference float64, action string, limitOffset float64) {
	if p == nil {
		return
	}
	p.OrderType = strings.ToUpper(strings.TrimSpace(orderType))
	if p.OrderType == "" {
		p.OrderType = rpc.OrderTypeTRAIL
	}
	trail := &rpc.OrderTrailSpec{
		Basis:      rpc.OrderTrailBasisInstrumentPrice,
		OffsetType: rpc.OrderTrailOffsetPercent,
	}
	if reference > 0 {
		amount := ceilPriceToTick(reference*pct/100, trailMinimumTick(p.Contract, reference))
		trail.OffsetType = rpc.OrderTrailOffsetAmount
		trail.TrailingAmount = cloneFloat64Ptr(&amount)
		trail.InitialStopPrice = trailingStopInitialPriceForContract(action, reference, amount, p.Contract)
	} else {
		trail.TrailingPercent = cloneFloat64Ptr(&pct)
	}
	if strings.EqualFold(p.OrderType, rpc.OrderTypeTRAILLIMIT) && limitOffset > 0 {
		trail.LimitOffset = cloneFloat64Ptr(&limitOffset)
	}
	p.Trail = trail
	if isTrailOrderType(p.OrderType) {
		p.LimitPrice = nil
	}
}

func trailingStopTrailDetail(pct float64, trail *rpc.OrderTrailSpec, currency string) string {
	return trailingStopTrailDetailWithLabel("trail", pct, trail, currency)
}

func trailingStopPremiumTrailDetail(pct float64, trail *rpc.OrderTrailSpec, currency string) string {
	return trailingStopTrailDetailWithLabel("premium trail", pct, trail, currency)
}

func trailingStopTrailDetailWithLabel(label string, pct float64, trail *rpc.OrderTrailSpec, currency string) string {
	if trail != nil && trail.TrailingAmount != nil {
		unit := strings.ToUpper(strings.TrimSpace(currency))
		if unit == "" {
			unit = "currency"
		}
		return fmt.Sprintf("%s=%.1f%% initial -> fixed %.2f %s broker trail", label, pct, *trail.TrailingAmount, unit)
	}
	return fmt.Sprintf("%s=%.1f%%", label, pct)
}

func trailingStopReference(row rpc.PositionView, action string) (float64, string, time.Time) {
	at := row.QuotePriceAt
	if at.IsZero() {
		at = row.PriceAt
	}
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		if row.Ask != nil && *row.Ask > 0 {
			return *row.Ask, "ask", at
		}
	} else if row.Bid != nil && *row.Bid > 0 {
		return *row.Bid, "bid", at
	}
	if row.QuotePrice != nil && *row.QuotePrice > 0 {
		source := strings.TrimSpace(row.QuotePriceSource)
		if source == "" {
			source = "quote_price"
		}
		return *row.QuotePrice, source, row.QuotePriceAt
	}
	if row.Mark > 0 {
		return row.Mark, "mark", row.PriceAt
	}
	if row.ValuationMark > 0 {
		return row.ValuationMark, "valuation_mark", row.PriceAt
	}
	return 0, "", time.Time{}
}

func completeTrailSizingFromProposal(sizing *rpc.TradeProposalTrailSizing, trail *rpc.OrderTrailSpec) {
	if sizing == nil || trail == nil {
		return
	}
	sizing.ChosenAmount = cloneFloat64Ptr(trail.TrailingAmount)
	if trail.InitialStopPrice > 0 {
		sizing.InitialStopPrice = new(trail.InitialStopPrice)
	}
}

func trailingStopSizingDetail(sizing *rpc.TradeProposalTrailSizing) string {
	if sizing == nil {
		return ""
	}
	if sizing.Fallback {
		fallbackPct := sizing.PolicyFallbackPct
		if fallbackPct <= 0 {
			fallbackPct = sizing.ChosenPct
		}
		return fmt.Sprintf("trail_sizing=fallback %.1f%%: ATR unavailable, %.1f%% policy fallback used", sizing.ChosenPct, fallbackPct)
	}
	if sizing.Capped {
		return fmt.Sprintf("trail_sizing=%s %.1f%% capped at policy max %.1f%%", sizing.SelectedBy, sizing.ChosenPct, sizing.PolicyMaxPct)
	}
	if sizing.SelectedBy != "" {
		return fmt.Sprintf("trail_sizing=%s %.1f%%", sizing.SelectedBy, sizing.ChosenPct)
	}
	return ""
}

func stockPositionLooksInactive(row rpc.PositionView) bool {
	return row.Mark <= 0 &&
		row.ValuationMark <= 0 &&
		row.MarketValue == 0 &&
		(row.QuotePrice == nil || *row.QuotePrice <= 0) &&
		(row.Bid == nil || *row.Bid <= 0) &&
		(row.Ask == nil || *row.Ask <= 0)
}

func optionTrailReference(row rpc.PositionView, action string) (reference float64, spreadAbs float64, ok bool) {
	if row.OptionBid == nil || row.OptionAsk == nil || *row.OptionBid <= 0 || *row.OptionAsk <= 0 || *row.OptionAsk < *row.OptionBid {
		return 0, 0, false
	}
	spreadAbs = *row.OptionAsk - *row.OptionBid
	if strings.EqualFold(action, rpc.OrderActionBuy) {
		return *row.OptionAsk, spreadAbs, true
	}
	return *row.OptionBid, spreadAbs, true
}

func directionalOptionIntents(cfg policyfiles.TrailOption) map[int]policyfiles.DirectionalIntent {
	out := make(map[int]policyfiles.DirectionalIntent, len(cfg.DirectionalIntents))
	for _, intent := range cfg.DirectionalIntents {
		if intent.ConID > 0 {
			out[intent.ConID] = intent
		}
	}
	return out
}

// optionExitPurpose applies standing policy only to an ordinary, ungrouped
// contract with no exact override. An expired override remains an exception;
// defaults cannot silently renew it or dissolve a strategy.
func optionExitPurpose(cfg policyfiles.TrailOption, row rpc.PositionView, pos *rpc.PositionsResult, legs map[int]bool, ambiguous map[string]bool, pol risk.RulebookPolicy, now time.Time) string {
	for _, intent := range cfg.DirectionalIntents {
		if intent.ConID == row.ConID && row.ConID > 0 {
			return optionExitIntentState(cfg, row.ConID, now)
		}
	}
	contract, valid := optionExitContract(row)
	if !valid || contract.SecType != "OPT" || row.Quantity <= 0 || row.Multiplier != 100 || legs[row.ConID] || ambiguous[normSym(row.Symbol)] || pos == nil {
		return "unconfirmed"
	}
	if cfg.DefaultIndexPutsProtection && row.Right == "P" && pol.IsHedgeSymbol(row.Symbol) {
		return "protection"
	}
	if cfg.DefaultLongCallsDirectional && (row.Right == "C" || row.Right == "P") {
		// A long option is a hedge only where there is something it can cover:
		// a call over a short stock of its own underlying, a put over a long
		// stock of its own underlying, or, for an index option, such a stock
		// anywhere in the book. A holding elsewhere is unrelated exposure and
		// does not turn every long option into an open question. A short
		// option of the same underlying is already a spread or an ambiguous
		// set above. An invalid quantity anywhere leaves the book
		// unclassifiable. Hedge-listed puts were classified above when the
		// protection default is on; with it off they follow the same rule.
		if !optionExitBookQuantitiesValid(pos) {
			return "unconfirmed"
		}
		if optionExitCallHedge(row, pos, pol) || optionExitPutHedge(row, pos, pol) {
			return "protection"
		}
		return "directional"
	}
	return "unconfirmed"
}

// optionExitBookQuantitiesValid reports whether every held quantity is a
// number; a NaN or infinite quantity anywhere leaves the book unclassifiable.
func optionExitBookQuantitiesValid(pos *rpc.PositionsResult) bool {
	for _, holdings := range [][]rpc.PositionView{pos.Stocks, pos.Options} {
		for _, holding := range holdings {
			if math.IsNaN(holding.Quantity) || math.IsInf(holding.Quantity, 0) {
				return false
			}
		}
	}
	return true
}

// optionExitStrategyScope preserves confirmed or unresolved strategy membership.
// An inferred pair of long options may be managed independently only when both
// exact contracts have current operator declarations. Group exposure is unchanged.
// A strategy of one option leg (a call written against shares) is a name for
// the position, not a unit: its call stays a contract of its own here.
func optionExitStrategyScope(pos *rpc.PositionsResult, intents map[int]policyfiles.DirectionalIntent, now time.Time) (map[int]bool, map[string]bool) {
	legs := make(map[int]bool)
	ambiguous := make(map[string]bool)
	if pos == nil {
		return legs, ambiguous
	}
	memberships := make(map[int]int)
	for _, strategy := range pos.Strategies {
		if len(strategy.Legs) < 2 && strategy.Stock != nil {
			continue
		}
		for _, leg := range strategy.Legs {
			memberships[leg.Contract.ConID]++
		}
	}
	for _, strategy := range pos.Strategies {
		if len(strategy.Legs) < 2 && strategy.Stock != nil {
			continue
		}
		independent := optionExitIndependentInferredPair(strategy, intents, now)
		for _, leg := range strategy.Legs {
			if memberships[leg.Contract.ConID] != 1 {
				independent = false
			}
		}
		if independent {
			continue
		}
		for _, leg := range strategy.Legs {
			if leg.Contract.ConID > 0 {
				legs[leg.Contract.ConID] = true
			}
		}
	}
	for _, issue := range pos.StrategyIssues {
		if underlying := strings.ToUpper(strings.TrimSpace(issue.Underlying)); underlying != "" {
			ambiguous[underlying] = true
		}
	}
	return legs, ambiguous
}

func optionExitIndependentInferredPair(strategy rpc.PositionStrategy, intents map[int]policyfiles.DirectionalIntent, now time.Time) bool {
	if strategy.Source != rpc.PositionStrategySourceInferred || strategy.Status != rpc.PositionStrategyStatusCurrent ||
		strategy.GuaranteedCombo || len(strategy.Legs) != 2 {
		return false
	}
	first := 0
	for _, leg := range strategy.Legs {
		id := leg.Contract.ConID
		intent, ok := intents[id]
		if id <= 0 || id == first || !ok || intent.ConID != id || !intent.IndependentExit ||
			intent.ApprovedAt.IsZero() || now.Before(intent.ApprovedAt) || !now.Before(intent.ExpiresAt) ||
			leg.Quantity <= 0 || math.IsNaN(leg.Quantity) || math.IsInf(leg.Quantity, 0) ||
			math.Abs(leg.Quantity-math.Round(leg.Quantity)) > 1e-9 {
			return false
		}
		first = id
	}
	return true
}

// optionExitEconomicRole refuses to infer intent from a hedge-listed put's
// product shape. Such a contract must be economically directional under the
// current Rulebook as well as explicitly declared directional by the operator.
func optionExitEconomicRole(row rpc.PositionView, pol risk.RulebookPolicy, evidence ...optionExitBookEvidence) (bool, string) {
	if !pol.IsHedgeSymbol(row.Symbol) || !strings.EqualFold(strings.TrimSpace(row.Right), "P") {
		return true, risk.IndexPutRoleDirectional
	}
	if len(evidence) == 1 && evidence[0].Scope != "" && evidence[0].Fingerprint != "" && !evidence[0].AsOf.IsZero() {
		role := evidence[0].Roles[row.ConID]
		if role == risk.IndexPutRoleDirectional || role == risk.IndexPutRoleProtection {
			return role == risk.IndexPutRoleDirectional, role
		}
	}
	return false, risk.IndexPutRoleUnclassified
}

// Blocker codes for an exact option quote that was requested and never read.
// They lead the quote requirements the failure leaves unmet, so a broker
// outage does not read as a missing market.
const (
	optionQuoteBrokerUnavailable = "option_quote_broker_unavailable"
	optionQuoteRequestFailed     = "option_quote_request_failed"
)

// errOptionExitBrokerUnavailable marks a quote read that ended because the
// broker connection changed or was not ready, rather than a request the
// broker refused or did not answer in time.
var errOptionExitBrokerUnavailable = errors.New("broker connection changed or not ready")

// optionExitExactQuote discards any symbol/Greeks-cache quote fields and reads
// a new non-sharing subscription keyed by the held contract's positive ConID.
// This keeps SPX/SPXW and other trading-class distinctions exact and carries
// the broker tick receipt time into the decision row. When no quote was read
// it also returns the fixed blocker code naming why; broker error text never
// leaves this function.
func (e *proposalEngine) optionExitExactQuote(ctx context.Context, row rpc.PositionView) (rpc.PositionView, string) {
	row = optionExitWithoutQuote(row)
	if e == nil || e.server == nil || row.ConID <= 0 {
		return row, ""
	}
	contract := proposalContractFromPosition(row, positionWireSecType(row.SecType))
	var quote rpc.OrderQuoteSnapshot
	var err error
	if e.optionExitSource != nil {
		quote, err = e.optionExitSource.quote(ctx, contract)
	} else {
		authority, captureErr := e.server.captureOrderPreviewBrokerAuthority()
		if captureErr != nil || authority == nil {
			return row, optionQuoteBrokerUnavailable
		}
		quote, err = (optionExitBrokerSource{server: e.server, authority: authority}).quote(ctx, contract)
	}
	if errors.Is(err, errOptionExitBrokerUnavailable) {
		return row, optionQuoteBrokerUnavailable
	}
	if err != nil {
		return row, optionQuoteRequestFailed
	}
	row.OptionBid = cloneFloat64Ptr(quote.Bid)
	row.OptionAsk = cloneFloat64Ptr(quote.Ask)
	row.DataType = quote.DataType
	row.PriceAt = quote.PriceAt
	row.PriceAsOf = quote.PriceAsOf
	row.Stale = quote.Stale
	row.StaleReason = quote.StaleReason
	row.SessionContext = quote.SessionContext
	return row, ""
}

// leadWithQuoteReadFailure puts the reason no quote was read ahead of every
// other blocker. The quote requirements it leaves unmet stay in the payload
// for adapters that classify on them.
func leadWithQuoteReadFailure(p *rpc.TradeProposal, code string, cfg policyfiles.TrailOption) {
	if p == nil || code == "" {
		return
	}
	p.State = rpc.TradeProposalStateBlocked
	p.Blockers = slices.Insert(p.Blockers, 0, rpc.TradingBlocker{Code: code, Message: optionExitBlockerMessage(code, cfg), Action: optionExitBlockerAction(code)})
}

func optionExitWithoutQuote(row rpc.PositionView) rpc.PositionView {
	row.OptionBid = nil
	row.OptionAsk = nil
	row.DataType = ""
	row.PriceAt = time.Time{}
	row.PriceAsOf = ""
	row.Stale = true
	row.StaleReason = "exact option quote unavailable"
	row.SessionContext = nil
	return row
}

// optionExitRowContext is what one row's evaluation needs beyond the position:
// its resolved purpose, grouping and role, whether a quote was requested, the
// Rulebook's loss line and expiry act level, the fresh underlying price from
// this refresh's exact evidence and the profit trail's carried high water.
type optionExitRowContext struct {
	directionalIntent bool
	standalone        bool
	roleAllowed       bool
	// quoteSkipped means the engine requested no broker quote for this row.
	quoteSkipped   bool
	lossExitPct    float64
	expiryCloseDTE int
	underlying     float64
	highWater      risk.OptionExitHighWater
}

func evaluateOptionExitRow(cfg policyfiles.TrailOption, row rpc.PositionView, now time.Time, rc optionExitRowContext) risk.OptionExitDecision {
	dte := optionExitDTE(row, now)
	sessionOpen := marketcal.USOptionsOpen(now)
	if row.SessionContext != nil {
		sessionOpen = row.SessionContext.IsOpen
	}
	in := risk.OptionExitInput{
		ConID: row.ConID, Quantity: row.Quantity, Multiplier: row.Multiplier, AvgCost: row.AvgCost,
		DTE: dte, DirectionalIntent: rc.directionalIntent, Standalone: rc.standalone, EconomicRoleAllowed: rc.roleAllowed,
		QuoteLive: rpc.IsLiveDataType(row.DataType), QuoteFresh: !row.Stale && !row.PriceAt.IsZero(),
		SessionOpen: sessionOpen, QuoteSkipped: rc.quoteSkipped,
		Right: row.Right, Strike: row.Strike, Underlying: rc.underlying, CarriedHighWater: rc.highWater,
	}
	if row.OptionBid != nil {
		in.Bid = *row.OptionBid
	}
	if row.OptionAsk != nil {
		in.Ask = *row.OptionAsk
	}
	return risk.EvaluateOptionExit(in, risk.OptionExitPolicy{
		MinDTE: cfg.MinDTE, LossExitPct: rc.lossExitPct, ProfitArmGainPct: cfg.ProfitArmGainPct,
		ProfitTrailPct: cfg.DefaultPct, LockedGainPct: cfg.LockedGainPct, MinTrailPct: cfg.MinPct,
		MaxTrailPct: cfg.MaxPct, MaxSpreadPctOfMid: cfg.MaxSpreadPctOfMid,
		MinTrailAbs: cfg.MinTrailAbs, SpreadMultiple: cfg.SpreadMultiple, ExpiryCloseDTE: rc.expiryCloseDTE,
	})
}

// optionExitTrailKey is the key a long leg's profit trail and profit take
// publish under: the trailing-stop bucket's sell close of the exact contract.
func optionExitTrailKey(row rpc.PositionView) string {
	return proposalKey(rpc.TradeProposalBucketTrailingStop, proposalContractFromPosition(row, positionWireSecType(row.SecType)), rpc.OrderActionSell)
}

// legHighWater carries a single option's profit-trail high-water mark across
// refreshes from the last published row of the same leg, with the cost basis
// and quantity it was recorded against, exactly as unitHighWater does for a
// unit. The evaluator drops it when either changed. A daemon restart starts it
// again from the current bid.
func (e *proposalEngine) legHighWater(key string) risk.OptionExitHighWater {
	if e == nil {
		return risk.OptionExitHighWater{}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, p := range e.snapshot.Proposals {
		if p.Key == key && p.OptionExit != nil && p.OptionExit.HighWaterPerShare != nil {
			out := risk.OptionExitHighWater{PerShare: *p.OptionExit.HighWaterPerShare, Quantity: p.PositionQuantity}
			if p.OptionExit.CostBasisPremium != nil {
				out.CostPremium = *p.OptionExit.CostBasisPremium
			}
			return out
		}
	}
	return risk.OptionExitHighWater{}
}

func optionExitDTE(row rpc.PositionView, now time.Time) int {
	if dte, ok := optionDTE(row.Expiry, now); ok {
		return dte
	}
	return -1
}

func optionExitIntentState(cfg policyfiles.TrailOption, conID int, now time.Time) string {
	for _, intent := range cfg.DirectionalIntents {
		if intent.ConID == conID && conID > 0 && !now.Before(intent.ApprovedAt) && now.Before(intent.ExpiresAt) {
			return "directional"
		}
	}
	return "unconfirmed"
}

func optionExitBlock(p *rpc.TradeProposal, code, message string) {
	proposalBlock(p, code, message)
	for i := range p.Blockers {
		if p.Blockers[i].Code == code {
			p.Blockers[i].Action = optionExitBlockerAction(code)
		}
	}
}

func optionExitBlockerAction(code string) string {
	switch code {
	case "directional_intent_required":
		return "Operator: confirm whether this exact option is a directional trade or portfolio protection; record directional intent only if that is its actual purpose."
	case "standalone_option_required":
		return "Operator: review the legs together. Only current independent-exit declarations for both exact long legs can resolve an inferred pair; confirmed strategy lineage and unresolved grouping still require the strategy workflow."
	case "directional_role_not_confirmed":
		return "Canary needs fresh broker Greeks tied to each exact contract and a complete portfolio exposure check. Shared Greeks or another intent approval cannot clear this blocker."
	case "long_option_required":
		return "Review this short option through the strategy or short-position workflow; the approved option exit policy covers long positions only."
	case "exact_contract_required", "whole_contract_quantity_required", "option_cost_basis_unavailable", "option_numeric_input_invalid":
		return "Refresh broker positions and resolve the missing or invalid contract, quantity or cost evidence before considering an exit."
	case optionQuoteBrokerUnavailable:
		return "This says nothing about the contract's market. Canary reads the quote again on its next refresh once the broker connection is ready; `canary status` shows the connection."
	case optionQuoteRequestFailed:
		return "Canary requests the quote again on its next refresh. If this repeats while the options session is open, check `canary status` and the options market-data subscription; a contract without a two-sided market stays blocked."
	case "live_option_quote_required", "fresh_option_quote_required", "two_sided_option_quote_required", "option_spread_too_wide":
		return "Once intent is current, refresh during the listed-options session with live two-sided quotes for this exact contract. Canary must verify freshness and spread."
	case "option_rth_closed":
		return "Re-evaluate when the regular listed-options session opens; a closed-market review does not establish an executable exit."
	case "option_exit_min_dte":
		return "Nothing to fix: the profit trail needs its approved minimum DTE, and the loss exit still applies until expiry. Close the position yourself if you want to keep the gain now."
	case "option_expiry_underlying_unavailable":
		return "Canary reads the underlying price from the exact-contract risk data it collects for the whole book during the options session; refresh once that data is complete. Until then, check yourself whether the option is in the money before it expires."
	case "option_trail_outside_policy_bounds", "option_trail_locked_gain_not_met":
		return "Review an alternative exit. Current spread and tick constraints cannot produce the approved profit trail; do not widen its limits automatically."
	case "option_exit_policy_invalid":
		return "Correct the invalid option policy before refreshing proposals; do not substitute unapproved numeric defaults."
	default:
		return "Resolve the specific blockers above and refresh proposals. This review row is not a measured action, a working stop or permission to trade."
	}
}

func optionExitBlockerMessage(code string, cfg policyfiles.TrailOption) string {
	switch code {
	case "exact_contract_required":
		return "option exits require a positive exact broker contract id"
	case "directional_intent_required":
		return "option purpose is not confirmed by a current exact-contract directional declaration (missing, future or expired)"
	case "standalone_option_required":
		return "option belongs to or may belong to a multi-leg strategy; close it through the strategy workflow"
	case "directional_role_not_confirmed":
		return "exact-contract risk evidence has not confirmed directional exposure; current shared Greeks cannot establish this role, and declared intent alone cannot authorize removing possible protection"
	case "long_option_required":
		return "option exit V1 supports long option positions only"
	case "whole_contract_quantity_required":
		return "option exits require a positive whole-contract position quantity"
	case "option_exit_min_dte":
		return fmt.Sprintf("the profit trail requires at least %d calendar DTE; the loss exit still applies up to and including expiry day", cfg.MinDTE)
	case "option_expiry_underlying_unavailable":
		return "the option is inside the Rulebook expiry window, but no fresh underlying price from this refresh's exact-contract evidence shows whether it is in the money"
	case "option_cost_basis_unavailable":
		return "option exit requires positive multiplier-adjusted broker cost basis"
	case optionQuoteBrokerUnavailable:
		return "no option quote was read: the broker connection changed or was not ready"
	case optionQuoteRequestFailed:
		return fmt.Sprintf("no option quote was read: the exact-contract request failed or no two-sided quote arrived within %s", optionExitQuoteTimeout)
	case "live_option_quote_required":
		return "option exit requires live option market data"
	case "fresh_option_quote_required":
		return "option exit requires a fresh timestamped option quote"
	case "option_rth_closed":
		return "option exit proposals require the regular listed-options session to be open"
	case "two_sided_option_quote_required":
		return "option exit requires a positive two-sided option bid/ask"
	case "option_spread_too_wide":
		return fmt.Sprintf("option spread exceeds the %.1f%% of mid outer data-quality limit", cfg.MaxSpreadPctOfMid)
	case "option_trail_outside_policy_bounds":
		return fmt.Sprintf("computed premium trail falls outside the %.1f%% to %.1f%% policy bounds", cfg.MinPct, cfg.MaxPct)
	case "option_trail_locked_gain_not_met":
		return fmt.Sprintf("initial trail stop must retain at least %.1f%% over cost after spread and tick floors", cfg.LockedGainPct)
	case "option_numeric_input_invalid":
		return "option exit received a non-finite position, cost, or quote value and is blocked"
	case "option_exit_policy_invalid":
		return "option exit policy contains a non-finite numeric value and is blocked"
	default:
		return "option exit policy requirement is not satisfied"
	}
}

func optionTrailSelectedBy(cfg policyfiles.TrailOption, decision risk.OptionExitDecision) string {
	const eps = 1e-9
	reference := decision.HighWater
	if !positiveFinite(reference) {
		reference = decision.ReferencePrice
	}
	defaultAmount := reference * cfg.DefaultPct / 100
	spreadFloor := cfg.SpreadMultiple * decision.SpreadAbs
	if spreadFloor > defaultAmount+eps && spreadFloor >= cfg.MinTrailAbs-eps {
		return "spread_floor"
	}
	if cfg.MinTrailAbs > defaultAmount+eps && cfg.MinTrailAbs >= spreadFloor-eps {
		return "absolute_floor"
	}
	return "policy_default"
}

func proposalBlock(p *rpc.TradeProposal, code, message string) {
	if p == nil {
		return
	}
	p.State = rpc.TradeProposalStateBlocked
	p.Blockers = appendTradingBlockerOnce(p.Blockers, rpc.TradingBlocker{Code: code, Message: message})
}

// positionWireSecType maps PositionView.SecType — the canonical AssetType
// enum carried on position rows ("STOCK", "OPTION", …; positionSecType is
// the forward mapping) — to the IBKR wire security type for broker contract
// fields. The enum forms are not valid on the wire: TWS rejects secType
// "STOCK" with error 321 "Please enter a valid security type".
func positionWireSecType(raw string) string {
	switch {
	case strings.EqualFold(raw, "OPTION") || strings.EqualFold(raw, "OPT"):
		return "OPT"
	case strings.EqualFold(raw, "ETF"):
		return "ETF"
	case strings.EqualFold(raw, rpc.SecTypeFuture) || strings.EqualFold(raw, "FUT"):
		// A held future keeps its type: only the index hedge's own path
		// trades one (index_hedge_order.go); every other gate refuses it.
		return "FUT"
	case ibkrlib.IsBillOrBond(raw):
		// A held bill or bond keeps its own type: proposal gates refuse it
		// (unsupported_security_type) outside a cash_sweep row's own bill.
		return ibkrlib.BillOrBondSecType(raw)
	default:
		return "STK"
	}
}

func baseProposal(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, sources rpc.TradeProposalSourceFingerprints, now time.Time, bucket string, row rpc.PositionView, action string, qty int, effect string, reason string) rpc.TradeProposal {
	secType := positionWireSecType(row.SecType)
	contract := proposalContractFromPosition(row, secType)
	maxQuantity := 0
	if !math.IsNaN(row.Quantity) && !math.IsInf(row.Quantity, 0) {
		maxQuantity = int(math.Ceil(math.Abs(row.Quantity)))
	}
	p := rpc.TradeProposal{Key: proposalKey(bucket, contract, action), State: rpc.TradeProposalStateGenerated, Bucket: bucket, Symbol: contract.Symbol, SecType: secType, Action: action, Quantity: qty, MaxQuantity: maxQuantity, PositionQuantity: row.Quantity, PositionEffect: effect, OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay, Contract: contract, Reason: reason, PolicyID: policy.PolicyID, PolicyVersion: policy.PolicyVersion, PolicyFingerprint: status.Fingerprint, SourceFingerprints: sources, CreatedAt: now}
	if row.Mark > 0 {
		v := row.Mark
		p.LimitPrice = &v
		p.Notional = math.Abs(row.Mark) * float64(qty) * float64(max(row.Multiplier, 1))
	}
	return p
}

func proposalContractFromPosition(row rpc.PositionView, secType string) rpc.ContractParams {
	contract := rpc.ContractParams{
		ConID:        row.ConID,
		Symbol:       strings.ToUpper(strings.TrimSpace(row.Symbol)),
		SecType:      secType,
		Exchange:     nonEmptyString(row.Exchange, "SMART"),
		Currency:     nonEmptyString(row.Currency, "USD"),
		LocalSymbol:  row.LocalSymbol,
		TradingClass: row.TradingClass,
		Expiry:       row.Expiry,
		Strike:       row.Strike,
		Right:        row.Right,
		Multiplier:   row.Multiplier,
	}
	if secType == "STK" || secType == "ETF" {
		// msgPortfolioValue stores the *primary* exchange under row.Exchange
		// (documented wire quirk); routing a protective order directly to it
		// forfeits SMART routing. Route SMART and keep the venue as
		// PrimaryExch — ConID anchors contract identity either way.
		primary := strings.ToUpper(strings.TrimSpace(row.Exchange))
		if primary != "" && primary != "SMART" {
			contract.PrimaryExch = primary
		}
		contract.Exchange = "SMART"
		if primary == "IBIS" || primary == "IBIS2" {
			contract.Market = "de"
			contract.Currency = nonEmptyString(row.Currency, "EUR")
		}
	}
	if secType == "FUT" {
		// A future is ordered on its listing exchange, never SMART, and the
		// portfolio stream names that exchange only as the primary one: a
		// held hedge's row has no Exchange. Without either the contract
		// stays unnamed and the future preview says so.
		contract.Exchange = strings.ToUpper(strings.TrimSpace(row.Exchange))
		if contract.Exchange == "" || contract.Exchange == "SMART" {
			contract.Exchange = strings.ToUpper(strings.TrimSpace(row.PrimaryExch))
		}
	}
	return contract
}

func applyMarketEventFlagsToProposal(prop *rpc.TradeProposal, events *rpc.MarketEventsResult) {
	if prop == nil || events == nil {
		return
	}
	flags := proposalMarketEventFlags(*prop, events)
	if len(flags) == 0 {
		return
	}
	prop.MarketFlags = flags
	for _, flag := range flags {
		switch {
		case flag.ID == rpc.MarketEventHaltRegulatoryOrNews && flag.Status == rpc.MarketEventStatusActive:
			marketEventBlockProposal(prop, flag, "active halt")
		case flag.ID == rpc.MarketEventLULDRecent && flag.Status == rpc.MarketEventStatusActive:
			marketEventBlockProposal(prop, flag, "active LULD pause")
		}
	}
}

func proposalMarketEventFlags(prop rpc.TradeProposal, events *rpc.MarketEventsResult) []rpc.MarketEventFlag {
	if events == nil || events.BySymbol == nil {
		return nil
	}
	symbol := strings.ToUpper(strings.TrimSpace(prop.Symbol))
	if symbol == "" {
		return nil
	}
	out := []rpc.MarketEventFlag{}
	for _, flag := range events.BySymbol[symbol] {
		if !proposalMarketEventFlagApplies(prop, flag) {
			continue
		}
		out = append(out, flag)
	}
	slices.SortFunc(out, func(a, b rpc.MarketEventFlag) int {
		if c := marketevents.CompareSeverity(a.Severity, b.Severity); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

func proposalMarketEventFlagApplies(prop rpc.TradeProposal, flag rpc.MarketEventFlag) bool {
	switch flag.ID {
	case rpc.MarketEventHaltRegulatoryOrNews, rpc.MarketEventLULDRecent:
		return flag.Status == rpc.MarketEventStatusActive || flag.Status == rpc.MarketEventStatusRecent
	case rpc.MarketEventRegSHOThreshold:
		return proposalCloseReduceEffect(prop.PositionEffect)
	case rpc.MarketEventBorrowInventoryTight, rpc.MarketEventBorrowFeeExtreme:
		return prop.PositionQuantity < 0 &&
			strings.EqualFold(prop.Action, rpc.OrderActionBuy) &&
			proposalCloseReduceEffect(prop.PositionEffect)
	default:
		return flag.Status == rpc.MarketEventStatusActive || flag.Status == rpc.MarketEventStatusRecent
	}
}

func marketEventBlockProposal(prop *rpc.TradeProposal, flag rpc.MarketEventFlag, reason string) {
	prop.State = rpc.TradeProposalStateBlocked
	code := "market_event_" + flag.ID
	message := fmt.Sprintf("%s is %s for %s", flag.Label, reason, flag.Symbol)
	if flag.Source != "" {
		message += " (" + flag.Source + ")"
	}
	prop.Blockers = appendTradingBlockerOnce(prop.Blockers, rpc.TradingBlocker{
		Code:    code,
		Message: message + "; refresh proposals after the market event clears.",
		Action:  "Wait for fresh tradability context before previewing or submitting this protection proposal.",
	})
}
