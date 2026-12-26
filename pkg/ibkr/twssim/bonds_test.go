// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

// bondDetailsFields names the fields of a bondContractData message after its
// id, in the order IBKR's EDecoder.processBondContractDataMsg reads them at
// server version 203; the security ids follow secIdListCount as tag and
// value, and bondDetailsTail follows them.
var (
	bondDetailsFields = strings.Fields(`reqId symbol secType cusip coupon maturity issueDate ratings bondType couponType
		convertible callable putable descAppend exchange currency marketName tradingClass conid minTick orderTypes validExchanges
		nextOptionDate nextOptionType nextOptionPartial notes longName timeZoneId tradingHours liquidHours evRule evMultiplier secIdListCount`)
	bondDetailsTail = strings.Fields(`aggGroup marketRuleIds minSize sizeIncrement suggestedSizeIncrement`)
)

func readBondDetails(t *testing.T, body []byte) map[string]string {
	t.Helper()
	fields := strings.Split(strings.TrimSuffix(string(body), "\x00"), "\x00")
	out := map[string]string{}
	take := func(name string) {
		if len(fields) == 0 {
			t.Fatalf("the frame ends before %s", name)
		}
		out[name], fields = fields[0], fields[1:]
	}
	for _, name := range bondDetailsFields {
		take(name)
	}
	for range atoi(out["secIdListCount"]) {
		take("tag")
		take("id." + out["tag"])
	}
	for _, name := range bondDetailsTail {
		take(name)
	}
	if len(fields) != 0 {
		t.Fatalf("%d fields past the layout: %q", len(fields), fields)
	}
	return out
}

func bondDetailsRequest(id, conID int, symbol, secType, currency, secIDType, secID string) []byte {
	return textMessage(reqContractDetails, "8", itoa(id), itoa(conID), symbol, secType, "", "", "", "", "SMART", "", currency, "", "", "0", secIDType, secID, "")
}

func TestBondContractDetailsFollowIBKRsLayout(t *testing.T) {
	s := Start(t, Options{Book: BondsBook(time.Now())})
	cl := dialClient(t, s, 7)
	ask := func(req []byte) (map[string]string, []int) {
		t.Helper()
		cl.send(req)
		_, body := cl.until(msgBondContractData)
		d := readBondDetails(t, body)
		seen, _ := cl.until(msgContractDetailsEnd)
		return d, seen
	}
	bill, _ := ask(bondDetailsRequest(1, 0, "912797ZZ3", "BILL", "USD", "", ""))
	listed, _ := s.Book().Contract(BondBill35)
	for name, want := range map[string]string{"reqId": "1", "symbol": "", "secType": "BILL", "cusip": "912797ZZ3", "maturity": listed.Bond.Maturity, "issueDate": listed.Bond.IssueDate,
		"coupon": "0", "currency": "USD", "conid": itoa(BondBill35), "minTick": "0.0005", "validExchanges": "SMART", "minSize": "1", "sizeIncrement": "1", "id.CUSIP": "912797ZZ3", "id.ISIN": "US912797ZZ37"} {
		if bill[name] != want {
			t.Errorf("bill %s = %q, want %q", name, bill[name], want)
		}
	}
	if len(strings.Split(bill["liquidHours"], ";")) != 9 || bill["timeZoneId"] != "US/Eastern" {
		t.Errorf("bill hours %q in %q", bill["liquidHours"], bill["timeZoneId"])
	}
	// The ISIN names a line as its CUSIP does, and so does the contract id.
	if btf, _ := ask(bondDetailsRequest(2, 0, "FR0128ZZZZ13", "BILL", "EUR", "", "")); btf["conid"] != itoa(BondBTF) || btf["cusip"] != "FR0128ZZZZ13" {
		t.Errorf("EUR bill %v", btf)
	}
	if note, _ := ask(bondDetailsRequest(3, BondNote, "", "BOND", "USD", "", "")); note["maturity"] != "" || note["coupon"] != "" || note["cusip"] != "91282CZZ7" || note["minSize"] != "1" {
		t.Errorf("unlicensed note %v", note)
	}
	// A symbol search without a line ends empty; the secIdType form is refused.
	cl.send(bondDetailsRequest(4, 0, "912797ZZ3", "BOND", "USD", "", ""))
	if seen, _ := cl.until(msgContractDetailsEnd); len(seen) != 1 {
		t.Errorf("a bill asked as BOND answered %v", seen)
	}
	cl.send(bondDetailsRequest(5, 0, "", "BILL", "USD", "CUSIP", "912797ZZ3"))
	if code, _ := cl.errorCode(5); code != 200 {
		t.Errorf("secIdType form answered %d", code)
	}
	// A factor-priced line announces it before its details.
	cl.send(bondDetailsRequest(6, 0, "91282CZY0", "BOND", "USD", "", ""))
	if code, _ := cl.errorCode(6); code != codeFactorPriced {
		t.Errorf("factor-priced line answered %d first", code)
	}
}

// bondOrder is a LMT DAY placeOrder on a bond line.
func bondOrder(id, conID int, secType, action, qty string, limit float64, whatIf bool) []byte {
	return bondOrderNaming("", id, conID, secType, action, qty, limit, whatIf)
}

// bondOrderNaming is bondOrder with a symbol beside the contract id.
func bondOrderNaming(symbol string, id, conID int, secType, action, qty string, limit float64, whatIf bool) []byte {
	var contract, order, body protoWriter
	contract = contract.varint(1, int64(conID)).str(2, symbol).str(3, secType).str(8, "SMART").str(10, "USD")
	order = order.varint(1, 7).str(5, action).str(6, qty).str(8, "LMT").double(9, limit).str(11, "DAY").str(12, DefaultAccount).boolean(65, whatIf).boolean(66, true)
	return protoMessage(placeOrder, body.varint(1, int64(id)).bytes(2, contract).bytes(3, order))
}

func TestBondOrdersAreValuedPerHundredOfFace(t *testing.T) {
	s := Start(t, Options{Book: BondsBook(time.Now())})
	b := s.Book()
	in, _ := b.Contract(BondBill35)
	b.mu.Lock()
	w := b.whatIfLocked(PlaceOrder{OrderID: 9, ConID: BondBill35, SecType: "BILL", Action: "BUY", Quantity: 20, OrderType: "LMT", LimitPrice: 99.6}, in)
	b.mu.Unlock()
	if got := w.initAfter - w.initBefore; math.Abs(got-19_920*billMargin) > 1e-6 || w.commission != 5 {
		t.Fatalf("WhatIf of 20,000 of face: margin %+.2f, commission %.2f", got, w.commission)
	}
	cl := dialClient(t, s, 7)
	cash := b.Cash("USD")
	// Below the ask it rests; the broker's fill at its limit moves 20,000 × 99.6%.
	cl.send(bondOrder(1, BondBill35, "BILL", "BUY", "20", 99.6, false))
	cl.until(msgOrderStatus + protoOffset)
	if o := b.Orders(); len(o) != 1 || o[0].Status != "Submitted" {
		t.Fatalf("resting order %+v", o)
	}
	if err := s.Fill(1, 0, 99.6); err != nil {
		t.Fatal(err)
	}
	if p, ok := b.Position(BondBill35); !ok || p.Quantity != 20 || math.Abs(cash-b.Cash("USD")-19_925) > 1e-6 {
		t.Fatalf("after the fill: %+v, cash moved %.2f", p, cash-b.Cash("USD"))
	}
}

func TestBondOrderChecks(t *testing.T) {
	now := time.Now()
	book := BondsBook(now)
	s := Start(t, Options{Book: book})
	cl := dialClient(t, s, 7)
	for i, tc := range []struct {
		name string
		req  func(id int) []byte
		code int
	}{
		{"asked under the other type", func(id int) []byte { return bondOrder(id, BondBill35, "BOND", "BUY", "20", 99.6, true) }, 200},
		{"the CUSIP as its symbol", func(id int) []byte {
			return bondOrderNaming("912797ZZ3", id, BondBill35, "BILL", "BUY", "20", 99.6, true)
		}, codeContractConflict},
		{"off the tick", func(id int) []byte { return bondOrder(id, BondBill35, "BILL", "BUY", "20", 99.6001, true) }, codePriceIncrement},
		{"off the size grid", func(id int) []byte { return bondOrder(id, BondBill35, "BILL", "BUY", "1.5", 99.6, true) }, codeRejected},
		{"below the minimum", func(id int) []byte { return bondOrder(id, BondBill35, "BILL", "BUY", "0.5", 99.6, false) }, codeRejected},
		{"a sale of a line not held", func(id int) []byte { return bondOrder(id, BondBill35, "BILL", "SELL", "20", 99.6, false) }, codeRejected},
	} {
		cl.send(tc.req(i + 1))
		if code, text := cl.errorCode(i + 1); code != tc.code {
			t.Errorf("%s: %d %s, want %d", tc.name, code, text, tc.code)
		}
	}
	if o := book.Orders(); len(o) != 0 {
		t.Fatalf("refused orders stayed at the broker: %+v", o)
	}
	// Outside the line's own hours an order rests, and the details say when
	// it trades.
	if err := book.SetBondHours(BondBill35, now.Add(2*time.Hour), now.Add(8*time.Hour)); err != nil {
		t.Fatal(err)
	}
	cl.send(bondOrder(20, BondBill35, "BILL", "BUY", "20", 99.7, false))
	cl.until(msgOrderStatus + protoOffset)
	if o := book.Orders(); !slices.ContainsFunc(o, func(o Order) bool { return o.OrderID == 20 && o.Status == "PreSubmitted" && o.Filled == 0 }) {
		t.Fatalf("an order outside the line's hours: %+v", o)
	}
	in, _ := book.Contract(BondBill35)
	want := now.Add(2*time.Hour).In(newYork).Format("20060102:1504") + "-" + now.Add(8*time.Hour).In(newYork).Format("20060102:1504")
	if got := in.Bond.hours(now); got != want {
		t.Fatalf("hours %q, want %q", got, want)
	}
}
