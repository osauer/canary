// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondfacts

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondsource"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Measure measures one row in place, or says in RiskUnmeasured why
// it cannot be.
func Measure(ctx context.Context, src *bondsource.Issuers, b *rpc.PositionBond, now time.Time) {
	unmeasured := func(reason string) { b.RiskUnmeasured = reason }
	if b.Class != rpc.BondClassBill && b.Class != rpc.BondClassBond {
		unmeasured(nonEmptyString("the line is not classified: "+b.Reason, "the line is not classified"))
		return
	}
	if src.FactorPricedConID(b.ConID) {
		unmeasured("inflation-linked: IBKR prices it on a factored principal")
		return
	}
	id := nonEmptyString(b.ISIN, b.CUSIP)
	if id == "" || src == nil {
		unmeasured("IBKR names no ISIN or CUSIP, so no source can supply its coupon")
		return
	}
	line := ibkrlib.BondContractDetails{ConID: b.ConID, DescAppend: b.Issuer, Currency: b.Currency, SecIDs: map[string]string{}}
	if b.ISIN != "" {
		line.SecIDs[ibkrlib.BondIdentifierISIN] = b.ISIN
	}
	if b.CUSIP != "" {
		line.SecIDs[ibkrlib.BondIdentifierCUSIP] = b.CUSIP
	}
	maturity, coupon := time.Time{}, 0.0
	ev, err := src.EvidenceFor(ctx, line, id, now)
	switch {
	case err == nil:
		b.EvidenceIssuer, b.IssuerClass, b.EvidenceSource = ev.Issuer, ev.Class, ev.Source
		maturity, coupon = ev.Maturity, ev.Coupon
		b.Coupon = new(coupon)
		if held, parseErr := time.Parse(time.DateOnly, b.Maturity); parseErr == nil && !held.Equal(maturity) {
			unmeasured(fmt.Sprintf("its maturity %s differs from %s's %s", b.Maturity, ev.Source, maturity.Format(time.DateOnly)))
			return
		}
		b.Maturity = maturity.Format(time.DateOnly)
	case b.Class == rpc.BondClassBill && b.Maturity != "":
		// A bill pays no coupon: its classified maturity measures it; the
		// issuer class stays unknown and it counts as non-government.
		maturity, _ = time.Parse(time.DateOnly, b.Maturity)
	default:
		unmeasured("issuer evidence: " + err.Error())
		return
	}
	if !(b.Mark > 0) {
		unmeasured("IBKR sent no mark")
		return
	}
	m, err := risk.MeasureBond(b.Mark, coupon, maturity, now, risk.BondCouponsPerYear(b.Currency))
	if err != nil {
		unmeasured("its yield cannot be solved: " + err.Error())
		return
	}
	b.YieldPct, b.ModifiedDuration = new(m.YieldPct), new(m.ModifiedDuration)
	if b.MarketValueBase == nil {
		unmeasured("its value in the base currency is unknown")
		return
	}
	value := *b.MarketValueBase
	b.DV01Base = new(value * m.ModifiedDuration * 0.0001)
	b.RateShockLossBase = new(value * m.LossFraction(risk.BondShockPoints))
}

// StateBuyRisk states a bond buy's yield, duration and the loss on a
// one-point rise at its limit price, for the preview; nil terms or a bond
// that cannot be measured leave them unset.
func StateBuyRisk(terms *rpc.OrderBondTerms, price float64, currency string, now time.Time) {
	if terms == nil || terms.Coupon == nil || strings.TrimSpace(terms.Maturity) == "" {
		return
	}
	maturity, err := time.Parse(time.DateOnly, terms.Maturity)
	if err != nil {
		return
	}
	m, err := risk.MeasureBond(price, *terms.Coupon, maturity, now, risk.BondCouponsPerYear(currency))
	if err != nil {
		return
	}
	value := terms.FaceValue * price / 100
	terms.YieldPct, terms.ModifiedDuration = new(m.YieldPct), new(m.ModifiedDuration)
	terms.RateShockLoss = new(value * m.LossFraction(risk.BondShockPoints))
}
