// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
	"github.com/osauer/canary/v5/pkg/ibkr/twssim"
)

// What has been sent to the broker gets its outcome recorded, even when the
// request that sent it has ended: its deadline passed, or the daemon stops.
// Each scenario ends the request after the frame has left and reads the
// record back, across a restart too.

// askUntil dispatches a request whose context the caller ends, as its
// deadline does.
func askUntil[T any](ctx context.Context, t *testing.T, srv *Server, method string, params any) (T, *rpc.Error) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	srv.dispatch(ctx, &rpc.Request{ID: "ends-early", Method: method, Params: raw}, json.NewEncoder(&buf), bufio.NewReader(strings.NewReader("")))
	var res rpc.Response
	var out T
	if err := json.Unmarshal(buf.Bytes(), &res); err != nil {
		t.Fatalf("%s: %s: %v", method, buf.String(), err)
	}
	if res.Ok {
		if err := json.Unmarshal(res.Result, &out); err != nil {
			t.Fatalf("%s: %v", method, err)
		}
	}
	return out, res.Error
}

// sendOverSocket writes a request to the daemon's own socket, whose requests
// end with the daemon, and returns the open connection.
func sendOverSocket(t *testing.T, srv *Server, method string, params any) net.Conn {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := net.Dial("unix", srv.socketPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	if err := json.NewEncoder(conn).Encode(rpc.Request{ID: "socket", Method: method, Params: raw}); err != nil {
		t.Fatal(err)
	}
	return conn
}

// handOrder lists a working order entered by hand in TWS and returns the
// request that cancels it, with the control switched on and proven.
func (d *stopDesk) handOrder(requestID string) rpc.OrderTWSControlParams {
	d.t.Helper()
	if err := enableTWSOrderControl(d.t, d.srv, rpc.OrderOriginHumanTTY); err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.srv.recordTWSOrderControlPaperProof(d.t.Context(), rpc.OrderOriginHumanTTY); err != nil {
		d.t.Fatal(err)
	}
	if _, err := d.sim.AddOutsideOrder(planSYNA, "BUY", 10, 45); err != nil {
		d.t.Fatal(err)
	}
	var p rpc.OrderTWSControlParams
	d.driveUntil("the hand order in the open-order list", 2*protectionOrderSnapshotRefreshEvery, func() bool {
		open, rerr := dispatchJSON[rpc.OrdersOpenResult](d.t, d.srv, rpc.MethodOrdersOpen, rpc.OrdersOpenParams{})
		if rerr != nil {
			return false
		}
		for _, v := range open.Untracked {
			if v.ConID == planSYNA && v.PermID != 0 {
				p = rpc.OrderTWSControlParams{RequestID: requestID, PermID: v.PermID, Origin: rpc.OrderOriginPairedDevice,
					Terms: rpc.OrderTWSControlTerms{ConID: v.ConID, Symbol: v.Symbol, SecType: v.SecType, Action: v.Action,
						Quantity: v.Quantity, OrderType: v.OrderType, LimitPrice: v.LimitPrice, TIF: v.TIF}}
				return true
			}
		}
		return false
	})
	return p
}

// A cancel of an order entered by hand in TWS goes out over the real client-0
// connection, and the request ends before its outcome is recorded. The record
// says what is known: the broker's answer, uncertain where none came, refused
// where nothing was sent. The same request answers with it and sends nothing.
func TestSimulatedTWSHandOrderOutcomeOutlivesTheRequest(t *testing.T) {
	for _, tc := range []struct {
		name, outcome string
		message       string // the exact words, where the request's end is the cause
		cancels       int    // that reach the broker
		send          func(*testing.T, *stopDesk, rpc.OrderTWSControlParams)
	}{
		{"the deadline passes before the send", rpc.TWSOrderControlOutcomeRefused, "The request ended before anything was sent to TWS.", 0, func(t *testing.T, d *stopDesk, p rpc.OrderTWSControlParams) {
			ctx, end := context.WithCancel(t.Context())
			d.srv.testSeams.twsOrderControlRun = func(ctx context.Context, cfg ibkrlib.TWSOrderControlConfig, action string, target ibkrlib.TWSOrderControlTarget, change ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error) {
				end()
				return ibkrlib.RunTWSOrderControl(ctx, cfg, action, target, change)
			}
			_, _ = askUntil[rpc.OrderTWSControlResult](ctx, t, d.srv, rpc.MethodOrderTWSCancel, p)
		}},
		{"the deadline passes between the bind and the send", rpc.TWSOrderControlOutcomeRefused, "The request ended before the cancel or change was sent.", 0, func(t *testing.T, d *stopDesk, p rpc.OrderTWSControlParams) {
			ctx, end := context.WithCancel(t.Context())
			d.srv.testSeams.twsOrderControlRun = func(ctx context.Context, cfg ibkrlib.TWSOrderControlConfig, action string, target ibkrlib.TWSOrderControlTarget, change ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error) {
				// Each send asks for its own guard: the bind first, then the cancel.
				guards, newGuard := 0, cfg.NewWireGuard
				cfg.NewWireGuard = func() (func() error, func()) {
					if guards++; guards == 2 {
						end()
					}
					return newGuard()
				}
				return ibkrlib.RunTWSOrderControl(ctx, cfg, action, target, change)
			}
			_, _ = askUntil[rpc.OrderTWSControlResult](ctx, t, d.srv, rpc.MethodOrderTWSCancel, p)
		}},
		{"the deadline passes at the confirmation", rpc.TWSOrderControlOutcomeConfirmed, "", 1, func(t *testing.T, d *stopDesk, p rpc.OrderTWSControlParams) {
			ctx, end := context.WithCancel(t.Context())
			d.srv.testSeams.twsOrderControlRun = func(ctx context.Context, cfg ibkrlib.TWSOrderControlConfig, action string, target ibkrlib.TWSOrderControlTarget, change ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error) {
				defer end()
				return ibkrlib.RunTWSOrderControl(ctx, cfg, action, target, change)
			}
			res, rerr := askUntil[rpc.OrderTWSControlResult](ctx, t, d.srv, rpc.MethodOrderTWSCancel, p)
			if rerr != nil || !res.Accepted || strings.Contains(res.Message, "could not be journaled") {
				t.Errorf("the request answered %+v %+v", res, rerr)
			}
		}},
		{"the daemon stops while the cancel is pending", rpc.TWSOrderControlOutcomePending, "", 1, func(t *testing.T, d *stopDesk, p rpc.OrderTWSControlParams) {
			d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultCancelPending})
			sendOverSocket(t, d.srv, rpc.MethodOrderTWSCancel, p)
			d.waitFor("the pending cancel at the broker", 15*time.Second, func() bool {
				for _, o := range d.sim.Book().Orders() {
					if o.ConID == planSYNA && o.Status == "PendingCancel" {
						return true
					}
				}
				return false
			})
			time.Sleep(300 * time.Millisecond) // the answer reaches the control connection
			d.stop()
			d.start(t, d.sim)
		}},
		{"the daemon stops before the broker answers", rpc.TWSOrderControlOutcomeUncertain, "The request was sent, but Canary stopped waiting before TWS answered. Check your open orders.", 1, func(t *testing.T, d *stopDesk, p rpc.OrderTWSControlParams) {
			d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultCancelSilent})
			sendOverSocket(t, d.srv, rpc.MethodOrderTWSCancel, p)
			d.waitFor("the cancel at the broker", 15*time.Second, func() bool { return d.cancels() == 1 })
			d.stop()
			d.start(t, d.sim)
		}},
		{"the client leaves while the cancel is pending", rpc.TWSOrderControlOutcomePending, "", 1, func(t *testing.T, d *stopDesk, p rpc.OrderTWSControlParams) {
			d.sim.ArmFault(twssim.Fault{Kind: twssim.FaultCancelPending})
			conn := sendOverSocket(t, d.srv, rpc.MethodOrderTWSCancel, p)
			d.waitFor("the cancel at the broker", 15*time.Second, func() bool { return d.cancels() == 1 })
			_ = conn.Close()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := startStopDesk(t)
			p := d.handOrder("hand-cancel")
			tc.send(t, d, p)
			// A repeat waits for the first request to give the write lock back.
			res, rerr := dispatchJSON[rpc.OrderTWSControlResult](t, d.srv, rpc.MethodOrderTWSCancel, p)
			bound := tc.name != "the deadline passes before the send"
			if rerr != nil || res.Outcome != tc.outcome || strings.Contains(res.Message, "no outcome was recorded") || (res.BoundOrderID != 0) != bound {
				t.Errorf("the record says %q, want %q: %+v %+v", res.Outcome, tc.outcome, res, rerr)
			}
			if tc.message != "" && res.Message != tc.message {
				t.Errorf("the record reads %q, want %q", res.Message, tc.message)
			}
			t.Logf("%s: %s", res.Outcome, res.Message)
			if n := d.cancels(); n != tc.cancels {
				t.Errorf("%d cancels reached the broker, want %d", n, tc.cancels)
			}
		})
	}
}

// Desk's controller sends a protective stop, and the request ends once the
// order has left. The order's own journal knows it was sent; the request's
// receipt says so too, so the controller is not held behind an outcome that
// nothing would ever establish.
func TestSimulatedTWSDeskExecutionOutcomeOutlivesTheRequest(t *testing.T) {
	for _, by := range []string{"its deadline", "the daemon's stop"} {
		t.Run(by, func(t *testing.T) {
			setSessions(t, true)
			d := startStopDesk(t)
			prop, ok := d.synaStop()
			if !ok {
				t.Fatal("no stop row for SYNA")
			}
			scope, err := d.srv.deskExecutionScope()
			if err != nil {
				t.Fatal(err)
			}
			auth := installDeskMandate(t, d.srv, scope, "full", true)
			item := rpc.DeskExecutionItem{RequestID: "desk-stop", EpisodeID: "stop:" + prop.Key, Intent: rpc.DeskExecutionIntent{Class: rpc.DeskClassProtect, Proposal: &rpc.DeskExecutionProposal{Key: prop.Key, Revision: prop.Revision}}}
			in := rpc.DeskExecutionSubmitParams{Automatic: &auth, Items: []rpc.DeskExecutionItem{item}}

			ctx, end := context.WithCancel(t.Context())
			defer end()
			var stopped <-chan struct{}
			d.afterTheFrame(func() {
				end()
				if by == "the daemon's stop" {
					stopped = d.beginStop()
				}
			})
			res, rerr := askUntil[rpc.DeskExecutionSubmitResult](ctx, t, d.srv, rpc.MethodDeskExecutionSubmit, in)
			if rerr != nil || len(res.Receipts) != 1 || res.Receipts[0].Outcome != rpc.DeskOutcomeAccepted {
				t.Fatalf("the request answered %+v %+v", res, rerr)
			}
			if stopped != nil {
				<-stopped
				d.start(t, d.sim)
			}
			look, rerr := dispatchJSON[rpc.DeskExecutionLookupResult](t, d.srv, rpc.MethodDeskExecutionLookup, rpc.DeskExecutionLookupParams{RequestIDs: []string{item.RequestID}})
			sent := d.realPlaces()
			if len(sent) != 1 {
				t.Fatalf("%d orders sent, want one", len(sent))
			}
			if rerr != nil || len(look.Receipts) != 1 || look.Receipts[0].Outcome != rpc.DeskOutcomeAccepted || look.Receipts[0].OrderRef != sent[0].OrderRef {
				t.Fatalf("the record says %+v %+v, the broker has %s", look.Receipts, rerr, sent[0].OrderRef)
			}
		})
	}
}

// afterTheFrame runs hook once the next order's frame has left, inside the
// send.
func (d *stopDesk) afterTheFrame(hook func()) {
	srv := d.srv
	srv.testSeams.orderWriteBeforeBrokerSend = func() {
		srv.testSeams.orderWriteBeforeBrokerSend = nil
		c := srv.gatewayConnectorForTest()
		session, _ := c.CaptureSession()
		// Set once the write is bound to the real session.
		srv.testSeams.orderPlaceBroker = func(ctx context.Context, contract *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
			err := c.SubmitOrderForSessionGuarded(ctx, session, contract, order, nil)
			hook()
			return err
		}
	}
}

// A staged order's frame has left and the request ends. Its record holds the
// broker's order ID from before the frame, so the order a person then
// transmits is followed, and the log does not say the ID was lost.
func TestSimulatedTWSStagedOrderRecordOutlivesTheRequest(t *testing.T) {
	setSessions(t, true)
	d := startStopDesk(t)
	limit := 49.50
	review, rerr := dispatchJSON[rpc.OrderPreviewResult](t, d.srv, rpc.MethodOrderPreview, rpc.OrderPreviewParams{Stage: true, Action: "BUY",
		Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Quantity: 10,
		OrderType: "LMT", LimitPrice: &limit, Strategy: "explicit-limit", TIF: "DAY"})
	if rerr != nil || !review.SubmitEligible {
		t.Fatalf("staging review: %+v", rerr)
	}
	ctx, end := context.WithCancel(t.Context())
	defer end()
	c := d.srv.gatewayConnectorForTest()
	session, _ := c.CaptureSession()
	d.srv.testSeams.orderStageBroker = func(ctx context.Context, contract *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
		defer end()
		// The production guard's own record, before the frame.
		return c.StageOrderForSessionGuarded(ctx, session, contract, order, func() error { return d.srv.recordStagedOrderID(order.OrderRef, order.OrderID) })
	}
	res, rerr := askUntil[rpc.OrderStageResult](ctx, t, d.srv, rpc.MethodOrderStage, rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: rpc.OrderOriginAgent})
	if rerr != nil || !res.Staged {
		t.Fatalf("order.stage: %+v", rerr)
	}
	orders := d.srv.orders.orderStaging.snapshot().Orders
	if len(orders) != 1 || orders[0].OrderID != res.Order.OrderID || orders[0].ClientID != res.Order.ClientID {
		t.Fatalf("the record %+v, the answer %+v", orders, res.Order)
	}
	d.waitFor("the order held at the broker", 5*time.Second, func() bool { return len(d.sim.HeldOrders()) == 1 })
	if err := d.sim.TransmitHeld(res.Order.OrderID); err != nil {
		t.Fatal(err)
	}
	d.waitFor("the transmitted order in the record", 10*time.Second, func() bool {
		o := d.srv.orders.orderStaging.snapshot().Orders
		return len(o) == 1 && o[0].State == rpc.StagedOrderTransmitted
	})
	if strings.Contains(d.log.String(), "record broker order ID") {
		t.Fatalf("the log says the record failed:\n%s", tail(d.log.String(), 2000))
	}
}
