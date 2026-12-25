// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/wording"
)

// Settlement carries a legacy estimate from journal fills. The live
// adapter never certifies Known: actual settlement dates and account-wide
// fill coverage are unverified. Unknown names currencies a fill could not be
// attributed to (key "" applies to every currency).
type Settlement struct {
	Known  bool
	Reason string
	// Since is the start of the settlement window.
	Since           time.Time
	Unknown         map[string]string
	SaleProceeds    map[string]float64
	PurchaseCosts   map[string]float64
	EquivalentSales map[string]float64
}

// SettlementWindowStart bounds the legacy T+1 estimate. It has no
// settlement-calendar or T+2 authority and never certifies settled cash.
func SettlementWindowStart(now time.Time) time.Time {
	day := marketcal.UTCDay(now).AddDate(0, 0, -1)
	for day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
		day = day.AddDate(0, 0, -1)
	}
	return day
}

// SettlementFrom sums the scope's fills since the window start per
// currency, from each order's cumulative fill events. A bond fill is valued
// at its currency's bill convention (price per 100 × face per unit, A5); a
// fill it cannot attribute to one currency (no currency, a conversion) or
// cannot value (a bond in a currency without a bill convention) makes that
// currency unknown.
func SettlementFrom(views []rpc.OrderView, eventsByKey orderbook.OrderEventRows, scope stateio.BrokerScope, since time.Time) Settlement {
	out := Settlement{Known: true, Since: since, Unknown: map[string]string{},
		SaleProceeds: map[string]float64{}, PurchaseCosts: map[string]float64{}, EquivalentSales: map[string]float64{}}
	for _, view := range views {
		if !viewInScope(view, scope) {
			continue
		}
		ccy := wording.Code(view.Currency)
		secType := strings.ToUpper(strings.TrimSpace(view.SecType))
		filled, cost := 0.0, 0.0
		for ev := range eventsByKey.Of(orderbook.OrderViewKey(view)) {
			if ev.Filled <= filled+1e-9 {
				continue
			}
			price := ev.AvgFillPrice
			cumulative := ev.Filled * price
			delta := cumulative - cost
			if price <= 0 {
				delta = 0
			}
			quantity := ev.Filled - filled
			filled, cost = ev.Filled, cumulative
			if ev.At.Before(since) {
				continue
			}
			switch {
			case secType == "CASH":
				out.Unknown[""] = "a currency conversion filled inside the settlement window; its settlement is not modelled"
				continue
			case ccy == "":
				out.Unknown[""] = "a fill inside the settlement window carries no currency"
				continue
			case price <= 0 || quantity <= 0:
				out.Unknown[ccy] = fmt.Sprintf("a fill in %s inside the settlement window has no fill price", ccy)
				continue
			}
			multiplier, ok := cashMultiplier(secType, view.Multiplier, ccy)
			if !ok && isBond(secType) {
				out.Unknown[ccy] = fmt.Sprintf("a bond fill in %s inside the settlement window has no bill convention to value it", ccy)
				continue
			}
			if !ok {
				out.Unknown[ccy] = fmt.Sprintf("a %s fill in %s inside the settlement window has no multiplier", secType, ccy)
				continue
			}
			amount := delta * multiplier
			switch strings.ToUpper(strings.TrimSpace(view.Action)) {
			case rpc.OrderActionBuy:
				out.PurchaseCosts[ccy] += amount
			case rpc.OrderActionSell:
				out.SaleProceeds[ccy] += amount
				if isBond(secType) {
					// A bill sold inside the window is a pending redemption: it
					// counts toward keep_cash so the sale is not repeated
					// while its proceeds settle.
					out.EquivalentSales[ccy] += amount
				}
			default:
				out.Unknown[ccy] = fmt.Sprintf("a fill in %s inside the settlement window has no side", ccy)
			}
		}
	}
	return out
}
