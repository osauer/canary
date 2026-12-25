// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package bondfacts

import (
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// yieldModel is the yield convention one line's facts are read on: a
// bill's simple money-market yield on its currency's day count, or a
// coupon bond's yield to maturity (risk.MeasureBond).
type yieldModel struct {
	class, currency string
	coupon          float64
	maturity        time.Time
}

func (m yieldModel) bill() bool { return m.class == rpc.BondClassBill }

func (m yieldModel) basis() string {
	if m.bill() {
		basis, _ := risk.BillYieldBasis(m.currency)
		return basis
	}
	return risk.BondYieldBasis(m.currency)
}

func (m yieldModel) basisNote() string {
	if m.bill() {
		_, count := risk.BillYieldBasis(m.currency)
		return fmt.Sprintf("simple annualised yield from price to par, actual/%d", int(count))
	}
	return fmt.Sprintf("yield to maturity compounded %d× a year, days over 365.25", risk.BondCouponsPerYear(m.currency))
}

// yield is the line's yield in percent at a price per 100 on a day.
func (m yieldModel) yield(price float64, day time.Time) (float64, error) {
	if m.bill() {
		_, count := risk.BillYieldBasis(m.currency)
		return risk.BillYieldPct(price, marketcal.DaysUntil(marketcal.UTCDay(day), m.maturity), count)
	}
	measure, err := risk.MeasureBond(price, m.coupon, m.maturity, day, risk.BondCouponsPerYear(m.currency))
	if err != nil {
		return 0, err
	}
	return measure.YieldPct, nil
}

// scenario is the value change on face for a 25 bp rise and fall and the
// value lost per 1 bp rise, at a price on a day.
func (m yieldModel) scenario(face, price float64, day time.Time) (up, down, dv01 float64) {
	if m.bill() {
		_, count := risk.BillYieldBasis(m.currency)
		days := marketcal.DaysUntil(marketcal.UTCDay(day), m.maturity)
		y, err := risk.BillYieldPct(price, days, count)
		if err != nil {
			return 0, 0, 0
		}
		return risk.BillScenario(face, y, days, count, scenarioBp), risk.BillScenario(face, y, days, count, -scenarioBp),
			-risk.BillScenario(face, y, days, count, 1)
	}
	measure, err := risk.MeasureBond(price, m.coupon, m.maturity, day, risk.BondCouponsPerYear(m.currency))
	if err != nil {
		return 0, 0, 0
	}
	value := face * price / 100
	return -value * measure.LossFraction(scenarioBp/100), -value * measure.LossFraction(-scenarioBp/100), value * measure.LossFraction(0.01)
}

// split is the clean gain since purchase in its parts.
func (m yieldModel) split(lots []risk.BondLot, price float64, day time.Time, benchNow *float64) (risk.BondPnLSplit, error) {
	if m.bill() {
		_, count := risk.BillYieldBasis(m.currency)
		return risk.SplitBillPnL(lots, price, marketcal.DaysUntil(marketcal.UTCDay(day), m.maturity), count, m.maturity, benchNow)
	}
	return risk.SplitBondPnL(lots, price, m.coupon, m.maturity, day, risk.BondCouponsPerYear(m.currency))
}
