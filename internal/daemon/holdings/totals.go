// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Totals rolls per-leg Greeks and currency exposure
// into one PositionsPortfolio block.
//
// Sign convention: Quantity carries the position sign (long calls +qty,
// short puts -qty). EffectiveDelta sums per-leg delta × qty × multiplier
// plus stock qty. DollarDelta uses the model-computation underlying
// price IBKR sent alongside the Greeks (kept in lockstep so the dollar
// figure is consistent with the delta it was computed against).
//
// Currency mixing is honest: we report DollarDeltaCurrency as the
// single contract currency only when every contributing option leg
// agrees. A truly mixed-currency option book gets "MIX" so the
// caller knows not to compare to a single FX rate.
//
// Always returns a non-nil result (the renderer relies on this), but
// individual pointer fields stay nil when their inputs were absent.
func Totals(stocks, options []rpc.PositionView, baseCcy string) *rpc.PositionsPortfolio {
	acc := newAccumulator(baseCcy)
	for _, o := range options {
		acc.addOption(o)
	}
	for _, st := range stocks {
		acc.addStock(st)
	}
	return acc.portfolio()
}

type accumulator struct {
	baseCcy string
	p       rpc.PositionsPortfolio

	effectiveDelta float64
	dollarDelta    float64
	dailyTheta     float64
	gamma          float64
	vega           float64

	dollarDeltaBase convertedSum
	dailyThetaBase  convertedSum

	haveEffectiveDelta bool
	haveDollarDelta    bool
	haveDailyTheta     bool
	haveGamma          bool
	haveVega           bool

	dollarDeltaCcy   string
	dollarDeltaMixed bool
	dailyThetaCcy    string
	dailyThetaMixed  bool
}

func newAccumulator(baseCcy string) *accumulator {
	return &accumulator{baseCcy: wording.Code(baseCcy)}
}

func (a *accumulator) addOption(o rpc.PositionView) {
	a.p.GreeksTotal++
	mult := float64(bookdelta.OptionMultiplier(o))
	if o.Delta != nil {
		a.effectiveDelta += *o.Delta * o.Quantity * mult
		a.haveEffectiveDelta = true
	}
	if localDollarDelta, ok := bookdelta.DollarDelta(o, true); ok {
		a.addDollarDelta(localDollarDelta, o)
	}
	if o.Theta != nil {
		a.addDailyTheta(*o.Theta*o.Quantity*mult, o)
	}
	if o.Gamma != nil {
		a.gamma += *o.Gamma * o.Quantity * mult
		a.haveGamma = true
	}
	if o.Vega != nil {
		a.vega += *o.Vega * o.Quantity * mult
		a.haveVega = true
	}
	if hasGreek(o) {
		a.p.GreeksCoverage++
	}
}

func (a *accumulator) addStock(st rpc.PositionView) {
	if ibkrlib.IsBillOrBond(st.SecType) {
		// A bill or bond has no equity delta: its quantity is face and its
		// mark a price per 100 of face, so quantity × mark is neither.
		return
	}
	localDollarDelta, ok := bookdelta.DollarDelta(st, false)
	if !ok {
		return
	}
	// Stock legs add raw share-equivalent exposure to effective + dollar
	// delta (delta=1 for stock by definition). bookdelta.DollarDelta rejects
	// mark=0 zombie rows so this aggregate stays stable across calls.
	a.effectiveDelta += st.Quantity
	a.haveEffectiveDelta = true
	a.addDollarDelta(localDollarDelta, st)
}

func (a *accumulator) addDollarDelta(value float64, row rpc.PositionView) {
	a.dollarDelta += value
	a.haveDollarDelta = true
	a.dollarDeltaBase.add(value, row, a.baseCcy)
	trackCurrency(&a.dollarDeltaCcy, &a.dollarDeltaMixed, row.Currency)
}

func (a *accumulator) addDailyTheta(value float64, row rpc.PositionView) {
	a.dailyTheta += value
	a.haveDailyTheta = true
	a.dailyThetaBase.add(value, row, a.baseCcy)
	trackCurrency(&a.dailyThetaCcy, &a.dailyThetaMixed, row.Currency)
}

func (a *accumulator) portfolio() *rpc.PositionsPortfolio {
	if a.haveEffectiveDelta {
		v := a.effectiveDelta
		a.p.EffectiveDelta = &v
	}
	if a.haveDollarDelta {
		v := a.dollarDelta
		a.p.DollarDelta = &v
		if a.dollarDeltaMixed {
			a.p.DollarDeltaCurrency = "MIX"
		} else {
			a.p.DollarDeltaCurrency = a.dollarDeltaCcy
		}
		if v := a.dollarDeltaBase.ptr(); v != nil {
			a.p.DollarDeltaBase = v
			a.p.DollarDeltaBaseCurrency = a.baseCcy
		}
	}
	if a.haveDailyTheta {
		v := a.dailyTheta
		a.p.DailyTheta = &v
		if a.dailyThetaMixed {
			a.p.DailyThetaCurrency = "MIX"
		} else {
			a.p.DailyThetaCurrency = a.dailyThetaCcy
		}
		if v := a.dailyThetaBase.ptr(); v != nil {
			a.p.DailyThetaBase = v
			a.p.DailyThetaBaseCurrency = a.baseCcy
		}
	}
	if a.haveGamma {
		v := a.gamma
		a.p.Gamma = &v
	}
	if a.haveVega {
		v := a.vega
		a.p.Vega = &v
	}
	return &a.p
}

func hasGreek(row rpc.PositionView) bool {
	return row.Delta != nil || row.Theta != nil || row.Gamma != nil || row.Vega != nil
}

func trackCurrency(current *string, mixed *bool, ccy string) {
	ccy = wording.Code(ccy)
	if *current == "" {
		*current = ccy
	} else if ccy != *current {
		*mixed = true
	}
}

// AddBaseContext puts the base currency, the net liquidation value and each
// underlying's exposure beside the totals.
func AddBaseContext(p *rpc.PositionsPortfolio, groups []rpc.PositionGroup, baseCcy string, netLiquidationBase *float64) {
	if p == nil {
		return
	}
	baseCcy = wording.Code(baseCcy)
	p.BaseCurrency = baseCcy
	p.NetLiquidationBase = netLiquidationBase
	p.ExposureBase, p.ExposureUnmeasured = exposuresOf(groups, baseCcy)
}
