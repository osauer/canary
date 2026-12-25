// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondline

import (
	"maps"
	"slices"
	"strings"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Convention is how the broker counts and prices one
// vocabulary instrument, and when its orders can fill. EVERY VALUE IS AN
// ASSUMPTION TO VERIFY on the post-install proof
// (internal-docs/design/cash-sweep.md, A5). The order path sizes and prices
// by them: an invest row's quantity is whole QuantityUnits, its limit is per
// 100 of face, and a held bill's quantity turns into face value for the
// ladder.
type Convention struct {
	// QuantityUnit is what one unit of order quantity counts
	// (rpc.BondQuantityUnit*); FacePerUnit is that unit in face value of
	// the instrument's currency (0 for ETF shares).
	QuantityUnit string
	FacePerUnit  float64
	// PriceConvention is how a quote is expressed (rpc.BondPriceConvention*).
	PriceConvention string
	// SecTypes are the IBKR security types a line of the instrument is
	// asked as, in order (A10).
	SecTypes []string
	// SessionLabel, TimeZone, Open and Close (local HHMM on weekdays) are the
	// assumed session a DAY order fills in, used only when the line's
	// contract details carry no liquid or trading hours. Holidays are not
	// modelled: on one the assumed session reads open and the preview's live
	// quote requirement refuses instead.
	SessionLabel string
	TimeZone     string
	Open, Close  int
}

// cashSweepInstrumentConventions: assumptions to verify, never facts.
//   - us_tbill: IBKR counts US Treasuries in bonds of 1,000 USD face and
//     quotes them per 100 of face; they trade 08:00–17:00 New York time.
//   - de_bubill, fr_btf: IBKR counts EUR bills in bonds of 1,000 EUR face,
//     as US bills, and quotes them per 100 of face. Proven for a
//     Bubill (proof step 7): its line read min_size 1, and WhatIfs of 50,
//     5,000 and 50,000 units moved the initial margin by 2.5% of units ×
//     1,000 EUR; the face_1 assumption had drafted a 50,000 EUR sweep as
//     50 million of face, which the unit and fee checks refused. A BTF
//     follows the Bubill: the journal values a EUR bond at one unit.
//     Bubills and BTFs trade 09:00–17:30 Frankfurt and Paris time.
//   - uk_tbill, ca_tbill: IBKR counts UK and Canadian bills in face value
//     of their currency (one unit is 1 of face), unproven, and quotes them
//     per 100 of face; UK bills trade 08:00–16:30 London, Canadian bills
//     08:00–17:00 Toronto.
//   - every bill: the contract's own min_size, size_increment and min_tick
//     bound an order, and its liquid hours (else trading hours) replace the
//     assumed session.
//   - etf: shares, quoted per share, on its exchange's calendar.
//   - security type (A10): IBKR lists US Treasury bills as secType BILL, so
//     us_tbill is asked as BILL only; a German, French, UK or Canadian bill
//     is asked as BILL first and BOND second, and the row records which one
//     resolved.
var cashSweepInstrumentConventions = map[string]Convention{
	policyfiles.SweepUSTBill: {QuantityUnit: rpc.BondQuantityUnitFace1000, FacePerUnit: 1000, PriceConvention: rpc.BondPriceConventionPer100,
		SecTypes:     []string{ibkrlib.SecTypeBill},
		SessionLabel: "US Treasury bills", TimeZone: "America/New_York", Open: 800, Close: 1700},
	policyfiles.SweepDEBubill: {QuantityUnit: rpc.BondQuantityUnitFace1000, FacePerUnit: 1000, PriceConvention: rpc.BondPriceConventionPer100,
		SecTypes:     []string{ibkrlib.SecTypeBill, ibkrlib.SecTypeBond},
		SessionLabel: "German Bubills", TimeZone: "Europe/Berlin", Open: 900, Close: 1730},
	policyfiles.SweepFRBTF: {QuantityUnit: rpc.BondQuantityUnitFace1000, FacePerUnit: 1000, PriceConvention: rpc.BondPriceConventionPer100,
		SecTypes:     []string{ibkrlib.SecTypeBill, ibkrlib.SecTypeBond},
		SessionLabel: "French BTFs", TimeZone: "Europe/Paris", Open: 900, Close: 1730},
	policyfiles.SweepUKTBill: {QuantityUnit: rpc.BondQuantityUnitFace1, FacePerUnit: 1, PriceConvention: rpc.BondPriceConventionPer100,
		SecTypes:     []string{ibkrlib.SecTypeBill, ibkrlib.SecTypeBond},
		SessionLabel: "UK Treasury bills", TimeZone: "Europe/London", Open: 800, Close: 1630},
	policyfiles.SweepCATBill: {QuantityUnit: rpc.BondQuantityUnitFace1, FacePerUnit: 1, PriceConvention: rpc.BondPriceConventionPer100,
		SecTypes:     []string{ibkrlib.SecTypeBill, ibkrlib.SecTypeBond},
		SessionLabel: "Canadian Treasury bills", TimeZone: "America/Toronto", Open: 800, Close: 1700},
	policyfiles.SweepETF: {QuantityUnit: rpc.BondQuantityUnitShares, PriceConvention: rpc.BondPriceConventionPerShare},
}

// ConventionOf is the convention of a vocabulary instrument; the
// zero convention, which has no unit, for any other.
func ConventionOf(instrument string) Convention {
	return cashSweepInstrumentConventions[instrument]
}

// InstrumentSecTypes are the IBKR security types a vocabulary
// bill is asked as, in order; any other instrument is asked as BOND.
func InstrumentSecTypes(instrument string) []string {
	if secTypes := cashSweepInstrumentConventions[instrument].SecTypes; len(secTypes) > 0 {
		return slices.Clone(secTypes)
	}
	return []string{ibkrlib.SecTypeBond}
}

// HeldSecTypes are the types a held line is asked as by contract
// id: the position's own type first, then the instrument's.
func HeldSecTypes(positionSecType, instrument string) []string {
	out := []string{ibkrlib.BillOrBondSecType(positionSecType)}
	for _, secType := range InstrumentSecTypes(instrument) {
		if !slices.Contains(out, secType) {
			out = append(out, secType)
		}
	}
	return out
}

// IdentifierInstrument names the vocabulary bill an identifier
// would be, or "": a US Treasury bill CUSIP (or its US ISIN) is us_tbill;
// another ISIN follows its issuer country. A line of that country may still
// be a bond; the lookup asks both types.
func IdentifierInstrument(idType, id string) string {
	switch idType {
	case ibkrlib.BondIdentifierCUSIP:
		if IsUSTreasuryBillCUSIP(id) {
			return policyfiles.SweepUSTBill
		}
	case ibkrlib.BondIdentifierISIN:
		if len(id) != 12 {
			return ""
		}
		if id[:2] == "US" {
			if IsUSTreasuryBillCUSIP(id[2:11]) {
				return policyfiles.SweepUSTBill
			}
			return ""
		}
		return policyfiles.SweepISINCountryInstrument[id[:2]]
	}
	return ""
}

// LineConvention is the convention of a bill or bond line in ccy
// that is not known to be a vocabulary bill: a working order or a fill
// Canary's journal holds for it, or a bond named by identifier. A BILL line
// takes its currency's bill unit (USD and EUR 1,000 of face, proven; GBP and
// CAD 1, assumed); any other line its currency's bond unit (A5): USD 1,000
// of face, EUR, GBP and CAD 1, unproven for EUR bonds. Any other currency
// has none and stays unvalued.
func LineConvention(secType, ccy string) (Convention, bool) {
	for _, instrument := range slices.Sorted(maps.Keys(policyfiles.SweepBillCurrency)) {
		if policyfiles.SweepBillCurrency[instrument] != wording.Code(ccy) {
			continue
		}
		conv := cashSweepInstrumentConventions[instrument]
		if ibkrlib.BillOrBondSecType(secType) == ibkrlib.SecTypeBill {
			return conv, true
		}
		face := cashSweepBondFacePerUnit[wording.Code(ccy)]
		conv.FacePerUnit, conv.QuantityUnit = face, rpc.BondQuantityUnitFace1
		if face == 1000 {
			conv.QuantityUnit = rpc.BondQuantityUnitFace1000
		}
		return conv, true
	}
	return Convention{}, false
}

// cashSweepBondFacePerUnit is a BOND line's face per order unit by currency
// (A5): the bill unit before EUR bills were proven to count in thousands.
var cashSweepBondFacePerUnit = map[string]float64{"USD": 1000, "EUR": 1, "GBP": 1, "CAD": 1}

// usTreasuryBillCUSIPPrefixes are the CUSIP issuer numbers the US Treasury
// has issued bills under. A CUSIP outside them is not a T-bill.
var usTreasuryBillCUSIPPrefixes = []string{"912794", "912795", "912796", "912797"}

func IsUSTreasuryBillCUSIP(cusip string) bool {
	return slices.ContainsFunc(usTreasuryBillCUSIPPrefixes, func(p string) bool { return strings.HasPrefix(cusip, p) })
}

// HeldBillInstrument names the vocabulary instrument a classified
// bill belongs to, or "" when it is not a vocabulary bill of ccy: a US bill
// by its Treasury CUSIP, any other by its ISIN's issuer country.
func HeldBillInstrument(b rpc.PositionBond, ccy string) string {
	if b.Class != rpc.BondClassBill {
		return ""
	}
	instrument := ""
	switch {
	case ccy == "USD":
		if IsUSTreasuryBillCUSIP(b.CUSIP) || (strings.HasPrefix(b.ISIN, "US") && IsUSTreasuryBillCUSIP(b.ISIN[2:])) {
			instrument = policyfiles.SweepUSTBill
		}
	case len(b.ISIN) == 12:
		instrument = policyfiles.SweepISINCountryInstrument[b.ISIN[:2]]
	}
	if instrument == "" || policyfiles.SweepBillCurrency[instrument] != ccy {
		return ""
	}
	return instrument
}
