// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstmt

import (
	"context"
	"encoding/xml"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// FXSnapshot is a reconciled single-reporting-day native currency book.
// An invalid or incomplete snapshot retains Reason; it never certifies zero.
type FXSnapshot struct {
	Day, PreviousDay, BaseCurrency, Reason string
	SingleDay, Foreign, ClosingForeign     bool
	Book, Rates                            map[string]float64
	CashStart, CashEnd                     map[string]float64
	InterestStart, InterestEnd             map[string]float64
	CollateralStart, CollateralEnd         map[string]float64
	Conversion, External                   map[string]float64
	ExternalBase, NAV                      float64
	// Calendar reports identify lending days to acquire first, so missing
	// native evidence is discovered before the rest of a long backfill.
	LendingDays []string
	// InterestAccrued is each currency's broker interest accrued on the
	// statement's day (credit positive, debit negative) and SettledEnd its
	// ending settled cash. Both are read for every single-day statement,
	// independent of the attribution gates above; a currency whose row is
	// absent, duplicated or unreadable is left out, never read as zero.
	InterestAccrued, SettledEnd map[string]float64
}

type fxNode struct {
	Attrs []xml.Attr `xml:",any,attr"`
}

func (n fxNode) text(key string) string {
	for _, a := range n.Attrs {
		if a.Name.Local == key {
			return strings.TrimSpace(a.Value)
		}
	}
	return ""
}

func (n fxNode) number(key string) (float64, error) {
	x, err := strconv.ParseFloat(n.text(key), 64)
	if err != nil || math.IsNaN(x) || math.IsInf(x, 0) {
		return 0, fmt.Errorf("missing or invalid %s", key)
	}
	return x, nil
}

type fxSection struct {
	Rows []fxNode `xml:",any"`
}
type fxRawStatement struct {
	Cash             *fxSection `xml:"CashReport"`
	Positions        *fxSection `xml:"OpenPositions"`
	Interest         *fxSection `xml:"InterestAccruals"`
	NAV              *fxSection `xml:"EquitySummaryInBase"`
	Trades           *fxSection `xml:"Trades"`
	CashTransactions *fxSection `xml:"CashTransactions"`
	Transfers        *fxSection `xml:"Transfers"`
	CorporateActions *fxSection `xml:"CorporateActions"`
	Lending          *fxSection `xml:"SLBOpenContracts"`
}

func parseFXSnapshots(ctx context.Context, data []byte, statements []Statement) {
	var doc struct {
		Statements []fxRawStatement `xml:"FlexStatements>FlexStatement"`
	}
	if unmarshalContext(ctx, data, &doc) != nil || len(doc.Statements) != len(statements) {
		return
	}
	for i, raw := range doc.Statements {
		st := &statements[i]
		f := &FXSnapshot{Day: st.ToDate.Format("2006-01-02"), SingleDay: st.FromDate.Equal(st.ToDate), Book: map[string]float64{}, Rates: map[string]float64{}, CashStart: map[string]float64{}, CashEnd: map[string]float64{}, InterestStart: map[string]float64{}, InterestEnd: map[string]float64{}, CollateralStart: map[string]float64{}, CollateralEnd: map[string]float64{}, Conversion: map[string]float64{}, External: map[string]float64{}}
		st.FX = f
		if raw.NAV != nil {
			for _, row := range raw.NAV.Rows {
				borrowed, _ := row.number("slbDirectSecuritiesBorrowed")
				lent, _ := row.number("slbDirectSecuritiesLent")
				if borrowed != 0 || lent != 0 {
					if day, err := parseFlexDate(row.text("reportDate")); err == nil {
						f.LendingDays = append(f.LendingDays, day.Format("2006-01-02"))
					}
				}
			}
		}
		if !f.SingleDay {
			f.Reason = "daily_statement_required"
			continue
		}
		readInterestEvidence(raw, *st, f)
		if err := buildFXSnapshot(raw, *st, f); err != nil {
			f.Reason = err.Error()
		}
	}
}

// readInterestEvidence keeps, per currency, the day's interest accrual and
// ending settled cash: what an interest rate is measured from. A row for
// another account or day, or a currency seen twice, is left out.
func readInterestEvidence(raw fxRawStatement, st Statement, f *FXSnapshot) {
	f.InterestAccrued, f.SettledEnd = map[string]float64{}, map[string]float64{}
	read := func(section *fxSection, key string, into map[string]float64) {
		if section == nil {
			return
		}
		seen := map[string]bool{}
		for _, row := range section.Rows {
			c := strings.ToUpper(row.text("currency"))
			if c == "" || c == "BASE_SUMMARY" || row.text("model") != "" {
				continue
			}
			if a := row.text("accountId"); a != "" && a != st.AccountID {
				continue
			}
			if to, err := parseFlexDate(row.text("toDate")); err == nil && !to.Equal(st.ToDate) {
				continue
			}
			v, err := row.number(key)
			if err != nil || seen[c] {
				delete(into, c)
				seen[c] = true
				continue
			}
			seen[c] = true
			into[c] = v
		}
	}
	read(raw.Interest, "interestAccrued", f.InterestAccrued)
	read(raw.Cash, "endingSettledCash", f.SettledEnd)
}

// buildFXSnapshot proves st's native currency book into f, one native section
// at a time. It returns the first reason the day cannot be certified, leaving
// in f what was read until then.
func buildFXSnapshot(raw fxRawStatement, st Statement, f *FXSnapshot) error {
	if raw.NAV == nil || raw.Cash == nil || raw.Positions == nil || raw.Interest == nil || raw.Trades == nil || raw.CashTransactions == nil || raw.Transfers == nil || raw.CorporateActions == nil {
		return fmt.Errorf("daily_fx_sections_missing")
	}
	if len(raw.Transfers.Rows) != 0 {
		return fmt.Errorf("asset_or_cash_transfer_requires_review")
	}
	// Corporate actions can contain external distributions and spin-offs. Do
	// not fabricate attribution until a complete native event bridge is known.
	if len(raw.CorporateActions.Rows) != 0 {
		return fmt.Errorf("corporate_action_requires_review")
	}
	proof := &fxBookProof{raw: raw, st: &st, f: f, loans: map[string]float64{}, positionTotals: map[string]float64{}, ledger: map[string]float64{}}
	if err := proof.readNAV(); err != nil {
		return err
	}
	if err := proof.readRates(); err != nil {
		return err
	}
	if err := proof.readCashAndInterest(); err != nil {
		return err
	}
	if err := proof.readLoans(); err != nil {
		return err
	}
	if err := proof.readCollateral(); err != nil {
		return err
	}
	if err := proof.readPositions(); err != nil {
		return err
	}
	if err := proof.readTrades(); err != nil {
		return err
	}
	if err := proof.readCashEvents(); err != nil {
		return err
	}
	if err := proof.reconcileCash(); err != nil {
		return err
	}
	if err := proof.reconcileNAVComponents(); err != nil {
		return err
	}
	return proof.reconcileBook()
}

// fxBookProof is one day's native currency book while its sections are read
// and reconciled. Each step relies on the ones before it: the base currency
// comes from the NAV, translated values from the rates, and the closing
// checks from everything read.
type fxBookProof struct {
	raw fxRawStatement
	st  *Statement
	f   *FXSnapshot
	// loans is the native collateral owed back on open loans, by currency.
	loans map[string]float64
	// positionTotals is the base value of the open positions by asset category.
	positionTotals map[string]float64
	// ledger is the day's explained cash movement by currency.
	ledger map[string]float64
}

// checkRow refuses a row of another account or of an advisor model.
func (p *fxBookProof) checkRow(row fxNode) error {
	if a := row.text("accountId"); a != "" && a != p.st.AccountID {
		return fmt.Errorf("fx_account_scope_mismatch")
	}
	if row.text("model") != "" {
		return fmt.Errorf("fx_model_scope_unsupported")
	}
	return nil
}

// readNAV takes the day's net asset value, its base currency and the latest
// earlier reporting day. All three must be present.
func (p *fxBookProof) readNAV() error {
	f := p.f
	seenNAV := map[string]bool{}
	for _, row := range p.raw.NAV.Rows {
		if err := p.checkRow(row); err != nil {
			return err
		}
		if seenNAV[row.text("reportDate")] {
			return fmt.Errorf("duplicate_nav_date")
		}
		seenNAV[row.text("reportDate")] = true
		d, err := parseFlexDate(row.text("reportDate"))
		if err != nil {
			return fmt.Errorf("invalid_nav_date")
		}
		day := d.Format("2006-01-02")
		if day < f.Day && day > f.PreviousDay {
			f.PreviousDay = day
		}
		if day == f.Day {
			f.BaseCurrency = strings.ToUpper(row.text("currency"))
			f.NAV, err = row.number("total")
			if err != nil {
				return fmt.Errorf("invalid_nav_value")
			}
		}
	}
	if f.BaseCurrency == "" || f.PreviousDay == "" {
		return fmt.Errorf("nav_currency_or_boundary_missing")
	}
	return nil
}

// readRates takes the day's rates to the base currency and refuses two
// different rates for one currency.
func (p *fxBookProof) readRates() error {
	f := p.f
	f.Rates[f.BaseCurrency] = 1
	for _, rate := range p.st.FXRates {
		if rate.ToCurrency == f.BaseCurrency && rate.Date.Equal(p.st.ToDate) && rate.Rate != nil && *rate.Rate > 0 {
			if old, ok := f.Rates[rate.FromCurrency]; ok && math.Abs(old-*rate.Rate) > 1e-12 {
				return fmt.Errorf("conflicting_daily_fx_rate")
			}
			f.Rates[rate.FromCurrency] = *rate.Rate
		}
	}
	return nil
}

// readCashAndInterest books the cash and accrual balances, proves each
// accrual movement, and requires at least one native cash balance.
func (p *fxBookProof) readCashAndInterest() error {
	f := p.f
	if err := p.addBalance(p.raw.Cash, "startingCash", "endingCash", f.CashStart, f.CashEnd); err != nil {
		return err
	}
	if err := p.addBalance(p.raw.Interest, "startingAccrualBalance", "endingAccrualBalance", f.InterestStart, f.InterestEnd); err != nil {
		return err
	}
	for _, row := range p.raw.Interest.Rows {
		if row.text("currency") == "BASE_SUMMARY" {
			continue
		}
		a, e1 := row.number("interestAccrued")
		b, e2 := row.number("accrualReversal")
		translation, e3 := row.number("fxTranslation")
		c := row.text("currency")
		if e1 != nil || e2 != nil || e3 != nil || math.Abs(f.InterestEnd[c]-f.InterestStart[c]-a-b-translation) > .02 {
			return fmt.Errorf("native_accrual_movement_does_not_reconcile")
		}
	}
	if len(f.CashEnd) == 0 {
		return fmt.Errorf("native_cash_balances_missing")
	}
	return nil
}

// addBalance books one section's opening and closing balance per native
// currency; each currency appears once and covers exactly the day.
func (p *fxBookProof) addBalance(section *fxSection, startKey, endKey string, starts, ends map[string]float64) error {
	f := p.f
	seen := map[string]bool{}
	for _, row := range section.Rows {
		if err := p.checkRow(row); err != nil {
			return err
		}
		c := strings.ToUpper(row.text("currency"))
		if c == "BASE_SUMMARY" {
			continue
		}
		if c == "" || seen[c] {
			return fmt.Errorf("fx_duplicate_or_missing_currency")
		}
		seen[c] = true
		from, e1 := parseFlexDate(row.text("fromDate"))
		to, e2 := parseFlexDate(row.text("toDate"))
		if e1 != nil || e2 != nil || !from.Equal(p.st.ToDate) || !to.Equal(p.st.ToDate) {
			return fmt.Errorf("fx_balance_date_mismatch")
		}
		a, e1 := row.number(startKey)
		b, e2 := row.number(endKey)
		if e1 != nil || e2 != nil {
			return fmt.Errorf("fx_balance_value_missing")
		}
		starts[c], ends[c] = a, b
		f.Book[c] += b
		if c != f.BaseCurrency && b != 0 {
			f.ClosingForeign = true
		}
		if c != f.BaseCurrency && (a != 0 || b != 0) {
			f.Foreign = true
		}
	}
	return nil
}

// readLoans totals the collateral of the open loans per native currency.
// Lending collateral is an asset with a matching return obligation: the pair
// is proved in each native currency, a zero base sum alone is unsafe.
func (p *fxBookProof) readLoans() error {
	if p.raw.Lending == nil {
		return nil
	}
	seen := map[string]bool{}
	for _, row := range p.raw.Lending.Rows {
		if err := p.checkRow(row); err != nil {
			return err
		}
		d, err := parseFlexDate(row.text("date"))
		if err != nil || !d.Equal(p.st.ToDate) {
			return fmt.Errorf("lending_date_mismatch")
		}
		id := row.text("slbTransactionId")
		if id == "" || seen[id] {
			return fmt.Errorf("lending_identity_missing_or_duplicate")
		}
		seen[id] = true
		if typ := row.text("type"); typ != "ManagedLoan" && typ != "DirectLoan" {
			return fmt.Errorf("native_borrow_requires_review")
		}
		c := row.text("currency")
		amount, e1 := row.number("collateralAmount")
		quantity, e2 := row.number("quantity")
		if c == "" || e1 != nil || e2 != nil || amount <= 0 || quantity >= 0 {
			return fmt.Errorf("native_lending_units_missing")
		}
		p.loans[c] += amount
	}
	return nil
}

// readCollateral books each currency's cash collateral net of the loans it
// secures and refuses collateral or loans without their counterpart.
func (p *fxBookProof) readCollateral() error {
	f := p.f
	for _, row := range p.raw.Cash.Rows {
		c := row.text("currency")
		if c == "BASE_SUMMARY" {
			continue
		}
		a, e1 := row.number("slbStartingCashCollateral")
		b, e2 := row.number("slbEndingCashCollateral")
		movement, e3 := row.number("slbNetSecuritiesLentActivity")
		if e1 != nil || e2 != nil || e3 != nil {
			return fmt.Errorf("native_collateral_balances_missing")
		}
		if a < 0 || b < 0 || math.Abs(b-a-movement) > .02 {
			return fmt.Errorf("native_collateral_movement_does_not_reconcile")
		}
		if (a != 0 || b != 0) && p.raw.Lending == nil {
			return fmt.Errorf("native_lending_section_missing")
		}
		if math.Abs(b-p.loans[c]) > .02 {
			return fmt.Errorf("native_lending_collateral_pair_does_not_reconcile")
		}
		f.CollateralStart[c], f.CollateralEnd[c] = a, b
		f.Book[c] += b - p.loans[c]
		if c != f.BaseCurrency && (a != 0 || b != 0) {
			f.Foreign = true
		}
		if c != f.BaseCurrency && b != 0 {
			f.ClosingForeign = true
		}
	}
	for c, amount := range p.loans {
		if _, ok := f.CollateralEnd[c]; !ok && amount != 0 {
			return fmt.Errorf("lending_collateral_currency_missing")
		}
	}
	return nil
}

// readPositions books each open position's native value, which must equal
// its quantity, multiplier and mark.
func (p *fxBookProof) readPositions() error {
	f := p.f
	seenPositions := map[string]bool{}
	for _, row := range p.raw.Positions.Rows {
		if err := p.checkRow(row); err != nil {
			return err
		}
		if strings.ToUpper(row.text("levelOfDetail")) != "SUMMARY" {
			return fmt.Errorf("position_summary_required")
		}
		if category := row.text("assetCategory"); category != "STK" && category != "OPT" && category != "BOND" && category != "FUND" {
			return fmt.Errorf("native_position_category_requires_review")
		}
		day, err := parseFlexDate(row.text("reportDate"))
		if err != nil || !day.Equal(p.st.ToDate) {
			return fmt.Errorf("position_date_mismatch")
		}
		id := row.text("conid")
		if id == "" || seenPositions[id] {
			return fmt.Errorf("duplicate_position_summary")
		}
		seenPositions[id] = true
		c := strings.ToUpper(row.text("currency"))
		v, err := row.number("positionValue")
		if c == "" || err != nil {
			return fmt.Errorf("native_position_value_missing")
		}
		q, e1 := row.number("position")
		m, e2 := row.number("multiplier")
		mark, e3 := row.number("markPrice")
		if e1 != nil || e2 != nil || e3 != nil || m <= 0 || math.Abs(v-q*m*mark) > .02 {
			return fmt.Errorf("position_value_does_not_reconcile")
		}
		p.positionTotals[row.text("assetCategory")] += v * f.Rates[c]
		f.Book[c] += v
		if c != f.BaseCurrency && q != 0 {
			f.ClosingForeign = true
			f.Foreign = true
		}
	}
	return nil
}

// readTrades adds each execution's proceeds, taxes and commission to the
// ledger, and a currency conversion's bought side with them.
func (p *fxBookProof) readTrades() error {
	seenTrades := map[string]bool{}
	for _, row := range p.raw.Trades.Rows {
		if err := p.checkRow(row); err != nil {
			return err
		}
		if strings.ToUpper(row.text("levelOfDetail")) != "EXECUTION" {
			continue
		}
		id := row.text("transactionID")
		if id == "" || seenTrades[id] {
			return fmt.Errorf("trade_identity_missing_or_duplicate")
		}
		seenTrades[id] = true
		day, err := parseFlexDate(row.text("reportDate"))
		if err != nil || !day.Equal(p.st.ToDate) {
			return fmt.Errorf("trade_date_mismatch")
		}
		proceeds, ep := row.number("proceeds")
		taxes, et := row.number("taxes")
		commission, ec := row.number("ibCommission")
		c := row.text("currency")
		cc := row.text("ibCommissionCurrency")
		if ep != nil || et != nil || ec != nil || c == "" || cc == "" {
			return fmt.Errorf("trade_cash_units_missing")
		}
		p.ledger[c] += proceeds + taxes
		p.ledger[cc] += commission
		if c != p.f.BaseCurrency {
			p.f.Foreign = true
		}
		if row.text("assetCategory") != "CASH" {
			continue
		}
		if err := p.addConversion(row); err != nil {
			return err
		}
	}
	return nil
}

// addConversion books both sides of one currency trade. Its pair, quantity,
// price and proceeds must agree and it carries no tax.
func (p *fxBookProof) addConversion(row fxNode) error {
	pair := strings.Split(row.text("symbol"), ".")
	q, e1 := row.number("quantity")
	proceeds, e2 := row.number("proceeds")
	price, e3 := row.number("tradePrice")
	tax, e4 := row.number("taxes")
	if len(pair) != 2 || pair[1] != row.text("currency") || e1 != nil || e2 != nil || e3 != nil || e4 != nil || tax != 0 || math.Abs(proceeds+q*price) > .02 {
		return fmt.Errorf("fx_conversion_units_unproved")
	}
	p.ledger[pair[0]] += q
	p.f.Conversion[pair[0]] += q
	p.f.Conversion[pair[1]] += proceeds
	if q != 0 {
		p.f.Foreign = true
	}
	return nil
}

// readCashEvents adds each classified cash event to the ledger, and a
// deposit or withdrawal to the external flows at its own stated rate.
func (p *fxBookProof) readCashEvents() error {
	f := p.f
	seenCash := map[string]bool{}
	for _, row := range p.raw.CashTransactions.Rows {
		if err := p.checkRow(row); err != nil {
			return err
		}
		day, err := parseFlexDate(row.text("reportDate"))
		if err != nil || !day.Equal(p.st.ToDate) {
			return fmt.Errorf("cash_event_date_mismatch")
		}
		id := row.text("transactionID")
		if id == "" || seenCash[id] {
			return fmt.Errorf("cash_event_identity_missing_or_duplicate")
		}
		seenCash[id] = true
		c := strings.ToUpper(row.text("currency"))
		a, ea := row.number("amount")
		if c == "" || ea != nil {
			return fmt.Errorf("cash_event_units_missing")
		}
		p.ledger[c] += a
		typ := row.text("type")
		if typ != "Deposits/Withdrawals" && !knownNonFlowTypes[typ] {
			return fmt.Errorf("unclassified_cash_event")
		}
		if typ != "Deposits/Withdrawals" {
			continue
		}
		x, e2 := row.number("fxRateToBase")
		if e2 != nil || x <= 0 {
			return fmt.Errorf("external_flow_fx_missing")
		}
		f.External[c] += a
		f.ExternalBase += a * x
		if c != f.BaseCurrency && a != 0 {
			f.Foreign = true
		}
	}
	return nil
}

// reconcileCash proves every currency's cash movement from the ledger and
// refuses a ledger currency without a cash balance.
func (p *fxBookProof) reconcileCash() error {
	f := p.f
	for _, row := range p.raw.Cash.Rows {
		c := row.text("currency")
		if c == "BASE_SUMMARY" {
			continue
		}
		tax, err := row.number("salesTax")
		if err != nil {
			return fmt.Errorf("cash_sales_tax_missing")
		}
		if math.Abs(f.CashEnd[c]-f.CashStart[c]-p.ledger[c]-tax) > .02 {
			return fmt.Errorf("native_cash_movement_does_not_reconcile")
		}
		delete(p.ledger, c)
	}
	for _, v := range p.ledger {
		if math.Abs(v) > .02 {
			return fmt.Errorf("cash_ledger_currency_missing")
		}
	}
	return nil
}

// reconcileNAVComponents proves each component of the day's NAV from the
// native book and refuses a day that holds a component the book cannot read.
func (p *fxBookProof) reconcileNAVComponents() error {
	f, positionTotals := p.f, p.positionTotals
	for _, row := range p.raw.NAV.Rows {
		d, _ := parseFlexDate(row.text("reportDate"))
		if !d.Equal(p.st.ToDate) {
			continue
		}
		for _, key := range []string{"ipoSubscription", "slbDirectSecuritiesBorrowed", "commodities", "notes", "dividendAccruals", "liteSurchargeAccruals", "cgtWithholdingAccruals", "incentiveCouponAccruals", "brokerFeesAccrualsComponent", "eventContractInterestAccruals", "marginFinancingChargeAccruals", "softDollars", "forexCfdUnrealizedPl", "cfdUnrealizedPl", "physDel", "crypto", "bondInterestAccrualsComponent", "fdicInsuredAccountInterestAccrualsComponent"} {
			v, err := row.number(key)
			if err != nil {
				return fmt.Errorf("nav_component_coverage_missing")
			}
			if math.Abs(v) > .000001 {
				return fmt.Errorf("unsupported_native_nav_component")
			}
		}
		checks := map[string]float64{"cash": 0, "stock": positionTotals["STK"], "options": positionTotals["OPT"], "bonds": positionTotals["BOND"], "funds": positionTotals["FUND"], "interestAccruals": 0, "slbCashCollateral": 0, "slbDirectSecuritiesLent": 0}
		for c, amount := range f.CollateralEnd {
			checks["slbCashCollateral"] += amount * f.Rates[c]
		}
		for c, amount := range p.loans {
			checks["slbDirectSecuritiesLent"] -= amount * f.Rates[c]
		}
		for c, v := range f.CashEnd {
			checks["cash"] += v * f.Rates[c]
		}
		for c, v := range f.InterestEnd {
			checks["interestAccruals"] += v * f.Rates[c]
		}
		for key, want := range checks {
			got, err := row.number(key)
			if err != nil || math.Abs(got-want) > .02 {
				return fmt.Errorf("nav_component_does_not_reconcile")
			}
		}
	}
	return nil
}

// reconcileBook proves that the whole native book, translated at the day's
// rates, is the reported NAV.
func (p *fxBookProof) reconcileBook() error {
	f := p.f
	translated := 0.0
	for c, b := range f.Book {
		x, ok := f.Rates[c]
		if !ok || x <= 0 {
			return fmt.Errorf("daily_fx_rate_missing")
		}
		translated += b * x
	}
	if math.Abs(translated-f.NAV) > .02 {
		return fmt.Errorf("native_book_does_not_reconcile_to_nav")
	}
	return nil
}
