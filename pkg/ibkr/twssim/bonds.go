// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Bills and bonds. A line is an [Instrument] of security type BILL or BOND
// with [Bond] terms. Its price is quoted per 100 of face and its quantity
// counts units of FacePerUnit, so its value is quantity × FacePerUnit × price
// / 100: AddInstrument puts FacePerUnit/100 in the instrument's multiplier,
// which no frame carries for these types. A client finds a line by contract
// id, or by its CUSIP or ISIN as the contract's symbol, as IBKR's own sample
// does (ContractSamples, "enter CUSIP as symbol").
//
// Not modelled: accrued interest on a coupon bond, settlement after the trade
// day (settled cash moves with the fill), a redemption at maturity, and the
// dialogs TWS can hold a bond order behind.

// msgBondContractData is the bondContractData message (EDecoder's
// BOND_CONTRACT_DATA).
const msgBondContractData = 18

// Yield ticks of a bond quote, sent as price ticks (TickType's BID_YIELD,
// ASK_YIELD and LAST_YIELD).
const (
	tickBidYield  = 50
	tickAskYield  = 51
	tickLastYield = 52
)

// codeFactorPriced is the notice IBKR sends with the details of a line priced
// on a factored principal, as an inflation-linked bond is.
const codeFactorPriced = 2130

// codeContractConflict answers an order whose symbol is not the one IBKR keeps
// for the contract id: a CUSIP finds a line and quotes it, but does not order
// it (seen live).
const codeContractConflict = 478

// MarketBonds is the session bills and bonds trade in. The daemon's calendar
// has no such market: a client reads a line's hours from its contract
// details. SetBondHours sets a line's hours at the exchange and in its
// details together; SetSession closes the exchange alone.
const MarketBonds = "bonds"

// Contract ids of the lines [BondsBook] lists.
const (
	BondBill35        = 950001 // USD bill maturing 35 days out
	BondBill60        = 950002 // USD bill maturing 60 days out
	BondNote          = 950003 // USD note, details as a client without bond data gets them
	BondInflationNote = 950004 // USD note priced on a factored principal
	BondBTF           = 950005 // EUR bill
)

// Bond is what a BILL or BOND line has beyond the common terms.
type Bond struct {
	CUSIP, ISIN string
	// Coupon is the yearly coupon in percent of face; zero for a bill.
	Coupon float64
	// Maturity and IssueDate are YYYYMMDD.
	Maturity, IssueDate string
	// FacePerUnit is the face value one unit of order quantity counts; zero
	// is 1,000.
	FacePerUnit float64
	// MinSize is the smallest order in units; zero is the size increment.
	MinSize float64
	// Unlicensed leaves the maturity, issue date, coupon, bond type and
	// coupon type out of the contract details, as IBKR does for a client
	// without bond data.
	Unlicensed bool
	// FactorPriced sends notice 2130 ahead of the contract details.
	FactorPriced bool
	// Open and Close bound the line's one session; both zero is open around
	// the clock (see SetBondHours).
	Open, Close time.Time
}

// billMargin and bondMargin are the margin rates AddInstrument gives a line,
// unless SetMargin gave it its own.
const (
	billMargin = 0.025
	bondMargin = 0.10
)

func isBond(in Instrument) bool { return in.Bond != nil }

func bondSecType(secType string) bool {
	return strings.EqualFold(secType, "BILL") || strings.EqualFold(secType, "BOND")
}

// withBondDefaults fills what a bond line leaves out.
func withBondDefaults(in Instrument) Instrument {
	bond := *in.Bond
	if bond.FacePerUnit == 0 {
		bond.FacePerUnit = 1000
	}
	if bond.MinSize == 0 {
		bond.MinSize = in.lot()
	}
	in.Multiplier = bond.FacePerUnit / 100
	in.Bond = &bond
	return in
}

func defaultBondMargin(in Instrument) Margin {
	if in.SecType == "BILL" {
		return Margin{Initial: billMargin, Maintenance: billMargin}
	}
	return Margin{Initial: bondMargin, Maintenance: bondMargin}
}

// named reports whether a contract request's symbol names the instrument: a
// bill or bond by its CUSIP or ISIN, anything else by its symbol.
func named(in Instrument, symbol string) bool {
	if !isBond(in) {
		return strings.EqualFold(in.Symbol, symbol)
	}
	return symbol != "" && (strings.EqualFold(symbol, in.Bond.CUSIP) || strings.EqualFold(symbol, in.Bond.ISIN))
}

// BondsBook is [Default] with two USD Treasury bills, two USD notes and a EUR
// bill listed, their dates counted from now's UTC day, 60,000 EUR in cash and
// the EUR rate. The account holds none of the lines. Every identifier is
// invented; its check digit is valid.
func BondsBook(now time.Time) *Book {
	b := Default()
	b.SetCash("EUR", 60_000)
	b.SetFX("EUR", 1.08)
	today := now.UTC().Truncate(24 * time.Hour)
	day := func(days int) string { return today.AddDate(0, 0, days).Format("20060102") }
	for _, in := range []Instrument{
		{ConID: BondBill35, Symbol: "SYNTB", SecType: "BILL", Currency: "USD", LongName: "SYNTHETIC TREASURY BILL 35D", MinTick: 0.0005, Price: 99.6, Spread: 0.02,
			Bond: &Bond{CUSIP: "912797ZZ3", ISIN: "US912797ZZ37", Maturity: day(35), IssueDate: day(-56)}},
		{ConID: BondBill60, Symbol: "SYNTB", SecType: "BILL", Currency: "USD", LongName: "SYNTHETIC TREASURY BILL 60D", MinTick: 0.0005, Price: 99.3, Spread: 0.02,
			Bond: &Bond{CUSIP: "912797ZY6", ISIN: "US912797ZY61", Maturity: day(60), IssueDate: day(-31)}},
		{ConID: BondNote, Symbol: "SYNTN", SecType: "BOND", Currency: "USD", LongName: "SYNTHETIC TREASURY NOTE", MinTick: 0.0078125, Price: 98.4375, Spread: 0.03125,
			Bond: &Bond{CUSIP: "91282CZZ7", ISIN: "US91282CZZ75", Coupon: 4, Maturity: day(5 * 365), IssueDate: day(-365), Unlicensed: true}},
		{ConID: BondInflationNote, Symbol: "SYNTI", SecType: "BOND", Currency: "USD", LongName: "SYNTHETIC INFLATION NOTE", MinTick: 0.0078125, Price: 97.5, Spread: 0.03125,
			Bond: &Bond{CUSIP: "91282CZY0", ISIN: "US91282CZY01", Coupon: 1.5, Maturity: day(5 * 365), IssueDate: day(-365), FactorPriced: true}},
		{ConID: BondBTF, Symbol: "SYNTF", SecType: "BILL", Currency: "EUR", LongName: "SYNTHETIC BTF", MinTick: 0.001, Price: 99.7, Spread: 0.02,
			Bond: &Bond{ISIN: "FR0128ZZZZ13", Maturity: day(50), IssueDate: day(-41)}},
	} {
		in.Exchange = "SMART"
		b.AddInstrument(in)
	}
	return b
}

// SetBondHours gives a line one session, from open to close to the minute,
// at the exchange and in the contract details asked for from now on. Zero
// times make it trade around the clock again. An order resting for the open is
// worked when SetSession opens MarketBonds, not by the hour passing.
func (b *Book) SetBondHours(conID int, open, closeAt time.Time) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	in := b.instr[conID]
	if in == nil || in.Bond == nil {
		return fmt.Errorf("twssim: contract %d is not a listed bill or bond", conID)
	}
	open, closeAt = open.Truncate(time.Minute), closeAt.Truncate(time.Minute)
	if open.IsZero() != closeAt.IsZero() || !open.IsZero() && !closeAt.After(open) {
		return fmt.Errorf("twssim: contract %d: a session from %s to %s is not one", conID, open, closeAt)
	}
	// A copy: an instrument already handed out keeps the hours it had.
	bond := *in.Bond
	bond.Open, bond.Close = open, closeAt
	in.Bond = &bond
	return nil
}

// openAt reports whether the line's session is open.
func (bond Bond) openAt(at time.Time) bool {
	return bond.Open.IsZero() || !at.Before(bond.Open) && at.Before(bond.Close)
}

// hours is the line's session as contract details list it, in New York time:
// "YYYYMMDD:HHMM-YYYYMMDD:HHMM" segments, for a line open around the clock
// one a day from yesterday to a week ahead.
func (bond Bond) hours(now time.Time) string {
	const stamp = "20060102:1504"
	if !bond.Open.IsZero() {
		return bond.Open.In(newYork).Format(stamp) + "-" + bond.Close.In(newYork).Format(stamp)
	}
	ny := now.In(newYork)
	var days []string
	for i := -1; i <= 7; i++ {
		start := time.Date(ny.Year(), ny.Month(), ny.Day()+i, 0, 0, 0, 0, newYork)
		days = append(days, start.Format(stamp)+"-"+start.AddDate(0, 0, 1).Format(stamp))
	}
	return strings.Join(days, ";")
}

// tradingNow reports whether the exchange works an order in the contract now:
// its market's session is open and, for a bill or bond, the line's own.
func (s *Server) tradingNow(in Instrument) bool {
	return s.sessionOpen(marketOf(in)) && (!isBond(in) || in.Bond.openAt(s.now()))
}

// bondContractFields is the bondContractData layout at server version 203,
// in the order EDecoder.processBondContractDataMsg reads it: no message
// version (dropped from server 164), the trading hours (from 188), the
// security ids, the aggregate group, the market rules and the size rules. The
// symbol is empty and a line without a CUSIP carries its ISIN in the cusip
// field, as a client has seen them.
func bondContractFields(reqID int, in Instrument, now time.Time) []string {
	bond := *in.Bond
	coupon, maturity, issued, bondType, couponType := num(bond.Coupon), bond.Maturity, bond.IssueDate, "GOVT", "FIXED"
	if bond.Coupon == 0 {
		couponType = "ZERO"
	}
	if bond.Unlicensed {
		coupon, maturity, issued, bondType, couponType = "", "", "", "", ""
	}
	id := bond.CUSIP
	if id == "" {
		id = bond.ISIN
	}
	hours := bond.hours(now)
	out := []string{itoa(reqID), "", in.SecType, id, coupon, maturity, issued, "", bondType, couponType, "0", "0", "0", in.LongName,
		in.Exchange, in.Currency, in.TradingClass, in.TradingClass, itoa(in.ConID), num(in.MinTick), "LMT,MKT", in.validExchanges(),
		"", "", "0", "", in.LongName, timeZoneOf(in), hours, hours, "", "0"}
	var ids []string
	if bond.CUSIP != "" {
		ids = append(ids, "CUSIP", bond.CUSIP)
	}
	if bond.ISIN != "" {
		ids = append(ids, "ISIN", bond.ISIN)
	}
	out = append(append(out, itoa(len(ids)/2)), ids...)
	return append(out, "0", "26", num(bond.MinSize), num(in.lot()), num(in.lot()))
}

// bondYieldTicks are the yields beside a line's prices, in percent: a bill's
// simple yield to maturity over 365 days, a bond's coupon over its price.
func bondYieldTicks(id string, in Instrument, q quote, now time.Time) [][]byte {
	maturity, err := time.Parse("20060102", in.Bond.Maturity)
	if err != nil {
		return nil
	}
	days := max(maturity.Sub(now).Hours()/24, 1)
	var out [][]byte
	for _, t := range []struct {
		tick  int
		price float64
	}{{tickBidYield, q.bid}, {tickAskYield, q.ask}, {tickLastYield, q.last}} {
		if t.price <= 0 {
			continue
		}
		yield := in.Bond.Coupon / t.price * 100
		if in.Bond.Coupon == 0 {
			yield = (100/t.price - 1) * 36500 / days
		}
		out = append(out, textMessage(msgTickPrice, "6", id, itoa(t.tick), num(roundTo(yield, 0.0001)), "0", "0"))
	}
	return out
}

// checkBondOrder is the broker's own check of a bill or bond order, on WhatIf
// and on place: the line's security type and currency, IBKR's own symbol or
// none, a size on its grid, and no sale beyond the holding.
func (b *Book) checkBondOrder(o PlaceOrder, in Instrument) (refusal, bool) {
	if !isBond(in) {
		return refusal{}, true
	}
	reject := func(reason string) (refusal, bool) {
		return refusal{codeRejected, "Order rejected - reason:" + reason}, false
	}
	step := in.lot()
	switch {
	case !strings.EqualFold(o.SecType, in.SecType), o.Currency != "" && !strings.EqualFold(o.Currency, in.Currency):
		return refusal{200, noSecurityDefinition}, false
	case o.Symbol != "" && !strings.EqualFold(o.Symbol, in.Symbol):
		return refusal{codeContractConflict, fmt.Sprintf("Parameters in request conflicts with contract parameters received by contract id: requested symbol %s, in contract %s", o.Symbol, in.Symbol)}, false
	case o.Quantity < in.Bond.MinSize:
		return reject(fmt.Sprintf("The order size %g is below the minimum of %g.", o.Quantity, in.Bond.MinSize))
	case math.Mod(o.Quantity, step) != 0:
		return reject(fmt.Sprintf("The order size %g is not a multiple of %g.", o.Quantity, step))
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	held := 0.0
	if p := b.pos[in.ConID]; p != nil {
		held = p.Quantity
	}
	if held+b.signedRemainingLocked(o) < 0 && o.Action == "SELL" {
		return reject("The contract is not available for short sale.")
	}
	return refusal{}, true
}

// bondFee is the commission of a bill or bond fill: 0.002 percent of its
// face, at least 5.
func bondFee(in Instrument, units float64) float64 {
	return math.Round(max(5, units*in.Bond.FacePerUnit*0.00002)*100) / 100
}
