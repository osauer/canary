// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"fmt"
	"math"
	"slices"
)

// Short stock and margin. A sale larger than the holding opens a short. The
// contract's Borrow says what the broker then does: refuse it (201), hold it
// while shares are located (404), or work it. An order whose initial margin
// the account cannot carry is refused (201). Both checks leave an attached
// child alone: it works against the position its parent opens.

// codeSharesNotLocated is IBKR's message for a short whose shares are not
// immediately available: the order is held, not ended (IBKR's message codes).
const codeSharesNotLocated = 404

const (
	sharesNotLocated   = "Order held while securities are located."
	notShortable       = "Order rejected - reason:The contract is not available for short sale."
	insufficientMargin = "Order rejected - reason:YOUR ORDER IS NOT ACCEPTED. IN ORDER TO OBTAIN THE DESIRED POSITION YOUR EQUITY WITH LOAN VALUE MUST EXCEED THE INITIAL MARGIN"
)

// Borrow is what the broker can lend of a stock. A contract without one
// answers no borrow data (no tick 46 or 89, no FEE_RATE history) and shorts
// without a check.
type Borrow struct {
	// Shares is the count tick 89 reports. A short larger than it is held.
	// A fill does not draw it down.
	Shares float64
	// FeeRate is the yearly fee in percent that FEE_RATE history serves.
	FeeRate float64
	// NotShortable refuses every sale that would open or add to a short.
	NotShortable bool
}

// difficulty is generic tick 46 by IBKR's published bands: above 2.5 at least
// 1000 shares, above 1.5 shares can be located, else not available.
func (br Borrow) difficulty() int {
	switch {
	case br.NotShortable:
		return 1
	case br.Shares >= 1000:
		return 3
	default:
		return 2
	}
}

// SetBorrow sets what the broker can lend of a listed stock.
func (b *Book) SetBorrow(conID int, borrow Borrow) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if in := b.instr[conID]; in == nil || in.SecType != "STK" {
		return fmt.Errorf("twssim: contract %d is not a listed stock", conID)
	}
	if borrow.Shares < 0 || borrow.FeeRate < 0 {
		return fmt.Errorf("twssim: borrow of contract %d is negative", conID)
	}
	b.borrow[conID] = borrow
	return nil
}

func (b *Book) borrowOf(conID int) (Borrow, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	br, ok := b.borrow[conID]
	return br, ok
}

// LocateShares sets the shares to borrow of a contract and works the orders
// held for want of them that now fit.
//
// While the link is down (BreakLink) the held orders work at the restore.
func (s *Server) LocateShares(conID int, shares float64) error {
	b := s.book
	br, _ := b.borrowOf(conID)
	br.Shares = shares
	if err := b.SetBorrow(conID, br); err != nil {
		return err
	}
	work := func() { s.workLocated(conID) }
	if !s.deferWhileDown(work) {
		work()
	}
	return nil
}

func (s *Server) workLocated(conID int) {
	b := s.book
	for _, o := range b.Orders() {
		if o.locating && o.ConID == conID {
			s.transmit(o.PlaceOrder, Fault{}, false)
		}
	}
}

// signedRemaining is what an order can still add to its position: a modified
// order counts without the shares it has already filled.
func (b *Book) signedRemainingLocked(o PlaceOrder) float64 {
	qty := o.Quantity
	if prior := b.orders[o.OrderID]; prior != nil {
		qty = max(0, qty-prior.Filled)
	}
	if o.Action == "SELL" {
		return -qty
	}
	return qty
}

// checkCarry is whether the account can take the position the order leads
// to: a refusal, or that the order must wait for shares to borrow.
func (b *Book) checkCarry(o PlaceOrder, in Instrument, w whatIf) (r refusal, refused, locate bool) {
	if o.ParentID > 0 {
		return refusal{}, false, false
	}
	b.mu.Lock()
	held := 0.0
	if p := b.pos[in.ConID]; p != nil {
		held = p.Quantity
	}
	after := held + b.signedRemainingLocked(o)
	br, known := b.borrow[in.ConID]
	b.mu.Unlock()
	opensShort := in.SecType == "STK" && o.Action == "SELL" && after < 0
	if opensShort && known && br.NotShortable {
		return refusal{codeRejected, notShortable}, true, false
	}
	// A conversion between currencies is not margined here.
	if in.SecType != "CASH" && w.initAfter > w.initBefore && w.initAfter > w.equityAfter {
		return refusal{codeRejected, insufficientMargin}, true, false
	}
	toBorrow := -after + min(held, 0)
	return refusal{}, false, opensShort && known && toBorrow > br.Shares
}

// marginOf is the margin a line of this signed value needs, initial and
// maintenance alike.
func marginOf(in Instrument, value float64) float64 {
	if value < 0 && in.SecType == "STK" {
		return -value * shortMarginRate
	}
	return math.Abs(value) * marginRate
}

// moveAverage is the average cost of a line after a fill: a fill that opens
// or crosses zero starts at its own price, one that adds averages in, one
// that reduces leaves the average alone.
func moveAverage(quantity, average, signed, price float64) float64 {
	next := quantity + signed
	switch {
	case quantity == 0 || quantity*next < 0:
		return price
	case quantity*signed > 0:
		return (average*math.Abs(quantity) + price*math.Abs(signed)) / math.Abs(next)
	default:
		return average
	}
}

// endChildren cancels the working children of an ended parent and tells the
// client that placed them.
func (s *Server) endChildren(parentID int) {
	for _, child := range s.book.Orders() {
		if child.ParentID != parentID || !child.Working() {
			continue
		}
		if ended, ok := s.endOrder(child.OrderID, "Cancelled"); ok {
			s.tell(ended.ClientID, orderStatusFrame(ended, 0))
			if ss := s.sessionFor(ended.ClientID); ss != nil {
				ss.fail(ended.OrderID, codeCancelled, "Order Canceled - reason:")
			}
		}
	}
}

// feeRateBars are the borrow fee as FEE_RATE history serves it: one flat bar
// a session on the dates of the daily price bars.
func feeRateBars(bars []dailyBar, rate float64) []dailyBar {
	out := slices.Clone(bars)
	for i := range out {
		out[i].open, out[i].high, out[i].low, out[i].close = rate, rate, rate, rate
	}
	return out
}

// whatIfFor previews an order, a combination by its own model.
func (b *Book) whatIfFor(o PlaceOrder, in Instrument) whatIf {
	if o.SecType == "BAG" {
		return b.bagWhatIfLocked(o, in)
	}
	return b.whatIfLocked(o, in)
}

// setLocating marks a stored order held for shares and returns it.
func (s *Server) setLocating(id int) Order {
	b := s.book
	b.mu.Lock()
	defer b.mu.Unlock()
	o := b.orders[id]
	o.locating = true
	return *o
}

// failTo sends an error about an order to the client that placed it.
func (s *Server) failTo(clientID, id, code int, message string) {
	if ss := s.sessionFor(clientID); ss != nil {
		ss.fail(id, code, message)
	}
}
