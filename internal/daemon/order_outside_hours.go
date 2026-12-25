// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/quoterow"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// previewOutsideHoursCode marks an order refused for its outside-regular-hours
// mark: sent while it would work in the night session, or put on a trailing
// stop.
const previewOutsideHoursCode = "outside_hours_not_allowed"

// outsideHoursRefusal bounds the outside-regular-hours mark on an order.
//
// Since 2026-12-06 the broker works such an order on a US stock from 21:00 to
// 20:00 New York the next day, through the exchanges' new night session;
// before, from 04:00 to 20:00. Canary does not send an order that would work
// at night. A marked US stock order is good for the
// day, so it is sent only while the stock trade day is in its pre-market,
// regular or after-hours phase and then ends at 20:00; sent at night, in the
// 20:00 pause, on a weekend or on a holiday it would start working at the next
// 21:00, and is refused. The same check runs at preview and again when the
// order is sent or modified, because a preview can outlive the phase.
//
// The mark is refused on a trailing stop in any market: the broker documents
// it for limit and stop-limit orders, says plain stops do not work outside
// regular hours, and says nothing of trailing stops.
//
// What still bounds a marked order: the order cap, its limit price, the
// explicit mark behind a preview, and the hours above. Other markets keep the
// mark as it was.
func (s *Server) outsideHoursRefusal(contract rpc.ContractParams, orderType string, outsideRTH bool, now time.Time) error {
	if !outsideRTH {
		return nil
	}
	refuse := func(message, action string) error {
		return refusePreview(errBadRequest(message), rpc.TradingBlocker{Code: previewOutsideHoursCode, Message: message, Action: action})
	}
	if isTrailOrderType(orderType) {
		return refuse("a trailing stop cannot be marked to work outside regular hours: the broker does not say what such an order does there",
			"Preview the trailing stop without the outside-hours mark.")
	}
	if !tradesUSStockDay(contract) {
		return nil
	}
	phase, known, checked := s.stockPhaseForOrder(now)
	if !checked {
		return nil
	}
	if known && (phase == marketcal.PhasePreMarket || phase == marketcal.PhaseRegular || phase == marketcal.PhasePostMarket) {
		return nil
	}
	state := "outside the calendar Canary holds, so the trading phase is not known"
	switch {
	case !known:
	case phase == marketcal.PhaseOvernight:
		state = "in the night session"
	default:
		state = "not trading"
	}
	return refuse(fmt.Sprintf("an order marked to work outside regular hours is sent only between 04:00 and 20:00 New York on a session day; US stocks are %s now, and the order would work in the night session", state),
		"Send it in the pre-market, regular or after-hours session, or without the outside-hours mark to rest until the regular open.")
}

// stockPhaseForOrder is the US stock trade-day phase the order rule judges.
// A test that replaced the broker behind previews without a phase hook keeps
// the calendar out of its way, as previewSession does; checked is false then.
func (s *Server) stockPhaseForOrder(at time.Time) (phase marketcal.Phase, known, checked bool) {
	if s != nil && s.testSeams.orderStockPhaseAt != nil {
		phase, known = s.testSeams.orderStockPhaseAt(at)
		return phase, known, true
	}
	if s != nil && s.hasOrderPreviewBrokerTestSeam() {
		return "", false, false
	}
	phase, _, known = marketcal.New().USEquityPhaseAt(at)
	return phase, known, true
}

// tradesUSStockDay reports whether a stock trades on the US stock trade day,
// night session included. listingMarket defaults unknown venues and
// currencies (EUR, GBP, CAD or CHF on SMART) to US equity, so a non-USD stock
// counts only when its venue is explicitly a US exchange.
func tradesUSStockDay(contract rpc.ContractParams) bool {
	if market, ok := quoterow.SessionMarket(contract); !ok || market != marketcal.MarketUSEquity {
		return false
	}
	if ccy := normCcy(contract.Currency); ccy != "" && ccy != "USD" {
		for _, venue := range []string{contract.PrimaryExch, contract.Exchange} {
			if m, ok := briefview.VenueMarket(venue); ok && m == marketcal.MarketUSEquity {
				return true
			}
		}
		return false
	}
	return true
}
