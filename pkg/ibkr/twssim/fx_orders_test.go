// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"testing"
)

type fxOrder struct {
	id             int
	conID          int
	exchange       string
	action, qty    string
	typ            string
	limit          float64
	whatIf, staged bool
}

func (o fxOrder) frame() []byte {
	var contract, order, body protoWriter
	contract = contract.varint(1, int64(o.conID)).str(2, "EUR").str(3, "CASH").str(8, o.exchange).str(10, "USD")
	order = order.varint(1, 7).str(5, o.action).str(6, o.qty).str(8, o.typ).double(9, o.limit).str(11, "DAY").str(12, DefaultAccount).boolean(65, o.whatIf).boolean(66, !o.staged)
	return protoMessage(placeOrder, body.varint(1, int64(o.id)).bytes(2, contract).bytes(3, order))
}

// A conversion moves both currencies' cash and the base currency's
// commission, opens no position, and rests while its limit is out of reach.
func TestServerConvertsCurrency(t *testing.T) {
	b := EuropeanBook()
	pair := b.lookup(0, "EUR", "CASH", "USD")[0]
	s := Start(t, Options{Book: b, ClosedMarkets: []string{MarketUSEquity, MarketDEXetra}})
	cl := readyClient(t, s)
	q := quoteOf(pair)
	eur, usd := b.Cash("EUR"), b.Cash("USD")
	order := func(id int, action, typ string, limit float64) fxOrder {
		return fxOrder{id: id, conID: pair.ConID, exchange: "IDEALPRO", action: action, qty: "10000", typ: typ, limit: limit}
	}

	preview := order(1, "SELL", "LMT", q.bid)
	preview.whatIf = true
	cl.send(preview.frame())
	_, body := cl.until(msgOpenOrder + protoOffset)
	fields, err := decodeProto(body)
	if err != nil {
		t.Fatal(err)
	}
	fee, ccy, margin := 0.0, "", 1.0
	for _, f := range fields {
		if f.num != 4 {
			continue
		}
		state, _ := decodeProto(f.b)
		for _, s := range state {
			switch s.num {
			case 5:
				margin = s.double()
			case 11:
				fee = s.double()
			case 14:
				ccy = string(s.b)
			}
		}
	}
	if fee != 2 || ccy != "USD" || margin != 0 || len(b.Orders()) != 0 {
		t.Fatalf("WhatIf commission %v %s, margin change %v, %d orders", fee, ccy, margin, len(b.Orders()))
	}

	// Sold at the bid, with both stock markets closed.
	cl.send(order(2, "SELL", "LMT", q.bid).frame())
	cl.until(msgCommissionReport)
	if !near(b.Cash("EUR"), eur-10000) || !near(b.Cash("USD"), usd+10000*q.bid-2) {
		t.Fatalf("EUR %v from %v, USD %v from %v at %v", b.Cash("EUR"), eur, b.Cash("USD"), usd, q.bid)
	}
	if _, held := b.Position(pair.ConID); held {
		t.Fatal("a conversion opened a position")
	}
	if ex := b.Executions(); len(ex) != 1 || ex[0].Exchange != "IDEALPRO" || ex[0].Side != "SLD" || ex[0].Price != q.bid || ex[0].FeeCcy != "USD" {
		t.Fatalf("executions %+v", ex)
	}

	// Bought below the ask, it rests until filled.
	eur, usd = b.Cash("EUR"), b.Cash("USD")
	cl.send(order(3, "BUY", "LMT", q.bid).frame())
	if st := cl.statusOf(3); st != "Submitted" || b.Cash("EUR") != eur {
		t.Fatalf("a limit under the ask: %s, EUR %v", st, b.Cash("EUR"))
	}
	if err := s.FillFX(3, 4000, q.bid); err != nil {
		t.Fatal(err)
	}
	if o := bookOrder(t, s, 3); o.Status != "Submitted" || o.Remaining() != 6000 || !near(b.Cash("EUR"), eur+4000) || !near(b.Cash("USD"), usd-4000*q.bid-2) {
		t.Fatalf("part filled: %+v, EUR %v, USD %v", o, b.Cash("EUR"), b.Cash("USD"))
	}
	if err := s.FillFX(2, 0, 0); err == nil {
		t.Fatal("filled an ended conversion")
	}

	s.ArmFault(Fault{Kind: FaultReject})
	cl.send(order(4, "SELL", "LMT", q.bid).frame())
	if code, _ := cl.errorCode(4); code != codeRejected || bookOrder(t, s, 4).Status != "Inactive" {
		t.Fatalf("scripted reject %d", code)
	}
}

func TestServerRefusesAConversion(t *testing.T) {
	b := EuropeanBook()
	pair := b.lookup(0, "EUR", "CASH", "USD")[0]
	s := Start(t, Options{Book: b})
	cl := readyClient(t, s)
	good := fxOrder{conID: pair.ConID, exchange: "IDEALPRO", action: "SELL", qty: "10000", typ: "LMT", limit: 1.07}
	for i, tc := range []struct {
		name string
		edit func(*fxOrder)
		code int
	}{
		{"on SMART", func(o *fxOrder) { o.exchange = "SMART" }, 200},
		{"on a stock's contract id", func(o *fxOrder) { o.conID = 900001 }, 200},
		{"off the pair's grid", func(o *fxOrder) { o.limit = 1.070001 }, codePriceIncrement},
		{"as a stop", func(o *fxOrder) { o.typ = "STP" }, codeUnsupportedType},
		{"of nothing", func(o *fxOrder) { o.qty = "0" }, codeRejected},
	} {
		o := good
		o.id = 10 + i
		tc.edit(&o)
		cl.send(o.frame())
		if code, text := cl.errorCode(o.id); code != tc.code {
			t.Errorf("%s: %d %q", tc.name, code, text)
		}
	}
	if len(b.Orders()) != 0 || b.Cash("EUR") != 20_000 {
		t.Fatalf("a refused conversion left orders %+v or moved cash", b.Orders())
	}
}
