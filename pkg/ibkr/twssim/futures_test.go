// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"math"
	"testing"
	"time"
)

func toCent(a, b float64) bool { return math.Abs(a-b) < 0.005 }

// The listed months are the next third Fridays of the quarter months, under
// the exchange's month codes, and roll on once one has expired.
func TestMicroFuturesListTheNextQuarters(t *testing.T) {
	for _, tc := range []struct {
		now           string
		expiry, local string
	}{
		{"2026-12-24", "20270319", "MESH7"},
		{"2026-12-17", "20261218", "MESZ6"},
		{"2026-12-18", "20270319", "MESH7"}, // not on its expiry day
		{"2027-03-20", "20270618", "MESM7"},
	} {
		now, _ := time.Parse(time.DateOnly, tc.now)
		b := FuturesBook(now)
		id, ok := b.FutureConID("MES", 0)
		in, _ := b.Contract(id)
		if !ok || in.Expiry != tc.expiry || in.LocalSymbol != tc.local || in.Multiplier != 5 {
			t.Errorf("%s: front %+v, want %s %s", tc.now, in, tc.local, tc.expiry)
		}
		if last, ok := b.FutureConID("MES", listedQuarters-1); !ok || last == id {
			t.Errorf("%s: fewer than %d months", tc.now, listedQuarters)
		}
		if _, ok := b.FutureConID("MES", listedQuarters); ok {
			t.Errorf("%s: more than %d months", tc.now, listedQuarters)
		}
	}
}

// Selling futures brings in no cash: the account's value moves only with the
// price, times the multiplier, and closing settles the gain in cash.
func TestAFutureSettlesItsGainNotItsFaceValue(t *testing.T) {
	b := FuturesBook(time.Date(2026, 12, 24, 0, 0, 0, 0, time.UTC))
	id, _ := b.FutureConID("MES", 0)
	in, _ := b.Contract(id)
	figures := func() accountFigures {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.figuresLocked()
	}
	fill := func(orderID int, action string, qty, price float64) {
		b.mu.Lock()
		defer b.mu.Unlock()
		b.fillLocked(&Order{OrderID: orderID, Action: action, Quantity: qty}, in, 0, price, time.Now())
	}
	start, cash := figures(), b.Cash("USD")

	fill(1, "SELL", 3, in.Price)
	f := figures()
	if !toCent(b.Cash("USD"), cash-3*futureFee) || !toCent(f.nlv, start.nlv-3*futureFee) || !toCent(f.gross, start.gross) {
		t.Fatalf("after selling 3: cash %.2f, value %.2f, gross %.2f; want only the commission gone from %.2f, %.2f and gross %.2f", b.Cash("USD"), f.nlv, f.gross, cash, start.nlv, start.gross)
	}
	if want := start.initMargin + 3*5*in.Price*futureMarginRate; !toCent(f.initMargin, want) {
		t.Fatalf("margin %.2f, want %.2f", f.initMargin, want)
	}

	b.SetPrice(id, in.Price-100)
	if f = figures(); !toCent(f.nlv, start.nlv-3*futureFee+1500) || !toCent(b.Cash("USD"), cash-3*futureFee) {
		t.Fatalf("a 100-point fall: value %.2f, cash %.2f; want a gain of 1500 not yet in cash", f.nlv, b.Cash("USD"))
	}

	// Buying 2 back settles two thirds of the gain; the value does not move.
	fill(2, "BUY", 2, in.Price-100)
	if f = figures(); !toCent(b.Cash("USD"), cash-5*futureFee+1000) || !toCent(f.nlv, start.nlv-5*futureFee+1500) {
		t.Fatalf("after buying 2 back: cash %.2f, value %.2f", b.Cash("USD"), f.nlv)
	}
	// Buying 3 closes the last one and opens 2 long at the new price.
	fill(3, "BUY", 3, in.Price-100)
	p, _ := b.Position(id)
	if f = figures(); p.Quantity != 2 || !toCent(p.AvgCost, 5*(in.Price-100)) || !toCent(b.Cash("USD"), cash-8*futureFee+1500) || !toCent(f.nlv, start.nlv-8*futureFee+1500) {
		t.Fatalf("after crossing to long 2: %+v, cash %.2f, value %.2f", p, b.Cash("USD"), f.nlv)
	}
}

// A future trades while the stock market is shut, and rests while its own
// session is.
func TestAFutureTradesInItsOwnSession(t *testing.T) {
	b := FuturesBook(time.Now())
	id, _ := b.FutureConID("MES", 0)
	in, _ := b.Contract(id)
	s := Start(t, Options{Book: b, ClosedMarkets: []string{MarketUSEquity}})
	order := PlaceOrder{OrderID: 71, ConID: id, Symbol: "MES", SecType: "FUT", Exchange: "CME", Currency: "USD", Action: "SELL", Quantity: 1, OrderType: "LMT", LimitPrice: in.Price - 10, TIF: "DAY", Transmit: true}
	s.transmit(order, Fault{}, false)
	if o, _ := s.order(71); o.Status != "Filled" {
		t.Fatalf("with stocks shut: %s, want Filled", o.Status)
	}
	s.SetSession(MarketUSFutures, false)
	order.OrderID = 72
	s.transmit(order, Fault{}, false)
	if o, _ := s.order(72); o.Status != "PreSubmitted" {
		t.Fatalf("with futures shut: %s, want PreSubmitted", o.Status)
	}
	s.SetSession(MarketUSFutures, true)
	if o, _ := s.order(72); o.Status != "Filled" {
		t.Fatalf("once futures open: %s, want Filled", o.Status)
	}
}

// The account's margin bounds a future as it does any order.
func TestAFutureTheAccountCannotMarginIsRefused(t *testing.T) {
	b := FuturesBook(time.Now())
	id, _ := b.FutureConID("MES", 0)
	in, _ := b.Contract(id)
	s := Start(t, Options{Book: b})
	order := PlaceOrder{OrderID: 81, ConID: id, SecType: "FUT", Action: "SELL", Quantity: 60, OrderType: "LMT", LimitPrice: in.Price, TIF: "DAY", Transmit: true}
	s.transmit(order, Fault{}, false)
	if o, _ := s.order(81); o.Status != "Inactive" {
		t.Fatalf("60 contracts on a 105,000 account: %s, want refused", o.Status)
	}
	if _, held := b.Position(id); held {
		t.Fatal("the refused sale moved the position")
	}
}

// The day's end moves the open gain into cash and leaves the account's value;
// a later close settles only what is new since.
func TestTheDaysEndSettlesFuturesIntoCash(t *testing.T) {
	b := FuturesBook(time.Now())
	id, _ := b.FutureConID("MNQ", 0)
	in, _ := b.Contract(id)
	s := Start(t, Options{Book: b})
	b.SetPosition(id, -4, 2*in.Price)
	cash := b.Cash("USD")
	b.SetPrice(id, in.Price+50)
	value := func() float64 { b.mu.Lock(); defer b.mu.Unlock(); return b.figuresLocked().nlv }
	before := value()
	s.EndDay()
	if !toCent(b.Cash("USD"), cash-400) || !toCent(value(), before) {
		t.Fatalf("a 50-point rise on 4 short: cash moved %.2f, value %.2f to %.2f; want -400 and no change", b.Cash("USD")-cash, before, value())
	}
	s.EndDay()
	if !toCent(b.Cash("USD"), cash-400) {
		t.Fatalf("a second day without a move changed the cash by %.2f", b.Cash("USD")-cash+400)
	}
	b.mu.Lock()
	b.fillLocked(&Order{OrderID: 1, Action: "BUY", Quantity: 4}, in, 0, in.Price+60, time.Now())
	b.mu.Unlock()
	if want := cash - 400 - 80 - 4*futureFee; !toCent(b.Cash("USD"), want) {
		t.Fatalf("cash after the close %.2f, want %.2f", b.Cash("USD"), want)
	}
}

// An expired contract settles in cash, ends its orders and is not found; the
// next month is the front one.
func TestAnExpiredFutureIsSettledAndGone(t *testing.T) {
	b := FuturesBook(time.Now())
	id, _ := b.FutureConID("MES", 0)
	next, _ := b.FutureConID("MES", 1)
	in, _ := b.Contract(id)
	s := Start(t, Options{Book: b})
	b.SetPosition(id, -2, 5*in.Price)
	s.transmit(PlaceOrder{OrderID: 91, ConID: id, SecType: "FUT", Action: "BUY", Quantity: 1, OrderType: "LMT", LimitPrice: in.Price - 500, TIF: "GTC", Transmit: true}, Fault{}, false)
	cash := b.Cash("USD")
	if err := s.ExpireFuture(id, in.Price-10); err != nil {
		t.Fatal(err)
	}
	if _, held := b.Position(id); held || !toCent(b.Cash("USD"), cash+100) {
		t.Fatalf("held %v, cash moved %.2f; want no line and 100", held, b.Cash("USD")-cash)
	}
	if o, _ := s.order(91); o.Status != "Cancelled" {
		t.Fatalf("its working order is %s", o.Status)
	}
	if front, _ := b.FutureConID("MES", 0); front != next {
		t.Fatalf("the front month is %d, want %d", front, next)
	}
	if _, ok := checkOrder(PlaceOrder{OrderType: "LMT", LimitPrice: 6000, Quantity: 1}, *b.instr[id]); ok {
		t.Fatal("an order on the expired contract was accepted")
	}
	if s.ExpireFuture(id, 0) == nil || s.ExpireFuture(900001, 0) == nil {
		t.Fatal("expired twice, or a stock")
	}
}

func TestFuturesTradeInWholeContracts(t *testing.T) {
	b := FuturesBook(time.Now())
	id, _ := b.FutureConID("MES", 0)
	in, _ := b.Contract(id)
	for qty, want := range map[float64]bool{1: true, 0.5: false, 2.5: false} {
		if _, ok := checkOrder(PlaceOrder{OrderType: "LMT", LimitPrice: 6000, Quantity: qty}, in); ok != want {
			t.Errorf("%g contracts accepted: %v, want %v", qty, ok, want)
		}
	}
}

// Initial margin decides what may be opened, maintenance what is left over.
func TestAContractCanCarryItsOwnMargin(t *testing.T) {
	b := FuturesBook(time.Now())
	id, _ := b.FutureConID("MES", 0)
	in, _ := b.Contract(id)
	if b.SetMargin(id, Margin{Initial: 0.05, Maintenance: 0.08}) == nil || b.SetMargin(1, Margin{Initial: 1, Maintenance: 1}) == nil {
		t.Fatal("accepted maintenance above initial, or an unknown contract")
	}
	if err := b.SetMargin(id, Margin{Initial: 0.5, Maintenance: 0.2}); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	face := 5 * in.Price
	before := b.figuresLocked()
	w := b.whatIfLocked(PlaceOrder{OrderID: 1, Action: "SELL", Quantity: 2, LimitPrice: in.Price}, in)
	if !toCent(w.initAfter-w.initBefore, face) || !toCent(w.maintAfter-w.maintBefore, 0.4*face) {
		t.Fatalf("preview adds initial %.2f and maintenance %.2f, want %.2f and %.2f", w.initAfter-w.initBefore, w.maintAfter-w.maintBefore, face, 0.4*face)
	}
	b.pos[id] = &Position{ConID: id, Quantity: -2, AvgCost: face, settled: face}
	if f := b.figuresLocked(); !toCent(f.initMargin-before.initMargin, face) || !toCent(f.maintMargn-before.maintMargn, 0.4*face) {
		t.Fatalf("held: initial %.2f, maintenance %.2f", f.initMargin-before.initMargin, f.maintMargn-before.maintMargn)
	}
}

// Shorting uses up the shares to borrow and covering gives them back; a sale
// out of a holding does neither.
func TestAFillMovesTheSharesToBorrow(t *testing.T) {
	b := Default()
	if err := b.SetBorrow(900001, Borrow{Shares: 500}); err != nil {
		t.Fatal(err)
	}
	in, _ := b.Contract(900001)
	for i, step := range []struct {
		action string
		qty    float64
		left   float64
	}{{"SELL", 60, 500}, {"SELL", 140, 400}, {"BUY", 30, 430}, {"BUY", 90, 500}} { // the book starts with 100 shares
		b.mu.Lock()
		b.fillLocked(&Order{OrderID: i + 1, Action: step.action, Quantity: step.qty}, in, 0, 50, time.Now())
		b.mu.Unlock()
		if br, _ := b.borrowOf(900001); br.Shares != step.left {
			t.Fatalf("after %s %g: %g shares left to borrow, want %g", step.action, step.qty, br.Shares, step.left)
		}
	}
}
