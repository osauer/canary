// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"errors"
	"testing"
)

func stageTestContract() *Contract {
	return &Contract{ConID: 1, Symbol: "TEST", SecType: "STK", Exchange: "SMART", Currency: "USD"}
}

func stageTestOrder() *RawOrder {
	return &RawOrder{Action: "BUY", TotalQty: 1, OrderType: "LMT", LmtPrice: 10, TIF: "DAY", Account: "DU7654321", OrderRef: "stage-test"}
}

// The staged frame is a placeOrder that TWS holds: it reaches the socket with
// neither transmit nor whatIf, in the build that has no placing path.
func TestStageOrderWritesAHeldFrame(t *testing.T) {
	_, connector, socket, _, _ := newQueuedInstructionReconnectFixture(t)
	binding, ok := connector.CaptureSession()
	if !ok {
		t.Fatal("no session to bind")
	}
	order := stageTestOrder()
	if err := connector.StageOrderForSessionGuarded(t.Context(), binding, stageTestContract(), order, nil); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if order.OrderID <= 0 {
		t.Fatalf("staged order has no broker order ID")
	}
	payload := extractFramePayload(t, socket)
	if err := requireHeldPlaceOrderFrame(payload); err != nil {
		t.Fatalf("frame on the wire is not held: %v", err)
	}
	summary, err := parsePlaceOrderProtoSummary(payload[4:])
	if err != nil {
		t.Fatalf("parse frame: %v", err)
	}
	if summary.orderID != order.OrderID {
		t.Fatalf("frame order ID = %d, want %d", summary.orderID, order.OrderID)
	}
	// A staged ID is not a placed one: the change paths trust placed IDs,
	// and a change to a staged ID would transmit the held line.
	if connector.PlacedOrderID(order.OrderID) {
		t.Fatalf("staged order ID is recorded as placed by this process")
	}
}

// The check runs on the encoded bytes: the transmitting twin of the same
// order, and a WhatIf, are both refused.
func TestHeldFrameCheckRefusesTransmitAndWhatIf(t *testing.T) {
	base := func() *IBKROrder {
		o := rawIBKROrder(stageTestContract(), stageTestOrder())
		o.OrderID, o.OpenClose = 7, "O"
		o.Transmit, o.WhatIf = false, false
		return o
	}
	held, err := encodePlaceOrderProtoFrame(base())
	if err != nil {
		t.Fatalf("encode: %v", err)
	}
	if err := requireHeldPlaceOrderFrame(held); err != nil {
		t.Fatalf("held frame refused: %v", err)
	}
	for name, mutate := range map[string]func(*IBKROrder){
		"transmit": func(o *IBKROrder) { o.Transmit = true },
		"whatIf":   func(o *IBKROrder) { o.WhatIf = true },
	} {
		o := base()
		mutate(o)
		frame, err := encodePlaceOrderProtoFrame(o)
		if err != nil {
			t.Fatalf("%s: encode: %v", name, err)
		}
		if err := requireHeldPlaceOrderFrame(frame); !errors.Is(err, ErrStageOrderRefused) {
			t.Fatalf("%s frame: err = %v, want a staging refusal", name, err)
		}
		if _, err := encodeStageOrderProtoFrame(o); !errors.Is(err, ErrStageOrderRefused) {
			t.Fatalf("%s order: stage encoder err = %v, want a staging refusal", name, err)
		}
	}
}

// Every shape but a standalone stock limit day order is refused before any
// byte is written.
func TestStageOrderRefusesOtherShapes(t *testing.T) {
	cases := map[string]func(*Contract, *RawOrder){
		"option":        func(c *Contract, _ *RawOrder) { c.SecType = "OPT" },
		"combination":   func(c *Contract, _ *RawOrder) { c.ComboLegs = []ComboLeg{{ConID: 2, Ratio: 1, Action: "BUY"}} },
		"market order":  func(_ *Contract, o *RawOrder) { o.OrderType = "MKT" },
		"stop":          func(_ *Contract, o *RawOrder) { o.OrderType, o.AuxPrice = "STP", 9 },
		"good till":     func(_ *Contract, o *RawOrder) { o.TIF = "GTC" },
		"no limit":      func(_ *Contract, o *RawOrder) { o.LmtPrice = 0 },
		"existing ID":   func(_ *Contract, o *RawOrder) { o.OrderID = 150 },
		"child":         func(_ *Contract, o *RawOrder) { o.ParentID = 99 },
		"linked group":  func(_ *Contract, o *RawOrder) { o.OcaGroup, o.OcaType = "g", 1 },
		"outside hours": func(_ *Contract, o *RawOrder) { o.OutsideRth = true },
		"adaptive":      func(_ *Contract, o *RawOrder) { o.AdaptivePriority = "Normal" },
		"short action":  func(_ *Contract, o *RawOrder) { o.Action = "SSHORT" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			_, connector, socket, _, _ := newQueuedInstructionReconnectFixture(t)
			binding, _ := connector.CaptureSession()
			contract, order := stageTestContract(), stageTestOrder()
			mutate(contract, order)
			err := connector.StageOrderForSessionGuarded(t.Context(), binding, contract, order, nil)
			if !errors.Is(err, ErrStageOrderRefused) {
				t.Fatalf("err = %v, want a staging refusal", err)
			}
			if SendDispositionOf(err) != SendDispositionDefinitelyUnsent {
				t.Fatalf("refusal is not marked definitely unsent: %v", err)
			}
			if socket.Len() != 0 {
				t.Fatalf("%d bytes written for a refused shape", socket.Len())
			}
		})
	}
}

// The caller's last authority check runs at the socket: when it fails,
// nothing is written.
func TestStageOrderHonoursTheWireGuard(t *testing.T) {
	_, connector, socket, _, _ := newQueuedInstructionReconnectFixture(t)
	binding, _ := connector.CaptureSession()
	refused := errors.New("authority changed")
	err := connector.StageOrderForSessionGuarded(t.Context(), binding, stageTestContract(), stageTestOrder(), func() error { return refused })
	if !errors.Is(err, refused) {
		t.Fatalf("err = %v, want the guard's refusal", err)
	}
	if socket.Len() != 0 {
		t.Fatalf("%d bytes written past a failed guard", socket.Len())
	}
}
