// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package positionrows

import (
	"strings"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/rpc"
)

// normCcy is a currency code as rows and ledgers are compared by: upper case,
// trimmed.
func normCcy(s string) string { return strings.ToUpper(strings.TrimSpace(s)) }

// FillFXRates copies the per-currency ExchangeRate into each non-base
// position's FXRate field. Same-currency rows keep it nil because the
// conversion is implicitly 1.0.
func FillFXRates(rows []rpc.PositionView, ledger map[string]broker.CurrencyLedger, baseCcy string) {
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

// FillBaseValues adds each row's values in the account's base currency where its
// rate is known.
func FillBaseValues(rows []rpc.PositionView, baseCcy string) {
	for i := range rows {
		p := &rows[i]
		rate, ok := bookdelta.BaseRate(*p, baseCcy)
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

// AddFXSensitivity computes the portfolio-wide 1%-FX-move sensitivity
// in base currency: Σ (non-base NetLiquidation × ExchangeRate × 0.01).
// Skips when the ledger is empty (single-currency book or pre-handshake)
// — never fabricates a zero when the answer is "unknown".
func AddFXSensitivity(p *rpc.PositionsPortfolio, ledger map[string]broker.CurrencyLedger, baseCcy string) {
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

// FillOptionDayChange computes the position-level money move on each
// option leg from the contract's own previous close (OptionPrevClose), not
// the underlying's: quantity × multiplier × (Mark − OptionPrevClose). Legs
// missing either price keep a nil DayChangeMoney; a missing multiplier
// defaults to 100, the standard equity-option contract size.
func FillOptionDayChange(options []rpc.PositionView) {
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

// DayChange returns (chg, chg_pct) pointers describing how
// far the position's current mark sits from the previous regular-session
// close. Both stay nil unless we have a usable mark AND a positive
// cached prev close — no fabrication, no divide-by-zero.
func DayChange(mark, prevClose float64) (*float64, *float64) {
	if mark <= 0 || prevClose <= 0 {
		return nil, nil
	}
	chg := mark - prevClose
	pct := chg / prevClose * 100
	return &chg, &pct
}
