// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package rulefacts

import (
	"fmt"
	"strings"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// BaseCurrency is the account's base currency as a three-letter code; false
// when the broker named none.
func BaseCurrency(raw string) (string, bool) {
	currency := strings.ToUpper(strings.TrimSpace(raw))
	if len(currency) != 3 || currency == "BASE" {
		return "", false
	}
	for i := range len(currency) {
		if currency[i] < 'A' || currency[i] > 'Z' {
			return "", false
		}
	}
	return currency, true
}

// NonBaseExposure sums base-normalized NLV held outside the account's base
// currency (rule 14). nil = unavailable: an empty currency report is only
// trusted as "base-only" when the positions snapshot corroborates it —
// $LEDGER flakes must degrade to unknown, never pass a 90%-USD book.
func NonBaseExposure(acct *rpc.AccountResult, pos *rpc.PositionsResult) (*float64, []string) {
	base := strings.ToUpper(strings.TrimSpace(acct.BaseCurrency))
	if base == "" {
		return nil, nil
	}
	if len(acct.CurrencyExposure) == 0 {
		if positionsCarryNonBase(pos, base) {
			return nil, nil // report absent but the book visibly holds non-base legs
		}
		return new(0.0), nil // documented same-currency shape, corroborated
	}
	total := 0.0
	var ccys []string
	for _, row := range acct.CurrencyExposure {
		ccy := strings.ToUpper(strings.TrimSpace(row.Currency))
		if ccy == "" || ccy == base || ccy == "BASE" {
			continue
		}
		if row.ExchangeRate == 0 || (row.NetLiquidationBase == 0 && row.NetLiquidationCcy != 0) {
			return nil, nil // FX conversion unavailable for this slice of NLV
		}
		if !row.NetLiquidationObserved && (row.CashCcy != 0 || row.StockMarketValueCcy != 0 || row.OptionMarketValueCcy != 0) {
			// The broker sent cash, stock, or options in this currency and no
			// net liquidation for it: the zero is a missing figure, not a
			// measurement, and summing it would pass a book that holds
			// foreign currency.
			return nil, nil
		}
		total += row.NetLiquidationBase
		ccys = append(ccys, ccy)
	}
	return &total, ccys
}

func positionsCarryNonBase(pos *rpc.PositionsResult, base string) bool {
	if pos == nil {
		return true // can't corroborate — stay unknown
	}
	// Walk the flat lists, not ByUnderlying. Only equities anchor a group, so a
	// bond, bill, fund, future or cash leg never appears there — and this
	// function decides whether an absent currency report may be read as a
	// corroborated base-only book. Missing those rows meant a desk holding a
	// foreign bond looked same-currency, and rule 14 asserted a clean 0.0% on a
	// book it had not measured. A false pass is the one direction the rulebook
	// must never take, so every held leg is inspected regardless of grouping.
	for _, p := range pos.Stocks {
		if p.Currency != "" && !strings.EqualFold(p.Currency, base) {
			return true
		}
	}
	for _, o := range pos.Options {
		if o.Currency != "" && !strings.EqualFold(o.Currency, base) {
			return true
		}
	}
	if pos.Portfolio != nil && pos.Portfolio.FXSensitivityPerPct != nil {
		return true
	}
	return false
}

// RiskCapital is the pure half of rulebookRiskCapital: it names
// the first missing input and reads the capital report only when the
// constitution carries every number the effective risk capital needs.
func RiskCapital(c *risk.Constitution, baseCcy string, report func() *rpc.CapitalStateReport) *risk.RiskCapitalInput {
	if c == nil {
		return &risk.RiskCapitalInput{Missing: "capital.declared_risk_capital and capital.protected_floor in risk-policy.toml (no constitution is loaded)"}
	}
	var missing []string
	if c.Capital.DeclaredRiskCapital == nil {
		missing = append(missing, "capital.declared_risk_capital")
	}
	if c.Capital.ProtectedFloor == nil {
		missing = append(missing, "capital.protected_floor")
	}
	if len(missing) > 0 {
		return &risk.RiskCapitalInput{Missing: strings.Join(missing, " and ") + " in risk-policy.toml"}
	}
	if want, have := strings.ToUpper(strings.TrimSpace(c.Capital.BaseCurrency)), strings.ToUpper(strings.TrimSpace(baseCcy)); want != "" && have != "" && want != have {
		return &risk.RiskCapitalInput{Missing: fmt.Sprintf("risk capital in the account's base currency (the constitution declares %s, the account reports %s)", want, have)}
	}
	rep := report()
	if rep == nil || rep.EffectiveRiskCapitalBase == nil {
		return &risk.RiskCapitalInput{Missing: "a current equity observation to compute effective risk capital"}
	}
	return &risk.RiskCapitalInput{EffectiveBase: new(*rep.EffectiveRiskCapitalBase)}
}
