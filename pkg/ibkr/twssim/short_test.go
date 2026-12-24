// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"encoding/binary"
	"strconv"
	"testing"
)

const synb = 900002 // listed at 120, quoted 119.98/120.02, not held

func synbOrder(id int, action, qty, typ string) testOrder {
	return testOrder{id: id, conID: synb, symbol: "SYNB", currency: "USD", exchange: "SMART", action: action, qty: qty, typ: typ, tif: "GTC"}
}

func figures(b *Book) accountFigures {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.figuresLocked()
}

func position(t *testing.T, b *Book, conID int) Position {
	t.Helper()
	p, _ := b.Position(conID)
	return p
}

// A sale from flat opens a short at its price, a further sale averages into
// it, a buy that reduces it leaves the average alone and one that crosses
// zero starts the new side at its own price.
func TestShortPositionCarriesItsOwnAverageCost(t *testing.T) {
	s := Start(t, Options{})
	cl := readyClient(t, s)
	for i, step := range []struct {
		action, qty   string
		price         float64
		wantQty, want float64
	}{
		{"SELL", "100", 120, -100, 119.98},
		{"SELL", "100", 110, -200, (119.98 + 109.98) / 2},
		{"BUY", "50", 100, -150, (119.98 + 109.98) / 2},
		{"BUY", "250", 90, 100, 90.02},
		{"SELL", "300", 80, -200, 79.98},
	} {
		s.Book().SetPrice(synb, step.price)
		cl.send(synbOrder(i+1, step.action, step.qty, "MKT").frame())
		cl.sync()
		if p := position(t, s.Book(), synb); p.Quantity != step.wantQty || !near(p.AvgCost, step.want) {
			t.Fatalf("step %d (%s %s): position %g at %.4f, want %g at %.4f", i, step.action, step.qty, p.Quantity, p.AvgCost, step.wantQty, step.want)
		}
	}
}

// Selling short changes the account's value by the spread and the fee only;
// the shares owed then lose money as the price rises.
func TestShortPositionIsALiability(t *testing.T) {
	s := Start(t, Options{})
	b := s.Book()
	cl := readyClient(t, s)
	before := figures(b)
	cl.send(synbOrder(1, "SELL", "100", "MKT").frame())
	cl.sync()
	sold := figures(b)
	if cost := before.nlv - sold.nlv; cost < 0 || cost > 10 {
		t.Fatalf("opening a short moved net liquidation from %.2f to %.2f", before.nlv, sold.nlv)
	}
	if sold.maintMargn <= before.maintMargn || sold.gross <= before.gross {
		t.Fatalf("opening a short lowered margin %.2f to %.2f or gross %.2f to %.2f", before.maintMargn, sold.maintMargn, before.gross, sold.gross)
	}
	b.SetPrice(synb, 130)
	if lost := sold.nlv - figures(b).nlv; !near(roundTo(lost, 0.01), 1000) {
		t.Fatalf("a 10 point rise against 100 shares short cost %.2f, want 1000", lost)
	}
}

// The preview's margin after an order is what the account shows once that
// order has filled at its limit, whichever side it is on.
func TestWhatIfMarginFollowsThePositionTheOrderLeaves(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		held, qty    float64
		up           bool
	}{
		{"opens a short", "SELL", 0, 100, true},
		{"adds to a short", "SELL", -100, 100, true},
		{"covers part of a short", "BUY", -100, 40, false},
		{"covers a short", "BUY", -100, 100, false},
		{"sells part of a long", "SELL", 100, 40, false},
		{"adds to a long", "BUY", 100, 40, true},
		{"sells through a long into a larger short", "SELL", 100, 300, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := Default()
			b.SetPosition(synb, tc.held, 120)
			in, _ := b.Contract(synb)
			b.mu.Lock()
			w := b.whatIfLocked(PlaceOrder{Action: tc.action, Quantity: tc.qty, OrderType: "LMT", LimitPrice: in.Price}, in)
			b.mu.Unlock()
			if (w.maintAfter > w.maintBefore) != tc.up {
				t.Fatalf("maintenance margin %.2f to %.2f", w.maintBefore, w.maintAfter)
			}
			after := tc.held + tc.qty
			if tc.action == "SELL" {
				after = tc.held - tc.qty
			}
			b.SetPosition(synb, after, 120)
			if f := figures(b); !near(roundTo(f.maintMargn, 0.01), roundTo(w.maintAfter, 0.01)) || !near(roundTo(f.initMargin, 0.01), roundTo(w.initAfter, 0.01)) {
				t.Fatalf("the preview says %.2f/%.2f, the filled book %.2f/%.2f", w.initAfter, w.maintAfter, f.initMargin, f.maintMargn)
			}
		})
	}
}

// An order whose initial margin the account cannot carry is refused with 201
// on WhatIf and on place; one that lowers the requirement never is.
func TestServerRefusesAnOrderTheAccountCannotCarry(t *testing.T) {
	s := Start(t, Options{})
	b := s.Book()
	cl := readyClient(t, s)
	for i, side := range []string{"BUY", "SELL"} {
		for j, whatIf := range []bool{true, false} {
			o := synbOrder(1+2*i+j, side, "50000", "LMT")
			o.limit, o.whatIf = 120, whatIf
			cl.send(o.frame())
			if code, text := cl.errorCode(o.id); code != codeRejected {
				t.Fatalf("%s whatIf=%t: %d %q, want 201", side, whatIf, code, text)
			}
		}
	}
	if p := position(t, b, synb); p.Quantity != 0 {
		t.Fatalf("a refused order moved the position to %g", p.Quantity)
	}
	// Far under water: a cover still goes through, more shares do not.
	b.SetPosition(synb, -5000, 60)
	cover := synbOrder(10, "BUY", "1000", "MKT")
	cl.send(cover.frame())
	cl.sync()
	if p := position(t, b, synb); p.Quantity != -4000 {
		t.Fatalf("the cover left %g shares, want -4000", p.Quantity)
	}
	cl.send(synbOrder(11, "SELL", "100", "MKT").frame())
	if code, _ := cl.errorCode(11); code != codeRejected {
		t.Fatalf("more short stock without margin answered %d, want 201", code)
	}
}

// A name that is not shortable refuses the sale that would open a short and
// takes the one that only reduces a holding.
func TestServerRefusesAShortInANameThatCannotBeBorrowed(t *testing.T) {
	s := Start(t, Options{})
	b := s.Book()
	if err := b.SetBorrow(900001, Borrow{NotShortable: true}); err != nil {
		t.Fatal(err)
	}
	cl := readyClient(t, s)
	for id, whatIf := range map[int]bool{1: true, 2: false} {
		o := synaOrder(id, "SELL", "150", "LMT")
		o.limit, o.whatIf = 49, whatIf
		cl.send(o.frame())
		if code, text := cl.errorCode(id); code != codeRejected {
			t.Fatalf("whatIf=%t: %d %q, want 201", whatIf, code, text)
		}
	}
	cl.send(synaOrder(3, "SELL", "100", "MKT").frame())
	cl.sync()
	if got := bookOrder(t, s, 3); got.Status != "Filled" {
		t.Fatalf("the sale of held shares is %s", got.Status)
	}
}

// Too few shares to borrow: the broker holds the order with 404 rather than
// ending it, works it once shares are found, and lets it be cancelled while
// it is held.
func TestServerHoldsAShortWhileSharesAreLocated(t *testing.T) {
	s := Start(t, Options{})
	b := s.Book()
	if err := b.SetBorrow(synb, Borrow{Shares: 50}); err != nil {
		t.Fatal(err)
	}
	cl := readyClient(t, s)
	for id := 1; id <= 2; id++ {
		cl.send(synbOrder(id, "SELL", "100", "MKT").frame())
		if code, _ := cl.errorCode(id); code != codeSharesNotLocated {
			t.Fatalf("order %d answered %d, want 404", id, code)
		}
		if got := cl.statusOf(id); got != "Inactive" {
			t.Fatalf("held order %d reported %s", id, got)
		}
	}
	cl.send(cancelFrame(2))
	if got := cl.statusOf(2); got != "Cancelled" {
		t.Fatalf("cancel of a held order reported %s", got)
	}
	if err := s.LocateShares(synb, 5000); err != nil {
		t.Fatal(err)
	}
	cl.sync()
	if got := bookOrder(t, s, 1); got.Status != "Filled" {
		t.Fatalf("the held order is %s after shares were found", got.Status)
	}
	if p := position(t, b, synb); p.Quantity != -100 {
		t.Fatalf("position %g, want -100: a cancelled order came back", p.Quantity)
	}
}

// Generic tick 236 answers the shares to borrow as tick 89 and the
// difficulty as tick 46, and only for a contract that has a borrow set.
func TestServerQuotesSharesToBorrow(t *testing.T) {
	s := Start(t, Options{})
	if err := s.Book().SetBorrow(synb, Borrow{Shares: 7500}); err != nil {
		t.Fatal(err)
	}
	cl := readyClient(t, s)
	ticks := func(conID int, generic string) map[string]string {
		cl.send(textMessage(reqMktData, "11", "70", strconv.Itoa(conID), "", "STK", "", "0", "", "", "SMART", "", "USD", "", "", "0", generic, "0", "0", ""))
		cl.send(textMessage(reqCurrentTime, "1"))
		out := map[string]string{}
		for {
			body := cl.read()
			fields := fieldsOf(body[4:])
			switch int(binary.BigEndian.Uint32(body[:4])) {
			case msgCurrentTime:
				return out
			case msgTickSize, msgTickGeneric:
				out[field(fields, 2)] = field(fields, 3)
			}
		}
	}
	if got := ticks(synb, "233,236"); got["89"] != "7500" || got["46"] != "3" {
		t.Fatalf("borrow ticks %v, want 89=7500 and 46=3", got)
	}
	if got := ticks(synb, "233"); got["89"] != "" {
		t.Fatalf("tick 89 sent without generic tick 236: %v", got)
	}
	if got := ticks(900001, "236"); got["89"] != "" || got["46"] != "" {
		t.Fatalf("a contract without a borrow quoted one: %v", got)
	}
}

// The attached stop of a cancelled entry stays or goes with it, by option.
func TestServerChildOfACancelledParent(t *testing.T) {
	for option, want := range map[string]string{"": "PreSubmitted", ChildCancelled: "Cancelled"} {
		s := Start(t, Options{ChildOnParentCancel: option})
		cl := readyClient(t, s)
		entry := synbOrder(1, "SELL", "100", "LMT")
		entry.limit, entry.tif, entry.untransmit = 125, "DAY", true
		stop := synbOrder(2, "BUY", "100", "STP")
		stop.aux, stop.parent = 130, 1
		cl.send(entry.frame())
		cl.send(stop.frame())
		cl.send(cancelFrame(1))
		cl.sync()
		if got := bookOrder(t, s, 2).Status; got != want {
			t.Fatalf("option %q: the stop of a cancelled entry is %s, want %s", option, got, want)
		}
	}
}
