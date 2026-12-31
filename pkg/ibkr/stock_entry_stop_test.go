// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package ibkr

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"strconv"
	"testing"
)

func TestStockEntryStopUsesHeldParentAndOneGuard(t *testing.T) {
	t.Parallel()
	_, c, socket, _, gate := newQueuedInstructionReconnectFixture(t)
	session, _ := c.CaptureSession()
	parentID, err := c.ReserveOrderIDForSession(session)
	if err != nil {
		t.Fatal(err)
	}
	childID, err := c.ReserveOrderIDForSession(session)
	if err != nil {
		t.Fatal(err)
	}
	entry := &RawOrder{OrderID: parentID, ClientID: gate.ClientID, Account: gate.Account, OrderRef: "test-entry", Action: "BUY", OrderType: "LMT", LmtPrice: 80, TotalQty: 10, TIF: "DAY"}
	calls := 0
	err = c.SubmitPaperStockEntryStopForSessionGuarded(context.Background(), session, gate, &Contract{ConID: 10001, Symbol: "SYNX", SecType: "STK", Exchange: "SMART", Currency: "USD"}, entry, childID, "test-child", 76, func() error { calls++; return nil })
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 {
		t.Fatalf("guards %d", calls)
	}
	data := socket.Bytes()
	var frames [][]byte
	for len(data) > 0 {
		if len(data) < 4 {
			t.Fatal("partial prefix")
		}
		n := int(binary.BigEndian.Uint32(data[:4]))
		if n > len(data)-4 {
			t.Fatal("partial frame")
		}
		frames = append(frames, data[4:4+n])
		data = data[4+n:]
	}
	if len(frames) != 2 {
		t.Fatalf("frames %d", len(frames))
	}
	a, err := parsePlaceOrderProtoSummary(frames[0][4:])
	if err != nil {
		t.Fatal(err)
	}
	b, err := parsePlaceOrderProtoSummary(frames[1][4:])
	if err != nil {
		t.Fatal(err)
	}
	if a.quantity != "10" || b.quantity != "10" || a.lmtPrice != 80 || b.auxPrice != 76 || b.parentID != parentID || b.triggerMethod != 2 || b.outsideRth || a.transmit || a.whatIf || a.action != "BUY" || a.orderType != "LMT" || b.whatIf || !b.transmit || b.action != "SELL" || b.orderType != "STP" || b.tif != "GTC" {
		t.Fatalf("unexpected pair %+v %+v", a, b)
	}
	if !c.PlacedOrderID(parentID) || !c.PlacedOrderID(childID) {
		t.Fatal("pair identity not retained")
	}
	before := len(socket.Bytes())
	err = c.SubmitPaperStockEntryStopForSessionGuarded(context.Background(), session, gate, &Contract{ConID: 10001, Symbol: "SYNX", SecType: "STK", Exchange: "SMART", Currency: "USD"}, entry, childID, "test-child", 76, nil)
	if err == nil || len(socket.Bytes()) != before {
		t.Fatal("replay was not refused")
	}
}

func TestStockEntryStopGuardRefusalWritesNeitherLeg(t *testing.T) {
	t.Parallel()
	_, c, socket, _, gate := newQueuedInstructionReconnectFixture(t)
	session, _ := c.CaptureSession()
	a, _ := c.ReserveOrderIDForSession(session)
	b, _ := c.ReserveOrderIDForSession(session)
	err := c.SubmitPaperStockEntryStopForSessionGuarded(context.Background(), session, gate, &Contract{ConID: 10001, Symbol: "SYNX", SecType: "STK", Exchange: "SMART", Currency: "USD"}, &RawOrder{OrderID: a, ClientID: gate.ClientID, Account: gate.Account, OrderRef: "test-entry", Action: "BUY", OrderType: "LMT", LmtPrice: 80, TotalQty: 10, TIF: "DAY"}, b, "test-child", 76, func() error { return errors.New("authority drift") })
	if err == nil || SendDispositionOf(err) != SendDispositionDefinitelyUnsent || len(socket.Bytes()) != 0 || c.PlacedOrderID(a) || c.PlacedOrderID(b) {
		t.Fatalf("guard refusal: %v", err)
	}
}

type firstPairFrameOnly struct{ bytes []byte }

func (w *firstPairFrameOnly) Write(p []byte) (int, error) {
	n := 4 + int(binary.BigEndian.Uint32(p[:4]))
	if n > len(p) {
		return 0, io.ErrUnexpectedEOF
	}
	w.bytes = append(w.bytes, p[:n]...)
	return n, io.ErrClosedPipe
}
func TestStockEntryStopPartialTransportIsUncertainAndNeverRetried(t *testing.T) {
	t.Parallel()
	conn, c, _, _, gate := newQueuedInstructionReconnectFixture(t)
	writer := &firstPairFrameOnly{}
	conn.writer = bufio.NewWriterSize(writer, 65536)
	session, _ := c.CaptureSession()
	a, _ := c.ReserveOrderIDForSession(session)
	b, _ := c.ReserveOrderIDForSession(session)
	entry := &RawOrder{OrderID: a, ClientID: gate.ClientID, Account: gate.Account, OrderRef: "partial-entry", Action: "BUY", OrderType: "LMT", LmtPrice: 80, TotalQty: 10, TIF: "DAY"}
	contract := &Contract{ConID: 10001, Symbol: "SYNX", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	err := c.SubmitPaperStockEntryStopForSessionGuarded(context.Background(), session, gate, contract, entry, b, "partial-stop", 76, nil)
	if err == nil || SendDispositionOf(err) != SendDispositionMayHaveWritten || !c.PlacedOrderID(a) || !c.PlacedOrderID(b) {
		t.Fatalf("lost uncertain pair: %v", err)
	}
	before := len(writer.bytes)
	err = c.SubmitPaperStockEntryStopForSessionGuarded(context.Background(), session, gate, contract, entry, b, "partial-stop", 76, nil)
	if err == nil || len(writer.bytes) != before {
		t.Fatal("uncertain pair retried")
	}
}

// The two entries keep to their own side: a buy with its sell stop below, a
// short sale with its buy stop above, and nothing crossed over.
func TestShortStockEntryStopKeepsToItsSide(t *testing.T) {
	t.Parallel()
	_, c, socket, _, gate := newQueuedInstructionReconnectFixture(t)
	session, _ := c.CaptureSession()
	a, _ := c.ReserveOrderIDForSession(session)
	b, _ := c.ReserveOrderIDForSession(session)
	contract := &Contract{ConID: 10001, Symbol: "SYNX", SecType: "STK", Exchange: "SMART", Currency: "USD"}
	entry := func(action string) *RawOrder {
		return &RawOrder{OrderID: a, ClientID: gate.ClientID, Account: gate.Account, OrderRef: "short-entry", Action: action, OrderType: "LMT", LmtPrice: 80, TotalQty: 10, TIF: "DAY"}
	}
	type send func(context.Context, ConnectorSessionBinding, PaperOrderGate, *Contract, *RawOrder, int, string, float64, func() error) error
	for name, tc := range map[string]struct {
		send   send
		action string
		stop   float64
	}{
		"short with its stop below":  {c.SubmitPaperShortStockEntryStopForSessionGuarded, "SELL", 76},
		"short with its stop at it":  {c.SubmitPaperShortStockEntryStopForSessionGuarded, "SELL", 80},
		"buy sent as a short":        {c.SubmitPaperShortStockEntryStopForSessionGuarded, "BUY", 84},
		"short sent as a long entry": {c.SubmitPaperStockEntryStopForSessionGuarded, "SELL", 84},
		"long with its stop above":   {c.SubmitPaperStockEntryStopForSessionGuarded, "BUY", 84},
	} {
		if err := tc.send(t.Context(), session, gate, contract, entry(tc.action), b, "short-stop", tc.stop, nil); err == nil || SendDispositionOf(err) != SendDispositionDefinitelyUnsent || len(socket.Bytes()) != 0 {
			t.Fatalf("%s: %v, %d bytes written", name, err, len(socket.Bytes()))
		}
	}
	if err := c.SubmitPaperShortStockEntryStopForSessionGuarded(t.Context(), session, gate, contract, entry("SELL"), b, "short-stop", 84, nil); err != nil {
		t.Fatal(err)
	}
	data := socket.Bytes()
	first := 4 + int(binary.BigEndian.Uint32(data[:4]))
	parent, err := parsePlaceOrderProtoSummary(data[8:first])
	if err != nil {
		t.Fatal(err)
	}
	child, err := parsePlaceOrderProtoSummary(data[first+8:])
	if err != nil {
		t.Fatal(err)
	}
	if parent.action != "SELL" || parent.orderType != "LMT" || parent.lmtPrice != 80 || parent.transmit ||
		child.action != "BUY" || child.orderType != "STP" || child.auxPrice != 84 || child.tif != "GTC" || child.parentID != a || !child.transmit {
		t.Fatalf("unexpected pair %+v %+v", parent, child)
	}
}

// A short held while shares are located reads Inactive but is still open: a
// later rejection reaches the client. An Inactive order without that reason
// has ended and is forgotten.
func TestHeldShortStaysTracked(t *testing.T) {
	t.Parallel()
	for whyHeld, want := range map[string]int{"locate": 1, "": 0} {
		_, c, _, _, gate := newQueuedInstructionReconnectFixture(t)
		session, _ := c.CaptureSession()
		a, _ := c.ReserveOrderIDForSession(session)
		b, _ := c.ReserveOrderIDForSession(session)
		if err := c.SubmitPaperShortStockEntryStopForSessionGuarded(t.Context(), session, gate, &Contract{ConID: 10001, Symbol: "SYNX", SecType: "STK", Exchange: "SMART", Currency: "USD"},
			&RawOrder{OrderID: a, ClientID: gate.ClientID, Account: gate.Account, OrderRef: "held-entry", Action: "SELL", OrderType: "LMT", LmtPrice: 80, TotalQty: 10, TIF: "DAY"}, b, "held-stop", 84, nil); err != nil {
			t.Fatal(err)
		}
		rejections := 0
		c.RegisterOrderLifecycleHandler(func(ev OrderLifecycleEvent) {
			if ev.OrderID == a && ev.ErrorCode == 201 {
				rejections++
			}
		})
		id := strconv.Itoa(a)
		c.handleOrderStatus([]string{"3", "protobuf", "orderId=" + id, "status=Inactive", "filled=0", "remaining=10", "whyHeld=" + whyHeld})
		c.notifyOrderErrorLifecycleUnderBarrier(session, a, 201, "Order rejected", "")
		if rejections != want {
			t.Fatalf("whyHeld %q: %d rejections heard, want %d", whyHeld, rejections, want)
		}
	}
}
