// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import "testing"

// testOrder is one placeOrder a bare client sends.
type testOrder struct {
	id, conID          int
	symbol, currency   string
	exchange           string
	action, qty, typ   string
	tif                string
	limit, aux         float64
	trailPct, trailAt  float64
	offset             float64
	trigger, parent    int
	oca                string
	ocaType            int
	whatIf, untransmit bool
}

func synaOrder(id int, action, qty, typ string) testOrder {
	return testOrder{id: id, conID: 900001, symbol: "SYNA", currency: "USD", exchange: "SMART", action: action, qty: qty, typ: typ, tif: "GTC"}
}

func (o testOrder) frame() []byte {
	var contract protoWriter
	contract = contract.varint(1, int64(o.conID)).str(2, o.symbol).str(3, "STK").str(8, o.exchange).str(10, o.currency)
	var order protoWriter
	order = order.varint(1, 7)
	if o.parent > 0 {
		order = order.varint(4, int64(o.parent))
	}
	order = order.str(5, o.action).str(6, o.qty).str(8, o.typ)
	if o.limit != 0 {
		order = order.double(9, o.limit)
	}
	if o.aux != 0 {
		order = order.double(10, o.aux)
	}
	order = order.str(11, o.tif).str(12, DefaultAccount)
	if o.trailAt != 0 {
		order = order.double(23, o.trailAt)
	}
	if o.trailPct != 0 {
		order = order.double(22, o.trailPct)
	}
	if o.oca != "" {
		order = order.str(27, o.oca).varint(30, int64(o.ocaType))
	}
	if o.trigger != 0 {
		order = order.varint(31, int64(o.trigger))
	}
	if o.offset != 0 {
		order = order.double(99, o.offset)
	}
	order = order.boolean(65, o.whatIf).boolean(66, !o.untransmit)
	var body protoWriter
	body = body.varint(1, int64(o.id)).bytes(2, contract).bytes(3, order)
	return protoMessage(placeOrder, body)
}

func cancelFrame(id int) []byte {
	var body protoWriter
	return protoMessage(cancelOrder, body.varint(1, int64(id)))
}

// errorCode reads frames until an error for reqID arrives and returns its
// code and text.
func (cl *client) errorCode(reqID int) (int, string) {
	cl.t.Helper()
	for {
		_, body := cl.until(msgError + protoOffset)
		fields, err := decodeProto(body)
		if err != nil {
			cl.t.Fatal(err)
		}
		id, code, text := 0, 0, ""
		for _, f := range fields {
			switch f.num {
			case 1:
				id = int(int64(f.u))
			case 3:
				code = int(f.u)
			case 4:
				text = string(f.b)
			}
		}
		if id == reqID {
			return code, text
		}
	}
}

// statusOf reads frames until an orderStatus for id arrives and returns the
// status it reports.
func (cl *client) statusOf(id int) string {
	cl.t.Helper()
	for {
		_, body := cl.until(msgOrderStatus + protoOffset)
		fields, err := decodeProto(body)
		if err != nil {
			cl.t.Fatal(err)
		}
		got, status := 0, ""
		for _, f := range fields {
			switch f.num {
			case 1:
				got = int(f.u)
			case 2:
				status = string(f.b)
			}
		}
		if got == id {
			return status
		}
	}
}

// sync sends reqCurrentTime and reads up to its answer, so every frame the
// broker sent before it has been read.
func (cl *client) sync() []int {
	cl.t.Helper()
	cl.send(textMessage(reqCurrentTime, "1"))
	seen, _ := cl.until(msgCurrentTime)
	return seen
}

func bookOrder(t *testing.T, s *Server, id int) Order {
	t.Helper()
	o, ok := s.order(id)
	if !ok {
		t.Fatalf("the broker holds no order %d", id)
	}
	return o
}

func near(a, b float64) bool { return a-b < 1e-9 && b-a < 1e-9 }

func readyClient(t *testing.T, s *Server) *client {
	t.Helper()
	cl := dialClient(t, s, 7)
	cl.until(msgManagedAccounts)
	return cl
}

// A price off the contract's grid is refused with 110 on a WhatIf and on a
// place, and nothing is kept: one cent for SYNA, the HKEX spread table for
// an SEHK line (0.05 between 20 and 100), a tenth of a penny for an LSE line
// quoted in pence and ordered in pounds.
func TestServerRefusesAPriceOffItsGrid(t *testing.T) {
	s := Start(t, Options{Book: EuropeanBook()})
	cl := readyClient(t, s)
	for i, o := range []testOrder{
		{conID: 900001, symbol: "SYNA", currency: "USD", exchange: "SMART", limit: 50.105, qty: "10"},
		{conID: 900701, symbol: "SYNH", currency: "HKD", exchange: "SEHK", limit: 82.53, qty: "100"},
		{conID: 900402, symbol: "SYNG", currency: "GBP", exchange: "SMART", limit: 2.5105, qty: "10"},
	} {
		for _, whatIf := range []bool{true, false} {
			o.id, o.action, o.typ, o.tif, o.whatIf = 10*i+1+map[bool]int{true: 0, false: 5}[whatIf], "BUY", "LMT", "DAY", whatIf
			cl.send(o.frame())
			if code, _ := cl.errorCode(o.id); code != 110 {
				t.Fatalf("%s at %g (whatIf %t): code %d, want 110", o.symbol, o.limit, whatIf, code)
			}
		}
	}
	if n := len(s.Book().Orders()); n != 0 {
		t.Fatalf("the broker kept %d refused orders", n)
	}
	on := testOrder{id: 40, conID: 900701, symbol: "SYNH", currency: "HKD", exchange: "SEHK", action: "BUY", qty: "100", typ: "LMT", tif: "DAY", limit: 82.55, whatIf: true}
	cl.send(on.frame())
	cl.until(msgOpenOrder + protoOffset)
	stop := synaOrder(41, "SELL", "10", "STP")
	stop.aux = 47.005
	cl.send(stop.frame())
	if code, _ := cl.errorCode(41); code != 110 {
		t.Fatalf("stop off its grid: code %d", code)
	}
}

// An order type or time in force IBKR does not name is refused (387 and
// 201); one IBKR names that the simulator does not work is refused too,
// under the simulator's name, rather than kept and never worked.
func TestServerRefusesAnUnknownTypeOrTimeInForce(t *testing.T) {
	s := Start(t, Options{})
	cl := readyClient(t, s)
	for _, tc := range []struct {
		typ, tif string
		code     int
	}{{"LIMIT", "DAY", 387}, {"MIDPRICE", "DAY", 387}, {"LMT", "WEEK", 201}, {"LMT", "IOC", 201}} {
		o := synaOrder(len(s.Recorder().PlaceOrders())+1, "BUY", "10", tc.typ)
		o.limit, o.tif = 49, tc.tif
		cl.send(o.frame())
		if code, text := cl.errorCode(o.id); code != tc.code {
			t.Fatalf("%s %s: code %d %q, want %d", tc.typ, tc.tif, code, text, tc.code)
		}
	}
	o := synaOrder(10, "BUY", "10", "LMT")
	o.limit, o.tif = 49, ""
	cl.send(o.frame())
	if got := cl.statusOf(10); got != "Submitted" {
		t.Fatalf("an order with no time in force (the API's DAY): %s", got)
	}
}

// An order id that has ended is never revived: a filled one is refused with
// 104, a cancelled one with 103. A working order's id modifies it in place
// and keeps its perm id.
func TestServerRefusesAnEndedOrderID(t *testing.T) {
	s := Start(t, Options{})
	cl := readyClient(t, s)
	buy := synaOrder(1, "BUY", "10", "LMT")
	buy.limit = 50.10
	cl.send(buy.frame())
	cl.until(msgCommissionReport)
	cl.send(buy.frame())
	if code, _ := cl.errorCode(1); code != 104 {
		t.Fatalf("a filled id placed again: code %d", code)
	}
	rest := synaOrder(2, "BUY", "10", "LMT")
	rest.limit = 49
	cl.send(rest.frame())
	cl.statusOf(2)
	cl.send(cancelFrame(2))
	if got := cl.statusOf(2); got != "Cancelled" {
		t.Fatalf("cancel: %s", got)
	}
	if code, _ := cl.errorCode(2); code != 202 {
		t.Fatalf("cancel: code %d", code)
	}
	cl.send(rest.frame())
	if code, _ := cl.errorCode(2); code != 103 {
		t.Fatalf("a cancelled id placed again: code %d", code)
	}
	if o := bookOrder(t, s, 2); o.Status != "Cancelled" {
		t.Fatalf("the cancelled order came back: %+v", o)
	}
	work := synaOrder(3, "BUY", "10", "LMT")
	work.limit = 49
	cl.send(work.frame())
	cl.statusOf(3)
	perm := bookOrder(t, s, 3).PermID
	work.limit, work.qty = 49.5, "20"
	cl.send(work.frame())
	cl.statusOf(3)
	if o := bookOrder(t, s, 3); o.PermID != perm || o.LimitPrice != 49.5 || o.Quantity != 20 || o.Status != "Submitted" {
		t.Fatalf("modify of a working order: %+v", o)
	}
	cl.send(cancelFrame(1))
	if code, _ := cl.errorCode(1); code != 10148 {
		t.Fatalf("cancel of a filled order: code %d", code)
	}
	cl.send(cancelFrame(99))
	if code, _ := cl.errorCode(99); code != 10147 {
		t.Fatalf("cancel of an unknown order: code %d", code)
	}
}

// The cancel faults. A placeOrder never takes one. PendingCancel holds the
// order working, fillable, until ConfirmCancel; a fill that races the
// cancel fills the remainder and the cancel is refused with 10148; a silent
// cancel ends the order and says nothing, and open-order reads stop listing
// it.
func TestServerCancelFaults(t *testing.T) {
	s := Start(t, Options{})
	cl := readyClient(t, s)
	place := func(id int) {
		t.Helper()
		o := synaOrder(id, "SELL", "10", "LMT")
		o.limit = 50.5
		cl.send(o.frame())
		if got := cl.statusOf(id); got != "Submitted" {
			t.Fatalf("order %d: %s", id, got)
		}
	}
	s.ArmFault(Fault{Kind: FaultCancelPending})
	place(1)
	cl.send(cancelFrame(1))
	if got := cl.statusOf(1); got != "PendingCancel" {
		t.Fatalf("held cancel: %s", got)
	}
	if o := bookOrder(t, s, 1); !o.Working() {
		t.Fatalf("an order pending its cancel stopped working: %+v", o)
	}
	if err := s.Fill(1, 4, 0); err != nil {
		t.Fatalf("fill while the cancel is pending: %v", err)
	}
	if got := cl.statusOf(1); got != "PendingCancel" {
		t.Fatalf("after a part fill: %s", got)
	}
	cl.send(cancelFrame(1))
	if got := cl.statusOf(1); got != "PendingCancel" {
		t.Fatalf("a second cancel while pending: %s", got)
	}
	if err := s.ConfirmCancel(1); err != nil {
		t.Fatal(err)
	}
	if got := cl.statusOf(1); got != "Cancelled" {
		t.Fatalf("confirmed: %s", got)
	}
	if o := bookOrder(t, s, 1); o.Filled != 4 || o.Status != "Cancelled" {
		t.Fatalf("after the confirm: %+v", o)
	}

	s.ArmFault(Fault{Kind: FaultCancelFill})
	place(2)
	cl.send(cancelFrame(2))
	if got := cl.statusOf(2); got != "Filled" {
		t.Fatalf("the fill that races the cancel: %s", got)
	}
	if code, _ := cl.errorCode(2); code != 10148 {
		t.Fatalf("the raced cancel: code %d", code)
	}
	if o := bookOrder(t, s, 2); o.Filled != 10 {
		t.Fatalf("raced: %+v", o)
	}

	s.ArmFault(Fault{Kind: FaultCancelSilent})
	place(3)
	cl.send(cancelFrame(3))
	cl.send(textMessage(reqOpenOrders, "1"))
	seen, _ := cl.until(msgOpenOrderEnd + protoOffset)
	for _, id := range seen {
		if id == msgOrderStatus+protoOffset || id == msgError+protoOffset {
			t.Fatalf("a silent cancel answered: frames %v", seen)
		}
	}
	if o := bookOrder(t, s, 3); o.Status != "Cancelled" {
		t.Fatalf("silent cancel: %+v", o)
	}
}

// Stops elect at their trigger and fill: a sell stop at the bid once the
// last trades at or under it, a buy stop at the ask at or over it; a stop
// limit becomes its limit; a trailing limit's limit is its stop less its
// offset. A stop never elects while its market is closed.
func TestServerElectsStops(t *testing.T) {
	s := Start(t, Options{})
	cl := readyClient(t, s)
	b := s.Book()
	sell := synaOrder(1, "SELL", "10", "STP")
	sell.aux = 49
	buy := synaOrder(2, "BUY", "10", "STP")
	buy.aux = 52
	stopLimit := synaOrder(3, "SELL", "10", "STP LMT")
	stopLimit.aux, stopLimit.limit = 48, 47.5
	trailLimit := synaOrder(4, "SELL", "10", "TRAIL LIMIT")
	trailLimit.aux, trailLimit.offset = 1, 0.5
	for _, o := range []testOrder{sell, buy, stopLimit} {
		cl.send(o.frame())
		cl.statusOf(o.id)
	}
	b.SetPrice(900001, 49.5)
	if bookOrder(t, s, 1).Status != "Submitted" {
		t.Fatal("a sell stop elected above its stop")
	}
	b.SetPrice(900001, 49)
	if o := bookOrder(t, s, 1); o.Status != "Filled" || !near(o.AvgPrice, 48.99) {
		t.Fatalf("sell stop at 49: %+v", o)
	}
	cl.send(trailLimit.frame())
	cl.statusOf(4)
	if o := bookOrder(t, s, 4); o.TrailStopPrice != 48 {
		t.Fatalf("a trail placed without a stop starts at the price less its amount: %+v", o)
	}
	b.SetPrice(900001, 52.5)
	if o := bookOrder(t, s, 2); o.Status != "Filled" || !near(o.AvgPrice, 52.51) {
		t.Fatalf("buy stop at 52: %+v", o)
	}
	if o := bookOrder(t, s, 4); o.Status != "Submitted" || o.TrailStopPrice != 51.5 {
		t.Fatalf("trail after the rise: %+v", o)
	}
	b.SetPrice(900001, 51.5)
	if o := bookOrder(t, s, 4); o.Status != "Filled" || o.LimitPrice != 51 || !near(o.AvgPrice, 51.49) {
		t.Fatalf("trailing limit at its stop: %+v", o)
	}
	s.SetSession(MarketUSEquity, false)
	b.SetPrice(900001, 47.9)
	if o := bookOrder(t, s, 3); o.Status != "Submitted" {
		t.Fatalf("a stop elected while its market is closed: %+v", o)
	}
	b.SetPrice(900001, 47.2)
	s.SetSession(MarketUSEquity, true)
	if o := bookOrder(t, s, 3); o.Status != "Submitted" || o.LimitPrice != 47.5 {
		t.Fatalf("a stop limit whose limit is above the bid at the open: %+v", o)
	}
	b.SetPrice(900001, 47.6)
	if o := bookOrder(t, s, 3); o.Status != "Filled" || !near(o.AvgPrice, 47.59) {
		t.Fatalf("the stop limit once the bid reaches its limit: %+v", o)
	}
}

// One-cancels-all on a fill, by type: 1 cancels the others, 2 reduces each
// by the shares filled (and cancels one left with nothing), and both block,
// so two members elected together never both fill; 3 reduces without block,
// so two members elected together both fill.
func TestServerOneCancelsAll(t *testing.T) {
	member := func(id int, typ string, qty string, price float64, ocaType int) testOrder {
		o := synaOrder(id, "SELL", qty, typ)
		if typ == "LMT" {
			o.limit = price
		} else {
			o.aux = price
		}
		o.oca, o.ocaType = "g", ocaType
		return o
	}
	start := func(t *testing.T, held float64, orders ...testOrder) (*Server, *client) {
		t.Helper()
		s := Start(t, Options{})
		s.Book().SetPosition(900001, held, 48)
		cl := readyClient(t, s)
		for _, o := range orders {
			cl.send(o.frame())
			cl.statusOf(o.id)
		}
		return s, cl
	}
	t.Run("cancel", func(t *testing.T) {
		s, cl := start(t, 100, member(1, "STP", "100", 47, 1), member(2, "LMT", "30", 50.5, 1))
		if err := s.Fill(2, 10, 0); err != nil {
			t.Fatal(err)
		}
		if got := cl.statusOf(1); got != "Cancelled" {
			t.Fatalf("type 1 sibling: %s", got)
		}
	})
	t.Run("reduce", func(t *testing.T) {
		s, cl := start(t, 100, member(1, "STP", "100", 47, 2), member(2, "LMT", "40", 49.99, 2))
		cl.sync()
		if o := bookOrder(t, s, 1); o.Quantity != 60 || o.Status != "Submitted" {
			t.Fatalf("type 2 sibling after a 40 fill: %+v", o)
		}
		third := member(3, "LMT", "60", 50.5, 2)
		cl.send(third.frame())
		cl.statusOf(3)
		if err := s.Fill(3, 0, 0); err != nil {
			t.Fatal(err)
		}
		cl.sync()
		if o := bookOrder(t, s, 1); o.Status != "Cancelled" || o.Remaining() != 0 {
			t.Fatalf("type 2 sibling reduced to nothing: %+v", o)
		}
		cl.send(textMessage(reqOpenOrders, "1"))
		cl.until(msgOpenOrderEnd + protoOffset)
	})
	for _, tc := range []struct {
		name    string
		ocaType int
		held    float64
	}{{"block", 2, 0}, {"non-block", 3, -100}} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := start(t, 100, member(1, "STP", "100", 47, tc.ocaType), member(2, "STP", "100", 47, tc.ocaType))
			s.Book().SetPrice(900001, 46.9)
			if p, _ := s.Book().Position(900001); p.Quantity != tc.held {
				t.Fatalf("two members elected together: position %v, want %v (%+v)", p.Quantity, tc.held, s.Book().Orders())
			}
		})
	}
}

// A link break between TWS and IBKR: 1100 at once; a fill and a cancel
// while it lasts are acted on only at the restore, after 1102, in order.
func TestServerLinkBreak(t *testing.T) {
	s := Start(t, Options{})
	cl := readyClient(t, s)
	o := synaOrder(1, "SELL", "10", "LMT")
	o.limit = 50.5
	cl.send(o.frame())
	cl.statusOf(1)
	s.BreakLink()
	if code, _ := cl.errorCode(-1); code != 1100 {
		t.Fatalf("break: code %d", code)
	}
	if err := s.Fill(1, 0, 0); err != nil {
		t.Fatal(err)
	}
	cl.send(cancelFrame(1))
	seen := cl.sync()
	for _, id := range seen {
		if id == msgOrderStatus+protoOffset || id == msgExecDetails+protoOffset {
			t.Fatalf("the broker answered while the link was down: %v", seen)
		}
	}
	if got := bookOrder(t, s, 1); got.Status != "Submitted" {
		t.Fatalf("while down: %+v", got)
	}
	if err := s.RestoreLink(LinkDataMaintained); err != nil {
		t.Fatal(err)
	}
	if code, _ := cl.errorCode(-1); code != 1102 {
		t.Fatalf("restore: code %d", code)
	}
	if got := cl.statusOf(1); got != "Filled" {
		t.Fatalf("after the restore: %s", got)
	}
	if code, _ := cl.errorCode(1); code != 10148 {
		t.Fatalf("the cancel after the fill: code %d", code)
	}
	if err := s.RestoreLink(LinkDataLost); err == nil {
		t.Fatal("restored a link that was not broken")
	}
}
