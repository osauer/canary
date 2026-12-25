// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxledger

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/briefquote"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// normCcy is a currency code as ledgers and rows are compared by: upper case,
// trimmed.
func normCcy(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// RepairQuoteBudget bounds each currency-pair quote a repair waits for.
const RepairQuoteBudget = 1200 * time.Millisecond

// RateResolver finds how much of the base currency one unit of ccy is worth.
type RateResolver func(context.Context, string, string, time.Duration) (float64, bool)

// Repair fills missing exchange rates by reading currency-pair quotes.
func Repair(ctx context.Context, c *ibkrlib.Connector, ledger map[string]broker.CurrencyLedger, baseCcy string) map[string]broker.CurrencyLedger {
	return RepairWith(ctx, ledger, baseCcy, RepairQuoteBudget, func(ctx context.Context, baseCcy, ccy string, timeout time.Duration) (float64, bool) {
		return BasePerCurrency(ctx, c, baseCcy, ccy, timeout)
	})
}

// RepairWith is Repair over any resolver. A rate that is missing, or 1 for a
// currency other than the base, is looked up; one that cannot be found is zero.
func RepairWith(ctx context.Context, ledger map[string]broker.CurrencyLedger, baseCcy string, timeout time.Duration, resolver RateResolver) map[string]broker.CurrencyLedger {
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

// BasePerCurrency reads the pair's quote either way round.
func BasePerCurrency(ctx context.Context, c *ibkrlib.Connector, baseCcy, ccy string, timeout time.Duration) (float64, bool) {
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
	if price, ok := pairPrice(ctx, c, baseCcy+"."+ccy, timeout); ok {
		return 1 / price, true
	}
	if price, ok := pairPrice(ctx, c, ccy+"."+baseCcy, timeout); ok {
		return price, true
	}
	return 0, false
}

func pairPrice(ctx context.Context, c *ibkrlib.Connector, pair string, timeout time.Duration) (float64, bool) {
	q := briefquote.ReadPrice(ctx, c, pair, timeout, nil)
	if q.Price <= 0 {
		return 0, false
	}
	return q.Price, true
}

// Merge takes primary's rows and fallback's for the currencies it lacks.
func Merge(primary, fallback map[string]broker.CurrencyLedger) map[string]broker.CurrencyLedger {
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

// MissingRates lists the currencies held positions trade in that have no rate.
func MissingRates(stocks, options []rpc.PositionView, ledger map[string]broker.CurrencyLedger, baseCcy string) []string {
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
