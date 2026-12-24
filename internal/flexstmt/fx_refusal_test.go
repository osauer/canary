// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstmt

import (
	"maps"
	"math"
	"strings"
	"testing"
)

const (
	fxLedgerConversion = `<Trade levelOfDetail="EXECUTION" transactionID="T1" reportDate="20261001" assetCategory="CASH" symbol="EUR.USD" currency="USD" quantity="10" tradePrice="1.25" proceeds="-12.5" taxes="0" ibCommission="-2" ibCommissionCurrency="EUR"/>`
	fxLedgerPurchase   = `<Trade levelOfDetail="EXECUTION" transactionID="T2" reportDate="20261001" assetCategory="STK" symbol="SYN" currency="USD" quantity="1" tradePrice="7.1" proceeds="-7.1" taxes="-0.2" ibCommission="-1" ibCommissionCurrency="USD"/>`
	fxLedgerDeposit    = `<CashTransaction reportDate="20261001" transactionID="C1" currency="usd" amount="50" type="Deposits/Withdrawals" fxRateToBase="0.8"/>`
	fxLedgerUSDCash    = `<CashReportCurrency currency="USD" fromDate="20261001" toDate="20261001" startingCash="20" endingCash="49.2" endingSettledCash="49.2" salesTax="0" slbStartingCashCollateral="0" slbEndingCashCollateral="0" slbNetSecuritiesLentActivity="0"/>`
)

// fxEdit applies old, new pairs, each of which must be present.
func fxEdit(t *testing.T, source string, pairs ...string) string {
	t.Helper()
	for i := 0; i < len(pairs); i += 2 {
		if !strings.Contains(source, pairs[i]) {
			t.Fatalf("fixture has no %s", pairs[i])
		}
		source = strings.Replace(source, pairs[i], pairs[i+1], 1)
	}
	return source
}

// fxSnapshotOf reads source's FX evidence under the scope, period and rates of
// the synthetic statement. The typed parser refuses some of these defects
// itself, so it reads only the clean statement.
func fxSnapshotOf(t *testing.T, source string) *FXSnapshot {
	t.Helper()
	rows, err := Parse([]byte(fxSynthetic))
	if err != nil {
		t.Fatal(err)
	}
	parseFXSnapshots(t.Context(), document{data: []byte(source)}, rows)
	if len(rows) != 1 || rows[0].FX == nil {
		t.Fatal("no FX snapshot")
	}
	return rows[0].FX
}

// fxLedgerStatement is a day with a conversion, a purchase, a summary row to
// ignore and a dollar deposit, whose cash and NAV reconcile.
func fxLedgerStatement(t *testing.T) string {
	return fxEdit(t, fxSynthetic,
		"<Trades/>", `<Trades><Trade levelOfDetail="ORDER" reportDate="bad"/>`+fxLedgerConversion+fxLedgerPurchase+"</Trades>",
		"<CashTransactions/>", "<CashTransactions>"+fxLedgerDeposit+"</CashTransactions>",
		`endingCash="100"`, `endingCash="108"`,
		"</CashReport>", fxLedgerUSDCash+`<CashReportCurrency currency="BASE_SUMMARY"/></CashReport>`,
		`total="900" cash="100"`, `total="947.36" cash="147.36"`)
}

func TestFXSnapshotLedgerValues(t *testing.T) {
	f := fxSnapshotOf(t, fxLedgerStatement(t))
	if f.Reason != "" {
		t.Fatalf("reason %q, want a certified day", f.Reason)
	}
	for _, c := range []struct {
		name      string
		got, want map[string]float64
	}{
		{"conversion", f.Conversion, map[string]float64{"EUR": 10, "USD": -12.5}},
		{"external", f.External, map[string]float64{"USD": 50}},
		{"book", f.Book, map[string]float64{"EUR": 108, "USD": 1049.2}},
		{"cash end", f.CashEnd, map[string]float64{"EUR": 108, "USD": 49.2}},
		{"rates", f.Rates, map[string]float64{"EUR": 1, "USD": 0.8}},
	} {
		if !maps.EqualFunc(c.got, c.want, func(a, b float64) bool { return math.Float64bits(a) == math.Float64bits(b) }) {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if f.ExternalBase != 40 || f.NAV != 947.36 || f.PreviousDay != "2026-09-30" || !f.Foreign || !f.ClosingForeign {
		t.Errorf("snapshot = %+v", f)
	}
}

// TestFXSnapshotRefusals pins the reason each unproved input gives and, where
// two faults are present, which one is named.
func TestFXSnapshotRefusals(t *testing.T) {
	ledger := fxLedgerStatement(t)
	transfer := []string{"<Transfers/>", `<Transfers><Transfer/></Transfers>`}
	corporate := []string{"<CorporateActions/>", `<CorporateActions><CorporateAction/></CorporateActions>`}
	for _, tt := range []struct {
		name, reason string
		edits        []string
	}{
		{"corporate action", "corporate_action_requires_review", corporate},
		{"transfer before corporate action", "asset_or_cash_transfer_requires_review", append(append([]string{}, corporate...), transfer...)},
		{"foreign account before model", "fx_account_scope_mismatch", []string{`<EquitySummaryByReportDateInBase `, `<EquitySummaryByReportDateInBase accountId="U-OTHER" model="M" `}},
		{"model scope", "fx_model_scope_unsupported", []string{`<EquitySummaryByReportDateInBase `, `<EquitySummaryByReportDateInBase model="M" `}},
		{"duplicate NAV day", "duplicate_nav_date", []string{`reportDate="20260930" total`, `reportDate="20261001" total`}},
		{"bad NAV day", "invalid_nav_date", []string{`reportDate="20260930" total`, `reportDate="bad" total`}},
		{"bad NAV value", "invalid_nav_value", []string{`total="947.36"`, `total="x"`}},
		{"no earlier NAV day", "nav_currency_or_boundary_missing", []string{`reportDate="20260930" total`, `reportDate="20261002" total`}},
		{"duplicate cash currency", "fx_duplicate_or_missing_currency", []string{`<CashReportCurrency currency="USD"`, `<CashReportCurrency currency="eur"`}},
		{"cash period", "fx_balance_date_mismatch", []string{`currency="USD" fromDate="20261001"`, `currency="USD" fromDate="20260930"`}},
		{"cash value", "fx_balance_value_missing", []string{`startingCash="20"`, `startingCash=""`}},
		{"cash before accrual", "fx_balance_value_missing", []string{`startingCash="20"`, `startingCash=""`, `startingAccrualBalance="0"`, ``}},
		{"collateral columns", "native_collateral_balances_missing", []string{`slbStartingCashCollateral="0"`, ``}},
		{"position detail before category", "position_summary_required", []string{`levelOfDetail="SUMMARY"`, `levelOfDetail="LOT"`, `assetCategory="STK" currency="USD" levelOfDetail`, `assetCategory="CFD" currency="USD" levelOfDetail`}},
		{"position day", "position_date_mismatch", []string{`levelOfDetail="SUMMARY" reportDate="20261001"`, `levelOfDetail="SUMMARY" reportDate="20260930"`}},
		{"position identity", "duplicate_position_summary", []string{`conid="100"`, `conid=""`}},
		{"position before trade", "duplicate_position_summary", []string{`conid="100"`, `conid=""`, `transactionID="T1"`, ``}},
		{"trade identity", "trade_identity_missing_or_duplicate", []string{`transactionID="T2"`, `transactionID="T1"`}},
		{"trade day", "trade_date_mismatch", []string{`transactionID="T1" reportDate="20261001"`, `transactionID="T1" reportDate="20260930"`}},
		{"trade commission currency", "trade_cash_units_missing", []string{`ibCommissionCurrency="EUR"`, ``}},
		{"conversion price", "fx_conversion_units_unproved", []string{`tradePrice="1.25"`, `tradePrice="1.26"`}},
		{"conversion pair", "fx_conversion_units_unproved", []string{`symbol="EUR.USD"`, `symbol="EUR.GBP"`}},
		{"taxed conversion", "fx_conversion_units_unproved", []string{`proceeds="-12.5" taxes="0"`, `proceeds="-12.5" taxes="1"`}},
		{"trade before cash event", "trade_date_mismatch", []string{`transactionID="T1" reportDate="20261001"`, `transactionID="T1" reportDate="20260930"`, `transactionID="C1"`, ``}},
		{"cash event identity", "cash_event_identity_missing_or_duplicate", []string{`transactionID="C1"`, ``}},
		{"cash event amount", "cash_event_units_missing", []string{`amount="50"`, ``}},
		{"deposit rate", "external_flow_fx_missing", []string{`fxRateToBase="0.8"`, `fxRateToBase="0"`}},
		{"deposit amount", "native_cash_movement_does_not_reconcile", []string{`amount="50"`, `amount="51"`}},
		{"sales tax", "cash_sales_tax_missing", []string{`salesTax="0"`, ``}},
		{"ledger currency without cash row", "cash_ledger_currency_missing", []string{fxLedgerUSDCash, ``}},
		{"NAV column absent", "nav_component_coverage_missing", []string{`crypto="0"`, ``}},
		{"NAV component held", "unsupported_native_nav_component", []string{`crypto="0"`, `crypto="1"`}},
		{"NAV cash", "nav_component_does_not_reconcile", []string{`cash="147.36"`, `cash="147.30"`}},
		{"NAV total", "native_book_does_not_reconcile_to_nav", []string{`total="947.36"`, `total="947.30"`}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := fxSnapshotOf(t, fxEdit(t, ledger, tt.edits...)).Reason; got != tt.reason {
				t.Fatalf("reason %q, want %q", got, tt.reason)
			}
		})
	}
	t.Run("currency without a rate", func(t *testing.T) {
		source := fxEdit(t, fxSynthetic, "</CashReport>",
			`<CashReportCurrency currency="GBP" fromDate="20261001" toDate="20261001" startingCash="0" endingCash="0" salesTax="0" slbStartingCashCollateral="0" slbEndingCashCollateral="0" slbNetSecuritiesLentActivity="0"/></CashReport>`)
		if got := fxSnapshotOf(t, source).Reason; got != "daily_fx_rate_missing" {
			t.Fatalf("reason %q", got)
		}
	})
}

func TestFXSnapshotConflictingRateRefused(t *testing.T) {
	rows, err := Parse([]byte(fxEdit(t, fxSynthetic, "</ConversionRates>",
		`<ConversionRate reportDate="20261001" fromCurrency="USD" toCurrency="EUR" rate="0.9"/></ConversionRates>`)))
	if err != nil {
		t.Fatal(err)
	}
	if got := rows[0].FX.Reason; got != "conflicting_daily_fx_rate" {
		t.Fatalf("reason %q", got)
	}
}

// TestSettlementRefusalNamesFirstFault pins which reason a cash report with
// several faults gives.
func TestSettlementRefusalNamesFirstFault(t *testing.T) {
	row := syntheticCashBalanceRow
	section := func(rows string) string { return "<CashReport>" + rows + "</CashReport>" }
	for _, tt := range []struct{ name, report, reason string }{
		{"two sections before scope", `<CashReport model="M"/><CashReport/>`, "cash_report_ambiguous_section"},
		{"container scope before segment", `<CashReport model="M" segment="Sec">` + row + `</CashReport>`, "cash_report_invalid_scope"},
		{"container segment before dates", `<CashReport segment="Sec" toDate="20260101">` + row + `</CashReport>`, "cash_report_ambiguous_segments"},
		{"container dates before rows", `<CashReport toDate="20260101">` + fxEdit(t, row, `currency="EUR"`, `currency="eur"`) + `</CashReport>`, "cash_report_invalid_dates"},
		{"miscased attribute", section(fxEdit(t, row, `endingCash=`, `EndingCash=`)), "cash_report_ambiguous_attributes"},
		{"row scope before segment", section(fxEdit(t, row, `currency="EUR"`, `currency="eur" segment="Sec"`)), "cash_report_invalid_scope"},
		{"account segment", section(fxEdit(t, row, `currency="EUR"`, `currency="EUR" accountSegment="Sec"`)), "cash_report_ambiguous_segments"},
		{"segment before duplicate", section(row + fxEdit(t, row, `currency="EUR"`, `currency="EUR" segment="Sec"`)), "cash_report_ambiguous_segments"},
		{"duplicate before dates", section(row + fxEdit(t, row, `toDate="20260930"`, `toDate="bad"`)), "cash_report_duplicate_currency"},
		{"dates before amount", section(fxEdit(t, row, `reportDate="20260930"`, `reportDate=""`, `endingCash="12000"`, ``)), "cash_report_invalid_dates"},
		{"cash amount before settled amount", section(fxEdit(t, row, `endingCash="12000"`, `endingCash="0x1p2"`, `endingSettledCash="11000"`, ``)), "cash_report_invalid_amount"},
		{"amount before segment sum", section(fxEdit(t, row, `endingSettledCash="11000"`, `endingCashSec="1"`)), "cash_report_missing_amount"},
		{"segment sum", section(fxEdit(t, row, `endingSettledCash="11000"`, `endingSettledCash="11000" endingCashSec="1"`)), "cash_report_ambiguous_segments"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			statements, err := Parse([]byte(syntheticCashBalanceStatement(tt.report)))
			if err != nil {
				t.Fatal(err)
			}
			if st := statements[0]; st.CashBalanceError != tt.reason || st.CashBalances != nil {
				t.Fatalf("error %q balances %v, want %q and none", st.CashBalanceError, st.CashBalances, tt.reason)
			}
		})
	}
}
