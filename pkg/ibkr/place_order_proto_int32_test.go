// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"math"
	"strings"
	"testing"
)

// Every int32 field of IBKR's placeOrder proto (PlaceOrderRequest.orderId,
// Contract.conId, ComboLeg.conId/ratio/openClose and Order's int32 fields)
// is narrowed by a check, never wrapped: a contract id past int32 would
// otherwise reach the broker as a different contract. These tests call the
// encoders directly, so the refusal holds even where the order-slice
// validation does not reach.
func TestPlaceOrderProtoNarrowingRefusesRatherThanWraps(t *testing.T) {
	t.Parallel()
	stock := func(f func(o *IBKROrder)) *IBKROrder { o := ordTStockLimit(); f(o); return o }
	encoders := map[string]func(*IBKROrder) ([]byte, error){
		"body":     encodePlaceOrderProtoBody,
		"contract": encodePlaceOrderContractProto,
		"order":    encodePlaceOrderOrderProto,
	}
	for _, tc := range []struct {
		name    string
		encoder string
		order   *IBKROrder
		want    string
	}{
		{"conID beyond int32", "body", stock(func(o *IBKROrder) { o.ConID = math.MaxInt32 + 1 }), "conID"},
		{"negative conID", "body", stock(func(o *IBKROrder) { o.ConID = -1 }), "conID=-1 is negative"},
		{"contract conID beyond int32", "contract", stock(func(o *IBKROrder) { o.ConID = math.MaxInt32 + 1 }), "conID"},
		{"contract negative conID", "contract", stock(func(o *IBKROrder) { o.ConID = -7 }), "conID=-7 is negative"},
		{"combo leg conID beyond int32", "contract", stock(func(o *IBKROrder) {
			o.ComboLegs = []ComboLeg{{ConID: math.MaxInt32 + 1, Ratio: 1, Action: "BUY", Exchange: "SMART"}}
		}), "comboLegs[0].conID"},
		{"combo leg negative conID", "contract", stock(func(o *IBKROrder) {
			o.ComboLegs = []ComboLeg{{ConID: 5, Ratio: 1, Action: "BUY", Exchange: "SMART"}, {ConID: -5, Ratio: 1, Action: "SELL", Exchange: "SMART"}}
		}), "comboLegs[1].conID=-5 is negative"},
		{"combo leg ratio beyond int32", "contract", stock(func(o *IBKROrder) {
			o.ComboLegs = []ComboLeg{{ConID: 5, Ratio: math.MaxInt32 + 1, Action: "BUY", Exchange: "SMART"}}
		}), "comboLegs[0].ratio"},
		{"attached stop parentID beyond int32", "body", func() *IBKROrder { o := ordTAttachedStop(100); o.ParentID = math.MaxInt32 + 1; return o }(), "parentID"},
		{"parentID beyond int32", "order", stock(func(o *IBKROrder) { o.ParentID = math.MaxInt32 + 1 }), "parentID"},
		{"clientID below int32", "order", stock(func(o *IBKROrder) { o.ClientID = math.MinInt32 - 1 }), "clientID"},
		{"origin beyond int32", "order", stock(func(o *IBKROrder) { o.Origin = math.MaxInt32 + 1 }), "origin"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := encoders[tc.encoder](tc.order)
			if err == nil {
				t.Fatalf("encoded %x, want a refusal naming %q", got, tc.want)
			}
			if got != nil {
				t.Fatalf("refused but returned %d bytes", len(got))
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not name %q", err, tc.want)
			}
		})
	}
}

// The int32 bounds themselves and the absent contract id still encode, and
// read back as the values sent.
func TestPlaceOrderProtoNarrowingKeepsInRangeValues(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                     string
		conID, orderID, clientID int
	}{
		{"largest ids", math.MaxInt32, math.MaxInt32, math.MaxInt32},
		{"absent conID, smallest clientID", 0, 1, math.MinInt32},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := ordTStockLimit()
			o.ConID, o.OrderID, o.ClientID = tc.conID, tc.orderID, tc.clientID
			body, err := encodePlaceOrderProtoBody(o)
			if err != nil {
				t.Fatal(err)
			}
			summary, err := parsePlaceOrderProtoSummary(body)
			if err != nil {
				t.Fatal(err)
			}
			if summary.conID != tc.conID || summary.orderID != tc.orderID || summary.clientID != tc.clientID {
				t.Fatalf("read back conID=%d orderID=%d clientID=%d, want %d %d %d",
					summary.conID, summary.orderID, summary.clientID, tc.conID, tc.orderID, tc.clientID)
			}
		})
	}
}

// An inbound message id is an int32 on the wire. One past that range is an
// invalid frame: it is dropped and never recorded as a wrapped id.
func TestInboundMessageIDBeyondInt32IsDropped(t *testing.T) {
	t.Parallel()
	conn, _ := wireTErrorConn(t)
	conn.processMessage(twsGatewayFrame(msgErrMsg, "2"))
	if got := conn.lastInboundMsgID.Load(); got != msgErrMsg {
		t.Fatalf("lastInboundMsgID after a valid frame = %d, want %d", got, msgErrMsg)
	}
	conn.processMessage(twsGatewayFrame(1<<31+msgErrMsg, "2", "-1", "502", "synthetic"))
	if got := conn.lastInboundMsgID.Load(); got != msgErrMsg {
		t.Fatalf("lastInboundMsgID after an out-of-range id = %d, want it unchanged at %d", got, msgErrMsg)
	}
	if conn.Status() != StatusConnected || wireTLastError(conn) != nil {
		t.Fatalf("out-of-range id changed state: status=%s err=%v", conn.Status(), wireTLastError(conn))
	}
}
