// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"cmp"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/rpc"
)

// CurrencyExposure flattens RawAccountSummary.CurrencyLedger into the
// wire-shape CurrencyExposure rows, sorted by currency for stable output.
// It drops the base row and invalid exchange rates; when base is unknown, a
// rate of exactly one is conservatively treated as the likely base row.
func CurrencyExposure(ledger map[string]broker.CurrencyLedger, baseCcy string) []rpc.CurrencyExposure {
	if len(ledger) == 0 {
		return nil
	}
	baseCcy = strings.ToUpper(strings.TrimSpace(baseCcy))
	out := make([]rpc.CurrencyExposure, 0, len(ledger))
	for ccy, row := range ledger {
		upper := strings.ToUpper(strings.TrimSpace(ccy))
		if upper == baseCcy {
			continue
		}
		if row.ExchangeRate <= 0 {
			continue
		}
		// ExchangeRate==1 is the conservative fallback when base is unknown.
		if baseCcy == "" && row.ExchangeRate == 1.0 {
			continue
		}
		nlBase := row.NetLiquidationByCurrency * row.ExchangeRate
		out = append(out, rpc.CurrencyExposure{
			Currency:               upper,
			NetLiquidationCcy:      row.NetLiquidationByCurrency,
			CashCcy:                row.CashBalance,
			StockMarketValueCcy:    row.StockMarketValue,
			OptionMarketValueCcy:   row.OptionMarketValue,
			UnrealizedPnLCcy:       row.UnrealizedPnL,
			RealizedPnLCcy:         row.RealizedPnL,
			ExchangeRate:           row.ExchangeRate,
			ExchangeRateImplied:    row.ExchangeRateImplied,
			NetLiquidationBase:     nlBase,
			NetLiquidationObserved: row.NetLiquidationObserved,
		})
	}
	slices.SortStableFunc(out, func(a, b rpc.CurrencyExposure) int { return cmp.Compare(a.Currency, b.Currency) })
	return out
}
