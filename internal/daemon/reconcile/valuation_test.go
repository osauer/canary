// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reconcile

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestReconMissingOrChangedBasisCannotPass(t *testing.T) {
	cases := map[string]func(*flexstmt.Statement, *rpc.ReconRuntimeValuation){
		"FX missing": func(st *flexstmt.Statement, _ *rpc.ReconRuntimeValuation) { delete(st.FX.Rates, "USD") },
		"runtime FX missing": func(_ *flexstmt.Statement, v *rpc.ReconRuntimeValuation) {
			v.Currencies["USD"] = rpc.ReconNativeValuation{Equity: 50000}
		},
		"native currency absent":  func(_ *flexstmt.Statement, v *rpc.ReconRuntimeValuation) { delete(v.Currencies, "USD") },
		"different base currency": func(_ *flexstmt.Statement, v *rpc.ReconRuntimeValuation) { v.BaseCurrency = "USD" },
		"different date":          func(_ *flexstmt.Statement, v *rpc.ReconRuntimeValuation) { v.AsOf = v.AsOf.Add(-24 * time.Hour) },
		"different quantity":      func(_ *flexstmt.Statement, v *rpc.ReconRuntimeValuation) { v.Positions[0].Quantity = 99 },
		"missing position":        func(_ *flexstmt.Statement, v *rpc.ReconRuntimeValuation) { v.Positions = nil },
		"incomplete closing book": func(st *flexstmt.Statement, _ *rpc.ReconRuntimeValuation) {
			st.FX.Reason = "native_cash_balances_missing"
		},
		"incoherent runtime":     func(_ *flexstmt.Statement, v *rpc.ReconRuntimeValuation) { v.Reason = "runtime_valuation_incoherent" },
		"unsupported instrument": func(st *flexstmt.Statement, _ *rpc.ReconRuntimeValuation) { st.Positions[0].AssetClass = "FUT" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			row, st, v := valuationSample()
			mutate(&st, &v)
			got := CompareValuation(row, st, v)
			if got.DivergencePct != nil || got.Comparability == "comparable" || got.Evidence == nil {
				t.Fatalf("unproved basis passed or evidence lost: %+v", got)
			}
		})
	}
}

func TestReconCapturesBrokerBasisWithoutInventingMissingRates(t *testing.T) {
	_, _, sample := valuationSample()
	raw := &broker.AccountSummary{BaseCurrency: "EUR", BaseCurrencyProvenance: broker.BaseCurrencyExplicitTag, NetLiquidation: new(sample.EquityBase), CurrencyLedger: map[string]broker.CurrencyLedger{
		"EUR": {NetLiquidationByCurrency: 50000, NetLiquidationObserved: true},
		"USD": {NetLiquidationByCurrency: 50000, NetLiquidationObserved: true, StockMarketValue: 10000, StockMarketValueText: "10000", ExchangeRate: .96, ExchangeRateObserved: true},
	}}
	positions := []*ibkrlib.RawPosition{{ValuationAt: sample.AsOf, Contract: ibkrlib.Contract{ConID: 101, SecType: "STK", Currency: "USD"}, Position: 100, MarketPrice: 100, MarketValue: 10000}}
	got := CaptureValuation(raw, positions, sample.AsOf, nil)
	if got == nil || got.Reason != "" || got.Currencies["USD"].FXRate != .96 {
		t.Fatalf("capture=%+v", got)
	}
	row := raw.CurrencyLedger["USD"]
	row.ExchangeRateObserved = false
	raw.CurrencyLedger["USD"] = row
	if got = CaptureValuation(raw, positions, sample.AsOf, nil); got == nil || got.Reason == "" {
		t.Fatal("unobserved FX rate was accepted")
	}
	row.ExchangeRateObserved = true
	raw.CurrencyLedger["USD"] = row
	positions[0].MarketValue = 9999
	if got = CaptureValuation(raw, positions, sample.AsOf, nil); got == nil || got.Reason != "runtime_valuation_incoherent" {
		t.Fatal("mixed book snapshots were accepted")
	}
	positions[0].MarketValue = math.NaN()
	got = CaptureValuation(raw, positions, sample.AsOf, nil)
	if _, err := json.Marshal(got); err != nil {
		t.Fatal("invalid broker value poisoned durable state", err)
	}
}

func TestReconBacktestSeparatesRawFromComparableDifference(t *testing.T) {
	row, st, sample := valuationSample()
	merged := Merge([]flexstmt.Statement{st})
	ctx := riskcapital.CapitalReplayContext{DailyEquity: map[string]float64{"2026-09-23": sample.EquityBase}, DailyValuation: map[string]rpc.ReconRuntimeValuation{"2026-09-23": sample}}
	got := ReplayCapital(merged, ctx, 10, 20, 100000, time.Time{})
	if got.SameDayComparisons != 1 || got.MaxSameDayDivergencePct == nil || *got.MaxSameDayDivergencePct != 0 || got.MaxRawSameDayDivergencePct == nil || *got.MaxRawSameDayDivergencePct != -2 {
		t.Fatalf("replay=%+v", got)
	}
	delete(ctx.DailyValuation, row.ReportDate.Format("2006-01-02"))
	got = ReplayCapital(merged, ctx, 10, 20, 100000, time.Time{})
	if got.SameDayComparisons != 0 || got.MaxSameDayDivergencePct != nil || got.RawSameDayComparisons != 1 {
		t.Fatal("legacy replay counted an unproved pair")
	}
}

func TestReconCaptureRespectsPublishedWholeUnitPrecision(t *testing.T) {
	_, _, sample := valuationSample()
	raw := &broker.AccountSummary{BaseCurrency: "EUR", BaseCurrencyProvenance: broker.BaseCurrencyExplicitTag, NetLiquidation: new(sample.EquityBase), Raw: map[string]string{"$LEDGER:StockMarketValue_USD": "10000"}, CurrencyLedger: map[string]broker.CurrencyLedger{
		"EUR": {NetLiquidationByCurrency: 50000, NetLiquidationObserved: true},
		"USD": {NetLiquidationByCurrency: 50000, NetLiquidationObserved: true, StockMarketValue: 10000, StockMarketValueText: "10000", ExchangeRate: .96, ExchangeRateObserved: true},
	}}
	positions := []*ibkrlib.RawPosition{{ValuationAt: sample.AsOf, Contract: ibkrlib.Contract{ConID: 101, SecType: "STK", Currency: "USD"}, Position: 100, MarketPrice: 100.002, MarketValue: 10000.20}}
	got := CaptureValuation(raw, positions, sample.AsOf, nil)
	if got == nil || got.Reason != "" {
		t.Fatalf("a book agreeing at the published whole-unit precision was rejected: %+v", got)
	}
}

func TestReconPublishedPrecisionIsEvidenceNotTolerance(t *testing.T) {
	for _, tc := range []struct {
		total    float64
		reported string
		matches  bool
	}{
		{10000.20, "10000", true}, {10000.20, "10000.00", false},
		{10001, "10000", false}, {-10000.20, "-10000", true},
		{10000, "", false}, {0, "", true}, {10000, "1e4", false}, {0, "NaN", false},
	} {
		if got := publishedValueMatches(tc.total, tc.reported); got != tc.matches {
			t.Errorf("%v vs %q: %t", tc.total, tc.reported, got)
		}
	}
}

// The statement keeps sub-cent FX dust in currencies the live account stream
// never publishes (CHF and HKD under a thousandth). A closing balance that
// rounds to zero at the cent, the broker's monetary precision, is no
// balance; anything at a cent or more still needs a runtime slice.
func TestReconSubCentClosingDustNeedsNoRuntimeSlice(t *testing.T) {
	row, st, sample := valuationSample()
	st.FX.Book["CHF"], st.FX.Rates["CHF"] = 0.000004, 1.07
	st.FX.Book["HKD"], st.FX.Rates["HKD"] = 0.0009, 0.11
	if got := CompareValuation(row, st, sample); got.Comparability != "comparable" {
		t.Fatalf("sub-cent dust blocked the comparison: %+v", got)
	}
	st.FX.Book["CHF"] = 0.01
	if got := CompareValuation(row, st, sample); got.Comparability != "runtime_currency_basis_missing" || got.DivergencePct != nil {
		t.Fatalf("a one-cent balance without a runtime slice passed: %+v", got)
	}
}

// The first input that cannot be compared names the check, whatever else is
// wrong after it, and the evidence gathered before it is kept: a refused
// comparison has no divergence figure but shows how far it got.
func TestReconValuationNamesTheFirstInputItCannotCompare(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		edit       func(*flexstmt.Statement, *rpc.ReconRuntimeValuation)
		positions  int
		market     bool
	}{
		{name: "contract listed twice", want: "statement_basis_missing", positions: 1, edit: func(st *flexstmt.Statement, v *rpc.ReconRuntimeValuation) {
			st.Positions = append(st.Positions, st.Positions[0])
			v.Currencies = nil
		}},
		{name: "unsupported line after a valued one", want: "position_valuation_unsupported", positions: 1, edit: func(st *flexstmt.Statement, _ *rpc.ReconRuntimeValuation) {
			bond := st.Positions[0]
			bond.ConID, bond.AssetClass = 102, "BOND"
			st.Positions = append(st.Positions, bond)
		}},
		{name: "zero multiplier", want: "statement_basis_missing", edit: func(st *flexstmt.Statement, _ *rpc.ReconRuntimeValuation) {
			st.Positions[0].Multiplier = new(0.0)
		}},
		{name: "quantity changed", want: "position_inventory_changed", positions: 1, edit: func(_ *flexstmt.Statement, v *rpc.ReconRuntimeValuation) {
			v.Positions[0].Quantity = 99
			v.Currencies = nil
		}},
		{name: "no runtime currencies", want: "runtime_currency_basis_missing", positions: 1, market: true, edit: func(_ *flexstmt.Statement, v *rpc.ReconRuntimeValuation) {
			v.Currencies = nil
		}},
		{name: "base currency rate is not one", want: "runtime_currency_basis_missing", positions: 1, market: true, edit: func(_ *flexstmt.Statement, v *rpc.ReconRuntimeValuation) {
			v.Currencies["EUR"] = rpc.ReconNativeValuation{Equity: 50000, FXRate: 1.01}
		}},
		{name: "flat line is no holding", want: "comparable", positions: 1, market: true, edit: func(st *flexstmt.Statement, _ *rpc.ReconRuntimeValuation) {
			flat := st.Positions[0]
			flat.ConID, flat.Quantity = 102, new(0.0)
			st.Positions = append(st.Positions, flat)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			row, st, sample := valuationSample()
			st.Positions[0].MarkPrice = new(101.0)
			tc.edit(&st, &sample)
			got := CompareValuation(row, st, sample)
			if got.Comparability != tc.want || (got.DivergencePct != nil) != (tc.want == "comparable") || got.RawDivergencePct == nil {
				t.Fatalf("check %+v, want %s", got, tc.want)
			}
			if len(got.Evidence.StatementPositions) != tc.positions || (got.Evidence.MarketAdjustmentBase == 100) != tc.market {
				t.Fatalf("evidence kept %d positions and %g of market adjustment", len(got.Evidence.StatementPositions), got.Evidence.MarketAdjustmentBase)
			}
		})
	}
}
