// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package holdings

import (
	"maps"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/rpc"
)

// AllocationTables builds two allocation tables from one book, both in
// signed market value over net liquidation: where the money sits, so the
// tabs sum to roughly the whole account with cash. Sectors are GICS, with
// index funds spread over published weights. A holding the broker no longer
// quotes, or one flagged zero-mark and zero-value pending the broker's
// verdict, holds no value and is counted out rather than drawn as a zero row.
func AllocationTables(a *rpc.AccountResult, p *rpc.PositionsResult, classes map[string]Classification) *rpc.PortfolioSnapshotResult {
	r := &rpc.PortfolioSnapshotResult{
		AsOf: time.Now(), AccountAsOf: a.AsOf, PositionsAsOf: p.AsOf, Authority: p.Authority, BaseCurrency: a.BaseCurrency,
		AssetClassMeasure: rpc.AllocationMeasureMarketValue,
		SectorMeasure:     rpc.AllocationMeasureMarketValue,
		SectorBasis:       "GICS sector · signed market value / NLV; options at premium value under their underlying's sector; index funds spread over published sector weights. S&P 500 names take Wikipedia's GICS sector, other stocks map from the broker's industry.",
		CoverageStatus:    "complete",
	}
	valid := func(v float64) bool { return !math.IsNaN(v) && !math.IsInf(v, 0) }
	if a.Authority.Fields != nil && a.Authority.Fields.NetLiquidation && valid(a.NetLiquidation) && a.NetLiquidation > 0 {
		v := a.NetLiquidation
		r.NetLiquidation = &v
	}
	assetRows := map[string]*rpc.PortfolioAllocation{}
	sectorRows := map[string]*rpc.PortfolioAllocation{}
	add := func(rows map[string]*rpc.PortfolioAllocation, name string, v *float64) {
		x := rows[name]
		if x == nil {
			x = &rpc.PortfolioAllocation{Name: name}
			rows[name] = x
		}
		if v == nil || !valid(*v) {
			x.Missing++
			r.CoverageStatus = "partial"
			return
		}
		x.Observed++
		if x.ValueBase == nil {
			z := 0.0
			x.ValueBase = &z
		}
		*x.ValueBase += *v
	}
	var cash *float64
	if a.Authority.Fields != nil && a.Authority.Fields.TotalCash && valid(a.TotalCash) {
		v := a.TotalCash
		cash = &v
	}
	add(assetRows, "Cash", cash)
	lookThrough := map[string]rpc.PortfolioLookThrough{}
	cost := 0.0
	visit := func(row rpc.PositionView, isOption bool) {
		if !isOption && row.QuoteExpectation == rpc.QuoteExpectationNone {
			r.DefunctExcluded++
			return
		}
		if !isOption && HasWarning(row.WarningDetails, "zero_value_stock_position") {
			r.UnquotedExcluded++
			return
		}
		cls := classes[strings.ToUpper(row.Symbol)]
		class := "Other"
		switch {
		case isOption:
			class = "Options"
		case strings.EqualFold(row.SecType, "STK"), strings.EqualFold(row.SecType, "STOCK"):
			class = "Stocks"
			if cls.Fund {
				class = "Funds"
			}
		}
		stale := row.Stale && rpc.ExpectsMarketData(row)
		value := row.MarketValueBase
		if stale {
			value = nil
		}
		add(assetRows, class, value)

		rate, rateOK := bookdelta.BaseRate(row, a.BaseCurrency)
		switch {
		case cls.LookThrough != nil:
			lookThrough[strings.ToUpper(row.Symbol)] = rpc.PortfolioLookThrough{Symbol: strings.ToUpper(row.Symbol), AsOf: cls.LookThrough.AsOf, Source: cls.LookThrough.Source}
			for sector, weight := range cls.LookThrough.Weights {
				var part *float64
				if value != nil {
					v := *value * weight / 100
					part = &v
				}
				add(sectorRows, sector, part)
			}
		case cls.Fund:
			add(sectorRows, sectorFunds, value)
		case cls.Sector != "":
			add(sectorRows, cls.Sector, value)
		default:
			add(sectorRows, sectorUnclassified, value)
			r.CoverageStatus = "partial"
		}

		// IBKR average option cost already includes its contract multiplier.
		if class == "Other" || !rateOK || !valid(rate) || !valid(row.AvgCost) || row.AvgCost <= 0 || !valid(row.Quantity) {
			r.CostBasisMissing++
			return
		}
		v := row.Quantity * row.AvgCost * rate
		if !valid(v) {
			r.CostBasisMissing++
			return
		}
		cost += v
		r.CostBasisObserved++
	}
	for _, row := range p.Stocks {
		visit(row, false)
	}
	for _, row := range p.Options {
		visit(row, true)
	}
	finish := func(rows map[string]*rpc.PortfolioAllocation) []rpc.PortfolioAllocation {
		out := []rpc.PortfolioAllocation{}
		for _, x := range rows {
			if x.Missing == 0 && x.ValueBase != nil && r.NetLiquidation != nil {
				v := *x.ValueBase / *r.NetLiquidation * 100
				x.PercentNLV = &v
			}
			out = append(out, *x)
		}
		sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
		return out
	}
	r.AssetClasses = finish(assetRows)
	r.Sectors = finish(sectorRows)
	for _, symbol := range slices.Sorted(maps.Keys(lookThrough)) {
		r.LookThrough = append(r.LookThrough, lookThrough[symbol])
	}
	if r.NetLiquidation == nil || r.CostBasisMissing > 0 {
		r.CoverageStatus = "partial"
	}
	if r.CostBasisMissing == 0 && valid(cost) {
		r.CostBasisBase = &cost
	}
	if !spx.SectorsAsOf().IsZero() {
		r.SectorBasis += " S&P sectors as of " + spx.SectorsAsOf().Format("2006-01-02") + "."
	}
	return r
}
