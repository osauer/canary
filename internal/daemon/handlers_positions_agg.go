// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/briefquote"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/daemon/positionrows"
	"github.com/osauer/canary/v5/internal/daemon/quotecache"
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
	q := briefquote.ReadPrice(ctx, c, pair, timeout, nil)
	if q.Price <= 0 {
		return 0, false
	}
	return q.Price, true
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
			if e, ok := s.marketCaches.prevCloses.Get(key, now); key != "" && ok && positiveFinite(e.Value) {
				anchor = e.Value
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
		p.DayChange, p.DayChangePct = positionrows.DayChange(p.Mark, anchor)
		if p.DayChange != nil {
			money := p.Quantity * *p.DayChange
			p.DayChangeMoney = &money
		}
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
		e, ok := s.marketCaches.prevCloses.Get(key, now)
		if key == "" || !ok || !positiveFinite(e.Value) {
			continue
		}
		v := e.Value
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
		if _, cached := s.marketCaches.prevCloses.Get(key, now); cached {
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
			s.marketCaches.prevCloses.Put(prevCloseContractKey(contract), quotecache.PrevClose{Value: value}, time.Now())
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
		if _, ok := s.marketCaches.greeks.Get(key, now); ok {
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
		s.marketCaches.greeks.Put(j.key, entry, time.Now())
	})
}

// captureOptionGreeks runs one option subscribe → poll → unsubscribe
// cycle and returns a cache entry. The entry is negative (ok=false)
// when no valid model-computation tick arrived before the deadline.
// Honors ctx cancellation so a daemon-shutdown mid-prewarm tears the
// subscription down promptly.
func captureOptionGreeks(ctx context.Context, c *ibkrlib.Connector, under, expiryYMD string, strike float64, right string, budget time.Duration) quotecache.Greeks {
	out := quotecache.Greeks{}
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
		out.Value = g
		out.OK = true
		if u, uok := c.OptionUnderlyingPrice(key); uok && u > 0 {
			out.Underlying = u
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
		e, ok := s.marketCaches.greeks.Get(key, now)
		if ok && e.OK {
			// e.ok is the cache's "captured tick" gate; per the wire
			// contract on PositionView.Delta etc. ("never zero-substituted"),
			// a genuine zero from the model — deep-ITM theta ≈ 0, ATM-
			// straddle delta ≈ 0 — must surface as a non-nil pointer.
			g := e.Value
			p.Delta = &g.Delta
			p.Gamma = &g.Gamma
			p.Theta = &g.Theta
			p.Vega = &g.Vega
			// Underlying spot from the same model-computation tick that
			// produced the Greeks. The aggregator pairs it with delta so
			// dollar delta is computed against the spot the delta was
			// modelled at — see rpc.PositionView.Underlying doc.
			if e.Underlying > 0 {
				u := e.Underlying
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
