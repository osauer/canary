// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"fmt"
	"math"
	"strings"
	"time"
)

// Currency conversions: CASH orders on IDEALPRO. A fill moves both
// currencies' cash and opens no position: TWS lists a conversion as a
// position only with its "include virtual FX positions" API setting, which is
// not modelled. IDEALPRO has its own hours and the simulator never closes it,
// so a stock market's session does not hold a conversion. A conversion is not
// margined (checkCarry says the same of every CASH order).

// The commission of a conversion: 0.2 basis points of its value, at least
// 2 USD, charged in the base currency. The rate is IBKR's lowest-volume
// tier; the charging currency is assumed.
const (
	fxCommissionBP     = 0.2
	fxCommissionMinUSD = 2.0
)

// MarketFX is the session currency conversions work in: open until
// SetSession closes it, whatever the stock markets do.
const MarketFX = "idealpro"

func isFX(in Instrument) bool { return in.SecType == "CASH" }

// fxFeeLocked is a conversion's commission in the base currency.
func (b *Book) fxFeeLocked(in Instrument, quantity, price float64) float64 {
	minimum := fxCommissionMinUSD
	if usd := b.fx["USD"]; b.base != "USD" && usd > 0 {
		minimum *= usd
	}
	value := quantity * price * b.fx[in.Currency]
	return math.Round(max(fxCommissionBP/10000*value, minimum)*100) / 100
}

// fillFXLocked fills quantity of a conversion (all that remains when it is
// zero or more than remains) at price: the pair's symbol against its
// currency, and the commission from the base currency.
func (b *Book) fillFXLocked(order *Order, in Instrument, quantity, price float64, now time.Time) *Execution {
	if quantity <= 0 || quantity > order.Remaining() {
		quantity = order.Remaining()
	}
	order.AvgPrice = (order.AvgPrice*order.Filled + price*quantity) / (order.Filled + quantity)
	order.Filled += quantity
	if order.Remaining() == 0 {
		order.Status = "Filled"
	}
	signed, side := quantity, "BOT"
	if order.Action == "SELL" {
		signed, side = -quantity, "SLD"
	}
	fee := b.fxFeeLocked(in, quantity, price)
	b.cash[in.Symbol] += signed
	b.cash[in.Currency] -= signed * price
	b.cash[b.base] -= fee
	b.execSeq++
	ex := Execution{
		ExecID: fmt.Sprintf("0000sim.%08d.01.01", b.execSeq), OrderID: order.OrderID, PermID: order.PermID, ClientID: order.ClientID,
		ConID: in.ConID, Side: side, Shares: quantity, Price: price, CumQty: order.Filled, AvgPrice: order.AvgPrice, Time: now,
		OrderRef: order.OrderRef, Fee: fee, FeeCcy: b.base, Account: b.account, Exchange: in.Exchange, Contract: in,
	}
	b.execs = append(b.execs, ex)
	return &ex
}

// fillFX fills a working conversion and reports it in the order every fill
// is reported in.
func (s *Server) fillFX(id int, quantity, price float64) {
	b := s.book
	b.mu.Lock()
	order := b.orders[id]
	if order == nil || !order.Working() || price <= 0 {
		b.mu.Unlock()
		return
	}
	in := *b.instr[order.ConID]
	order.Status = "Submitted"
	ex := b.fillFXLocked(order, in, quantity, price, s.now())
	filled := *order
	b.mu.Unlock()
	s.tell(filled.ClientID, execFrame(-1, *ex), openOrderFrame(filled, in, b.Account(), nil), orderStatusFrame(filled, ex.Price), commissionFrame(*ex))
	s.pushAccount()
}

// FillFX fills quantity of a working conversion (all that remains when zero)
// at price (the touch when zero), as the exchange would.
//
// While the link is down (BreakLink) the fill is made at the restore.
func (s *Server) FillFX(orderID int, quantity, price float64) error {
	o, ok := s.order(orderID)
	if !ok || !o.Working() || o.SecType != "CASH" {
		return fmt.Errorf("twssim: order %d is not a working conversion", orderID)
	}
	fill := func() {
		if price <= 0 {
			price, _ = s.fxTouch(o)
		}
		s.fillFX(orderID, quantity, price)
	}
	if !s.deferWhileDown(fill) {
		fill()
	}
	return nil
}

// fxTouch is the price a conversion trades at now, and whether its limit
// reaches it.
func (s *Server) fxTouch(o Order) (float64, bool) {
	in := s.instrumentOf(o.PlaceOrder)
	q, _ := s.feedFor(in, quoteOf(in))
	if o.Action == "SELL" {
		return q.bid, q.bid > 0 && (o.OrderType == "MKT" || o.LimitPrice <= q.bid)
	}
	return q.ask, q.ask > 0 && (o.OrderType == "MKT" || o.LimitPrice >= q.ask)
}

// placeFX answers a placeOrder for a CASH contract: the checks every order
// passes, the broker's WhatIf, and a conversion that fills whole at the touch
// when its limit reaches it and rests otherwise.
func (ss *session) placeFX(o PlaceOrder) {
	s, b := ss.srv, ss.srv.book
	if s.deferWhileDown(func() { ss.placeFX(o) }) {
		return
	}
	in, ok := b.instrument(o.ConID)
	switch {
	case !ok || !isFX(in) || !strings.EqualFold(o.Symbol, in.Symbol) || !strings.EqualFold(o.Currency, in.Currency) || !strings.EqualFold(o.Exchange, in.Exchange):
		ss.fail(o.OrderID, 200, noSecurityDefinition)
		return
	case o.Account != "" && o.Account != b.Account():
		ss.fail(o.OrderID, 321, "Error validating request.-'bN' : cause - The account code is invalid")
		return
	case o.OrderType != "LMT" && o.OrderType != "MKT":
		ss.fail(o.OrderID, codeUnsupportedType, "twssim: a "+o.OrderType+" conversion is not simulated")
		return
	case !(o.Quantity > 0):
		ss.fail(o.OrderID, codeRejected, "Order rejected - reason:The order size must be positive.")
		return
	}
	s.mu.Lock()
	s.nextID = max(s.nextID, o.OrderID+1)
	s.mu.Unlock()
	if r, ok := checkOrder(o, in); !ok {
		ss.fail(o.OrderID, r.code, r.message)
		return
	}
	if o.WhatIf {
		ss.whatIfFX(o, in)
		return
	}
	if r, reused := s.refuseReuse(o.OrderID); reused {
		ss.fail(o.OrderID, r.code, r.message)
		return
	}
	o.ClientID = ss.clientID
	if !o.Transmit {
		s.store(o, "Untransmitted")
		return
	}
	partial := 0.0
	if f, faulted := s.takeFault(o); faulted {
		if f.Kind != FaultPartial {
			// Every other fault ends or holds the order without a fill, for a
			// conversion as for a stock.
			s.transmit(o, f, true)
			return
		}
		partial = f.Quantity
	}
	order := s.store(o, "Submitted")
	ss.send(openOrderFrame(order, in, b.Account(), nil), orderStatusFrame(order, 0))
	price, reached := s.fxTouch(order)
	switch {
	case partial > 0:
		s.fillFX(o.OrderID, partial, price)
	case reached:
		s.fillFX(o.OrderID, 0, price)
	}
}

// whatIfFX answers a conversion's WhatIf: the margin as it stands, and the
// commission in the base currency.
func (ss *session) whatIfFX(o PlaceOrder, in Instrument) {
	s, b := ss.srv, ss.srv.book
	if s.whatIfDelay > 0 {
		time.Sleep(s.whatIfDelay)
	}
	price := o.LimitPrice
	if price <= 0 {
		price = in.Price
	}
	b.mu.Lock()
	f, fee := b.figuresLocked(), b.fxFeeLocked(in, o.Quantity, price)
	b.mu.Unlock()
	w := whatIf{
		initBefore: f.initMargin, maintBefore: f.maintMargn, equityBefore: f.nlv,
		initAfter: f.initMargin, maintAfter: f.maintMargn, equityAfter: f.nlv - fee,
		commission: fee, commissionCcy: b.base, marginCcy: b.base,
	}
	if fault, ok := s.takeFault(o); ok {
		if fault.Kind == FaultWhatIfReject {
			ss.fail(o.OrderID, codeOr(fault.Code, codeRejected), nonEmpty(fault.Message, insufficientMargin))
			return
		}
		w.noFee = true
	}
	order := Order{PlaceOrder: o, Status: "PreSubmitted"}
	order.ClientID = ss.clientID
	ss.send(openOrderFrame(order, in, b.Account(), &w))
}

// FXPair finds the listed IDEALPRO pair of a symbol and a currency.
func (b *Book) FXPair(symbol, currency string) (int, bool) {
	found := b.lookup(0, symbol, "CASH", currency)
	if len(found) != 1 {
		return 0, false
	}
	return found[0].ConID, true
}
