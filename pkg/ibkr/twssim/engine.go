// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"fmt"
	"maps"
	"math"
	"slices"
)

// The broker's order checks, its cancel answers, its stops and one-cancels-
// all groups, and a break of the link between TWS and IBKR. Each answer's
// provenance is listed in doc.go; every error code and text here is
// assumed (the API sources define none of them), except 110 at a WhatIf,
// which paper TWS answered.

// ibkrOrderTypes are the order types IBKR's API names (OrderType.java).
var ibkrOrderTypes = []string{
	"MKT", "LMT", "STP", "STP LMT", "REL", "TRAIL", "BOX TOP", "FIX PEGGED", "LIT", "LMT + MKT", "LOC", "MIDPRICE", "MIT",
	"MKT PRT", "MOC", "MTL", "PASSV REL", "PEG BENCH", "PEG BEST", "PEG MID", "PEG MKT", "PEG PRIM", "PEG STK", "REL + LMT",
	"REL + MKT", "SNAP MID", "SNAP MKT", "SNAP PRIM", "STP PRT", "TRAIL LIMIT", "TRAIL LIT", "TRAIL LMT + MKT", "TRAIL MIT",
	"TRAIL REL + MKT", "VOL", "VWAP", "QUOTE", "PPV", "PDV", "PMV", "PSV",
}

// modelledOrderTypes are the order types the simulator works.
var modelledOrderTypes = []string{"MKT", "LMT", "STP", "STP LMT", "TRAIL", "TRAIL LIMIT"}

// ibkrTIFs are the times in force IBKR's API names (Types.TimeInForce);
// an empty one is the API's default, DAY.
var ibkrTIFs = []string{"DAY", "GTC", "OPG", "IOC", "GTD", "GTT", "AUC", "FOK", "GTX", "DTC", "Minutes"}

// modelledTIFs are the times in force the simulator works: a DAY order
// ends at EndDay, a GTC order stays.
var modelledTIFs = []string{"", "DAY", "GTC"}

// Broker answers to an order the checks refuse and to cancels (assumed
// codes and texts; the API sources define none).
const (
	codeDuplicateOrderID  = 103
	codeModifyFilled      = 104
	codePriceIncrement    = 110
	codeRejected          = 201
	codeCancelled         = 202
	codeUnsupportedType   = 387
	codeCancelNotFound    = 10147
	codeCancelNotPossible = 10148
)

// refusal is why the broker refuses an order before it works it: a code
// and IBKR's text, or ok.
type refusal struct {
	code    int
	message string
}

// checkOrder is the broker's validation of an order before it works it or
// previews it: a known, modelled order type and time in force, and every
// price the order type uses on the contract's price grid. The grid is the
// one contract details name (minTick and the market rule); paper TWS
// refused a 0.053 limit on a 0.01 option with 110 at WhatIf (observed,
// order-staging.md).
func checkOrder(o PlaceOrder, in Instrument) (refusal, bool) {
	switch {
	case isFuture(in) && in.Defunct:
		return refusal{200, noSecurityDefinition}, false
	case isFuture(in) && o.Quantity != math.Trunc(o.Quantity):
		return refusal{codeRejected, "Order rejected - reason:The order size must be a whole number of contracts."}, false
	case !slices.Contains(ibkrOrderTypes, o.OrderType):
		return refusal{codeUnsupportedType, "Unsupported order type for this exchange and security type."}, false
	case !slices.Contains(modelledOrderTypes, o.OrderType):
		return refusal{codeUnsupportedType, "twssim: order type " + o.OrderType + " is not simulated"}, false
	case !slices.Contains(ibkrTIFs, o.TIF) && o.TIF != "":
		return refusal{codeRejected, "Order rejected - reason:Invalid time in force " + o.TIF}, false
	case !slices.Contains(modelledTIFs, o.TIF):
		return refusal{codeRejected, "twssim: time in force " + o.TIF + " is not simulated"}, false
	}
	for _, price := range orderPrices(o) {
		if !onGrid(price, priceTick(in, price)) {
			return refusal{codePriceIncrement, "The price does not conform to the minimum price variation for this contract."}, false
		}
	}
	return refusal{}, true
}

// orderPrices are the prices an order type uses: the limit of a limit, the
// stop of a stop, both of a stop limit, the stop a trail starts at when the
// client names one. A trailing amount and a TRAIL LIMIT's offset are not
// checked (assumed).
func orderPrices(o PlaceOrder) []float64 {
	var out []float64
	switch o.OrderType {
	case "LMT":
		out = append(out, o.LimitPrice)
	case "STP":
		out = append(out, o.AuxPrice)
	case "STP LMT":
		out = append(out, o.LimitPrice, o.AuxPrice)
	case "TRAIL", "TRAIL LIMIT":
		if o.TrailStopPrice != 0 {
			out = append(out, o.TrailStopPrice)
		}
	}
	return out
}

// priceTick is the price increment at price: the market rule's band for a
// Hong Kong line, else the contract's minimum tick in the order's currency
// (a line quoted in pence, price magnifier 100, is ordered in pounds).
func priceTick(in Instrument, price float64) float64 {
	if in.MarketRule == MarketRuleHK {
		tick := 0.0
		for _, band := range hkSpreadTable {
			if math.Abs(price) >= band[0] {
				tick = band[1]
			}
		}
		return tick
	}
	return in.MinTick / float64(max(in.PriceMagnifier, 1))
}

// onGrid reports whether price is a whole number of ticks.
func onGrid(price, tick float64) bool {
	if tick <= 0 {
		return true
	}
	r := price / tick
	return math.Abs(r-math.Round(r)) < 1e-6
}

// hkSpreadTable is HKEX's spread table: each band's low edge and increment.
// reqMarketRule serves it and checkOrder enforces it.
var hkSpreadTable = [][2]float64{{0, 0.001}, {0.25, 0.005}, {0.5, 0.01}, {10, 0.02}, {20, 0.05}, {100, 0.1}, {200, 0.2}, {500, 0.5}, {1000, 1}, {2000, 2}, {5000, 5}}

// refuseReuse is the broker's answer to a placeOrder whose order id names an
// order that has ended: 104 for a filled one, 103 for one cancelled or
// rejected (assumed). A working order's id modifies it; an untransmitted
// one's is the client's to transmit.
func (s *Server) refuseReuse(id int) (refusal, bool) {
	prior, ok := s.order(id)
	switch {
	case !ok, prior.open():
		return refusal{}, false
	case prior.Status == "Filled":
		return refusal{codeModifyFilled, "Can't modify a filled order."}, true
	default:
		return refusal{codeDuplicateOrderID, "Duplicate order id"}, true
	}
}

// Cancel fault kinds: what the broker does with the next cancelOrder. A
// placeOrder never takes one.
const (
	// FaultCancelPending answers the cancel with status PendingCancel and
	// holds it there: the order still works and can fill until
	// ConfirmCancel ends it.
	FaultCancelPending = "cancel-pending"
	// FaultCancelFill fills the order's remainder at the touch as the
	// cancel arrives, then refuses the cancel (10148, state Filled): the
	// fill that races a cancel.
	FaultCancelFill = "cancel-fill"
	// FaultCancelSilent ends the order Cancelled at the broker and says
	// nothing: no status, no error. Open-order reads stop listing it.
	FaultCancelSilent = "cancel-silent"
)

func cancelFault(kind string) bool {
	return kind == FaultCancelPending || kind == FaultCancelFill || kind == FaultCancelSilent
}

func (s *Server) takeCancelFault() (Fault, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, f := range s.faults {
		if cancelFault(f.Kind) {
			s.faults = slices.Delete(s.faults, i, i+1)
			return f, true
		}
	}
	return Fault{}, false
}

func (ss *session) cancel(orderID int) {
	s := ss.srv
	o, ok := s.order(orderID)
	switch {
	case !ok:
		ss.fail(orderID, codeCancelNotFound, fmt.Sprintf("OrderId %d that needs to be cancelled is not found.", orderID))
		return
	case o.Status == "PendingCancel":
		// Asked again while held: the broker repeats where it stands.
		ss.send(orderStatusFrame(o, 0))
		return
	case !o.open():
		ss.fail(orderID, codeCancelNotPossible, fmt.Sprintf("OrderId %d that needs to be cancelled cannot be cancelled, state: %s.", orderID, o.Status))
		return
	}
	if f, faulted := s.takeCancelFault(); faulted && o.Working() {
		switch f.Kind {
		case FaultCancelPending:
			s.setStatus(orderID, "PendingCancel")
			now, _ := s.order(orderID)
			s.tell(now.ClientID, orderStatusFrame(now, 0))
			return
		case FaultCancelFill:
			s.fill(orderID, 0, 0)
			if now, _ := s.order(orderID); now.Status == "Filled" {
				ss.fail(orderID, codeCancelNotPossible, fmt.Sprintf("OrderId %d that needs to be cancelled cannot be cancelled, state: Filled.", orderID))
				return
			}
		case FaultCancelSilent:
			s.endOrder(orderID, "Cancelled")
			return
		}
	}
	ended, ok := s.endOrder(orderID, "Cancelled")
	if !ok {
		return
	}
	ss.send(orderStatusFrame(ended, 0))
	ss.fail(orderID, codeCancelled, "Order Canceled - reason:")
	if s.childOnCancel == ChildCancelled {
		s.endChildren(orderID)
	}
}

// ConfirmCancel ends an order held in PendingCancel (FaultCancelPending):
// the exchange confirms the cancel, and the client that placed it hears
// Cancelled and 202.
func (s *Server) ConfirmCancel(orderID int) error {
	if s.deferWhileDown(func() { _ = s.ConfirmCancel(orderID) }) {
		return nil
	}
	o, ok := s.order(orderID)
	if !ok || o.Status != "PendingCancel" {
		return fmt.Errorf("twssim: order %d is not pending a cancel", orderID)
	}
	ended, _ := s.endOrder(orderID, "Cancelled")
	if ss := s.sessionFor(ended.ClientID); ss != nil {
		ss.send(orderStatusFrame(ended, 0))
		ss.fail(orderID, codeCancelled, "Order Canceled - reason:")
	}
	if s.childOnCancel == ChildCancelled {
		s.endChildren(orderID)
	}
	return nil
}

// Stops. A stop elects when the market reaches its stop: a sell at or
// under it, a buy at or over it, read by its trigger method (last for the
// default, 2, 3 and 7; the bid for a sell and the ask for a buy for 1 and
// 4; the midpoint for 8), and only while its market's session is open
// unless it may work outside regular hours (assumed). STP and TRAIL then
// fill whole at the touch; STP LMT and TRAIL LIMIT become a limit at their
// limit (a TRAIL LIMIT's is the stop less, for a buy plus, its offset) and
// fill once the market reaches the limit. A trail's stop follows the last price: a sell's
// rises to the price less its amount (or percent) and never falls, a buy's
// falls to the price plus it and never rises; one placed without a stop
// starts there. The broker reports a moved stop as trailStopPrice in the
// next openOrder a client reads and pushes no frame when only the stop
// moves (assumed: IBKR documents neither way).

func stopType(t string) bool {
	return t == "STP" || t == "STP LMT" || t == "TRAIL" || t == "TRAIL LIMIT"
}

func trailType(t string) bool { return t == "TRAIL" || t == "TRAIL LIMIT" }

// limitOnElection reports an order type that becomes a limit when elected.
func limitOnElection(t string) bool { return t == "STP LMT" || t == "TRAIL LIMIT" }

func triggerPrice(o *Order, q quote, last float64) float64 {
	switch o.TriggerMethod {
	case 1, 4:
		if o.Action == "SELL" {
			return q.bid
		}
		return q.ask
	case 8:
		if q.bid > 0 && q.ask > 0 {
			return (q.bid + q.ask) / 2
		}
		return 0
	default:
		return last
	}
}

// workStops ratchets every working trail and elects every working stop the
// market has reached. Every price change reaches it: Book.SetPrice and
// SetQuote, MovePrice, SetTouch and SetSpread, an order's acknowledgement,
// a parent's fill that releases its child and a session's open.
func (s *Server) workStops() {
	if s.deferWhileDown(s.workStops) {
		return
	}
	s.mu.Lock()
	closed := maps.Clone(s.closed)
	s.mu.Unlock()
	b := s.book
	var due, resting []int
	b.mu.Lock()
	for id, o := range b.orders {
		if o.Status == "Submitted" && o.elected && limitOnElection(o.OrderType) {
			resting = append(resting, id) // an elected limit fills once the market reaches it
			continue
		}
		if o.Status != "Submitted" || o.elected || !stopType(o.OrderType) || o.SecType == "BAG" {
			continue
		}
		in := b.instr[o.ConID]
		if in == nil || in.Price <= 0 || closed[marketOf(*in)] && !o.OutsideRTH {
			continue
		}
		last := in.Price
		stop := o.AuxPrice
		if trailType(o.OrderType) {
			offset := o.AuxPrice
			if o.TrailingPercent > 0 {
				offset = last * o.TrailingPercent / 100
			}
			if o.Action == "SELL" {
				if at := last - offset; o.TrailStopPrice == 0 || at > o.TrailStopPrice {
					o.TrailStopPrice = at
				}
			} else if at := last + offset; o.TrailStopPrice == 0 || at < o.TrailStopPrice {
				o.TrailStopPrice = at
			}
			stop = o.TrailStopPrice
		}
		q, _ := s.feedFor(*in, quoteOf(*in))
		p := triggerPrice(o, q, last)
		if p <= 0 || o.Action == "SELL" && p > stop+1e-9 || o.Action == "BUY" && p < stop-1e-9 {
			continue
		}
		o.elected, o.routed = true, true
		if o.OrderType == "TRAIL LIMIT" {
			limit := stop - o.LmtPriceOffset
			if o.Action == "BUY" {
				limit = stop + o.LmtPriceOffset
			}
			o.LimitPrice = roundTo(limit, priceTick(*in, limit))
		}
		due = append(due, id)
	}
	b.mu.Unlock()
	slices.Sort(resting)
	for _, id := range resting {
		s.fillIfMarketable(id)
	}
	slices.Sort(due)
	for _, id := range due {
		o, ok := s.order(id)
		if !ok || o.Status != "Submitted" || o.Remaining() <= 0 {
			continue // a one-cancels-all sibling's fill took it first
		}
		in := s.instrumentOf(o.PlaceOrder)
		if limitOnElection(o.OrderType) {
			s.tell(o.ClientID, openOrderFrame(o, in, b.Account(), nil), orderStatusFrame(o, 0))
			s.fillIfMarketable(id)
		} else {
			q, _ := s.feedFor(in, quoteOf(in))
			price := q.bid
			if o.Action == "BUY" {
				price = q.ask
			}
			s.fill(id, 0, price)
		}
		b.mu.Lock()
		if live := b.orders[id]; live != nil {
			live.routed = false
		}
		b.mu.Unlock()
	}
}

// One-cancels-all. A fill of a member of a group (Order.ocaGroup with its
// ocaType) acts on the group's other working members as IBKR names the
// types: 1 cancels them, 2 and 3 reduce each by the shares filled and
// cancel one left with nothing. "With block" (1 and 2) routes one member at
// a time, so a member elected in the same pass as the filled one is reduced
// or cancelled before it can fill; "non-block" (3) does not, so such a
// member fills its whole size and the group can sell more than one member's
// worth. A reduced member's new size is reported by openOrder and
// orderStatus, a cancelled one by orderStatus Cancelled, to the client that
// placed it (assumed: no 202 is sent). A group with type 0 is left alone.
func (b *Book) ocaAfterFillLocked(filled *Order, shares float64) []Order {
	if filled.OcaGroup == "" || shares <= 0 || filled.OcaType < 1 || filled.OcaType > 3 {
		return nil
	}
	var changed []Order
	for _, other := range b.orders {
		if other == filled || other.OcaGroup != filled.OcaGroup || !other.Working() {
			continue
		}
		if filled.OcaType == 3 && other.routed {
			continue // non-block: already routed, it fills unreduced
		}
		switch filled.OcaType {
		case 1:
			other.Status = "Cancelled"
		default:
			other.Quantity = max(other.Filled, other.Quantity-shares)
			if other.Remaining() <= 0 {
				other.Status = "Cancelled"
			}
		}
		changed = append(changed, *other)
	}
	slices.SortFunc(changed, func(x, y Order) int { return x.OrderID - y.OrderID })
	return changed
}

func (s *Server) reportOCA(changed []Order) {
	for _, o := range changed {
		in := s.instrumentOf(o.PlaceOrder)
		if o.Status == "Cancelled" {
			s.tell(o.ClientID, orderStatusFrame(o, 0))
			continue
		}
		s.tell(o.ClientID, openOrderFrame(o, in, s.book.Account(), nil), orderStatusFrame(o, 0))
	}
}

// The link between TWS and IBKR. BreakLink tells every client 1100; while
// the link is down the broker acts on nothing: placeOrder, cancelOrder,
// fills, elections, a confirmed cancel and the day's end wait, unanswered,
// and are acted on in order at the restore, after the client hears 1101
// (data lost) or 1102 (data maintained). Open-order and execution reads
// answer meanwhile from what TWS already knew (assumed: IBKR documents the
// codes, not what TWS does with orders while the link is down).

// Link restores BreakLink's break ends with.
const (
	// LinkDataLost restores the link with 1101: market data subscriptions
	// are lost and the client must request them again.
	LinkDataLost = "lost"
	// LinkDataMaintained restores it with 1102.
	LinkDataMaintained = "maintained"
)

// BreakLink breaks the link between TWS and IBKR: every client hears
// 1100, and the broker acts on nothing until RestoreLink.
func (s *Server) BreakLink() {
	s.mu.Lock()
	s.linkDown = true
	sessions := slices.Clone(s.sessions)
	s.mu.Unlock()
	for _, ss := range sessions {
		ss.fail(-1, 1100, "Connectivity between IB and Trader Workstation has been lost.")
	}
}

// RestoreLink restores the link with 1101 (LinkDataLost) or 1102
// (LinkDataMaintained) and then acts, in order, on everything that waited.
func (s *Server) RestoreLink(how string) error {
	code, text := 1102, "Connectivity between IB and Trader Workstation has been restored - data maintained."
	switch how {
	case LinkDataMaintained:
	case LinkDataLost:
		code, text = 1101, "Connectivity between IB and Trader Workstation has been restored - data lost."
	default:
		return fmt.Errorf("twssim: restore the link with %q or %q", LinkDataLost, LinkDataMaintained)
	}
	s.mu.Lock()
	if !s.linkDown {
		s.mu.Unlock()
		return fmt.Errorf("twssim: the link is not broken")
	}
	s.linkDown = false
	waited := s.waiting
	s.waiting = nil
	sessions := slices.Clone(s.sessions)
	s.mu.Unlock()
	for _, ss := range sessions {
		ss.fail(-1, code, text)
	}
	for _, fn := range waited {
		fn()
	}
	s.pushAccount()
	return nil
}

// LinkDown reports whether the link is broken.
func (s *Server) LinkDown() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.linkDown
}

// deferWhileDown keeps fn for the restore while the link is down and
// reports whether it did.
func (s *Server) deferWhileDown(fn func()) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.linkDown {
		return false
	}
	s.waiting = append(s.waiting, fn)
	return true
}
