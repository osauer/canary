// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package twssim

import (
	"bufio"
	"encoding/binary"
	"net"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// client is a bare TWS API client: framing only, no pkg/ibkr code.
type client struct {
	t *testing.T
	c net.Conn
	r *bufio.Reader
}

func dialClient(t *testing.T, s *Server, clientID int) *client {
	t.Helper()
	c, err := net.Dial("tcp", s.Addr())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	cl := &client{t: t, c: c, r: bufio.NewReader(c)}
	if _, err := c.Write(appendFrame([]byte("API\x00"), []byte("v100..203\x00"))); err != nil {
		t.Fatal(err)
	}
	if hello := cl.read(); string(hello[:4]) != "203\x00" {
		t.Fatalf("handshake answer %q", hello)
	}
	cl.send(textMessage(startAPI, "2", itoa(clientID), ""))
	return cl
}

func (cl *client) send(body []byte) {
	cl.t.Helper()
	if _, err := cl.c.Write(appendFrame(nil, body)); err != nil {
		cl.t.Fatal(err)
	}
}

func (cl *client) read() []byte {
	cl.t.Helper()
	body, err := readFrame(cl.r)
	if err != nil {
		cl.t.Fatal(err)
	}
	return body
}

// until reads frames until one with the wire id arrives and returns the
// wire ids seen on the way, that one included.
func (cl *client) until(wireID int) ([]int, []byte) {
	cl.t.Helper()
	var seen []int
	for {
		body := cl.read()
		id := int(binary.BigEndian.Uint32(body[:4]))
		seen = append(seen, id)
		if id == wireID {
			return seen, body[4:]
		}
	}
}

func buyLimit(orderID int, whatIf bool, extra func(order protoWriter) protoWriter) []byte {
	var contract protoWriter
	contract = contract.varint(1, 900001).str(2, "SYNA").str(3, "STK").str(8, "SMART").str(10, "USD")
	var order protoWriter
	order = order.varint(1, 7).str(5, "BUY").str(6, "10").str(8, "LMT").double(9, 50.10).str(11, "DAY").str(12, DefaultAccount).boolean(65, whatIf).boolean(66, true)
	if extra != nil {
		order = extra(order)
	}
	var body protoWriter
	body = body.varint(1, int64(orderID)).bytes(2, contract).bytes(3, order)
	return protoMessage(placeOrder, body)
}

// The order engine as a client sees it: a WhatIf answers with an openOrder
// and leaves nothing working; a marketable transmitted limit is acknowledged,
// fills at the ask, reports the execution and commission, and moves the
// book's position and cash.
func TestServerPreviewsThenFillsAMarketableBuy(t *testing.T) {
	s := Start(t, Options{})
	cl := dialClient(t, s, 7)
	cl.until(msgManagedAccounts)

	cl.send(buyLimit(1, true, nil))
	if _, body := cl.until(msgOpenOrder + protoOffset); len(body) == 0 {
		t.Fatal("empty WhatIf answer")
	}
	if orders := s.Book().Orders(); len(orders) != 0 {
		t.Fatalf("a WhatIf left orders: %+v", orders)
	}

	cash := s.Book().Cash("USD")
	cl.send(buyLimit(2, false, nil))
	seen, _ := cl.until(msgCommissionReport)
	for _, want := range []int{msgOpenOrder + protoOffset, msgOrderStatus + protoOffset, msgExecDetails + protoOffset} {
		if !slices.Contains(seen, want) {
			t.Fatalf("frames %v lack %d", seen, want)
		}
	}
	if p, ok := s.Book().Position(900001); !ok || p.Quantity != 110 {
		t.Fatalf("position after the fill: %+v", p)
	}
	ex := s.Book().Executions()
	if len(ex) != 1 || ex[0].Price != 50.01 || ex[0].Shares != 10 {
		t.Fatalf("executions: %+v", ex)
	}
	if got, want := s.Book().Cash("USD"), cash-10*50.01-ex[0].Fee; got != want {
		t.Fatalf("cash %v, want %v", got, want)
	}
	if o := s.Book().Orders(); len(o) != 1 || o[0].Status != "Filled" {
		t.Fatalf("orders: %+v", o)
	}
}

// A field the broker's Order message does not define, or one sent with the
// wrong wire type, is what the broker drops: the recorder names it.
func TestRecorderNamesFieldsTheBrokerDrops(t *testing.T) {
	s := Start(t, Options{})
	cl := dialClient(t, s, 7)
	cl.until(msgManagedAccounts)
	cl.send(buyLimit(3, true, func(o protoWriter) protoWriter {
		return o.varint(999, 1).str(9, "50.10") // unknown tag; lmtPrice as a string
	}))
	cl.until(msgOpenOrder + protoOffset)
	orders := s.Recorder().PlaceOrders()
	if len(orders) != 1 || !slices.Equal(orders[0].IgnoredByBroker, []string{"order.999", "order.9"}) {
		t.Fatalf("ignored fields: %+v", orders)
	}
}

// A second session under a client id in use is turned away with error 326.
func TestServerRefusesAClientIDInUse(t *testing.T) {
	s := Start(t, Options{})
	first := dialClient(t, s, 15)
	first.until(msgManagedAccounts)
	second := dialClient(t, s, 15)
	_, body := second.until(msgError + protoOffset)
	fields, err := decodeProto(body)
	if err != nil {
		t.Fatal(err)
	}
	code := 0
	for _, f := range fields {
		if f.num == 3 {
			code = int(f.u)
		}
	}
	if code != 326 {
		t.Fatalf("error code %d, want 326", code)
	}
}

// The simulator never listens off loopback or on an IBKR API port.
func TestListenRefusesLiveAddresses(t *testing.T) {
	for _, addr := range []string{"127.0.0.1:7496", "127.0.0.1:7497", "127.0.0.1:4001", "127.0.0.1:4002", "0.0.0.0:0", "192.0.2.1:0"} {
		if _, err := Listen(Options{Listen: addr}); err == nil {
			t.Errorf("listened on %s", addr)
		}
	}
}

// reqPositionsMulti answers with a row per held line, the option's contract
// whole, and an end, as IBKR's EDecoder reads them; another account gets the
// end only. Unanswered, every preview reading positions this way waited out
// its timeout (5 s each).
func TestServerAnswersPositionsMulti(t *testing.T) {
	s := Start(t, Options{Book: OptionsBook(time.Now())})
	cl := dialClient(t, s, 7)
	cl.until(msgManagedAccounts)
	read := func(reqID int, account string) [][]string {
		t.Helper()
		id := strconv.Itoa(reqID)
		cl.send(textMessage(reqPositionsMulti, "1", id, account, ""))
		var rows [][]string
		for {
			body := cl.read()
			wire := int(binary.BigEndian.Uint32(body[:4]))
			f := strings.Split(string(body[4:]), "\x00")
			switch {
			case wire == msgPositionMulti && f[1] == id:
				rows = append(rows, f)
			case wire == msgPositionMultiEnd && f[0] == "1" && f[1] == id:
				return rows
			}
		}
	}
	rows := read(1, DefaultAccount)
	b := s.Book()
	b.mu.Lock()
	held := len(b.portfolioLocked())
	b.mu.Unlock()
	if len(rows) == 0 || len(rows) != held {
		t.Fatalf("%d rows for %d held lines", len(rows), held)
	}
	var option []string
	for _, f := range rows {
		if len(f) < 17 || f[0] != "1" || f[2] != DefaultAccount {
			t.Fatalf("row %q", f)
		}
		if f[5] == "OPT" {
			option = f
		}
	}
	if option == nil || option[6] == "" || option[7] == "0" || option[8] == "" || option[9] != "100" {
		t.Fatalf("an option row without its contract: %q", option)
	}
	if got := read(2, "DU1234567"); len(got) != 0 {
		t.Fatalf("another account got %d rows", len(got))
	}
}

// A request the simulator does not model is answered with an error at once
// and counted, so a scenario can fail on what it silently went without.
func TestServerCountsUnsimulatedRequests(t *testing.T) {
	s := Start(t, Options{})
	cl := dialClient(t, s, 7)
	cl.until(msgManagedAccounts)
	const unmodelled = 52 // reqFundamentalData
	cl.send(textMessage(unmodelled, "1", "42"))
	for {
		_, body := cl.until(msgError + protoOffset)
		if strings.Contains(string(body), "not simulated") {
			break
		}
	}
	if got := s.Recorder().Unsimulated(); got["msg52"] != 1 || len(got) != 1 {
		t.Fatalf("unsimulated %v", got)
	}
}

// A delayed fill comes after its order's acknowledgement, on its own.
func TestDelayFillsFillsAWorkingOrderLater(t *testing.T) {
	s := Start(t, Options{})
	c := dialClient(t, s, 15)
	c.until(msgNextValidID)
	s.DelayFills(func() time.Duration { return 50 * time.Millisecond })
	c.send(buyLimit(1, false, nil))
	if seen, _ := c.until(msgOrderStatus + protoOffset); slices.Contains(seen, msgExecDetails+protoOffset) {
		t.Fatalf("filled before it was acknowledged: %v", seen)
	}
	if o, _ := s.order(1); o.Status != "Submitted" || o.Filled != 0 {
		t.Fatalf("the order before its delay: %+v", o)
	}
	c.until(msgExecDetails + protoOffset)
	if o, _ := s.order(1); o.Status != "Filled" {
		t.Fatalf("the order after its delay: %+v", o)
	}
}

// The master client hears the execution of an order a person placed in TWS, and
// no other client does.
func TestMasterClientHearsAnOutsideFill(t *testing.T) {
	for _, master := range []int{0, 15} {
		s := Start(t, Options{MasterClientID: master})
		c := dialClient(t, s, 15)
		c.until(msgNextValidID)
		id, err := s.AddOutsideOrder(900001, "SELL", 10, 49)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.Fill(id, 0, 0); err != nil {
			t.Fatal(err)
		}
		c.send(textMessage(reqCurrentTime, "1"))
		seen, _ := c.until(msgCurrentTime)
		if heard := slices.Contains(seen, msgExecDetails+protoOffset); heard != (master == 15) || slices.Contains(seen, msgOpenOrder+protoOffset) {
			t.Errorf("master client %d: the client heard %v", master, seen)
		}
	}
}

// A held portfolio stream still reports a fill as its execution, status and
// account values, and hears its rows once released.
func TestHoldPortfolioRowsLagsTheStreamBehindAFill(t *testing.T) {
	s := Start(t, Options{})
	c := dialClient(t, s, 15)
	c.until(msgNextValidID)
	c.send(textMessage(reqAccountUpdates, "2", "1", DefaultAccount))
	c.until(msgAccountDownloadEnd)
	s.HoldPortfolioRows(true)
	c.send(buyLimit(1, false, nil))
	seen, _ := c.until(msgCommissionReport)
	more, _ := c.until(msgAccountTime)
	if slices.Contains(append(seen, more...), msgPortfolioValue) {
		t.Fatal("a portfolio row was streamed during the hold")
	}
	if p, _ := s.Book().Position(900001); p.Quantity <= 100 {
		t.Fatalf("the book holds %v SYNA after the buy", p.Quantity)
	}
	s.HoldPortfolioRows(false)
	c.until(msgPortfolioValue)
}
