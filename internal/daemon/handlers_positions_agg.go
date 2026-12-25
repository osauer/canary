// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"context"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const fxRepairQuoteBudget = 1200 * time.Millisecond

type currencyRateResolver func(context.Context, string, string, time.Duration) (float64, bool)

// repairCurrencyLedgerFXRates repairs missing streaming-ledger FX rates.
func repairCurrencyLedgerFXRates(ctx context.Context, c *ibkrlib.Connector, ledger map[string]broker.CurrencyLedger, baseCcy string) map[string]broker.CurrencyLedger {
	return repairCurrencyLedgerFXRatesWithResolver(ctx, ledger, baseCcy, fxRepairQuoteBudget, func(ctx context.Context, baseCcy, ccy string, timeout time.Duration) (float64, bool) {
		return resolveBasePerCurrencyFXRate(ctx, c, baseCcy, ccy, timeout)
	})
}

func repairCurrencyLedgerFXRatesWithResolver(ctx context.Context, ledger map[string]broker.CurrencyLedger, baseCcy string, timeout time.Duration, resolver currencyRateResolver) map[string]broker.CurrencyLedger {
	if len(ledger) == 0 {
		return nil
	}
	baseCcy = normCcy(baseCcy)
	out := make(map[string]broker.CurrencyLedger, len(ledger))
	needsRepair := make([]string, 0)
	for ccy, row := range ledger {
		ccy = normCcy(ccy)
		if ccy == "" {
			continue
		}
		if baseCcy != "" && ccy != baseCcy && (row.ExchangeRate <= 0 || row.ExchangeRate == 1.0) {
			needsRepair = append(needsRepair, ccy)
		}
		out[ccy] = row
	}
	if baseCcy == "" || resolver == nil || len(needsRepair) == 0 {
		return out
	}

	resolved := make(map[string]float64, len(needsRepair))
	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, ccy := range needsRepair {
		wg.Go(func() {
			rate, ok := resolver(ctx, baseCcy, ccy, timeout)
			if !ok || rate <= 0 {
				return
			}
			mu.Lock()
			resolved[ccy] = rate
			mu.Unlock()
		})
	}
	wg.Wait()

	for _, ccy := range needsRepair {
		row := out[ccy]
		if rate, ok := resolved[ccy]; ok {
			row.ExchangeRate = rate
		} else {
			row.ExchangeRate = 0
		}
		out[ccy] = row
	}
	return out
}

func resolveBasePerCurrencyFXRate(ctx context.Context, c *ibkrlib.Connector, baseCcy, ccy string, timeout time.Duration) (float64, bool) {
	if c == nil {
		return 0, false
	}
	baseCcy = normCcy(baseCcy)
	ccy = normCcy(ccy)
	if baseCcy == "" || ccy == "" {
		return 0, false
	}
	if baseCcy == ccy {
		return 1, true
	}
	if price, ok := snapshotFXPrice(ctx, c, baseCcy+"."+ccy, timeout); ok {
		return 1 / price, true
	}
	if price, ok := snapshotFXPrice(ctx, c, ccy+"."+baseCcy, timeout); ok {
		return price, true
	}
	return 0, false
}

func snapshotFXPrice(ctx context.Context, c *ibkrlib.Connector, pair string, timeout time.Duration) (float64, bool) {
	q := briefSnapshotPriceWithClose(ctx, c, pair, timeout, nil)
	if q.price <= 0 {
		return 0, false
	}
	return q.price, true
}

func mergeCurrencyLedgers(primary, fallback map[string]broker.CurrencyLedger) map[string]broker.CurrencyLedger {
	if len(primary) == 0 {
		return fallback
	}
	out := make(map[string]broker.CurrencyLedger, len(primary)+len(fallback))
	for ccy, row := range primary {
		if ccy = normCcy(ccy); ccy != "" {
			out[ccy] = row
		}
	}
	for ccy, row := range fallback {
		ccy = normCcy(ccy)
		if ccy == "" {
			continue
		}
		if _, ok := out[ccy]; !ok {
			out[ccy] = row
		}
	}
	return out
}

func missingPositionFXCurrencies(stocks, options []rpc.PositionView, ledger map[string]broker.CurrencyLedger, baseCcy string) []string {
	baseCcy = normCcy(baseCcy)
	missing := map[string]struct{}{}
	check := func(rows []rpc.PositionView) {
		for _, row := range rows {
			ccy := normCcy(row.Currency)
			if ccy == "" || ccy == baseCcy {
				continue
			}
			entry, ok := ledger[ccy]
			if !ok || entry.ExchangeRate <= 0 {
				missing[ccy] = struct{}{}
			}
		}
	}
	check(stocks)
	check(options)
	out := make([]string, 0, len(missing))
	for ccy := range missing {
		out = append(out, ccy)
	}
	slices.Sort(out)
	return out
}

// fillFXRates copies the per-currency ExchangeRate into each non-base
// position's FXRate field. Same-currency rows keep it nil because the
// conversion is implicitly 1.0.
func fillFXRates(rows []rpc.PositionView, ledger map[string]broker.CurrencyLedger, baseCcy string) {
	for i := range rows {
		p := &rows[i]
		ccy := normCcy(p.Currency)
		if ccy == "" || ccy == baseCcy {
			continue
		}
		entry, ok := ledger[ccy]
		if !ok || entry.ExchangeRate <= 0 {
			continue
		}
		fx := entry.ExchangeRate
		p.FXRate = &fx
	}
}

func fillBaseValues(rows []rpc.PositionView, baseCcy string) {
	for i := range rows {
		p := &rows[i]
		rate, ok := positionBaseRate(*p, baseCcy)
		if !ok {
			continue
		}
		marketValueBase := p.MarketValue * rate
		p.MarketValueBase = &marketValueBase
		unrealizedBase := p.UnrealizedPnL * rate
		p.UnrealizedPnLBase = &unrealizedBase
		realizedBase := p.RealizedPnL * rate
		p.RealizedPnLBase = &realizedBase
		if p.DailyPnLBase == nil && p.DailyPnL != nil {
			dailyBase := *p.DailyPnL * rate
			p.DailyPnLBase = &dailyBase
		}
	}
}

func positionBaseRate(p rpc.PositionView, baseCcy string) (float64, bool) {
	baseCcy = normCcy(baseCcy)
	ccy := normCcy(p.Currency)
	if baseCcy == "" || ccy == "" {
		return 0, false
	}
	if ccy == baseCcy {
		return 1, true
	}
	if p.FXRate != nil && *p.FXRate > 0 {
		return *p.FXRate, true
	}
	return 0, false
}

func flagClosedOptionSession(options []rpc.PositionView, now time.Time) {
	if len(options) == 0 || marketcal.USOptionsOpen(now) {
		return
	}
	for i := range options {
		p := &options[i]
		if positionWarningHasCode(p.WarningDetails, "options_closed") {
			continue
		}
		p.WarningDetails = append(p.WarningDetails, rpc.DataWarning{
			Code:     "options_closed",
			Scope:    optionWarningScope(*p),
			Severity: "info",
			Message:  "The regular U.S. listed-options data surface is outside its official session.",
			Impact:   "Option bid/ask, previous close, IV, and Greeks are closed-session context, not executable quotes, unless live fields landed; missing Greeks on a thinly quoted leg are expected here, not a data fault; SPX/VIX extended sessions do not guarantee a complete API surface.",
			Action:   "Use the account mark for held-position valuation; Greeks and the full quote/OI/IV surface normally return with the next options session.",
		})
	}
}

func flagOptionMarkOutsideBidAsk(options []rpc.PositionView) {
	for i := range options {
		p := &options[i]
		if p.OptionBid == nil || p.OptionAsk == nil {
			continue
		}
		bid, ask := *p.OptionBid, *p.OptionAsk
		if bid < 0 || ask <= 0 || bid > ask {
			continue
		}
		const eps = 1e-9
		if p.Mark+eps >= bid && p.Mark-eps <= ask {
			continue
		}
		p.MarkOutsideBidAsk = true
		scope := optionWarningScope(*p)
		p.WarningDetails = append(p.WarningDetails, rpc.DataWarning{
			Code:     "mark_outside_bid_ask",
			Scope:    scope,
			Severity: "data_quality",
			Message:  "Option valuation mark is outside the bid/ask range.",
			Impact:   "The account mark may be stale, model-derived, or not currently executable.",
			Action:   "Refresh during the regular option session and compare option_bid/option_ask before using the mark.",
		})
	}
}

// zeroValueStockPositionCode marks a stock row whose quote probe left it with
// zero mark and zero market value: stale as a quote, but a known zero to the
// delta-reducing exit measurement (deltaLegBase).
const zeroValueStockPositionCode = "zero_value_stock_position"

// flagZeroValueStockPositions marks stock rows whose quote probe left them
// with zero marks and no quote fields as stale, adding one
// zero_value_stock_position data-quality warning. Numeric zeros are a
// data-quality flag, not authority: the row stays visible as unresolved
// exposure until a live quote or broker terminal evidence resolves it.
func flagZeroValueStockPositions(stocks []rpc.PositionView) {
	for i := range stocks {
		p := &stocks[i]
		if !stockPositionLooksInactive(*p) {
			continue
		}
		if positionWarningHasCode(p.WarningDetails, zeroValueStockPositionCode) {
			continue
		}
		p.Stale = true
		p.StaleReason = "zero-value portfolio row; likely inactive or defunct"
		p.WarningDetails = append(p.WarningDetails, rpc.DataWarning{
			Code:     zeroValueStockPositionCode,
			Scope:    p.Symbol,
			Severity: "data_quality",
			Message:  "Held stock position has nonzero quantity but zero mark and zero market value.",
			Impact:   "Unresolved exposure until a live quote or the broker's terminal non-reporting verdict resolves it; remains visible as account position truth.",
			Action:   "Reconcile the holding with broker records before using it in risk or protection workflows.",
		})
	}
}

func positionWarningHasCode(warnings []rpc.DataWarning, code string) bool {
	for _, w := range warnings {
		if w.Code == code {
			return true
		}
	}
	return false
}

func optionWarningScope(p rpc.PositionView) string {
	parts := []string{normSym(p.Symbol)}
	if p.Expiry != "" {
		parts = append(parts, p.Expiry)
	}
	if p.Right != "" {
		parts = append(parts, strings.ToUpper(p.Right))
	}
	if p.Strike > 0 {
		parts = append(parts, strconv.FormatFloat(p.Strike, 'f', -1, 64))
	}
	return strings.Join(parts, " ")
}

// addFXSensitivity computes the portfolio-wide 1%-FX-move sensitivity
// in base currency: Σ (non-base NetLiquidation × ExchangeRate × 0.01).
// Skips when the ledger is empty (single-currency book or pre-handshake)
// — never fabricates a zero when the answer is "unknown".
func addFXSensitivity(p *rpc.PositionsPortfolio, ledger map[string]broker.CurrencyLedger, baseCcy string) {
	if p == nil || len(ledger) == 0 {
		return
	}
	baseCcy = normCcy(baseCcy)
	if baseCcy == "" {
		return
	}
	var sens float64
	any := false
	for ccy, row := range ledger {
		if normCcy(ccy) == baseCcy {
			continue
		}
		if row.NetLiquidationByCurrency == 0 || row.ExchangeRate <= 0 {
			continue
		}
		sens += row.NetLiquidationByCurrency * row.ExchangeRate * 0.01
		any = true
	}
	if !any {
		return
	}
	v := sens
	p.FXSensitivityPerPct = &v
	p.FXBaseCurrency = baseCcy
}

// fillDailyChange populates previous-close and daily-change fields.
func (s *Server) fillDailyChange(stocks []rpc.PositionView) {
	now := time.Now()
	for i := range stocks {
		p := &stocks[i]
		// Only equity rows consume a stock close; futures and bonds have
		// different price semantics even when their symbols coincide.
		if !positionQuotesAsStock(*p) {
			continue
		}
		anchor := 0.0
		if p.RegularClose != nil && *p.RegularClose > 0 {
			anchor = *p.RegularClose
		} else if s.marketCaches.prevCloses != nil {
			key := prevCloseContractKey(rpc.ContractParams{Symbol: p.Symbol, SecType: "STK", Currency: p.Currency})
			if e, ok := s.marketCaches.prevCloses.get(key, now); key != "" && ok && positiveFinite(e.value) {
				anchor = e.value
			}
		}
		if anchor <= 0 {
			continue
		}
		v := anchor
		if p.RegularClose == nil {
			p.RegularClose = &v
		}
		p.PrevClose = &v
		p.DayChange, p.DayChangePct = computePositionDayChange(p.Mark, anchor)
		if p.DayChange != nil {
			money := p.Quantity * *p.DayChange
			p.DayChangeMoney = &money
		}
	}
}

// fillOptionDayChangeMoney computes the position-level money move on each
// option leg from the contract's own previous close (OptionPrevClose), not
// the underlying's: quantity × multiplier × (Mark − OptionPrevClose). Legs
// missing either price keep a nil DayChangeMoney; a missing multiplier
// defaults to 100, the standard equity-option contract size.
func fillOptionDayChangeMoney(options []rpc.PositionView) {
	for i := range options {
		p := &options[i]
		if p.OptionPrevClose == nil || p.Mark <= 0 || *p.OptionPrevClose <= 0 {
			continue
		}
		mult := p.Multiplier
		if mult <= 0 {
			mult = 100
		}
		money := p.Quantity * float64(mult) * (p.Mark - *p.OptionPrevClose)
		p.DayChangeMoney = &money
	}
}

// prevCloseContractKey namespaces close evidence by the quoted identity.
// A bare-symbol entry from an older caller proves no currency and is never
// read. Stocks and cash indices remain distinct even at the same symbol.
func prevCloseContractKey(contract rpc.ContractParams) string {
	sym, ccy := normSym(contract.Symbol), normCcy(contract.Currency)
	kind := strings.ToUpper(strings.TrimSpace(contract.SecType))
	if sym == "" || ccy == "" || kind != "STK" && kind != "IND" {
		return ""
	}
	return kind + ":" + ccy + ":" + sym
}

// optionUnderlyingCloseContract is shared by the close writer and reader:
// only an explicit currency agreeing with the existing underlying resolver
// is evidence for this option. A missing currency is never guessed as USD.
func optionUnderlyingCloseContract(row rpc.PositionView) (rpc.ContractParams, string) {
	sym, ccy := normSym(row.Symbol), normCcy(row.Currency)
	if sym == "" || ccy == "" {
		return rpc.ContractParams{}, ""
	}
	contract := mandateOptionUnderlyingContract(sym, ccy)
	if normCcy(contract.Currency) != ccy {
		return rpc.ContractParams{}, ""
	}
	return contract, prevCloseContractKey(contract)
}

// fillOptionUnderlyingPrevClose copies the cached underlying regular close.
func (s *Server) fillOptionUnderlyingPrevClose(options []rpc.PositionView) {
	if s.marketCaches.prevCloses == nil {
		return
	}
	now := time.Now()
	for i := range options {
		p := &options[i]
		_, key := optionUnderlyingCloseContract(*p)
		e, ok := s.marketCaches.prevCloses.get(key, now)
		if key == "" || !ok || !positiveFinite(e.value) {
			continue
		}
		v := e.value
		p.PrevClose = &v
	}
}

// prewarmOptionUnderlyingCloses supplies regular-close context for an option
// whose underlying is not held as a stock in the same listing currency.
// An absent option-model tick need not remove that context. This does not
// establish why a broker model tick is missing or promise its recovery.
// A failed read leaves the row unchanged.
func (s *Server) prewarmOptionUnderlyingCloses(ctx context.Context, c *ibkrlib.Connector, stocks, options []rpc.PositionView) {
	if s == nil || s.marketCaches.prevCloses == nil || len(options) == 0 || (c == nil && s.testSeams.optionUnderlyingCloseForTest == nil) {
		return
	}
	held := map[string]bool{}
	for _, row := range stocks {
		if positionQuotesAsStock(row) {
			if key := prevCloseContractKey(rpc.ContractParams{Symbol: row.Symbol, SecType: "STK", Currency: row.Currency}); key != "" {
				held[key] = true
			}
		}
	}
	var jobs []rpc.ContractParams
	now := time.Now()
	for _, row := range options {
		contract, key := optionUnderlyingCloseContract(row)
		if key == "" || held[key] {
			continue
		}
		held[key] = true
		if _, cached := s.marketCaches.prevCloses.get(key, now); cached {
			continue
		}
		jobs = append(jobs, contract)
	}
	ibkrpoll.RunBounded(jobs, positionsPrewarmWorkers, func(contract rpc.ContractParams) {
		if ctx.Err() != nil {
			return
		}
		var value float64
		var ok bool
		if s.testSeams.optionUnderlyingCloseForTest != nil {
			value, ok = s.testSeams.optionUnderlyingCloseForTest(ctx, contract)
		} else {
			q, read, _ := s.snapshotHeldStockQuote(ctx, c, contract, positionStockQuoteBudget)
			if read {
				s.rememberOptionStockQuote(prevCloseContractKey(contract), q, time.Now())
			}
			switch {
			case !read:
			case q.RegularClose != nil:
				value, ok = *q.RegularClose, true
			case q.PrevClose != nil:
				value, ok = *q.PrevClose, true
			}
		}
		if ok && positiveFinite(value) {
			s.marketCaches.prevCloses.put(prevCloseContractKey(contract), prevCloseEntry{value: value}, time.Now())
		}
	})
}

// positionsPrewarmWorkers bounds per-call market-data enrichment concurrency.
const positionsPrewarmWorkers = 4

// optionGreeksBudget bounds each option-Greeks capture.
const optionGreeksBudget = 2500 * time.Millisecond

// prewarmOptionGreeks dispatches bounded concurrent option-Greeks captures.
func (s *Server) prewarmOptionGreeks(ctx context.Context, c *ibkrlib.Connector, options []rpc.PositionView) {
	if s.marketCaches.greeks == nil || c == nil || len(options) == 0 {
		return
	}
	now := time.Now()
	type job struct {
		key    string
		under  string
		expiry string
		strike float64
		right  string
	}
	var jobs []job
	seen := map[string]bool{}
	for _, p := range options {
		key := optionGreeksKey(p)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		if _, ok := s.marketCaches.greeks.get(key, now); ok {
			continue
		}
		jobs = append(jobs, job{
			key:    key,
			under:  strings.ToUpper(p.Symbol),
			expiry: p.Expiry,
			strike: p.Strike,
			right:  p.Right,
		})
	}
	ibkrpoll.RunBounded(jobs, positionsPrewarmWorkers, func(j job) {
		if ctx.Err() != nil {
			return
		}
		entry := captureOptionGreeks(ctx, c, j.under, j.expiry, j.strike, j.right, optionGreeksBudget)
		s.marketCaches.greeks.put(j.key, entry, time.Now())
	})
}

// captureOptionGreeks runs one option subscribe → poll → unsubscribe
// cycle and returns a cache entry. The entry is negative (ok=false)
// when no valid model-computation tick arrived before the deadline.
// Honors ctx cancellation so a daemon-shutdown mid-prewarm tears the
// subscription down promptly.
func captureOptionGreeks(ctx context.Context, c *ibkrlib.Connector, under, expiryYMD string, strike float64, right string, budget time.Duration) greeksEntry {
	out := greeksEntry{}
	if under == "" || expiryYMD == "" || strike <= 0 || right == "" {
		return out
	}
	// Single-class default — captureOptionGreeks is called from the
	// chain-prewarm path which doesn't disambiguate SPX vs SPXW today.
	key, releaseOption, err := c.HoldOption(ctx, under, under, expiryYMD, strike, right)
	if err != nil {
		return out
	}
	defer func() { _ = releaseOption() }()

	_ = ibkrpoll.UntilWithReject(ctx, time.Now().Add(budget), c.SubscriptionRejectCh(key), key, func() bool {
		g, ok := c.OptionGreeks(key)
		if !ok {
			return false
		}
		out.value = g
		out.ok = true
		if u, uok := c.OptionUnderlyingPrice(key); uok && u > 0 {
			out.underlying = u
		}
		return true
	})
	return out
}

// fillOptionGreeks copies cached Greeks onto each option leg's
// Delta/Gamma/Theta/Vega fields, with the model's underlying price, plus the
// option-contract-level IV and prev_close pulled from the connector's tick
// maps (populated by the prewarm subscription). Legs whose data is absent
// keep nil pointers — never zero-substituted.
func (s *Server) fillOptionGreeks(c *ibkrlib.Connector, options []rpc.PositionView) {
	if s.marketCaches.greeks == nil {
		return
	}
	now := time.Now()
	for i := range options {
		p := &options[i]
		key := optionGreeksKey(*p)
		if key == "" {
			continue
		}
		e, ok := s.marketCaches.greeks.get(key, now)
		if ok && e.ok {
			// e.ok is the cache's "captured tick" gate; per the wire
			// contract on PositionView.Delta etc. ("never zero-substituted"),
			// a genuine zero from the model — deep-ITM theta ≈ 0, ATM-
			// straddle delta ≈ 0 — must surface as a non-nil pointer.
			g := e.value
			p.Delta = &g.Delta
			p.Gamma = &g.Gamma
			p.Theta = &g.Theta
			p.Vega = &g.Vega
			// Underlying spot from the same model-computation tick that
			// produced the Greeks. The aggregator pairs it with delta so
			// dollar delta is computed against the spot the delta was
			// modelled at — see rpc.PositionView.Underlying doc.
			if e.underlying > 0 {
				u := e.underlying
				p.Underlying = &u
			}
		}
		if c == nil {
			continue
		}
		if iv, ok := c.OptionIV(key); ok && iv > 0 {
			v := iv
			p.IV = &v
		}
		if pc, ok := c.OptionPrevClose(key); ok {
			v := pc
			p.OptionPrevClose = &v
		}
	}
}

// optionGreeksKey builds the same market-data key SubscribeOption uses, by
// calling ibkrlib.OptionMarketDataKey, so a held leg finds its own line's
// Greeks. It accepts both "OPTION" (the SecType stamped by pkg/ibkr's
// convertIBKRPositions, the canonical wire value) and "OPT" (the IBKR API
// request-side short form) as a belt-and-braces fix: the original v0.10.0
// release had only the "OPT" check and reported greeks_coverage 0/N for every
// option-bearing account.
func optionGreeksKey(p rpc.PositionView) string {
	if p.SecType != rpc.SecTypeOption && p.SecType != "OPT" {
		return ""
	}
	under := normSym(p.Symbol)
	if under == "" || len(p.Expiry) < 8 || p.Strike <= 0 || p.Right == "" {
		return ""
	}
	return ibkrlib.OptionMarketDataKey(under, p.Expiry, p.Right, p.Strike)
}

// buildPortfolioAggregates rolls per-leg Greeks and currency exposure
// into one PositionsPortfolio block.
//
// Sign convention: Quantity carries the position sign (long calls +qty,
// short puts -qty). EffectiveDelta sums per-leg delta × qty × multiplier
// plus stock qty. DollarDelta uses the model-computation underlying
// price IBKR sent alongside the Greeks (kept in lockstep so the dollar
// figure is consistent with the delta it was computed against).
//
// Currency mixing is honest: we report DollarDeltaCurrency as the
// single contract currency only when every contributing option leg
// agrees. A truly mixed-currency option book gets "MIX" so the
// caller knows not to compare to a single FX rate.
//
// Always returns a non-nil result (the renderer relies on this), but
// individual pointer fields stay nil when their inputs were absent.
func buildPortfolioAggregatesWithBase(stocks, options []rpc.PositionView, baseCcy string) *rpc.PositionsPortfolio {
	acc := newPortfolioAggregateAccumulator(baseCcy)
	for _, o := range options {
		acc.addOption(o)
	}
	for _, st := range stocks {
		acc.addStock(st)
	}
	return acc.portfolio()
}

type portfolioAggregateAccumulator struct {
	baseCcy string
	p       rpc.PositionsPortfolio

	effectiveDelta float64
	dollarDelta    float64
	dailyTheta     float64
	gamma          float64
	vega           float64

	dollarDeltaBase convertedSum
	dailyThetaBase  convertedSum

	haveEffectiveDelta bool
	haveDollarDelta    bool
	haveDailyTheta     bool
	haveGamma          bool
	haveVega           bool

	dollarDeltaCcy   string
	dollarDeltaMixed bool
	dailyThetaCcy    string
	dailyThetaMixed  bool
}

func newPortfolioAggregateAccumulator(baseCcy string) *portfolioAggregateAccumulator {
	return &portfolioAggregateAccumulator{baseCcy: normCcy(baseCcy)}
}

func (a *portfolioAggregateAccumulator) addOption(o rpc.PositionView) {
	a.p.GreeksTotal++
	mult := float64(optionMultiplier(o))
	if o.Delta != nil {
		a.effectiveDelta += *o.Delta * o.Quantity * mult
		a.haveEffectiveDelta = true
	}
	if localDollarDelta, ok := positionDollarDelta(o, true); ok {
		a.addDollarDelta(localDollarDelta, o)
	}
	if o.Theta != nil {
		a.addDailyTheta(*o.Theta*o.Quantity*mult, o)
	}
	if o.Gamma != nil {
		a.gamma += *o.Gamma * o.Quantity * mult
		a.haveGamma = true
	}
	if o.Vega != nil {
		a.vega += *o.Vega * o.Quantity * mult
		a.haveVega = true
	}
	if positionHasGreek(o) {
		a.p.GreeksCoverage++
	}
}

func (a *portfolioAggregateAccumulator) addStock(st rpc.PositionView) {
	if ibkrlib.IsBillOrBond(st.SecType) {
		// A bill or bond has no equity delta: its quantity is face and its
		// mark a price per 100 of face, so quantity × mark is neither.
		return
	}
	localDollarDelta, ok := positionDollarDelta(st, false)
	if !ok {
		return
	}
	// Stock legs add raw share-equivalent exposure to effective + dollar
	// delta (delta=1 for stock by definition). positionDollarDelta rejects
	// mark=0 zombie rows so this aggregate stays stable across calls.
	a.effectiveDelta += st.Quantity
	a.haveEffectiveDelta = true
	a.addDollarDelta(localDollarDelta, st)
}

func (a *portfolioAggregateAccumulator) addDollarDelta(value float64, row rpc.PositionView) {
	a.dollarDelta += value
	a.haveDollarDelta = true
	a.dollarDeltaBase.add(value, row, a.baseCcy)
	trackAggregateCurrency(&a.dollarDeltaCcy, &a.dollarDeltaMixed, row.Currency)
}

func (a *portfolioAggregateAccumulator) addDailyTheta(value float64, row rpc.PositionView) {
	a.dailyTheta += value
	a.haveDailyTheta = true
	a.dailyThetaBase.add(value, row, a.baseCcy)
	trackAggregateCurrency(&a.dailyThetaCcy, &a.dailyThetaMixed, row.Currency)
}

func (a *portfolioAggregateAccumulator) portfolio() *rpc.PositionsPortfolio {
	if a.haveEffectiveDelta {
		v := a.effectiveDelta
		a.p.EffectiveDelta = &v
	}
	if a.haveDollarDelta {
		v := a.dollarDelta
		a.p.DollarDelta = &v
		if a.dollarDeltaMixed {
			a.p.DollarDeltaCurrency = "MIX"
		} else {
			a.p.DollarDeltaCurrency = a.dollarDeltaCcy
		}
		if v := a.dollarDeltaBase.ptr(); v != nil {
			a.p.DollarDeltaBase = v
			a.p.DollarDeltaBaseCurrency = a.baseCcy
		}
	}
	if a.haveDailyTheta {
		v := a.dailyTheta
		a.p.DailyTheta = &v
		if a.dailyThetaMixed {
			a.p.DailyThetaCurrency = "MIX"
		} else {
			a.p.DailyThetaCurrency = a.dailyThetaCcy
		}
		if v := a.dailyThetaBase.ptr(); v != nil {
			a.p.DailyThetaBase = v
			a.p.DailyThetaBaseCurrency = a.baseCcy
		}
	}
	if a.haveGamma {
		v := a.gamma
		a.p.Gamma = &v
	}
	if a.haveVega {
		v := a.vega
		a.p.Vega = &v
	}
	return &a.p
}

func positionHasGreek(row rpc.PositionView) bool {
	return row.Delta != nil || row.Theta != nil || row.Gamma != nil || row.Vega != nil
}

func trackAggregateCurrency(current *string, mixed *bool, ccy string) {
	ccy = normCcy(ccy)
	if *current == "" {
		*current = ccy
	} else if ccy != *current {
		*mixed = true
	}
}

// optionMultiplier returns the contract multiplier used to scale a
// per-option Greek into a share-equivalent quantity. PositionView.Multiplier
// comes from the broker's portfolio row and covers standard equity options
// (100), minis (10) and index options (sometimes 50 or 1000). It falls back
// to 100 only when the row carried no positive value. Without the fallback a
// missing multiplier would erase option exposure.
func optionMultiplier(p rpc.PositionView) int {
	if p.Multiplier > 0 {
		return p.Multiplier
	}
	return 100
}

// groupByUnderlying produces one PositionGroup per underlying symbol present
// in stock and option rows; other security types do not anchor an equity group.
func groupByUnderlying(stocks, options []rpc.PositionView, baseCcy string, netLiquidationBase *float64) []rpc.PositionGroup {
	groups := map[string]*rpc.PositionGroup{}
	getOrInit := func(under string) *rpc.PositionGroup {
		g, ok := groups[under]
		if !ok {
			g = &rpc.PositionGroup{Underlying: under}
			groups[under] = g
		}
		return g
	}
	// A symbol can arrive as more than one equity row — a dual-listed share
	// held in two currencies is the reachable case. PositionGroup.Stock holds
	// one of them for display, so the group's own rows are tracked here and
	// handed to finalizePositionGroup whole: deriving the base-currency totals
	// from Stock alone counted one row while the raw totals below counted every
	// one, and the undercounted side is what feeds the concentration rule.
	stockRows := map[string][]rpc.PositionView{}
	for i := range stocks {
		s := stocks[i]
		if !positionCanAnchorUnderlyingGroup(s) {
			continue
		}
		under := strings.ToUpper(s.Symbol)
		g := getOrInit(under)
		stk := s
		g.Stock = &stk
		stockRows[under] = append(stockRows[under], s)
		g.GroupMarketValue += s.MarketValue
		g.GroupUnrealizedPnL += s.UnrealizedPnL
	}
	for i := range options {
		o := options[i]
		g := getOrInit(strings.ToUpper(o.Symbol))
		g.Options = append(g.Options, o)
		g.GroupMarketValue += o.MarketValue
		g.GroupUnrealizedPnL += o.UnrealizedPnL
	}
	out := make([]rpc.PositionGroup, 0, len(groups))
	for under, g := range groups {
		finalizePositionGroup(g, stockRows[under], baseCcy, netLiquidationBase)
		out = append(out, *g)
	}
	slices.SortStableFunc(out, func(a, b rpc.PositionGroup) int { return cmp.Compare(a.Underlying, b.Underlying) })
	return out
}

// positionCanAnchorUnderlyingGroup accepts only the equity aliases carried by
// position DTOs; missing type is not stock authority.
func positionCanAnchorUnderlyingGroup(row rpc.PositionView) bool {
	return positionQuotesAsStock(row)
}

// positionQuotesAsStock reports whether a non-option row is an equity — the
// only type safe to quote through the bare-symbol stock route.
func positionQuotesAsStock(row rpc.PositionView) bool {
	return rpc.PositionQuotesAsStock(row)
}

type convertedSum struct {
	sum     float64
	any     bool
	missing bool
}

func (s *convertedSum) add(value float64, row rpc.PositionView, baseCcy string) {
	rate, ok := positionBaseRate(row, baseCcy)
	if !ok {
		s.missing = true
		return
	}
	s.sum += value * rate
	s.any = true
}

func (s convertedSum) ptr() *float64 {
	if !s.any || s.missing {
		return nil
	}
	v := s.sum
	return &v
}

// finalizePositionGroup derives the group's base-currency totals and delta.
// stockRows is every equity row the group represents, not g.Stock: it
// aggregates all of them even though the display retains one representative.
func finalizePositionGroup(g *rpc.PositionGroup, stockRows []rpc.PositionView, baseCcy string, netLiquidationBase *float64) {
	if g == nil {
		return
	}
	baseCcy = normCcy(baseCcy)
	var marketBase, unrealizedBase, dailyBase, dollarDeltaBase convertedSum
	var effectiveDelta, dollarDelta float64
	var haveEffectiveDelta, haveDollarDelta bool
	dollarCcy := ""
	dollarMixed := false

	visit := func(row rpc.PositionView, isOption bool) {
		marketBase.add(row.MarketValue, row, baseCcy)
		unrealizedBase.add(row.UnrealizedPnL, row, baseCcy)
		if row.DailyPnL != nil {
			dailyBase.add(*row.DailyPnL, row, baseCcy)
		}
		if isOption {
			if row.Delta != nil {
				effectiveDelta += *row.Delta * row.Quantity * float64(optionMultiplier(row))
				haveEffectiveDelta = true
			}
		} else if row.Mark > 0 {
			effectiveDelta += row.Quantity
			haveEffectiveDelta = true
		}
		localDollarDelta, ok := positionDollarDelta(row, isOption)
		if !ok {
			return
		}
		dollarDelta += localDollarDelta
		haveDollarDelta = true
		dollarDeltaBase.add(localDollarDelta, row, baseCcy)
		ccy := normCcy(row.Currency)
		if dollarCcy == "" {
			dollarCcy = ccy
		} else if ccy != dollarCcy {
			dollarMixed = true
		}
	}

	for _, row := range stockRows {
		visit(row, false)
	}
	for _, opt := range g.Options {
		visit(opt, true)
	}

	if v := marketBase.ptr(); v != nil {
		g.GroupMarketValueBase = v
		if netLiquidationBase != nil && *netLiquidationBase != 0 {
			pct := *v / *netLiquidationBase * 100
			g.GroupMarketValuePctNLV = &pct
		}
	}
	g.GroupUnrealizedPnLBase = unrealizedBase.ptr()
	g.GroupDailyPnLBase = dailyBase.ptr()
	if haveEffectiveDelta {
		v := effectiveDelta
		g.GroupEffectiveDelta = &v
	}
	if haveDollarDelta {
		v := dollarDelta
		g.GroupDollarDelta = &v
		if dollarMixed {
			g.GroupDollarDeltaCurrency = "MIX"
		} else {
			g.GroupDollarDeltaCurrency = dollarCcy
		}
		g.GroupDollarDeltaBase = dollarDeltaBase.ptr()
	}
}

func positionDollarDelta(row rpc.PositionView, isOption bool) (float64, bool) {
	if isOption {
		if row.Delta == nil {
			return 0, false
		}
		spot := 0.0
		if row.Underlying != nil && *row.Underlying > 0 {
			spot = *row.Underlying
		} else if row.PrevClose != nil && *row.PrevClose > 0 {
			spot = *row.PrevClose
		}
		if spot <= 0 {
			return 0, false
		}
		return *row.Delta * row.Quantity * float64(optionMultiplier(row)) * spot, true
	}
	if row.Mark <= 0 {
		return 0, false
	}
	if positionIsFuture(row) {
		// A future's dollar delta is its contract value: quantity × price ×
		// multiplier (the index hedge).
		if row.Multiplier <= 0 {
			return 0, false
		}
		return row.Quantity * row.Mark * float64(row.Multiplier), true
	}
	return row.Quantity * row.Mark, true
}

func addPortfolioBaseContext(p *rpc.PositionsPortfolio, groups []rpc.PositionGroup, baseCcy string, netLiquidationBase *float64) {
	if p == nil {
		return
	}
	baseCcy = normCcy(baseCcy)
	p.BaseCurrency = baseCcy
	p.NetLiquidationBase = netLiquidationBase
	p.ExposureBase, p.ExposureUnmeasured = buildUnderlyingExposureBase(groups, baseCcy)
}

// buildUnderlyingExposureBase projects the groups the aggregator could value in
// the account base currency, and names the ones it could not. A group with no
// base market value is dropped rather than zeroed, so the names are the only
// evidence a consumer has that the returned rows are not the whole book.
func buildUnderlyingExposureBase(groups []rpc.PositionGroup, baseCcy string) ([]rpc.UnderlyingExposure, []string) {
	baseCcy = normCcy(baseCcy)
	out := make([]rpc.UnderlyingExposure, 0, len(groups))
	var unmeasured []string
	for _, g := range groups {
		if g.GroupMarketValueBase == nil {
			unmeasured = append(unmeasured, g.Underlying)
			continue
		}
		out = append(out, rpc.UnderlyingExposure{
			Underlying:        g.Underlying,
			MarketValueBase:   *g.GroupMarketValueBase,
			MarketValuePctNLV: g.GroupMarketValuePctNLV,
			EffectiveDelta:    g.GroupEffectiveDelta,
			DollarDeltaBase:   g.GroupDollarDeltaBase,
			UnrealizedPnLBase: g.GroupUnrealizedPnLBase,
			DailyPnLBase:      g.GroupDailyPnLBase,
			BaseCurrency:      baseCcy,
		})
	}
	slices.SortStableFunc(out, func(a, b rpc.UnderlyingExposure) int {
		if c := cmp.Compare(math.Abs(b.MarketValueBase), math.Abs(a.MarketValueBase)); c != 0 {
			return c
		}
		return cmp.Compare(a.Underlying, b.Underlying)
	})
	slices.Sort(unmeasured)
	return out, unmeasured
}
