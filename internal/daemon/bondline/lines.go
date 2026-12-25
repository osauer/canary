// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondline

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// ClassOf is the line's class: a bill is zero-coupon with at most 397
// days from issue to maturity, or, without an issue date, a US Treasury bill
// CUSIP. Every other line is a bond.
func ClassOf(line ibkrlib.BondContractDetails) string {
	if line.Coupon != 0 {
		return rpc.BondClassBond
	}
	maturity, okMaturity := line.MaturityDate()
	issue, okIssue := line.IssueDateValue()
	if okMaturity && okIssue {
		if days := int(math.Round(maturity.Sub(issue).Hours() / 24)); days > 0 && days <= policyfiles.SweepMaturityCeilingDays {
			return rpc.BondClassBill
		}
		return rpc.BondClassBond
	}
	if IsUSTreasuryBillCUSIP(line.CUSIP()) {
		return rpc.BondClassBill
	}
	return rpc.BondClassBond
}

// ContractView is the wire view of a line; today dates days to maturity.
func ContractView(line ibkrlib.BondContractDetails, today time.Time) rpc.BondContract {
	out := rpc.BondContract{ConID: line.ConID, Symbol: line.Symbol, SecType: line.SecType, ISIN: line.ISIN(), CUSIP: line.CUSIP(), Issuer: nonEmptyString(line.LongName, line.DescAppend), Ratings: strings.TrimSpace(line.Ratings),
		TradingClass: strings.TrimSpace(line.TradingClass), MarketName: strings.TrimSpace(line.MarketName),
		Class: ClassOf(line), Currency: line.Currency, Exchange: line.Exchange, PriceConvention: rpc.BondPriceConventionPer100}
	if maturity, ok := line.MaturityDate(); ok {
		out.Maturity = maturity.Format(time.DateOnly)
		out.DaysToMaturity = new(DaysLeft(today, maturity))
	}
	if issue, ok := line.IssueDateValue(); ok {
		out.IssueDate = issue.Format(time.DateOnly)
	}
	out.Coupon = new(line.Coupon)
	if line.Complete {
		out.MinSize, out.SizeIncrement = broker.Positive(line.MinSize), broker.Positive(line.SizeIncrement)
	}
	out.MinTick = broker.Positive(line.MinTick)
	if instrument := InstrumentOf(line); instrument != "" {
		out.QuantityUnit = ConventionOf(instrument).QuantityUnit
	}
	return out
}

// InstrumentOf names the vocabulary bill a line is, or "".
func InstrumentOf(line ibkrlib.BondContractDetails) string {
	return HeldBillInstrument(rpc.PositionBond{Class: ClassOf(line), ISIN: line.ISIN(), CUSIP: line.CUSIP()}, line.Currency)
}

// Pick picks the one BILL or BOND line of ccy among a lookup's lines
// (and, with conID, the line carrying it). Duplicates of one contract id
// count once; two contract ids are ambiguous.
func Pick(lines []ibkrlib.BondContractDetails, ccy string, conID int) (ibkrlib.BondContractDetails, int, error) {
	seen := map[int]ibkrlib.BondContractDetails{}
	for _, line := range lines {
		if line.ConID <= 0 || (conID > 0 && line.ConID != conID) || normCcy(line.Currency) != normCcy(ccy) ||
			(line.SecType != "" && !ibkrlib.IsBillOrBond(line.SecType)) {
			continue
		}
		if prior, ok := seen[line.ConID]; !ok || (!prior.Complete && line.Complete) {
			seen[line.ConID] = line
		}
	}
	switch len(seen) {
	case 0:
		return ibkrlib.BondContractDetails{}, 0, fmt.Errorf("no BILL or BOND line in %s", normCcy(ccy))
	case 1:
		for _, line := range seen {
			return line, 1, nil
		}
	}
	return ibkrlib.BondContractDetails{}, len(seen), fmt.Errorf("%d BILL or BOND lines in %s; the identifier is ambiguous", len(seen), normCcy(ccy))
}

// LookupReason words a lookup failure. A contract search that found no
// line carries the request and each form's answer with IBKR's own code and
// text, so the next attempt is diagnosable; other failures carry no broker
// free text.
func LookupReason(err error) string {
	if lookupErr, ok := errors.AsType[*ibkrlib.BondLookupError](err); ok {
		verdict := "IBKR refused the request"
		if errors.Is(err, ibkrlib.ErrContractNoDefinition) || errors.Is(err, ibkrlib.ErrBondContractNotFound) {
			verdict = "IBKR lists no such bond line"
		}
		return fmt.Sprintf("%s (%s; %s)", verdict, lookupErr.Request, lookupErr.Answers())
	}
	switch {
	case errors.Is(err, ErrLookupPending):
		return "the lookup is still running"
	case errors.Is(err, ibkrlib.ErrIBKRUnavailable):
		return "the gateway is not connected"
	case errors.Is(err, ibkrlib.ErrContractNoDefinition), errors.Is(err, ibkrlib.ErrBondContractNotFound):
		return "IBKR lists no such bond line"
	case errors.Is(err, context.DeadlineExceeded):
		return "the gateway did not answer in time"
	}
	if reqErr, ok := errors.AsType[*ibkrlib.ContractDetailsRequestError](err); ok {
		return fmt.Sprintf("IBKR refused the request (code %d)", reqErr.Code)
	}
	return err.Error()
}

// IdentifierFor reads an identifier as an ISIN or CUSIP and resolves
// the currency: the caller's, else the identifier's own where it has one.
func IdentifierFor(identifier, currency string) (idType, id, ccy string, err error) {
	id = strings.ToUpper(strings.TrimSpace(identifier))
	switch {
	case ibkrlib.ValidISIN(id):
		idType = ibkrlib.BondIdentifierISIN
	case ibkrlib.ValidCUSIP(id):
		idType = ibkrlib.BondIdentifierCUSIP
	default:
		return "", "", "", fmt.Errorf("identifier %q is neither an ISIN (12 characters) nor a CUSIP (9) with a valid check digit", identifier)
	}
	if ccy = normCcy(currency); ccy != "" {
		if len(ccy) != 3 {
			return "", "", "", fmt.Errorf("currency %q is not a three-letter code", currency)
		}
		return idType, id, ccy, nil
	}
	if idType == ibkrlib.BondIdentifierCUSIP {
		return idType, id, "USD", nil
	}
	if ccy = bondISINCurrency[id[:2]]; ccy == "" {
		return "", "", "", fmt.Errorf("the currency of %s cannot be read from its issuer country; give --currency", id)
	}
	return idType, id, ccy, nil
}

// bondISINCurrency is the currency of an issuer country with one currency.
var bondISINCurrency = map[string]string{
	"US": "USD", "GB": "GBP", "CA": "CAD", "CH": "CHF", "JP": "JPY",
	"DE": "EUR", "FR": "EUR", "IT": "EUR", "ES": "EUR", "NL": "EUR", "BE": "EUR", "AT": "EUR", "FI": "EUR",
	"IE": "EUR", "PT": "EUR", "LU": "EUR", "GR": "EUR", "SK": "EUR", "SI": "EUR", "LT": "EUR", "LV": "EUR", "EE": "EUR",
}

// Day is now's calendar day in UTC.
func Day(now time.Time) time.Time {
	now = now.UTC()
	return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
}

// DaysLeft counts calendar days from today to a maturity date.
func DaysLeft(today, maturity time.Time) int {
	return int(math.Ceil(Day(maturity).Sub(today).Hours() / 24))
}
