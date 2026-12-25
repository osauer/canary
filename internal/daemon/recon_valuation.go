// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The capital document retains the broker inputs, not display-repaired FX.
// The original NLV remains the starting value: unexplained residuals are never
// discarded by replacing it with a sum of statement components.
func captureReconValuation(raw *broker.AccountSummary, positions []*ibkrlib.RawPosition, asOf time.Time, quotes map[string]reconFXQuote) *rpc.ReconRuntimeValuation {
	if raw == nil || raw.NetLiquidation == nil || !reconFinite(*raw.NetLiquidation) {
		return nil
	}
	v := &rpc.ReconRuntimeValuation{AsOf: asOf, BaseCurrency: strings.ToUpper(strings.TrimSpace(raw.BaseCurrency)), EquityBase: *raw.NetLiquidation, Currencies: map[string]rpc.ReconNativeValuation{}}
	fail := func(reason string) *rpc.ReconRuntimeValuation { v.Reason = reason; return v }
	if !raw.BaseCurrencyProvenance.Proven() || asOf.IsZero() || !reconFinite(v.EquityBase) {
		return fail("runtime_basis_missing")
	}
	for c, row := range raw.CurrencyLedger {
		rate := row.ExchangeRate
		rateProven := row.ExchangeRateObserved && rate != 1
		var quote reconFXQuote
		switch {
		case c == v.BaseCurrency:
			rate, rateProven = 1, true
		case !rateProven && quotes[c].validAt(asOf):
			quote = quotes[c]
			rate, rateProven = quote.Rate, true
		}
		if !reconFinite(rate) || !reconFinite(row.NetLiquidationByCurrency) {
			v.Reason = "runtime_currency_basis_missing"
			continue
		}
		v.Currencies[c] = rpc.ReconNativeValuation{Equity: row.NetLiquidationByCurrency, FXRate: rate, FXSource: quote.Source, FXObservedAt: quote.At, StockValueReported: row.StockMarketValueText, OptionValueReported: row.OptionMarketValueText}
		// The account reader treats a foreign unit rate as unresolved. Without a
		// live quote of this moment, keep the broker value but do not promote it
		// into historical FX evidence.
		if !row.NetLiquidationObserved || !rateProven || rate <= 0 || !reconFinite(rate) || !reconFinite(row.NetLiquidationByCurrency) {
			v.Reason = "runtime_currency_basis_missing"
		}
	}
	if len(v.Currencies) == 0 {
		return fail("runtime_currency_basis_missing")
	}
	stocks, options := map[string]float64{}, map[string]float64{}
	seen := map[int]bool{}
	for _, p := range positions {
		if p == nil {
			return fail("runtime_position_basis_missing")
		}
		if p.Position == 0 {
			continue
		}
		if !reconFinite(p.Position) || !reconFinite(p.MarketPrice) || !reconFinite(p.MarketValue) {
			return fail("runtime_position_basis_missing")
		}
		c := p.Contract
		mult := c.Multiplier
		if c.SecType == "STK" && mult == 0 {
			mult = 1
		}
		v.Positions = append(v.Positions, rpc.ReconPositionValuation{ConID: int64(c.ConID), Currency: c.Currency, AssetClass: c.SecType, Quantity: p.Position, Multiplier: float64(mult), MarketValue: p.MarketValue, Mark: p.MarketPrice, ObservedAt: p.ValuationAt})
		if c.ConID <= 0 || seen[c.ConID] || !reconFinite(p.Position) || !reconFinite(p.MarketValue) || !reconFinite(p.MarketPrice) || mult <= 0 || p.ValuationAt.IsZero() || p.ValuationAt.After(asOf) || p.ValuationAt.UTC().Format("2006-01-02") != asOf.UTC().Format("2006-01-02") {
			return fail("runtime_position_basis_missing")
		}
		seen[c.ConID] = true
		if _, ok := v.Currencies[c.Currency]; !ok {
			return fail("runtime_currency_basis_missing")
		}
		switch c.SecType {
		case "STK":
			stocks[c.Currency] += p.MarketValue
		case "OPT":
			options[c.Currency] += p.MarketValue
		default:
			return fail("position_valuation_unsupported")
		}
	}
	// Both broker streams must describe the same marked book at the published
	// monetary precision. This is an accounting identity, not a risk tolerance.
	for c, row := range raw.CurrencyLedger {
		if !reconPublishedValueMatches(stocks[c], row.StockMarketValueText) || !reconPublishedValueMatches(options[c], row.OptionMarketValueText) {
			return fail("runtime_valuation_incoherent")
		}
	}
	slices.SortFunc(v.Positions, func(a, b rpc.ReconPositionValuation) int { return cmp.Compare(a.ConID, b.ConID) })
	return v
}

// Account-summary amounts may be whole units while portfolio rows carry cents.
// Use the numeric precision actually supplied by the broker, not a new tolerance.
func reconPublishedValueMatches(total float64, reported string) bool {
	if reported == "" {
		return total == 0
	}
	if strings.ContainsAny(reported, "eE") {
		return false
	}
	value, err := strconv.ParseFloat(reported, 64)
	if err != nil || !reconFinite(value) || !reconFinite(total) {
		return false
	}
	_, fraction, _ := strings.Cut(reported, ".")
	quantum := math.Pow10(-len(fraction))
	return quantum > 0 && reconFinite(total/quantum) && reconFinite(value/quantum) && math.Round(total/quantum) == math.Round(value/quantum)
}

func reconFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0) && math.Abs(v) != math.MaxFloat64
}

// compareReconValuation compares the statement's closing equity with the
// runtime sample of the same day, after restating the runtime book at the
// statement's closing marks and rates. Comparability names the first input that
// is missing or differs; the comparison then has no figure, only the evidence
// gathered so far.
func compareReconValuation(row flexstmt.EquityRow, st flexstmt.Statement, sample rpc.ReconRuntimeValuation) *rpc.ReconEquityCheck {
	check := &rpc.ReconEquityCheck{StatementDate: row.ReportDate, StatementTotalBase: row.TotalBase, RuntimeEquityBase: new(sample.EquityBase), RuntimeAsOf: sample.AsOf, Comparability: "runtime_basis_missing"}
	day := row.ReportDate.UTC().Format("2006-01-02")
	check.SameDay = !sample.AsOf.IsZero() && sample.AsOf.UTC().Format("2006-01-02") == day
	if row.TotalBase != 0 && reconFinite(sample.EquityBase) && reconFinite(row.TotalBase) {
		check.RawDivergencePct = new((sample.EquityBase - row.TotalBase) / math.Abs(row.TotalBase) * 100)
	}
	data, _ := json.Marshal(st)
	fingerprint := sha256.Sum256(data)
	evidence := &rpc.ReconValuationEvidence{Basis: "statement_close_v1", Runtime: riskcapital.CloneReconValuation(sample), StatementGeneratedAt: st.WhenGenerated, StatementFingerprint: hex.EncodeToString(fingerprint[:])}
	check.Evidence = evidence
	if !check.SameDay || sample.BaseCurrency == "" || !reconFinite(sample.EquityBase) || sample.Reason != "" {
		if sample.Reason != "" {
			check.Comparability = sample.Reason
		}
		return check
	}
	f := st.FX
	check.Comparability = "statement_basis_missing"
	if f == nil || !f.SingleDay || f.Reason != "" || f.Day != day || f.BaseCurrency != sample.BaseCurrency || !reconFinite(row.TotalBase) || row.TotalBase == 0 || f.NAV != row.TotalBase || st.WhenGenerated.IsZero() {
		return check
	}
	evidence.StatementRates = maps.Clone(f.Rates)
	statementPositions, reason := reconStatementPositions(evidence, st, row.ReportDate)
	if reason != "" {
		check.Comparability = reason
		return check
	}
	if reason := reconMarketAdjustment(evidence, statementPositions, sample, f.Rates); reason != "" {
		check.Comparability = reason
		return check
	}
	if !reconCurrencyAdjustment(evidence, sample, f) {
		check.Comparability = "runtime_currency_basis_missing"
		return check
	}
	compared := sample.EquityBase + evidence.FXAdjustmentBase + evidence.MarketAdjustmentBase
	if !reconFinite(compared) {
		check.Comparability = "runtime_currency_basis_missing"
		return check
	}
	check.ComparedRuntimeBase = &compared
	check.DivergencePct = new((compared - row.TotalBase) / math.Abs(row.TotalBase) * 100)
	check.Comparability = "comparable"
	return check
}

// reconStatementPositions reads the statement's closing positions by contract
// id and lists them on the evidence. A line it cannot value returns the reason,
// with the lines before it already listed.
func reconStatementPositions(evidence *rpc.ReconValuationEvidence, st flexstmt.Statement, reportDate time.Time) (map[int64]rpc.ReconPositionValuation, string) {
	statementPositions := map[int64]rpc.ReconPositionValuation{}
	for _, p := range st.Positions {
		if p.LevelOfDetail != "SUMMARY" || p.Quantity == nil || p.MarkPrice == nil || p.Multiplier == nil || p.ConID <= 0 || !p.ReportDate.Equal(reportDate) {
			return nil, "statement_basis_missing"
		}
		if *p.Quantity == 0 {
			continue
		}
		if p.AssetClass != "STK" && p.AssetClass != "OPT" {
			return nil, "position_valuation_unsupported"
		}
		if _, duplicate := statementPositions[p.ConID]; duplicate {
			return nil, "statement_basis_missing"
		}
		if !reconFinite(*p.Quantity) || !reconFinite(*p.MarkPrice) || !reconFinite(*p.Multiplier) || *p.Multiplier <= 0 {
			return nil, "statement_basis_missing"
		}
		position := rpc.ReconPositionValuation{ConID: p.ConID, Currency: p.Currency, AssetClass: p.AssetClass, Quantity: *p.Quantity, Multiplier: *p.Multiplier, Mark: *p.MarkPrice, MarketValue: *p.Quantity * *p.Multiplier * *p.MarkPrice, ObservedAt: p.ReportDate}
		statementPositions[p.ConID] = position
		evidence.StatementPositions = append(evidence.StatementPositions, position)
	}
	return statementPositions, ""
}

// reconMarketAdjustment adds what the runtime book is worth more or less at
// the statement's closing marks, in base currency. The two books must hold the
// same contracts in the same quantities, each with a statement rate.
func reconMarketAdjustment(evidence *rpc.ReconValuationEvidence, statementPositions map[int64]rpc.ReconPositionValuation, sample rpc.ReconRuntimeValuation, rates map[string]float64) string {
	if len(statementPositions) != len(sample.Positions) {
		return "position_inventory_changed"
	}
	seen := map[int64]bool{}
	for _, p := range sample.Positions {
		close, ok := statementPositions[p.ConID]
		if !ok || seen[p.ConID] || p.Quantity != close.Quantity || p.Currency != close.Currency || p.AssetClass != close.AssetClass || p.Multiplier != close.Multiplier {
			return "position_inventory_changed"
		}
		seen[p.ConID] = true
		rate, ok := rates[p.Currency]
		if !ok || rate <= 0 || !reconFinite(rate) || !reconFinite(p.MarketValue) {
			return "statement_currency_basis_missing"
		}
		evidence.MarketAdjustmentBase += (close.MarketValue - p.MarketValue) * rate
	}
	return ""
}

// reconCurrencyAdjustment restates the runtime balances at the statement's
// closing rates and records the runtime equity its currencies do not explain.
// It reports false, with no currency adjustment, unless every currency in
// either book has an observed runtime slice and both rates.
func reconCurrencyAdjustment(evidence *rpc.ReconValuationEvidence, sample rpc.ReconRuntimeValuation, f *flexstmt.FXSnapshot) bool {
	if len(sample.Currencies) == 0 {
		return false
	}
	// Every currency in either closing book needs an observed runtime slice.
	// A missing slice is not an assumed zero balance. A closing balance that
	// rounds to zero at the cent, the broker's monetary precision, is FX dust
	// the live stream never publishes, not a balance.
	for c, value := range f.Book {
		if _, ok := sample.Currencies[c]; !ok && math.Round(value*100) != 0 {
			return false
		}
	}
	nativeTotal, fxAdjustment := 0.0, 0.0
	foreignUnitRate := false
	for _, c := range slices.Sorted(maps.Keys(sample.Currencies)) {
		native := sample.Currencies[c]
		rate, ok := f.Rates[c]
		if !ok || rate <= 0 || native.FXRate <= 0 || !reconFinite(rate) || !reconFinite(native.FXRate) || !reconFinite(native.Equity) {
			return false
		}
		if c == sample.BaseCurrency && (rate != 1 || native.FXRate != 1) {
			return false
		}
		foreignUnitRate = foreignUnitRate || (c != sample.BaseCurrency && native.FXRate == 1)
		nativeTotal += native.Equity * native.FXRate
		fxAdjustment += native.Equity * (rate - native.FXRate)
	}
	evidence.UnallocatedRuntimeBase = sample.EquityBase - nativeTotal
	// Legacy retained samples can lack the capture guard's Reason. Preserve
	// their raw residual, without using unproved FX to normalize it away.
	if foreignUnitRate {
		return false
	}
	evidence.FXAdjustmentBase = fxAdjustment
	return true
}
