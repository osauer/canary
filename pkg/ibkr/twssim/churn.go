// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"fmt"
	"slices"
)

// AddOutsideOrder lists a working limit order placed outside the client,
// as a hand order in TWS is (client 0): every all-client open-order read
// reports it, and it never fills by itself.
func (s *Server) AddOutsideOrder(conID int, action string, quantity, limit float64) (int, error) {
	return s.addOutside(conID, action, "LMT", quantity, limit, 0)
}

// AddOutsideStop lists a working sell stop placed outside the client, as a
// protective stop entered in TWS is.
func (s *Server) AddOutsideStop(conID int, quantity, stop float64) (int, error) {
	return s.addOutside(conID, "SELL", "STP", quantity, 0, stop)
}

// AddOutsideHoursOrder lists a working day limit order placed outside the
// client and marked to work outside regular trading hours, as a hand order in
// TWS with that box ticked is.
func (s *Server) AddOutsideHoursOrder(conID int, action string, quantity, limit float64) (int, error) {
	return s.addOutsideOrder(conID, action, "LMT", quantity, limit, 0, "DAY", true)
}

func (s *Server) addOutside(conID int, action, orderType string, quantity, limit, aux float64) (int, error) {
	return s.addOutsideOrder(conID, action, orderType, quantity, limit, aux, "GTC", false)
}

func (s *Server) addOutsideOrder(conID int, action, orderType string, quantity, limit, aux float64, tif string, outsideRTH bool) (int, error) {
	in, ok := s.book.instrument(conID)
	if !ok {
		return 0, fmt.Errorf("twssim: contract %d is not listed", conID)
	}
	s.mu.Lock()
	s.outsideID++
	id := 900000 + s.outsideID
	s.mu.Unlock()
	s.store(PlaceOrder{OrderID: id, ClientID: 0, ConID: in.ConID, Symbol: in.Symbol, SecType: in.SecType, Exchange: in.Exchange, Currency: in.Currency,
		Action: action, Quantity: quantity, OrderType: orderType, LimitPrice: limit, AuxPrice: aux, TIF: tif, OutsideRTH: outsideRTH}, "Submitted")
	return id, nil
}

// SpeakOfOrder makes the broker name an order the client did not send, or
// believes it did not: it works at the broker and is acknowledged to its client
// at once, or, with filled, has filled and only its execution is reported.
func (s *Server) SpeakOfOrder(o PlaceOrder, filled bool) {
	order := s.store(o, "Submitted")
	in := s.instrumentOf(o)
	if !filled {
		s.tell(o.ClientID, openOrderFrame(order, in, s.book.Account(), nil), orderStatusFrame(order, 0))
		return
	}
	s.book.mu.Lock()
	ex := *s.book.fillLocked(s.book.orders[o.OrderID], in, 0, in.Price, s.now())
	s.book.mu.Unlock()
	s.tell(o.ClientID, execFrame(-1, ex))
	s.pushAccount()
}

// Churn re-sends openOrder and orderStatus for every working order to every
// connected client n times, as TWS does when orders are modified or the
// market moves them: a burst of order frames for the client's reader.
func (s *Server) Churn(n int) int {
	frames := 0
	for range n {
		var out [][]byte
		for _, o := range s.book.Orders() {
			if !o.Working() {
				continue
			}
			out = append(out, openOrderFrame(o, s.instrumentOf(o.PlaceOrder), s.book.Account(), nil), orderStatusFrame(o, 0))
		}
		for _, ss := range s.subscribedAll() {
			ss.send(out...)
		}
		frames += len(out)
	}
	return frames
}

func (s *Server) subscribedAll() []*session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*session(nil), s.sessions...)
}

// BeforeNextWhatIfAnswer runs fn once, before the next WhatIf answer is
// sent: whatever it sends the client (an account update, say) arrives ahead
// of that answer on the same socket.
func (s *Server) BeforeNextWhatIfAnswer(fn func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.beforeWhatIf = fn
}

// SilenceDefinition leaves every later contract-details request that finds the
// contract without an answer, as a broker that has lost the request does: no
// row, no end marker, no error. Everything else about the contract works.
func (s *Server) SilenceDefinition(conID int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.silent == nil {
		s.silent = map[int]bool{}
	}
	s.silent[conID] = true
}

func (s *Server) silentOn(found []Instrument) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.ContainsFunc(found, func(in Instrument) bool { return s.silent[in.ConID] })
}

// AddOutsideTrail lists a working GTC sell trailing stop placed outside the
// client, as one entered in TWS is: trailing amount (in price units) below
// the highest price since it was placed, starting at stop.
func (s *Server) AddOutsideTrail(conID int, quantity, amount, stop float64) (int, error) {
	in, ok := s.book.instrument(conID)
	if !ok {
		return 0, fmt.Errorf("twssim: contract %d is not listed", conID)
	}
	s.mu.Lock()
	s.outsideID++
	id := 900000 + s.outsideID
	s.mu.Unlock()
	s.store(PlaceOrder{OrderID: id, ClientID: 0, ConID: in.ConID, Symbol: in.Symbol, SecType: in.SecType, Exchange: in.Exchange, Currency: in.Currency,
		Action: "SELL", Quantity: quantity, OrderType: "TRAIL", AuxPrice: amount, TrailStopPrice: stop, TIF: "GTC"}, "Submitted")
	return id, nil
}

// MovePrice moves a contract's last price, as SetPrice on the book does;
// either way the broker works its stops at the new price (workStops): a
// trail ratchets, and a stop the price has reached is elected and fills.
func (s *Server) MovePrice(conID int, price float64) {
	s.book.SetPrice(conID, price)
}

// TransmitHeld is a person pressing Transmit in TWS on an order the client
// sent with transmit false: the broker works it as the client's own order
// and reports it to that client (openOrder with the order reference, then
// orderStatus). Observed on a paper account at server version 203: the held
// order is in no open-order read before the transmit
// and is listed as Submitted under the client's ID after it. That the
// reports are also pushed unasked is assumed.
func (s *Server) TransmitHeld(orderID int) error {
	o, ok := s.order(orderID)
	if !ok || o.Status != "Untransmitted" {
		return fmt.Errorf("twssim: order %d is not held untransmitted", orderID)
	}
	placed := o.PlaceOrder
	placed.Transmit = true
	s.transmit(placed, Fault{}, false)
	return nil
}

// HeldOrders lists the orders held untransmitted, as TWS shows them with a
// Transmit button. No client read reports them.
func (s *Server) HeldOrders() []Order {
	var out []Order
	for _, o := range s.book.Orders() {
		if o.Status == "Untransmitted" {
			out = append(out, o)
		}
	}
	return out
}
