// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/dailybars"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/optionexit"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/orderprice"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// generateBookWithStrategies is generateBook with a seventh value: every
// other register entry's row status, by id (core_rebalance.go).
func (e *proposalEngine) generateBookWithStrategies(ctx context.Context, policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, acct *rpc.AccountResult, pos *rpc.PositionsResult, sources rpc.TradeProposalSourceFingerprints, marketEvents *rpc.MarketEventsResult, scope stateio.BrokerScope, now time.Time) ([]rpc.TradeProposal, []proposalrow.ThetaSuppression, []rpc.OptionHedge, *rpc.TradeProposalBudgetStatus, *rpc.TradeProposalMandateStatus, *rpc.TradeProposalCoreStatus, []rpc.TradeProposalCoreStatus) {
	in := proposalrow.Inputs{Policy: policy, Status: status, Acct: acct, Pos: pos, Sources: sources, MarketEvents: marketEvents, Scope: scope, Now: now}
	var strategyStatus []rpc.TradeProposalCoreStatus
	var hedges []rpc.OptionHedge
	var out []rpc.TradeProposal
	var suppressions []proposalrow.ThetaSuppression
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
	holdBudgetBehindMandate(out)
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
	// whichever rule raised it (optionexit).
	optionexit.HoldStrategyLegs(out, pos, policy, now)
	e.blockUnplaceableRows(ctx, out, pos)
	return out, suppressions, hedges, budget, mandateStatus, coreStatus, strategyStatus
}

// thetaHygieneRows raises the theta rows, and records why a decaying option
// raised none.
func (e *proposalEngine) thetaHygieneRows(in proposalrow.Inputs) ([]rpc.TradeProposal, []proposalrow.ThetaSuppression) {
	var out []rpc.TradeProposal
	var suppressions []proposalrow.ThetaSuppression
	baseCcy := holdings.BaseCurrency(in.Pos)
	for _, row := range in.Pos.Options {
		p, ok, supp := proposalrow.ThetaRow(in.Policy, in.Status, row, in.Sources, in.Now)
		if ok {
			if rate, rateOK := bookdelta.BaseRate(row, baseCcy); rateOK && p.ThetaPerDay > 0 {
				base := p.ThetaPerDay * rate
				p.ThetaPerDayBase = &base
			}
			proposalrow.AddPositionContext(&p, row, in.Acct)
			proposalrow.ApplyMarketEvents(&p, in.MarketEvents)
			if !e.isIgnored(in.Scope, p.Key) {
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
func (e *proposalEngine) riskTrimRows(ctx context.Context, in proposalrow.Inputs) []rpc.TradeProposal {
	var out []rpc.TradeProposal
	trims := e.riskReductionProposals(ctx, in.Policy, in.Status, in.Acct, in.Pos, in.Sources, in.Now)
	trims = append(trims, e.hedgeTrimProposals(ctx, in.Policy, in.Status, in.Acct, in.Pos, in.Sources, in.Now)...)
	for _, p := range trims {
		proposalrow.ApplyMarketEvents(&p, in.MarketEvents)
		if !e.isIgnored(in.Scope, p.Key) {
			out = append(out, p)
		}
	}
	return out
}

// stockStopRows raises the trailing stop of every held stock and ETF. A row
// whose shares may cover a pending sold call, or that competes with an order
// already protecting them, is raised blocked, never dropped.
func (e *proposalEngine) stockStopRows(ctx context.Context, in proposalrow.Inputs) []rpc.TradeProposal {
	var out []rpc.TradeProposal
	pos := in.Pos
	stockEnabled := true
	if e != nil && e.server != nil {
		stockEnabled = e.server.stockProtectionEnabled()
	}
	var exitBook protectiveExitBook
	coverPos, coverErr := pos, error(nil)
	if e != nil && e.server != nil {
		coverPos, coverErr = e.server.positionsWithPendingSoldCalls(ctx, pos, in.Scope, &exitBook)
		if coverPos == nil {
			coverPos = pos
		}
	}
	for _, row := range pos.Stocks {
		if !stockStopRow(row) {
			continue // a held bill or bond: no stop, so nothing to ask the broker
		}
		trailSizing := e.stockTrailSizing(ctx, in.Policy.Buckets.TrailingStop.StockETF, row, in.Now)
		if p, ok := trailingStopStockProposal(in.Policy, in.Status, row, in.Sources, in.Now, stockEnabled, e.resolveRowMinTick(row), bookdelta.SharesCoveringShortOptions(coverPos, row), trailSizing); ok {
			enrichProtectiveStopProposal(&p, row, in.Acct)
			proposalrow.AddPositionContext(&p, row, in.Acct)
			proposalrow.ApplyMarketEvents(&p, in.MarketEvents)
			if coverErr != nil {
				proposalrow.BlockWith(&p, []rpc.TradingBlocker{{
					Code:    previewUncoveredShortCode,
					Message: "Canary cannot tell whether these shares cover a pending short call: " + coverErr.Error(),
					Action:  "Refresh open orders and check the staging record before placing a stock stop.",
				}})
			}
			for _, b := range e.duplicateProtectiveBlockers(ctx, p, pos) {
				proposalrow.Block(&p, b.Code, b.Message)
			}
			if b, ok := e.protectiveExitRowBlocker(ctx, p, &exitBook); ok {
				proposalrow.BlockWith(&p, []rpc.TradingBlocker{b})
			}
			if !e.isIgnored(in.Scope, p.Key) {
				out = append(out, p)
			}
		}
	}
	return out
}

// optionExitRows raises the exits of the held options, single contracts
// first and then units, and returns the ones held as protection, which raise
// no exit.
func (e *proposalEngine) optionExitRows(ctx context.Context, in proposalrow.Inputs) ([]rpc.TradeProposal, []rpc.OptionHedge) {
	var out []rpc.TradeProposal
	var hedges []rpc.OptionHedge
	book := e.optionExitBookFor(ctx, in)
	for _, row := range in.Pos.Options {
		if row.Quantity == 0 || book.UnitCovered[row.ConID] {
			continue
		}
		leg := e.optionExitLegFor(in, book, row)
		if leg.Purpose == "protection" {
			// Standing protection purpose is not a directional exit task.
			// Missing measurements remain source-health work; they do not
			// turn a retained hedge into a routine owner declaration. The
			// hedge is still a held fact: record it so it is visible.
			hedges = append(hedges, optionexit.HedgeRecord(row, in.Pos, book.Rulebook, leg.EconomicRole, book.Evidence, in.Now))
			continue
		}
		if p, ok := e.optionExitLegProposal(ctx, in, book, leg); ok && !e.isIgnored(in.Scope, p.Key) {
			proposalrow.SetOptionExitReadiness(&p, leg.Evidence.Closed)
			out = append(out, p)
		}
	}
	out = append(out, e.unitExitProposals(ctx, in, book)...)
	return out, hedges
}

// optionExitBookFor reads the exit book once per refresh. The whole-book
// measurement is made only when a unit or an unprotected single contract
// needs it.
func (e *proposalEngine) optionExitBookFor(ctx context.Context, in proposalrow.Inputs) optionexit.Book {
	cfg := in.Policy.Buckets.TrailingStop.Options
	book := optionexit.Book{Intents: optionexit.DirectionalIntents(cfg)}
	book.Legs, book.Ambiguous = optionexit.StrategyScope(in.Pos, book.Intents, in.Now)
	book.Rulebook = e.rulebookPolicy()
	// Every current strategy and every ambiguous underlying is one unit,
	// evaluated as one position; its legs never raise per-leg questions.
	book.Units = optionexit.UnitsFromBook(in.Pos, book.Legs, book.Ambiguous)
	book.UnitCovered = optionexit.UnitCovered(book.Units)
	needEvidence := len(book.Units) > 0
	for _, row := range in.Pos.Options {
		purpose := optionexit.Purpose(cfg, row, in.Pos, book.Legs, book.Ambiguous, book.Rulebook, in.Now)
		if purpose != "unconfirmed" && row.Quantity > 0 && !book.UnitCovered[row.ConID] {
			needEvidence = true
			break
		}
	}
	if needEvidence {
		// One complete book per refresh; independent exits and units
		// participate together in the same exposure calculation.
		book.Evidence = e.optionExitEvidence(ctx, in.Pos, in.Now)
	}
	return book
}

// optionExitLegFor settles what an option is held for. The standing
// index-put default is the fallback for an unmeasured role. A complete
// current measurement of the whole book outranks it: a put the book does not
// need as a hedge is a directional position and is managed as one. No owner
// declaration is involved.
func (e *proposalEngine) optionExitLegFor(in proposalrow.Inputs, book optionexit.Book, row rpc.PositionView) optionexit.Leg {
	leg := optionexit.Leg{Row: row}
	leg.Purpose = optionexit.Purpose(in.Policy.Buckets.TrailingStop.Options, row, in.Pos, book.Legs, book.Ambiguous, book.Rulebook, in.Now)
	leg.Standalone = !book.Legs[row.ConID] && !book.Ambiguous[strings.ToUpper(strings.TrimSpace(row.Symbol))]
	leg.Evidence = optionexit.EvidenceAt(book.Evidence, e.clock())
	leg.RoleAllowed, leg.EconomicRole = optionexit.EconomicRole(row, book.Rulebook, leg.Evidence)
	if book.Evidence.Closed && e.optionExitPreviouslyProtection(row.ConID) {
		leg.RoleAllowed, leg.EconomicRole = false, risk.IndexPutRoleProtection
	}
	leg.MeasuredDirectional = leg.Purpose == "protection" && row.Right == "P" && book.Rulebook.IsHedgeSymbol(row.Symbol) && leg.RoleAllowed && leg.EconomicRole == risk.IndexPutRoleDirectional
	if leg.MeasuredDirectional {
		leg.Purpose = "directional"
	}
	return leg
}

// optionExitLegProposal evaluates one option against the exit rules and
// writes its row: an exit, or the review work its missing evidence leaves.
// No row when no rule applies.
func (e *proposalEngine) optionExitLegProposal(ctx context.Context, in proposalrow.Inputs, book optionexit.Book, leg optionexit.Leg) (rpc.TradeProposal, bool) {
	row := leg.Row
	exactRow := optionexit.WithoutQuote(row)
	intentCurrent := leg.Purpose == "directional"
	// Missing intent still creates review work, without spending a broker
	// quote request on a contract that cannot yet qualify. The evaluator is
	// told so; a quote that was never requested is not reported as a quote
	// failure.
	quoteRequested := intentCurrent && row.Quantity > 0 && !book.Evidence.Closed
	quoteFailure := ""
	if quoteRequested {
		exactRow, quoteFailure = e.optionExitExactQuote(ctx, row)
	}
	p, decision, ok := optionexit.LegRow(in, book, leg, exactRow, quoteRequested, quoteFailure, e.legHighWater, e.resolveRowMinTick)
	if !ok {
		return rpc.TradeProposal{}, false
	}
	if p.Trail != nil {
		p.ExecutionSemantics = buildProposalExecutionSemantics(p, "bid", decision.ReferencePrice, exactRow.PriceAt)
	}
	proposalrow.AddPositionContext(&p, exactRow, in.Acct)
	proposalrow.ApplyMarketEvents(&p, in.MarketEvents)
	if decision.Action != "" {
		for _, b := range e.duplicateProtectiveBlockers(ctx, p, in.Pos) {
			proposalrow.Block(&p, b.Code, b.Message)
		}
	}
	return p, true
}

// blockUnplaceableRows blocks the rows an order cannot be placed for now.
// Theta hygiene, issuer trims and budget reductions net against working
// broker orders like the exits and stops. A shadow row never previews, so it
// reads no order evidence. While [order_limits] misses a key the trading
// gate refuses every order preview, so no row reads ready.
func (e *proposalEngine) blockUnplaceableRows(ctx context.Context, out []rpc.TradeProposal, pos *rpc.PositionsResult) {
	for i := range out {
		if proposalrow.IsReduction(out[i]) && !out[i].Shadow {
			proposalrow.BlockWith(&out[i], e.duplicateProtectiveBlockers(ctx, out[i], pos))
		}
	}
	if e != nil && e.server != nil {
		if limits := e.server.orderLimitsInForce(""); !limits.Complete {
			b := orderRiskLimitBlocker(limits, orderLimitsIncompleteError(limits))
			for i := range out {
				if !out[i].Shadow {
					proposalrow.BlockWith(&out[i], []rpc.TradingBlocker{b})
				}
			}
		}
	}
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
	reference, source, refAt := orderprice.StopReference(row, orderbook.CloseAction(row.Quantity))
	vol := e.stockTrailVolatility(ctx, row, now)
	return orderprice.StockTrailSizing(cfg, row, reference, source, refAt, vol, now)
}

func (e *proposalEngine) stockTrailVolatility(ctx context.Context, row rpc.PositionView, now time.Time) orderprice.Volatility {
	key := stockTrailVolatilityKey(row)
	if key == "" {
		return orderprice.Volatility{MissingReasons: []string{"volatility_symbol_missing"}}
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

func (e *proposalEngine) fetchStockTrailVolatility(ctx context.Context, row rpc.PositionView, now time.Time) orderprice.Volatility {
	if e == nil || e.server == nil {
		return orderprice.Volatility{MissingReasons: []string{"volatility_daemon_unavailable"}}
	}
	c := e.server.gatewayConnector()
	if c == nil {
		return orderprice.Volatility{MissingReasons: []string{"volatility_gateway_unavailable"}}
	}
	fetchCtx, cancel := context.WithTimeout(ctx, stockTrailVolatilityTimeout)
	defer cancel()
	contractParams := orderbook.HeldContract(row, orderbook.WireSecType(row.SecType))
	contract, _, _, err := normaliseStockQuoteContract(contractParams)
	var bars []ibkrlib.HistoricalBar
	if err == nil {
		bars, err = c.FetchHistoricalDailyBarsWithContract(fetchCtx, contract, stockTrailVolatilityDays, 0)
	}
	if err != nil {
		bars, err = c.FetchHistoricalDailyBars(fetchCtx, row.Symbol, stockTrailVolatilityDays, 0)
	}
	if err != nil {
		return orderprice.Volatility{MissingReasons: []string{"atr_14_unavailable", "history_unavailable"}}
	}
	atr := dailybars.AverageTrueRange(bars, 14)
	latest, ok := dailybars.Latest(bars)
	if atr <= 0 || !ok || latest.Close <= 0 {
		return orderprice.Volatility{MissingReasons: []string{"atr_14_unavailable"}}
	}
	atrPct := atr / latest.Close * 100
	asOf := now
	if !latest.Time.IsZero() {
		asOf = latest.Time
	}
	return orderprice.Volatility{ATR14: &atr, ATRPct: &atrPct, AsOf: asOf}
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

// stockStopCoverCode blocks a stock stop row whose every share covers a
// short option.
const stockStopCoverCode = "shares_cover_short_options"

// stockStopRow reports whether a row of the positions' stock section, which
// also lists bills and bonds, is a held stock or ETF.
func stockStopRow(row rpc.PositionView) bool {
	switch strings.ToUpper(strings.TrimSpace(row.SecType)) {
	case rpc.SecTypeStock, "STK", "ETF":
		return row.Quantity != 0
	}
	return false
}

func trailingStopStockProposal(policy policyfiles.Protection, status rpc.ProtectionPolicyStatus, row rpc.PositionView, sources rpc.TradeProposalSourceFingerprints, now time.Time, stockProtectionEnabled bool, minTick float64, covering float64, sizingInput ...*rpc.TradeProposalTrailSizing) (rpc.TradeProposal, bool) {
	if !stockStopRow(row) {
		return rpc.TradeProposal{}, false
	}
	cfg := policy.Buckets.TrailingStop.StockETF
	qty, fractionalRemainder := orderbook.CloseQuantity(row.Quantity)
	if qty == 0 {
		return rpc.TradeProposal{}, false
	}
	// Shares that cover a short option stay out of the stop: sold on a
	// trigger, they would leave the option uncovered. covering comes from
	// bookdelta.SharesCoveringShortOptions; a line it covers whole gets a blocked row
	// that says so instead of no row.
	effect, fullyCovered := rpc.OrderPositionEffectClose, false
	if covering > 0 {
		if free, _ := orderbook.CloseQuantity(math.Abs(row.Quantity) - covering); free >= 1 {
			qty, fractionalRemainder, effect = free, 0, rpc.OrderPositionEffectReduce
		} else {
			fullyCovered = true
		}
	}
	action := rpc.OrderActionSell
	if row.Quantity < 0 {
		action = rpc.OrderActionBuy
	}
	reference, refSource, refAt := orderprice.StopReference(row, action)
	if reference <= 0 && holdings.LooksInactive(row) {
		return rpc.TradeProposal{}, false
	}
	sizing := orderprice.FirstSizing(sizingInput)
	if sizing == nil {
		sizing = orderprice.StockTrailSizing(cfg, row, reference, refSource, refAt, orderprice.Volatility{MissingReasons: []string{"atr_14_unavailable"}}, now)
	}
	trailPct := cfg.DefaultPct
	if sizing.ChosenPct > 0 {
		trailPct = sizing.ChosenPct
	}
	p := proposalrow.New(policy, status, sources, now, rpc.TradeProposalBucketTrailingStop, row, action, qty, effect, fmt.Sprintf("broker-side trailing stop at %.1f%% below/above the instrument price", trailPct))
	p.Contract.MinTick = minTick
	if covering > 0 {
		kind := "calls"
		if row.Quantity < 0 {
			kind = "puts"
		}
		if fullyCovered {
			proposalrow.Block(&p, stockStopCoverCode, fmt.Sprintf("all %.4g shares of %s cover short %s; a stop on them would leave the %s uncovered, so none is proposed", math.Abs(row.Quantity), p.Symbol, kind, kind))
		} else {
			p.Details = append(p.Details, fmt.Sprintf("%.4g of the %.4g shares cover short %s and are left out of this stop; sold on a trigger they would leave the %s uncovered", covering, math.Abs(row.Quantity), kind, kind))
		}
	}
	p.TIF = policy.Buckets.TrailingStop.EffectiveTIF()
	if fractionalRemainder > 0 {
		p.Details = append(p.Details, fmt.Sprintf("fractional %.4g shares stay unprotected under the integer order path", fractionalRemainder))
	}
	orderprice.ApplyTrail(&p, cfg.OrderType, trailPct, reference, action, cfg.LimitOffsetAbs)
	orderprice.CompleteSizing(sizing, p.Trail)
	p.TrailSizing = sizing
	p.TriggerMethod = rpc.OrderTriggerMethodLast
	p.Score = math.Abs(row.MarketValue)
	p.Details = append(p.Details, orderprice.TrailDetail(trailPct, p.Trail, p.Contract.Currency))
	if detail := orderprice.SizingDetail(p.TrailSizing); detail != "" {
		p.Details = append(p.Details, detail)
	}
	p.Details = append(p.Details, orderprice.TIFDetail(p.TIF, false))
	enrichProtectiveStopProposal(&p, row, nil)
	if !stockProtectionEnabled {
		proposalrow.Block(&p, "stock_protection_disabled", "stock/ETF protection is disabled in platform settings")
	}
	if reference <= 0 {
		proposalrow.Block(&p, "missing_reference_price", "stock/ETF trailing stop requires bid/ask or a positive portfolio mark")
	}
	// 23/5 mixed-mark policy: do not seed a stock/ETF trailing stop from a
	// thin overnight quote. The clock decides, not the last trade's phase: a
	// stock that has not traded tonight still carries its after-hours trade
	// while its bid and ask are the night's. The 20:00 pause, weekends and
	// holidays are not the night session and keep the rule they had; outside
	// the calendar Canary holds the phase is unknown and nothing is blocked.
	if overnightUSStock(row, now) {
		proposalrow.Block(&p, "overnight_stock_quote", "stock/ETF trailing stop is not seeded from an overnight (23/5) quote; wait for regular or extended-hours liquidity")
	}
	if row.SpreadPct != nil && *row.SpreadPct > cfg.MaxSpreadPctOfMid {
		proposalrow.Block(&p, "wide_spread", fmt.Sprintf("stock/ETF spread %.1f%% exceeds policy max %.1f%% of mid", *row.SpreadPct, cfg.MaxSpreadPctOfMid))
	}
	return p, true
}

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
	row = optionexit.WithoutQuote(row)
	if e == nil || e.server == nil || row.ConID <= 0 {
		return row, ""
	}
	contract := orderbook.HeldContract(row, orderbook.WireSecType(row.SecType))
	var quote rpc.OrderQuoteSnapshot
	var err error
	if e.optionExitSource != nil {
		quote, err = e.optionExitSource.quote(ctx, contract)
	} else {
		authority, captureErr := e.server.captureOrderPreviewBrokerAuthority()
		if captureErr != nil || authority == nil {
			return row, optionexit.QuoteBrokerUnavailable
		}
		quote, err = (optionExitBrokerSource{server: e.server, authority: authority}).quote(ctx, contract)
	}
	if errors.Is(err, errOptionExitBrokerUnavailable) {
		return row, optionexit.QuoteBrokerUnavailable
	}
	if err != nil {
		return row, optionexit.QuoteRequestFailed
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

// legHighWater carries a single option's profit-trail high-water mark across
// refreshes from the last published row of the same leg, with the cost basis
// and quantity it was recorded against, exactly as unitHighWater does for a
// unit. The evaluator drops it when either changed. A daemon restart
// continues from the stored row, so a risen mark is saved at once
// (proposallog.ProposalsDigest).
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
