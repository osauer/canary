// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"errors"
	"math"
	"slices"
	"testing"
)

func stageTestContract() *Contract {
	return &Contract{ConID: 1, Symbol: "TEST", SecType: "STK", Exchange: "SMART", Currency: "USD"}
}

// stageTestOption is one exactly named call (synthetic underlying).
func stageTestOption() *Contract {
	return &Contract{ConID: 9001, Symbol: "TEST", SecType: "OPT", Exchange: "SMART", Currency: "USD",
		Expiry: "20300118", Strike: 100, Right: "C", Multiplier: 100, TradingClass: "TEST", LocalSymbol: "TEST  300118C00100000"}
}

func stageTestOrder() *RawOrder {
	return &RawOrder{Action: "BUY", TotalQty: 1, OrderType: "LMT", LmtPrice: 10, TIF: "DAY", Account: "DU7654321", OrderRef: "stage-test"}
}

// The staged frame is a placeOrder that TWS holds: it reaches the socket with
// neither transmit nor whatIf, in the build that has no placing path.
func TestStageOrderWritesAHeldFrame(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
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

// One option contract is staged held: the frame carries the option's identity in the
// fields IBKR's own Contract.proto numbers (conId 1, secType 3,
// lastTradeDateOrContractMonth 4, strike 5, right 6, multiplier 7,
// tradingClass 12), no comboLegs (20), and neither transmit (Order.proto 66)
// nor whatIf (65).
func TestStageOrderWritesAHeldOptionFrame(t *testing.T) {
	t.Parallel()
	_, connector, socket, _, _ := newQueuedInstructionReconnectFixture(t)
	binding, ok := connector.CaptureSession()
	if !ok {
		t.Fatal("no session to bind")
	}
	order := stageTestOrder()
	order.LmtPrice = 2.35
	if err := connector.StageOrderForSessionGuarded(t.Context(), binding, stageTestOption(), order, nil); err != nil {
		t.Fatalf("stage: %v", err)
	}
	payload := extractFramePayload(t, socket)
	if err := requireHeldPlaceOrderFrame(payload); err != nil {
		t.Fatalf("frame on the wire is not held: %v", err)
	}
	type contractFields struct {
		conID                       uint64
		secType, expiry, right, cls string
		strike, multiplier          float64
		comboLegs                   int
	}
	var got contractFields
	contracts := 0
	if err := forEachProtoField(payload[4:], func(field, wire int, value []byte) error {
		if field != 2 { // PlaceOrderRequest.contract
			return nil
		}
		contracts++
		return forEachProtoField(value, func(f, w int, v []byte) error {
			var err error
			var bits uint64
			switch f {
			case 1:
				got.conID, err = protoVarintValue(f, w, v)
			case 3:
				got.secType = string(v)
			case 4:
				got.expiry = string(v)
			case 5:
				bits, err = protoFixed64Value(f, w, v)
				got.strike = math.Float64frombits(bits)
			case 6:
				got.right = string(v)
			case 7:
				bits, err = protoFixed64Value(f, w, v)
				got.multiplier = math.Float64frombits(bits)
			case 12:
				got.cls = string(v)
			case 20:
				got.comboLegs++
			}
			return err
		})
	}); err != nil {
		t.Fatalf("read frame: %v", err)
	}
	want := contractFields{conID: 9001, secType: "OPT", expiry: "20300118", right: "C", cls: "TEST", strike: 100, multiplier: 100}
	if contracts != 1 || got != want {
		t.Fatalf("contract on the wire = %+v (%d contract messages), want %+v", got, contracts, want)
	}
	summary, err := parsePlaceOrderProtoSummary(payload[4:])
	if err != nil {
		t.Fatalf("parse frame: %v", err)
	}
	if summary.orderID != order.OrderID || summary.lmtPrice != 2.35 || summary.orderType != "LMT" || summary.tif != "DAY" || summary.transmit || summary.whatIf {
		t.Fatalf("order on the wire = %+v", summary)
	}
	if connector.PlacedOrderID(order.OrderID) {
		t.Fatalf("staged option order ID is recorded as placed by this process")
	}
}

func stageTestRoll() *Contract {
	return &Contract{Symbol: "TEST", SecType: "BAG", Exchange: "SMART", Currency: "USD", ComboLegs: []ComboLeg{
		{ConID: 9001, Ratio: 1, Action: "SELL", Exchange: "SMART"}, {ConID: 9002, Ratio: 1, Action: "BUY", Exchange: "SMART"}}}
}

// A roll is staged held as one combination. Its contract carries secType BAG
// (Contract.proto 3), conId (1) zero as the official client sends an unnamed
// contract, and two comboLegs (20), each with conId,
// ratio, action and exchange (ComboLeg.proto 1 to 4) and no openClose (5):
// zero is Same, the official client's default. The order carries the net
// limit (Order.proto 9) and openClose O (68), and neither transmit (66),
// whatIf (65) nor smartComboRoutingParams (64).
func TestStageOrderWritesAHeldRollFrame(t *testing.T) {
	t.Parallel()
	_, connector, socket, _, _ := newQueuedInstructionReconnectFixture(t)
	binding, ok := connector.CaptureSession()
	if !ok {
		t.Fatal("no session to bind")
	}
	order := stageTestOrder()
	order.LmtPrice, order.OpenClose = 1.45, "O"
	if err := connector.StageOrderForSessionGuarded(t.Context(), binding, stageTestRoll(), order, nil); err != nil {
		t.Fatalf("stage: %v", err)
	}
	payload := extractFramePayload(t, socket)
	if err := requireHeldPlaceOrderFrame(payload); err != nil {
		t.Fatalf("frame on the wire is not held: %v", err)
	}
	type leg struct {
		conID, ratio, openClose uint64
		action, exchange        string
	}
	var legs []leg
	secType, openClose, conID := "", "", uint64(0)
	present := map[int]bool{}
	var limit float64
	readLeg := func(value []byte) error {
		var l leg
		err := forEachProtoField(value, func(f, w int, v []byte) error {
			var err error
			switch f {
			case 1:
				l.conID, err = protoVarintValue(f, w, v)
			case 2:
				l.ratio, err = protoVarintValue(f, w, v)
			case 3:
				l.action = string(v)
			case 4:
				l.exchange = string(v)
			case 5:
				l.openClose, err = protoVarintValue(f, w, v)
			}
			return err
		})
		legs = append(legs, l)
		return err
	}
	if err := forEachProtoField(payload[4:], func(field, _ int, value []byte) error {
		switch field {
		case 2: // PlaceOrderRequest.contract
			return forEachProtoField(value, func(f, w int, v []byte) error {
				var err error
				switch f {
				case 1:
					conID, err = protoVarintValue(f, w, v)
				case 3:
					secType = string(v)
				case 20:
					return readLeg(v)
				}
				return err
			})
		case 3: // PlaceOrderRequest.order
			return forEachProtoField(value, func(f, w int, v []byte) error {
				present[f] = true
				switch f {
				case 9:
					bits, err := protoFixed64Value(f, w, v)
					limit = math.Float64frombits(bits)
					return err
				case 68:
					openClose = string(v)
				}
				return nil
			})
		}
		return nil
	}); err != nil {
		t.Fatalf("read frame: %v", err)
	}
	want := []leg{{conID: 9001, ratio: 1, action: "SELL", exchange: "SMART"}, {conID: 9002, ratio: 1, action: "BUY", exchange: "SMART"}}
	if secType != "BAG" || conID != 0 || !slices.Equal(legs, want) {
		t.Fatalf("contract on the wire: secType %q, conId %d, legs %+v", secType, conID, legs)
	}
	if limit != 1.45 || openClose != "O" || present[64] || present[65] || present[66] {
		t.Fatalf("order on the wire: limit %g, openClose %q, fields %v", limit, openClose, present)
	}
}

// Every shape but a standalone limit day order for a stock, one exact
// option contract or a roll is refused before any byte is written.
func TestStageOrderRefusesOtherShapes(t *testing.T) {
	t.Parallel()
	option := func(c *Contract) { *c = *stageTestOption() }
	roll := func(c *Contract) { *c = *stageTestRoll() }
	cases := map[string]func(*Contract, *RawOrder){
		"roll sold":                func(c *Contract, o *RawOrder) { roll(c); o.Action = "SELL" },
		"roll at zero":             func(c *Contract, o *RawOrder) { roll(c); o.LmtPrice = 0 },
		"roll for a credit":        func(c *Contract, o *RawOrder) { roll(c); o.LmtPrice = -0.5 },
		"roll of unequal counts":   func(c *Contract, _ *RawOrder) { roll(c); c.ComboLegs[1].Ratio = 2 },
		"roll buying both":         func(c *Contract, _ *RawOrder) { roll(c); c.ComboLegs[0].Action = "BUY" },
		"roll of one contract":     func(c *Contract, _ *RawOrder) { roll(c); c.ComboLegs[1].ConID = 9001 },
		"roll with a third leg":    func(c *Contract, _ *RawOrder) { roll(c); c.ComboLegs = append(c.ComboLegs, c.ComboLegs[1]) },
		"roll with a marked leg":   func(c *Contract, _ *RawOrder) { roll(c); c.ComboLegs[0].OpenClose = 2 },
		"roll on another exchange": func(c *Contract, _ *RawOrder) { roll(c); c.Exchange = "CBOE" },
		"roll naming a contract":   func(c *Contract, _ *RawOrder) { roll(c); c.ConID = 9003 },
		"roll in another currency": func(c *Contract, _ *RawOrder) { roll(c); c.Currency = "EUR" },
		"combination":              func(c *Contract, _ *RawOrder) { c.ComboLegs = []ComboLeg{{ConID: 2, Ratio: 1, Action: "BUY"}} },
		"option combination": func(c *Contract, _ *RawOrder) {
			option(c)
			c.ComboLegs = []ComboLeg{{ConID: 2, Ratio: 1, Action: "BUY"}}
		},
		"combination contract (BAG)": func(c *Contract, _ *RawOrder) { c.SecType = "BAG" },
		"future":                     func(c *Contract, _ *RawOrder) { c.SecType = "FUT" },
		"future option":              func(c *Contract, _ *RawOrder) { option(c); c.SecType = "FOP" },
		"bond":                       func(c *Contract, _ *RawOrder) { c.SecType = "BOND" },
		"currency":                   func(c *Contract, _ *RawOrder) { c.SecType = "CASH" },
		"option without contract ID": func(c *Contract, _ *RawOrder) { option(c); c.ConID = 0 },
		"option without expiry":      func(c *Contract, _ *RawOrder) { option(c); c.Expiry = "" },
		"option without strike":      func(c *Contract, _ *RawOrder) { option(c); c.Strike = 0 },
		"option without right":       func(c *Contract, _ *RawOrder) { option(c); c.Right = "" },
		"option without multiplier":  func(c *Contract, _ *RawOrder) { option(c); c.Multiplier = 0 },
		"option at no limit":         func(c *Contract, o *RawOrder) { option(c); o.LmtPrice = 0 },
		"option market order":        func(c *Contract, o *RawOrder) { option(c); o.OrderType = "MKT" },
		"option good till":           func(c *Contract, o *RawOrder) { option(c); o.TIF = "GTC" },
		"market order":               func(_ *Contract, o *RawOrder) { o.OrderType = "MKT" },
		"stop":                       func(_ *Contract, o *RawOrder) { o.OrderType, o.AuxPrice = "STP", 9 },
		"good till":                  func(_ *Contract, o *RawOrder) { o.TIF = "GTC" },
		"no limit":                   func(_ *Contract, o *RawOrder) { o.LmtPrice = 0 },
		"existing ID":                func(_ *Contract, o *RawOrder) { o.OrderID = 150 },
		"child":                      func(_ *Contract, o *RawOrder) { o.ParentID = 99 },
		"linked group":               func(_ *Contract, o *RawOrder) { o.OcaGroup, o.OcaType = "g", 1 },
		"outside hours":              func(_ *Contract, o *RawOrder) { o.OutsideRth = true },
		"adaptive":                   func(_ *Contract, o *RawOrder) { o.AdaptivePriority = "Normal" },
		"short action":               func(_ *Contract, o *RawOrder) { o.Action = "SSHORT" },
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
	t.Parallel()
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

// A broker error for an order that only waits in TWS reaches the caller,
// marked as staged; an error for an ID nobody staged does not.
func TestStagedOrderErrorIsDelivered(t *testing.T) {
	t.Parallel()
	_, connector, _, _, _ := newQueuedInstructionReconnectFixture(t)
	binding, ok := connector.CaptureSession()
	if !ok {
		t.Fatal("no session to bind")
	}
	var got []OrderLifecycleEvent
	connector.RegisterOrderLifecycleHandler(func(ev OrderLifecycleEvent) { got = append(got, ev) })
	order := stageTestOrder()
	if err := connector.StageOrderForSessionGuarded(t.Context(), binding, stageTestContract(), order, nil); err != nil {
		t.Fatalf("stage: %v", err)
	}
	connector.notifyOrderErrorLifecycleUnderBarrier(binding, order.OrderID+1000, 201, "not ours", "")
	if len(got) != 0 {
		t.Fatalf("an error for an unknown order ID was delivered: %+v", got)
	}
	connector.notifyOrderErrorLifecycleUnderBarrier(binding, order.OrderID, 201, "Order rejected", "")
	if len(got) != 1 || got[0].Type != OrderLifecycleEventError || got[0].OrderID != order.OrderID || !got[0].Staged || got[0].ErrorCode != 201 {
		t.Fatalf("staged order error = %+v, want one staged error event", got)
	}
}

// The guard reads the order ID before the frame is written, and a refused
// guard leaves no staged ID behind.
func TestStageOrderGuardSeesTheOrderID(t *testing.T) {
	t.Parallel()
	_, connector, _, _, _ := newQueuedInstructionReconnectFixture(t)
	binding, ok := connector.CaptureSession()
	if !ok {
		t.Fatal("no session to bind")
	}
	order, seen := stageTestOrder(), 0
	if err := connector.StageOrderForSessionGuarded(t.Context(), binding, stageTestContract(), order, func() error {
		seen = order.OrderID
		return nil
	}); err != nil || seen <= 0 || seen != order.OrderID {
		t.Fatalf("guard saw order ID %d, order has %d, err %v", seen, order.OrderID, err)
	}
	refused := stageTestOrder()
	err := connector.StageOrderForSessionGuarded(t.Context(), binding, stageTestContract(), refused, func() error { return errors.New("guard says no") })
	if err == nil || SendDispositionOf(err) != SendDispositionDefinitelyUnsent || refused.OrderID != 0 {
		t.Fatalf("refused guard: err %v, order ID %d", err, refused.OrderID)
	}
}

// No order ID at or under the floor is handed out, whatever TWS names as its
// next valid ID: a held line of an earlier session keeps its ID to itself.
func TestOrderIDsStayAboveTheStagedFloor(t *testing.T) {
	t.Parallel()
	_, connector, _, _, _ := newQueuedInstructionReconnectFixture(t)
	binding, ok := connector.CaptureSession()
	if !ok {
		t.Fatal("no session to bind")
	}
	first := stageTestOrder()
	if err := connector.StageOrderForSessionGuarded(t.Context(), binding, stageTestContract(), first, nil); err != nil {
		t.Fatalf("stage: %v", err)
	}
	floor := first.OrderID + 500
	connector.RaiseOrderIDFloor(floor)
	connector.RaiseOrderIDFloor(floor - 100) // never lowers
	next := stageTestOrder()
	if err := connector.StageOrderForSessionGuarded(t.Context(), binding, stageTestContract(), next, nil); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if next.OrderID <= floor {
		t.Fatalf("order ID %d handed out at or under the floor %d", next.OrderID, floor)
	}
}
