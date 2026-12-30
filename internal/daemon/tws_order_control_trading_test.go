// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/settingsdoc"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// twsControlRig is a paper daemon with the control enabled, one manual TWS
// order working at the broker, the ordinary cancel path fenced off, and the
// client-0 run replaced by a seam that records what it was asked.
type twsControlRig struct {
	srv           *Server
	runs          []twsControlRun
	ordinary      int
	receipt       ibkrlib.TWSOrderControlReceipt
	runErr        error
	inventoryDown bool
	outsideRTH    bool // the manual order carries the outside-regular-hours mark
}

type twsControlRun struct {
	cfg         ibkrlib.TWSOrderControlConfig
	action      string
	target      ibkrlib.TWSOrderControlTarget
	replacement ibkrlib.TWSOrderControlReplacement
}

func newTWSControlRig(t *testing.T) *twsControlRig {
	t.Helper()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	store := newStoredPlatformSettings(t)
	srv.policies.platformSettings = store
	if err := enableTWSOrderControl(t, srv, rpc.OrderOriginHumanTTY); err != nil {
		t.Fatalf("enable: %v", err)
	}
	rig := &twsControlRig{srv: srv, receipt: ibkrlib.TWSOrderControlReceipt{Outcome: ibkrlib.TWSOrderControlConfirmed, BoundOrderID: 7, BrokerStatus: "Cancelled"}}
	srv.testSeams.orderCancelBroker = func(context.Context, int) error {
		rig.ordinary++
		return errors.New("the ordinary cancel path must not carry a TWS order")
	}
	srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
		scope := stateio.BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}
		if rig.inventoryDown {
			return ibkrlib.OpenOrderSnapshot{}, scope, errBrokerOpenOrderInventoryUnavailable
		}
		return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow(), Orders: []ibkrlib.OrderLifecycleEvent{{
			Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 0, PermID: 31, ClientID: 0, ClientIDPresent: true, Status: "Submitted",
			Symbol: "AAPL", SecType: "STK", ConID: 265598, Exchange: "SMART", Currency: "USD", LocalSymbol: "AAPL", TradingClass: "NMS",
			Action: rpc.OrderActionBuy, TotalQuantity: 100, OrderType: rpc.OrderTypeLMT, LimitPrice: 150, TIF: rpc.OrderTIFDay, Account: "DU1234567", OutsideRth: rig.outsideRTH,
		}}}, scope, nil
	}
	srv.testSeams.twsOrderControlRun = func(_ context.Context, cfg ibkrlib.TWSOrderControlConfig, action string, target ibkrlib.TWSOrderControlTarget, replacement ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error) {
		rig.runs = append(rig.runs, twsControlRun{cfg, action, target, replacement})
		receipt := rig.receipt
		receipt.Action, receipt.PermID = action, target.PermID
		receipt.Bound = ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: receipt.BoundOrderID, PermID: target.PermID, ClientIDPresent: true,
			Symbol: target.Symbol, SecType: target.SecType, Action: target.Action, TotalQuantity: target.Quantity, OrderType: target.OrderType, LimitPrice: target.LimitPrice, TIF: target.TIF, Status: receipt.BrokerStatus}
		return receipt, rig.runErr
	}
	return rig
}

func twsControlTestParams(requestID string) rpc.OrderTWSControlParams {
	return rpc.OrderTWSControlParams{RequestID: requestID, PermID: 31, Origin: rpc.OrderOriginPairedDevice,
		Terms: rpc.OrderTWSControlTerms{ConID: 265598, Symbol: "AAPL", SecType: "STK", Action: rpc.OrderActionBuy, Quantity: 100, OrderType: rpc.OrderTypeLMT, LimitPrice: 150, TIF: rpc.OrderTIFDay}}
}

// A confirmed cancel: the gates pass, the inventory row matches the reviewed
// terms, the client-0 run gets the daemon's endpoint and account and the
// order's exact terms, both journal rows exist, the paper proof is recorded,
// and the ordinary cancel path is never touched.
func TestTWSOrderControlCancelRunsOnceAndRecordsTheProof(t *testing.T) {
	rig := newTWSControlRig(t)
	res, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlCancel, twsControlTestParams("desk-1"))
	if err != nil {
		t.Fatalf("cancel: %v", err)
	}
	if !res.Accepted || res.Outcome != rpc.TWSOrderControlOutcomeConfirmed || res.BoundOrderID != 7 || res.ClientID != 0 || !res.BoundFromTWS ||
		res.Origin != rpc.OrderOriginPairedDevice || res.Mode != rpc.AccountModePaper || res.Account != "DU1234567" || res.Order == nil || res.Order.PermID != 31 {
		t.Fatalf("result = %+v, want a confirmed client-0 cancel of perm 31", res)
	}
	if res.PaperProvenAt.IsZero() || !strings.Contains(res.Message, "confirmed the cancel") {
		t.Fatalf("result proof=%v message=%q, want the paper proof and a confirmation", res.PaperProvenAt, res.Message)
	}
	if len(rig.runs) != 1 || rig.ordinary != 0 {
		t.Fatalf("runs=%d ordinary cancels=%d, want one control run and no ordinary cancel", len(rig.runs), rig.ordinary)
	}
	run := rig.runs[0]
	if run.cfg.Host != "127.0.0.1" || run.cfg.Port != 4002 || run.cfg.Mode != rpc.AccountModePaper || run.cfg.Account != "DU1234567" || run.action != ibkrlib.TWSOrderControlCancel {
		t.Fatalf("run cfg=%+v action=%s, want the daemon's paper endpoint and account", run.cfg, run.action)
	}
	if run.target.PermID != 31 || run.target.ConID != 265598 || run.target.Symbol != "AAPL" || run.target.Quantity != 100 || run.target.LimitPrice != 150 || run.target.TIF != rpc.OrderTIFDay {
		t.Fatalf("run target = %+v, want the inventory row's terms", run.target)
	}
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}
	var request twsOrderControlRequestRow
	if ok, err := rig.srv.twsOrderControlEvent(context.Background(), twsOrderControlKey(scope, "request", "desk-1"), &request); err != nil || !ok ||
		request.Bound != twsOrderControlJournalOrigin || request.Origin != rpc.OrderOriginPairedDevice || request.Digest != res.Digest {
		t.Fatalf("request row ok=%t err=%v row=%+v, want bound_from_tws under the paired-device origin", ok, err, request)
	}
	var outcome twsOrderControlOutcomeRow
	if ok, err := rig.srv.twsOrderControlEvent(context.Background(), twsOrderControlKey(scope, "outcome", "desk-1"), &outcome); err != nil || !ok || outcome.Outcome != rpc.TWSOrderControlOutcomeConfirmed || outcome.BoundOrderID != 7 {
		t.Fatalf("outcome row ok=%t err=%v row=%+v, want confirmed on bound order 7", ok, err, outcome)
	}
	if avail := rig.srv.twsOrderControlAvailability(rpc.AccountModeLive); !avail.Available || avail.PaperProvenAt.IsZero() {
		t.Fatalf("live availability after the paper proof = %+v, want available", avail)
	}
}

// The request ends as TWS confirms its cancel. The outcome and the paper proof
// are recorded all the same, and a repeat answers from the record.
func TestTWSOrderControlRecordsTheOutcomeOfAnEndedRequest(t *testing.T) {
	rig := newTWSControlRig(t)
	ctx, end := context.WithCancel(t.Context())
	run := rig.srv.testSeams.twsOrderControlRun
	rig.srv.testSeams.twsOrderControlRun = func(ctx context.Context, cfg ibkrlib.TWSOrderControlConfig, action string, target ibkrlib.TWSOrderControlTarget, change ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error) {
		defer end()
		return run(ctx, cfg, action, target, change)
	}
	res, err := rig.srv.twsOrderControl(ctx, ibkrlib.TWSOrderControlCancel, twsControlTestParams("ended"))
	if err != nil || !res.Accepted || res.PaperProvenAt.IsZero() {
		t.Fatalf("cancel = %+v %v, want it accepted with the paper proof recorded", res, err)
	}
	again, err := rig.srv.twsOrderControl(t.Context(), ibkrlib.TWSOrderControlCancel, twsControlTestParams("ended"))
	if err != nil || again.Outcome != rpc.TWSOrderControlOutcomeConfirmed || len(rig.runs) != 1 {
		t.Fatalf("repeat = %+v %v after %d runs, want the recorded confirmation and one run", again, err, len(rig.runs))
	}
}

// A request that ended before its order was dealt with says so in plain words,
// in its answer and in the record a repeat reads. Every other cause keeps its
// own text, also one that arrives as the request ends.
func TestTWSOrderControlSaysInPlainWordsThatTheRequestEnded(t *testing.T) {
	const (
		unsent     = "The request ended before anything was sent to TWS."
		notActed   = "The request ended before the cancel or change was sent."
		unanswered = "The request was sent, but Canary stopped waiting before TWS answered. Check your open orders."
	)
	wrap := func(kind, cause error) error { return fmt.Errorf("%w: %w", kind, cause) }
	for _, tc := range []struct {
		name          string
		requestGoesOn bool
		outcome, code string
		err           error
		want          string // the error's own text when empty
	}{
		{"cancelled before the connection", false, rpc.TWSOrderControlOutcomeRefused, rpc.TWSOrderControlBlockerGate, wrap(ibkrlib.ErrTWSOrderControlGate, context.Canceled), unsent},
		{"deadline before the connection", false, rpc.TWSOrderControlOutcomeRefused, rpc.TWSOrderControlBlockerGate, wrap(ibkrlib.ErrTWSOrderControlGate, context.DeadlineExceeded), unsent},
		{"cancelled while connecting", false, rpc.TWSOrderControlOutcomeRefused, rpc.TWSOrderControlBlockerConnect, wrap(ibkrlib.ErrTWSOrderControlConnect, context.Canceled), unsent},
		{"cancelled before the answer", false, rpc.TWSOrderControlOutcomeUncertain, rpc.TWSOrderControlBlockerUncertain, wrap(ibkrlib.ErrTWSOrderControlUncertain, context.Canceled), unanswered},
		{"deadline before the answer", false, rpc.TWSOrderControlOutcomeUncertain, rpc.TWSOrderControlBlockerUncertain, wrap(ibkrlib.ErrTWSOrderControlUncertain, context.DeadlineExceeded), unanswered},

		{"the connection's own deadline", true, rpc.TWSOrderControlOutcomeRefused, rpc.TWSOrderControlBlockerConnect, wrap(ibkrlib.ErrTWSOrderControlConnect, context.DeadlineExceeded), ""},
		{"no answer in time", true, rpc.TWSOrderControlOutcomeUncertain, rpc.TWSOrderControlBlockerUncertain, wrap(ibkrlib.ErrTWSOrderControlUncertain, errors.New("no answer within 5s")), ""},
		{"a gate's reason", false, rpc.TWSOrderControlOutcomeRefused, rpc.TWSOrderControlBlockerGate, wrap(ibkrlib.ErrTWSOrderControlGate, errors.New("the order belongs to another account")), ""},
		{"a broker refusal", false, rpc.TWSOrderControlOutcomeRefused, rpc.TWSOrderControlBlockerBrokerRefused, wrap(ibkrlib.ErrTWSOrderControlRefused, errors.New("201 rejected")), ""},
		// The bind may have reached TWS and bound the order; the cancel has not.
		{"cancelled during the bind", false, rpc.TWSOrderControlOutcomeRefused, rpc.TWSOrderControlBlockerBind, wrap(ibkrlib.ErrTWSOrderControlBind, context.Canceled), notActed},
		{"deadline during the bind", false, rpc.TWSOrderControlOutcomeRefused, rpc.TWSOrderControlBlockerBind, wrap(ibkrlib.ErrTWSOrderControlBind, context.DeadlineExceeded), notActed},
		{"cancelled after the bind, before the send", false, rpc.TWSOrderControlOutcomeRefused, rpc.TWSOrderControlBlockerBrokerRefused, wrap(ibkrlib.ErrTWSOrderControlRefused, ibkrlib.WithSendDisposition(context.Canceled, ibkrlib.SendDispositionDefinitelyUnsent)), notActed},
		{"the bind's own deadline", true, rpc.TWSOrderControlOutcomeRefused, rpc.TWSOrderControlBlockerBind, wrap(ibkrlib.ErrTWSOrderControlBind, errors.New("no openOrderEnd within 10s")), ""},
		// Nothing proves that this frame left.
		{"cancelled inside the send", false, rpc.TWSOrderControlOutcomeUncertain, rpc.TWSOrderControlBlockerUncertain, wrap(ibkrlib.ErrTWSOrderControlUncertain, ibkrlib.WithSendDisposition(context.Canceled, ibkrlib.SendDispositionUnknown)), ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newTWSControlRig(t)
			ctx, end := context.WithCancel(t.Context())
			defer end()
			rig.srv.testSeams.twsOrderControlRun = func(context.Context, ibkrlib.TWSOrderControlConfig, string, ibkrlib.TWSOrderControlTarget, ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error) {
				if !tc.requestGoesOn {
					end()
				}
				return ibkrlib.TWSOrderControlReceipt{Outcome: tc.outcome}, tc.err
			}
			want := tc.want
			if want == "" {
				want = tc.err.Error()
			}
			for _, from := range []string{"answer", "record"} {
				res, err := rig.srv.twsOrderControl(ctx, ibkrlib.TWSOrderControlCancel, twsControlTestParams("ended"))
				if err != nil || res.Outcome != tc.outcome || len(res.Blockers) != 1 || res.Blockers[0].Code != tc.code {
					t.Fatalf("%s = %+v %v, want %s with %s", from, res, err, tc.outcome, tc.code)
				}
				if res.Message != want || res.Blockers[0].Message != want {
					t.Errorf("%s says %q, blocker %q, want %q", from, res.Message, res.Blockers[0].Message, want)
				}
				ctx = t.Context() // the repeat is a request of its own
			}
		})
	}
}

// A change carries the replacement to the run and is journaled with it.
func TestTWSOrderControlModifyCarriesTheReplacement(t *testing.T) {
	rig := newTWSControlRig(t)
	rig.receipt.BrokerStatus = "Submitted"
	p := twsControlTestParams("desk-2")
	p.Replacement = &rpc.OrderTWSControlReplacement{Quantity: 60, LimitPrice: 149.5}
	res, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlModify, p)
	if err != nil || !res.Accepted || res.Outcome != rpc.TWSOrderControlOutcomeConfirmed || res.Action != ibkrlib.TWSOrderControlModify {
		t.Fatalf("modify res=%+v err=%v, want a confirmed change", res, err)
	}
	if len(rig.runs) != 1 || rig.runs[0].replacement != (ibkrlib.TWSOrderControlReplacement{Quantity: 60, LimitPrice: 149.5}) {
		t.Fatalf("runs = %+v, want one modify with qty 60 at 149.5", rig.runs)
	}
}

// A repeat of the same request answers from the journal and runs nothing;
// the same request id with another intent is refused.
func TestTWSOrderControlReplayAnswersFromTheJournal(t *testing.T) {
	rig := newTWSControlRig(t)
	first, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlCancel, twsControlTestParams("desk-3"))
	if err != nil || !first.Accepted {
		t.Fatalf("first: res=%+v err=%v", first, err)
	}
	again, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlCancel, twsControlTestParams("desk-3"))
	if err != nil || !again.Accepted || again.Outcome != first.Outcome || again.BoundOrderID != first.BoundOrderID || again.Digest != first.Digest {
		t.Fatalf("replay res=%+v err=%v, want the first outcome %+v", again, err, first)
	}
	if len(rig.runs) != 1 {
		t.Fatalf("runs = %d after a replay, want one", len(rig.runs))
	}
	other := twsControlTestParams("desk-3")
	other.Terms.LimitPrice = 151
	conflict, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlCancel, other)
	if err != nil || conflict.Accepted || conflict.Outcome != rpc.TWSOrderControlOutcomeRefused || len(conflict.Blockers) == 0 || conflict.Blockers[0].Code != rpc.TWSOrderControlBlockerRequestReplay {
		t.Fatalf("conflict res=%+v err=%v, want a request-conflict refusal", conflict, err)
	}
	if len(rig.runs) != 1 {
		t.Fatalf("runs = %d after a conflicting replay, want one", len(rig.runs))
	}
}

// An uncertain run is reported uncertain, journaled as such, and a repeat
// says so again without a second run; no paper proof is recorded.
func TestTWSOrderControlUncertainIsNeverRetried(t *testing.T) {
	rig := newTWSControlRig(t)
	rig.receipt = ibkrlib.TWSOrderControlReceipt{Outcome: ibkrlib.TWSOrderControlUncertain, BoundOrderID: 7}
	rig.runErr = ibkrlib.ErrTWSOrderControlUncertain
	res, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlCancel, twsControlTestParams("desk-4"))
	if err != nil || res.Accepted || res.Outcome != rpc.TWSOrderControlOutcomeUncertain || res.BoundOrderID != 7 || len(res.Blockers) == 0 || res.Blockers[0].Code != rpc.TWSOrderControlBlockerUncertain || !res.PaperProvenAt.IsZero() {
		t.Fatalf("res=%+v err=%v, want an uncertain outcome without a proof", res, err)
	}
	again, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlCancel, twsControlTestParams("desk-4"))
	if err != nil || again.Outcome != rpc.TWSOrderControlOutcomeUncertain || len(rig.runs) != 1 {
		t.Fatalf("replay res=%+v err=%v runs=%d, want uncertain again without a run", again, err, len(rig.runs))
	}
	if avail := rig.srv.twsOrderControlAvailability(rpc.AccountModeLive); avail.Available {
		t.Fatalf("live availability after an uncertain paper outcome = %+v, want proof still required", avail)
	}
}

// Refusals before the run: the control off, a broker refusal, an inventory
// that cannot be read, an order that changed since review, and an order
// that is not there. None runs, none journals a proof.
func TestTWSOrderControlRefusesBeforeTheRun(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*twsControlRig, *rpc.OrderTWSControlParams)
		code    string
		runs    int
	}{
		{"control off", func(rig *twsControlRig, _ *rpc.OrderTWSControlParams) {
			patch := map[string]json.RawMessage{"trading": json.RawMessage(`{"tws_order_control":{"enabled":false}}`)}
			if err := rig.srv.applyPlatformSettingsPatch(context.Background(), patch, rpc.OrderOriginHumanTTY); err != nil {
				t.Fatal(err)
			}
		}, rpc.TWSOrderControlBlockerOff, 0},
		{"inventory unavailable", func(rig *twsControlRig, _ *rpc.OrderTWSControlParams) { rig.inventoryDown = true }, rpc.TWSOrderControlBlockerInventory, 0},
		{"terms changed", func(_ *twsControlRig, p *rpc.OrderTWSControlParams) { p.Terms.LimitPrice = 151 }, rpc.TWSOrderControlBlockerChanged, 0},
		{"not found", func(_ *twsControlRig, p *rpc.OrderTWSControlParams) { p.PermID = 99 }, rpc.TWSOrderControlBlockerNotFound, 0},
		{"broker refused", func(rig *twsControlRig, _ *rpc.OrderTWSControlParams) {
			rig.receipt = ibkrlib.TWSOrderControlReceipt{Outcome: ibkrlib.TWSOrderControlRefused, BoundOrderID: 7, BrokerCode: 161}
			rig.runErr = ibkrlib.ErrTWSOrderControlRefused
		}, rpc.TWSOrderControlBlockerBrokerRefused, 1},
		{"slot busy", func(rig *twsControlRig, _ *rpc.OrderTWSControlParams) {
			rig.receipt = ibkrlib.TWSOrderControlReceipt{Outcome: ibkrlib.TWSOrderControlRefused}
			rig.runErr = ibkrlib.ErrTWSOrderControlSlotBusy
		}, rpc.TWSOrderControlBlockerSlotBusy, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig := newTWSControlRig(t)
			p := twsControlTestParams("desk-" + tc.name)
			tc.arrange(rig, &p)
			res, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlCancel, p)
			if err != nil || res.Accepted || res.Outcome != rpc.TWSOrderControlOutcomeRefused {
				t.Fatalf("res=%+v err=%v, want a refusal", res, err)
			}
			if len(res.Blockers) == 0 || res.Blockers[0].Code != tc.code {
				t.Fatalf("blockers = %+v, want %s first", res.Blockers, tc.code)
			}
			if len(rig.runs) != tc.runs || rig.ordinary != 0 || !res.PaperProvenAt.IsZero() {
				t.Fatalf("runs=%d ordinary=%d proof=%v, want %d runs, no ordinary cancel, no proof", len(rig.runs), rig.ordinary, res.PaperProvenAt, tc.runs)
			}
			if avail := rig.srv.twsOrderControlAvailability(rpc.AccountModeLive); avail.Available {
				t.Fatalf("live availability after a refusal = %+v, want proof still required", avail)
			}
		})
	}
}

// The freeze blocks a change and lets a cancel through, as on the ordinary
// path.
func TestTWSOrderControlHonoursTheFreeze(t *testing.T) {
	rig := newTWSControlRig(t)
	patch := map[string]json.RawMessage{"trading": json.RawMessage(`{"freeze":true}`)}
	if err := rig.srv.applyPlatformSettingsPatch(context.Background(), patch, rpc.OrderOriginHumanTTY); err != nil {
		t.Fatal(err)
	}
	p := twsControlTestParams("desk-frozen-modify")
	p.Replacement = &rpc.OrderTWSControlReplacement{Quantity: 60, LimitPrice: 149.5}
	res, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlModify, p)
	if err != nil || res.Accepted || len(rig.runs) != 0 || !strings.Contains(strings.ToLower(res.Message), "frozen") && !strings.Contains(strings.ToLower(res.Message), "freeze") {
		t.Fatalf("frozen modify res=%+v err=%v runs=%d, want a freeze refusal without a run", res, err, len(rig.runs))
	}
	res, err = rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlCancel, twsControlTestParams("desk-frozen-cancel"))
	if err != nil || !res.Accepted || len(rig.runs) != 1 {
		t.Fatalf("frozen cancel res=%+v err=%v runs=%d, want the cancel to run", res, err, len(rig.runs))
	}
}

// Untracked rows in orders.open carry the eligibility and the control status.
func TestTWSOrderControlOrdersOpenShowsEligibility(t *testing.T) {
	rig := newTWSControlRig(t)
	res, err := rig.srv.handleOrdersOpen(context.Background(), &rpc.Request{Params: []byte(`{}`)})
	if err != nil {
		t.Fatalf("orders open: %v", err)
	}
	if res.UntrackedControl != rpc.TWSOrderControlStatusAvailable || len(res.Untracked) != 1 || !res.Untracked[0].CancelEligible || !res.Untracked[0].ModifyEligible {
		t.Fatalf("orders open = control %q untracked %+v, want an eligible row under an available control", res.UntrackedControl, res.Untracked)
	}
}

// No night orders, and a change that keeps one working counts. A change to
// an order placed by hand in TWS with the outside-regular-hours mark is
// refused while US stocks are in the night session, and nothing reaches the
// wire; the cancel still runs, and so does a change in the day session or to
// an order without the mark.
func TestTWSOrderControlModifyHonoursTheNightRule(t *testing.T) {
	change := func(t *testing.T, phase marketcal.Phase, marked bool, action string) (*twsControlRig, *rpc.OrderTWSControlResult) {
		t.Helper()
		rig := newTWSControlRig(t)
		rig.outsideRTH = marked
		rig.srv.testSeams.orderStockPhaseAt = func(time.Time) (marketcal.Phase, bool) { return phase, true }
		p := twsControlTestParams("desk-night")
		if action == ibkrlib.TWSOrderControlModify {
			rig.receipt.BrokerStatus = "Submitted"
			p.Replacement = &rpc.OrderTWSControlReplacement{Quantity: 60, LimitPrice: 149.5}
		}
		res, err := rig.srv.twsOrderControl(context.Background(), action, p)
		if err != nil {
			t.Fatalf("%s: %v", action, err)
		}
		return rig, res
	}
	rig, res := change(t, marketcal.PhaseOvernight, true, ibkrlib.TWSOrderControlModify)
	if res.Accepted || res.Outcome != rpc.TWSOrderControlOutcomeRefused || len(res.Blockers) == 0 || res.Blockers[0].Code != previewOutsideHoursCode {
		t.Fatalf("night change of a marked order: res=%+v, want a refusal with %s", res, previewOutsideHoursCode)
	}
	if len(rig.runs) != 0 {
		t.Fatalf("night change of a marked order reached the wire: %d runs", len(rig.runs))
	}
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}
	var outcome twsOrderControlOutcomeRow
	if ok, err := rig.srv.twsOrderControlEvent(context.Background(), twsOrderControlKey(scope, "outcome", "desk-night"), &outcome); err != nil || !ok || outcome.Outcome != rpc.TWSOrderControlOutcomeRefused {
		t.Fatalf("refusal outcome row ok=%t err=%v row=%+v, want the refusal journaled", ok, err, outcome)
	}
	for _, tc := range []struct {
		name   string
		phase  marketcal.Phase
		marked bool
		action string
	}{
		{"night cancel of a marked order", marketcal.PhaseOvernight, true, ibkrlib.TWSOrderControlCancel},
		{"day change of a marked order", marketcal.PhaseRegular, true, ibkrlib.TWSOrderControlModify},
		{"night change of an unmarked order", marketcal.PhaseOvernight, false, ibkrlib.TWSOrderControlModify},
	} {
		if rig, res := change(t, tc.phase, tc.marked, tc.action); !res.Accepted || len(rig.runs) != 1 {
			t.Errorf("%s: res=%+v runs=%d, want it to run", tc.name, res, len(rig.runs))
		}
	}
}

// A change that raises the value left to fill passes what an order of that
// size would: the cap refuses it before the client-0 run, evidence that cannot
// be read refuses it, and one inside the cap carries its evidence to the
// first-byte guard, which reads the limits again. A change that leaves the
// value the same or lower asks for none of it.
func TestTWSOrderControlRaiseIsHeldToTheOrderLimits(t *testing.T) {
	raise := func(t *testing.T, capBase float64, to rpc.OrderTWSControlReplacement, readable bool) (*twsControlRig, *rpc.OrderTWSControlResult) {
		t.Helper()
		rig := newTWSControlRig(t)
		rig.receipt.BrokerStatus = "Submitted"
		installTestOrderLimits(rig.srv, testOrderLimitsTable(capBase))
		if readable {
			rig.srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(0, to.Quantity, rpc.OrderPositionEffectOpen)
		} else {
			rig.srv.testSeams.orderPreviewPositionImpact = func(context.Context, rpc.ContractParams, string, int) (rpc.OrderPositionImpact, error) {
				return rpc.OrderPositionImpact{}, errors.New("positions unavailable")
			}
		}
		p := twsControlTestParams("desk-raise")
		p.Replacement = &to
		res, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlModify, p)
		if err != nil {
			t.Fatalf("change: %v", err)
		}
		return rig, res
	}
	// The order working in TWS buys 100 at 150: 15,000 left to fill.
	for _, tc := range []struct {
		name     string
		cap      float64
		to       rpc.OrderTWSControlReplacement
		readable bool
		runs     int
	}{
		{"a raise past the cap", 20_000, rpc.OrderTWSControlReplacement{Quantity: 100, LimitPrice: 250}, true, 0},
		{"a raise inside the cap", 20_000, rpc.OrderTWSControlReplacement{Quantity: 100, LimitPrice: 160}, true, 1},
		{"fewer shares at a price that raises the value", 20_000, rpc.OrderTWSControlReplacement{Quantity: 60, LimitPrice: 400}, true, 0},
		{"a raise with positions unreadable", 20_000, rpc.OrderTWSControlReplacement{Quantity: 100, LimitPrice: 160}, false, 0},
		{"a lower price on an order already past the cap", 10_000, rpc.OrderTWSControlReplacement{Quantity: 100, LimitPrice: 149}, false, 1},
		{"fewer shares at a higher price, less value", 10_000, rpc.OrderTWSControlReplacement{Quantity: 60, LimitPrice: 200}, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rig, res := raise(t, tc.cap, tc.to, tc.readable)
			if len(rig.runs) != tc.runs || res.Accepted != (tc.runs == 1) {
				t.Fatalf("runs=%d accepted=%v message=%q, want %d runs", len(rig.runs), res.Accepted, res.Message, tc.runs)
			}
			if tc.runs == 0 && (len(res.Blockers) == 0 || res.Blockers[0].Code != previewRiskLimitCode || !strings.Contains(res.Message, "nothing was sent")) {
				t.Fatalf("refusal %+v, want %s and that nothing was sent", res.Blockers, previewRiskLimitCode)
			}
		})
	}

	// The cap falls between admission and the send.
	rig := newTWSControlRig(t)
	installTestOrderLimits(rig.srv, testOrderLimitsTable(20_000))
	rig.srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(0, 100, rpc.OrderPositionEffectOpen)
	var atSend error
	rig.srv.testSeams.twsOrderControlRun = func(_ context.Context, cfg ibkrlib.TWSOrderControlConfig, _ string, _ ibkrlib.TWSOrderControlTarget, _ ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error) {
		installTestOrderLimits(rig.srv, testOrderLimitsTable(10_000))
		guard, release := cfg.NewWireGuard()
		defer release()
		atSend = guard()
		return ibkrlib.TWSOrderControlReceipt{Outcome: ibkrlib.TWSOrderControlRefused}, ibkrlib.ErrTWSOrderControlGate
	}
	p := twsControlTestParams("desk-raise")
	p.Replacement = &rpc.OrderTWSControlReplacement{Quantity: 100, LimitPrice: 160}
	if _, err := rig.srv.twsOrderControl(context.Background(), ibkrlib.TWSOrderControlModify, p); err != nil {
		t.Fatalf("change: %v", err)
	}
	if atSend == nil || !strings.Contains(atSend.Error(), "exceeds the order cap in force") {
		t.Fatalf("first-byte guard after the cap was lowered: %v, want the cap's refusal", atSend)
	}
}

// A settings write that lands between the last check and the end of the send
// waits for the send, for a cancel as for a change: the guard's lease covers
// the send, and only release ends it.
func TestTWSOrderControlLeaseHoldsSettingsThroughTheSend(t *testing.T) {
	for _, action := range []string{ibkrlib.TWSOrderControlCancel, ibkrlib.TWSOrderControlModify} {
		t.Run(action, func(t *testing.T) {
			rig := newTWSControlRig(t)
			var guardErr error
			var during, after bool
			written := make(chan error, 1)
			rig.srv.testSeams.twsOrderControlRun = func(_ context.Context, cfg ibkrlib.TWSOrderControlConfig, _ string, target ibkrlib.TWSOrderControlTarget, _ ibkrlib.TWSOrderControlReplacement) (ibkrlib.TWSOrderControlReceipt, error) {
				guard, release := cfg.NewWireGuard()
				guardErr = guard()
				store := rig.srv.policies.platformSettings
				go func() {
					written <- store.updateWithAudit(context.Background(), time.Now(), rpc.OrderOriginHumanTTY, []string{"trading.tws_order_control.enabled"}, func(next *settingsdoc.Data) error {
						next.Trading.TWSOrderControl.Enabled = new(false)
						return nil
					})
				}()
				select { // the send
				case err := <-written:
					during = true
					written <- err
				case <-time.After(100 * time.Millisecond):
				}
				release()
				select {
				case err := <-written:
					after = err == nil
				case <-time.After(5 * time.Second):
				}
				return ibkrlib.TWSOrderControlReceipt{Outcome: ibkrlib.TWSOrderControlRefused, PermID: target.PermID}, ibkrlib.ErrTWSOrderControlGate
			}
			params := twsControlTestParams("desk-lease-" + action)
			if action == ibkrlib.TWSOrderControlModify {
				params.Replacement = &rpc.OrderTWSControlReplacement{Quantity: 60, LimitPrice: 149.5}
			}
			if _, err := rig.srv.twsOrderControl(t.Context(), action, params); err != nil {
				t.Fatal(err)
			}
			if guardErr != nil {
				t.Fatalf("the guard refused: %v", guardErr)
			}
			if during {
				t.Error("the switch changed between the check and the end of the send")
			}
			if !after {
				t.Error("the settings write did not go through once the send was over")
			}
		})
	}
}
