// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v3/internal/config"
	"github.com/osauer/canary/v3/internal/discover"
	"github.com/osauer/canary/v3/internal/risk"
	"github.com/osauer/canary/v3/internal/rpc"
	ibkrlib "github.com/osauer/canary/v3/pkg/ibkr"
)

// newOrderStagingTestServer is a daemon as a fresh install leaves it: trading
// not enabled in config.toml, no account pinned there, TWS on its paper port.
// sent collects what reaches the stage-only sender.
func newOrderStagingTestServer(t *testing.T) (*Server, *[]*ibkrlib.RawOrder) {
	t.Helper()
	srv := newOrderPreviewTestServer(t, config.Trading{})
	srv.cfg.Gateway = config.Gateway{Host: "127.0.0.1", Port: new(7497)}
	srv.endpoint = discover.Endpoint{Host: "127.0.0.1", Port: 7497, ClientID: 15, Account: "DU1234567", PortOrigin: discover.OriginPinned}
	srv.orderStaging = &orderStagingStore{}
	srv.orderPreviewQuote = fixedPreviewQuote(100, 101)
	srv.orderPreviewPositionImpact = fixedPreviewPosition(0, 1, rpc.OrderPositionEffectOpen)
	srv.orderPreviewWhatIf = func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
		return rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true,
			Margin: &rpc.OrderMarginImpact{MaxCommission: new(1.0), CommissionCurrency: "USD"}}, nil
	}
	sent := &[]*ibkrlib.RawOrder{}
	nextID := 100
	srv.orderStageBroker = func(_ context.Context, _ *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
		nextID++
		order.OrderID = nextID
		*sent = append(*sent, order)
		return nil
	}
	return srv, sent
}

func stageReview(t *testing.T, srv *Server) *rpc.OrderPreviewResult {
	t.Helper()
	return stageReviewOf(t, srv, "SYNTHB")
}

func stageReviewOf(t *testing.T, srv *Server, symbol string) *rpc.OrderPreviewResult {
	t.Helper()
	res, err := srv.previewOrder(t.Context(), rpc.OrderPreviewParams{
		Action: "buy", Contract: rpc.ContractParams{Symbol: symbol, SecType: "STK"}, Quantity: 1, LimitPrice: new(100.0), Stage: true,
	})
	if err != nil {
		t.Fatalf("staging review: %v", err)
	}
	return res
}

// A fresh install stages an order: the first review ties staging to the
// connected account, the token has the stage scope, and the order reaches
// the stage-only sender and the record.
func TestStageOrderOnAFreshInstall(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	if got := srv.tradingStatus(srv.endpoint).Mode; got != config.TradingModeDisabled {
		t.Fatalf("placing gate mode = %q, want disabled", got)
	}
	review := stageReview(t, srv)
	if review.PreviewTokenScope != rpc.OrderTokenScopeStage || !review.SubmitEligible {
		t.Fatalf("review scope = %q, eligible = %v; want a stage token", review.PreviewTokenScope, review.SubmitEligible)
	}
	if pin := srv.orderStaging.snapshot().PinAccount; pin != "" {
		t.Fatalf("a review tied staging to %q; only staging an order may", pin)
	}
	res, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: rpc.OrderOriginAgent})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if d := srv.orderStaging.snapshot(); d.PinAccount != "DU1234567" || d.PinnedBy != rpc.OrderOriginAgent {
		t.Fatalf("staging tied to %q by %q, want the connected account by the staging origin", d.PinAccount, d.PinnedBy)
	}
	if len(*sent) != 1 || !res.Staged || res.Order.OrderID != (*sent)[0].OrderID || res.Order.State != rpc.StagedOrderWaiting || res.Waiting != 1 {
		t.Fatalf("result = %+v with %d sent, want one waiting order", res, len(*sent))
	}
	if o := (*sent)[0]; o.Action != "BUY" || o.TotalQty != 1 || o.OrderType != "LMT" || o.LmtPrice != 100 || o.TIF != "DAY" || o.Account != "DU1234567" {
		t.Fatalf("order sent = %+v", o)
	}
	if !strings.Contains(res.Where, "Transmit") {
		t.Fatalf("result does not say where the order waits: %q", res.Where)
	}
	// The placing gate is unchanged by staging.
	if got := srv.tradingStatus(srv.endpoint).Mode; got != config.TradingModeDisabled {
		t.Fatalf("placing gate mode after staging = %q, want disabled", got)
	}
}

// A stage token places nothing, and a placing token stages nothing.
func TestStageTokenAndPlaceTokenDoNotCross(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	// On a configuration that enables trading the gates coincide; the scope
	// alone must keep the tokens apart.
	srv.cfg.Trading.Mode = config.TradingModePaper
	srv.cfg.Gateway.Account, srv.cfg.Gateway.ClientID = "DU1234567", new(15)
	review := stageReview(t, srv)
	if _, err := srv.verifyPreviewTokenForPlace(review.PreviewToken); err == nil || !strings.Contains(err.Error(), "cannot be used for place") {
		t.Fatalf("a stage token on the placing path: %v, want a scope refusal", err)
	}
	place, err := srv.previewOrder(t.Context(), rpc.OrderPreviewParams{
		Action: "buy", Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK"}, Quantity: 1, LimitPrice: new(100.0),
	})
	if err != nil {
		t.Fatalf("placing review: %v", err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: place.PreviewToken}); err == nil || !strings.Contains(err.Error(), "cannot be used to stage") {
		t.Fatalf("a placing token on the staging path: %v, want a scope refusal", err)
	}
	if len(*sent) != 0 {
		t.Fatalf("%d orders sent", len(*sent))
	}
}

// One review stages one order.
func TestStageOrderRefusesAReplay(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	review := stageReview(t, srv)
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); err == nil || !strings.Contains(err.Error(), "already staged") {
		t.Fatalf("second use of the review: %v, want a refusal", err)
	}
	if len(*sent) != 1 {
		t.Fatalf("%d orders sent, want 1", len(*sent))
	}
}

// The caps come from the risk policy: the waiting cap, then the daily cap,
// and a transmitted order frees a waiting slot.
func TestStageOrderHoldsThePolicyCaps(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	setTestOrderLimits(srv, func(o *risk.ConstitutionOrderLimits) { o.MaxStagedWaiting, o.MaxStagedPerDay = new(2), new(3) })
	n := 0
	stage := func() error {
		// One order per instrument may wait, so each takes its own.
		n++
		_, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReviewOf(t, srv, "SYNTH"+string(rune('A'+n))).PreviewToken})
		return err
	}
	for i := range 2 {
		if err := stage(); err != nil {
			t.Fatalf("order %d: %v", i+1, err)
		}
	}
	if err := stage(); err == nil || !strings.Contains(err.Error(), "max_staged_waiting") {
		t.Fatalf("third waiting order: %v, want the waiting cap", err)
	}
	// A person transmits the first: the broker reports it under its reference.
	first := srv.orderStaging.snapshot().Orders[0]
	srv.noteStagedOrderLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: first.OrderID,
		ClientID: 15, ClientIDPresent: true, OrderRef: first.OrderRef, Status: "Submitted"}, "DU1234567")
	if got := srv.orderStaging.snapshot().Orders[0]; got.State != rpc.StagedOrderTransmitted || got.BrokerStatus != "Submitted" {
		t.Fatalf("record after transmit = %+v", got)
	}
	if err := stage(); err != nil {
		t.Fatalf("order after a transmit: %v", err)
	}
	if err := stage(); err == nil || !strings.Contains(err.Error(), "max_staged_waiting") && !strings.Contains(err.Error(), "max_staged_per_day") {
		t.Fatalf("fourth order: %v, want a cap", err)
	}
	// With room to wait, the daily cap is what refuses.
	setTestOrderLimits(srv, func(o *risk.ConstitutionOrderLimits) { o.MaxStagedWaiting = new(10) })
	if err := stage(); err == nil || !strings.Contains(err.Error(), "max_staged_per_day") {
		t.Fatalf("order past the daily cap: %v, want the daily cap", err)
	}
	if len(*sent) != 3 {
		t.Fatalf("%d orders sent, want 3", len(*sent))
	}
	// Unwritten caps refuse staging.
	setTestOrderLimits(srv, func(o *risk.ConstitutionOrderLimits) { o.MaxStagedWaiting = nil })
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReviewOf(t, srv, "SYNTHZ").PreviewToken}); err == nil || !strings.Contains(err.Error(), "max_staged_waiting") {
		t.Fatalf("staging without a written cap: %v", err)
	}
}

// Switched off, nothing is reviewed or staged, and a token minted while it
// was on is refused; switching on again restores it.
func TestStagingSwitch(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	review := stageReview(t, srv)
	set := func(on bool) *rpc.StagingStatus {
		t.Helper()
		status, err := srv.setStaging(t.Context(), rpc.StagingSetParams{Enabled: on, Origin: rpc.OrderOriginAgent})
		if err != nil {
			t.Fatalf("switch: %v", err)
		}
		return status
	}
	if status := set(false); status.Enabled || status.Refusal == "" {
		t.Fatalf("status after off = %+v", status)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); !errors.Is(err, errOrderStagingOff) {
		t.Fatalf("stage while off: %v", err)
	}
	if _, err := srv.previewOrder(t.Context(), rpc.OrderPreviewParams{Action: "buy", Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK"}, Quantity: 1, LimitPrice: new(100.0), Stage: true}); err == nil || !strings.Contains(err.Error(), "switched off") {
		t.Fatalf("review while off: %v", err)
	}
	if status := set(true); !status.Enabled || status.Refusal != "" || status.Account != "" || status.MaxWaiting != 5 || status.MaxPerDay != 20 {
		t.Fatalf("status after on = %+v; an assistant's switch ties staging to no account", status)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); err != nil {
		t.Fatalf("stage after on: %v", err)
	}
	if status := srv.stagingStatusView(); status.Account != "DU1234567" || status.AccountFrom != "staging" {
		t.Fatalf("status after the first staged order = %+v", status)
	}
	if len(*sent) != 1 {
		t.Fatalf("%d orders sent, want 1", len(*sent))
	}
}

// The freeze refuses staging like every other new broker write.
func TestStageOrderRefusedWhileFrozen(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	review := stageReview(t, srv)
	srv.platformSettings = &platformSettingsStore{data: platformSettingsData{Version: platformSettingsDocVersion}}
	srv.platformSettings.data.Trading.Freeze = new(true)
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); !errors.Is(err, errTradingFrozen) {
		t.Fatalf("stage while frozen: %v, want the freeze", err)
	}
	if len(*sent) != 0 {
		t.Fatalf("%d orders sent while frozen", len(*sent))
	}
}

// Only a plain stock limit day order is reviewed for staging.
func TestStageReviewRefusesOtherShapes(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	base := func() rpc.OrderPreviewParams {
		return rpc.OrderPreviewParams{Action: "buy", Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK"}, Quantity: 1, LimitPrice: new(100.0), Stage: true}
	}
	for name, mutate := range map[string]func(*rpc.OrderPreviewParams){
		"no limit":      func(p *rpc.OrderPreviewParams) { p.LimitPrice = nil },
		"good till":     func(p *rpc.OrderPreviewParams) { p.TIF = "GTC" },
		"outside hours": func(p *rpc.OrderPreviewParams) { p.OutsideRTH = true },
		"trail":         func(p *rpc.OrderPreviewParams) { p.OrderType = "TRAIL" },
		"option": func(p *rpc.OrderPreviewParams) {
			p.Contract = rpc.ContractParams{Symbol: "SYNTHB", SecType: "OPT", Expiry: "20260619", Strike: 100, Right: "C"}
		},
	} {
		p := base()
		mutate(&p)
		if _, err := srv.previewOrder(t.Context(), p); err == nil {
			t.Errorf("%s: reviewed for staging", name)
		}
	}
}

// A send that certainly wrote nothing leaves no record; one that may have
// written keeps it, so the order still counts.
func TestStageOrderRecordFollowsTheSend(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	srv.orderStageBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
		return ibkrlib.WithSendDisposition(errors.New("socket closed"), ibkrlib.SendDispositionDefinitelyUnsent)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err == nil {
		t.Fatal("an unsent order reported staged")
	}
	if n := len(srv.orderStaging.snapshot().Orders); n != 0 {
		t.Fatalf("%d records after a definite non-send", n)
	}
	if pin := srv.orderStaging.snapshot().PinAccount; pin != "" {
		t.Fatalf("an order that was not sent left staging tied to %q", pin)
	}
	srv.orderStageBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
		return ibkrlib.WithSendDisposition(errors.New("write interrupted"), ibkrlib.SendDispositionMayHaveWritten)
	}
	srv.orderStageBroker = func(_ context.Context, _ *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
		order.OrderID = 77
		return ibkrlib.WithSendDisposition(errors.New("write interrupted"), ibkrlib.SendDispositionMayHaveWritten)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err == nil || !strings.Contains(err.Error(), "may have reached TWS") {
		t.Fatalf("an uncertain send: %v", err)
	}
	// The record keeps the claimed order ID, so a later broker report finds it.
	if orders := srv.orderStaging.snapshot().Orders; len(orders) != 1 || orders[0].OrderID != 77 {
		t.Fatalf("records after an uncertain send = %+v, want one with its order ID", orders)
	}
}

// IB Gateway has no order window, so nothing is staged into it.
func TestStagingRefusedOnIBGateway(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	srv.cfg.Gateway.Port, srv.endpoint.Port = new(4001), 4001
	if _, err := srv.previewOrder(t.Context(), rpc.OrderPreviewParams{Action: "buy", Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK"}, Quantity: 1, LimitPrice: new(100.0), Stage: true}); err == nil || !strings.Contains(err.Error(), "IB Gateway") {
		t.Fatalf("review on IB Gateway: %v", err)
	}
}

// A staged order older than the window no longer counts as waiting.
func TestStagedOrderCountsWithinTheWindow(t *testing.T) {
	now := time.Date(2026, 12, 15, 12, 0, 0, 0, time.UTC)
	d := orderStagingData{Orders: []rpc.StagedOrder{
		{StagedAt: now.Add(-25 * time.Hour), State: rpc.StagedOrderWaiting},
		{StagedAt: now.Add(-2 * time.Hour), State: rpc.StagedOrderWaiting},
		{StagedAt: now.Add(-time.Hour), State: rpc.StagedOrderFilled},
	}}
	if waiting, today := d.counts(now); waiting != 1 || today != 2 {
		t.Fatalf("counts = %d waiting, %d today; want 1, 2", waiting, today)
	}
}

// Staging is tied to one account at the first staged order. An assistant can
// neither move the tie nor stage while TWS is logged into another account;
// a person at a terminal moves it.
func TestStagingAccountTieIsThePersons(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	var connected atomic.Pointer[string]
	connected.Store(new("DU1234567"))
	srv.gatewayAccountForTrading = func() string { return *connected.Load() }
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken, Origin: rpc.OrderOriginAgent}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	// TWS is now logged into another account.
	connected.Store(new("U7654321"))
	srv.mu.Lock()
	srv.endpoint.Account = "U7654321"
	srv.mu.Unlock()
	review := rpc.OrderPreviewParams{Action: "buy", Contract: rpc.ContractParams{Symbol: "SYNTHC", SecType: "STK"}, Quantity: 1, LimitPrice: new(100.0), Stage: true}
	if _, err := srv.previewOrder(t.Context(), review); err == nil || !strings.Contains(err.Error(), "tied to another account") {
		t.Fatalf("review on another account: %v, want the tie refusal", err)
	}
	if status, err := srv.setStaging(t.Context(), rpc.StagingSetParams{Enabled: true, Origin: rpc.OrderOriginAgent}); err != nil || status.Account != "DU1234567" || !strings.Contains(status.Refusal, "tied to another account") {
		t.Fatalf("an assistant's switch-on: %+v, %v; the tie must stay", status, err)
	}
	if pin := srv.orderStaging.snapshot().PinAccount; pin != "DU1234567" {
		t.Fatalf("tie after an assistant's switch-on = %q", pin)
	}
	if status, err := srv.setStaging(t.Context(), rpc.StagingSetParams{Enabled: true, Origin: rpc.OrderOriginHumanTTY}); err != nil || status.Account != "U7654321" || status.Refusal != "" {
		t.Fatalf("a person's switch-on: %+v, %v; the tie must move", status, err)
	}
	if len(*sent) != 1 {
		t.Fatalf("%d orders sent, want 1", len(*sent))
	}
}

// One order per instrument may wait: a second is refused at review and at
// staging until the first is transmitted or the person says it is deleted.
func TestOneStagedOrderPerInstrumentWaits(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	first := stageReview(t, srv)
	second := stageReview(t, srv) // reviewed while nothing waits
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: first.PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: second.PreviewToken}); err == nil || !strings.Contains(err.Error(), "already waits in TWS") {
		t.Fatalf("second staged order in the instrument: %v", err)
	}
	again := rpc.OrderPreviewParams{Action: "sell", Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK"}, Quantity: 1, LimitPrice: new(100.0), Stage: true}
	if _, err := srv.previewOrder(t.Context(), again); err == nil || !strings.Contains(err.Error(), "already waits in TWS") {
		t.Fatalf("review while one waits: %v", err)
	}
	// An assistant cannot clear the waiting orders; a person can.
	if _, err := srv.clearStagedWaiting(t.Context(), rpc.StagingClearParams{Origin: rpc.OrderOriginAgent}); err == nil {
		t.Fatal("an assistant cleared the waiting orders")
	}
	status, err := srv.clearStagedWaiting(t.Context(), rpc.StagingClearParams{Origin: rpc.OrderOriginHumanTTY})
	if err != nil || status.Waiting != 0 || status.Today != 1 {
		t.Fatalf("clear = %+v, %v; want none waiting and the day's count kept", status, err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err != nil {
		t.Fatalf("stage after clear: %v", err)
	}
	if len(*sent) != 2 {
		t.Fatalf("%d orders sent, want 2", len(*sent))
	}
}

// The record follows only broker reports that name its order: by reference
// and order ID, by order ID alone once identified, never across clients,
// accounts or an order ID that has aged out. A broker refusal ends it.
func TestStagedOrderRecordFollowsOnlyItsOwnReports(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	rec := srv.orderStaging.snapshot().Orders[0]
	state := func() rpc.StagedOrder { return srv.orderStaging.snapshot().Orders[0] }
	open := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: rec.OrderID, ClientID: 15, ClientIDPresent: true, OrderRef: rec.OrderRef, Status: "Submitted"}
	status := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventStatus, OrderID: rec.OrderID, ClientID: 15, ClientIDPresent: true, Status: "Filled", Filled: 1}

	for name, ev := range map[string]ibkrlib.OrderLifecycleEvent{
		"a status before any openOrder":  status,
		"another client's order":         func() ibkrlib.OrderLifecycleEvent { e := open; e.ClientID = 0; return e }(),
		"another reference on the ID":    func() ibkrlib.OrderLifecycleEvent { e := open; e.OrderRef = "hand-order"; return e }(),
		"another account":                func() ibkrlib.OrderLifecycleEvent { e := open; e.Account = "U7654321"; return e }(),
		"a broker notice, not a refusal": {Type: ibkrlib.OrderLifecycleEventError, OrderID: rec.OrderID, ErrorCode: 2109},
		"a warning for the staged line":  {Type: ibkrlib.OrderLifecycleEventError, Staged: true, OrderID: rec.OrderID, ErrorCode: 404},
	} {
		srv.noteStagedOrderLifecycle(ev, "DU1234567")
		if got := state(); got.State != rpc.StagedOrderWaiting {
			t.Fatalf("%s moved the record to %q", name, got.State)
		}
	}
	srv.noteStagedOrderLifecycle(open, "DU1234567")
	if got := state(); got.State != rpc.StagedOrderTransmitted {
		t.Fatalf("after its openOrder = %+v", got)
	}
	srv.noteStagedOrderLifecycle(status, "DU1234567")
	if got := state(); got.State != rpc.StagedOrderFilled || got.BrokerStatus != "Filled" {
		t.Fatalf("after its fill = %+v", got)
	}

	// A broker refusal ends an order the broker has reported, and no other:
	// an error names an order by ID alone, which another client's order can
	// share, so a waiting record does not move on it.
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReviewOf(t, srv, "SYNTHC").PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	refused := srv.orderStaging.snapshot().Orders[1]
	refusal := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventError, OrderID: refused.OrderID, ErrorCode: 201, Message: "broker prose"}
	srv.noteStagedOrderLifecycle(refusal, "DU1234567")
	if got := srv.orderStaging.snapshot().Orders[1]; got.State != rpc.StagedOrderWaiting {
		t.Fatalf("an error by ID alone moved a waiting record: %+v", got)
	}
	srv.noteStagedOrderLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: refused.OrderID, ClientID: 15, ClientIDPresent: true, OrderRef: refused.OrderRef, Status: "PreSubmitted"}, "DU1234567")
	srv.noteStagedOrderLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventError, OrderID: refused.OrderID, ErrorCode: 201, Message: "broker prose"}, "DU1234567")
	if got := srv.orderStaging.snapshot().Orders[1]; got.State != rpc.StagedOrderEnded || !strings.Contains(got.BrokerStatus, "code 201") || strings.Contains(got.BrokerStatus, "prose") {
		t.Fatalf("after a refusal = %+v", got)
	}

	// An order ID reused after a TWS reset never reaches an aged-out record.
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReviewOf(t, srv, "SYNTHD").PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	old := srv.orderStaging.snapshot().Orders[2]
	if _, err := srv.orderStaging.update(t.Context(), func(d *orderStagingData) error {
		d.Orders[2].StagedAt = d.Orders[2].StagedAt.Add(-4 * 24 * time.Hour)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	srv.noteStagedOrderLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: old.OrderID, ClientID: 15, ClientIDPresent: true, OrderRef: old.OrderRef, Status: "Submitted"}, "DU1234567")
	if got := srv.orderStaging.snapshot().Orders[2]; got.State != rpc.StagedOrderWaiting {
		t.Fatalf("an aged-out record followed a report: %+v", got)
	}
}

// The switch, the tie and the staged orders survive a restart.
func TestStagingRecordSurvivesARestart(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	if err := srv.orderStaging.bindCore(t.Context(), srv.coreStore); err != nil {
		t.Fatalf("bind: %v", err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := srv.setStaging(t.Context(), rpc.StagingSetParams{Enabled: false, Origin: rpc.OrderOriginHumanTTY}); err != nil {
		t.Fatalf("switch off: %v", err)
	}
	restarted := &orderStagingStore{}
	if err := restarted.bindCore(t.Context(), srv.coreStore); err != nil {
		t.Fatalf("bind after restart: %v", err)
	}
	d := restarted.snapshot()
	if !d.Disabled || d.PinAccount != "DU1234567" || len(d.Orders) != 1 || d.Orders[0].State != rpc.StagedOrderWaiting || d.Orders[0].OrderID == 0 {
		t.Fatalf("record after restart = %+v", d)
	}
}

// TWS's Read-Only API setting rejects every order frame; staging says so and
// names the setting instead of writing a frame TWS will refuse.
func TestStagingRefusedWhileTWSIsReadOnly(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	review := stageReview(t, srv)
	srv.gatewaySetup.set(srv.connectorEpoch, ibkrlib.APIConfigDiagnostic{State: "observed", Settings: &ibkrlib.APISettings{ReadOnly: new(true)}})
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); err == nil || !strings.Contains(err.Error(), "Read-Only API") {
		t.Fatalf("staging while TWS is read-only: %v", err)
	}
	if status := srv.stagingStatusView(); !strings.Contains(status.Refusal, "Read-Only API") {
		t.Fatalf("status = %+v", status)
	}
	if len(*sent) != 0 {
		t.Fatalf("%d orders sent to a read-only TWS", len(*sent))
	}
}

// A request that stages nothing ties staging to no account, and a record the
// daemon could not read refuses staging without touching anything else.
func TestStagingTiesOnlyOnAStagedOrder(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: "not-a-token", Origin: rpc.OrderOriginAgent}); err == nil {
		t.Fatal("a junk token staged an order")
	}
	if pin := srv.orderStaging.snapshot().PinAccount; pin != "" {
		t.Fatalf("a refused request tied staging to %q", pin)
	}
	review := stageReview(t, srv)
	srv.orderStaging.mu.Lock()
	srv.orderStaging.unreadable = errors.New("newer document version")
	srv.orderStaging.mu.Unlock()
	if st := srv.stagingStatusView(); st.Enabled || st.Refusal == "" {
		t.Fatalf("status on an unreadable record = %+v, want off with the reason", st)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); err == nil || !strings.Contains(err.Error(), "cannot read its record") {
		t.Fatalf("staging on an unreadable record: %v", err)
	}
	if status := srv.stagingStatusView(); !strings.Contains(status.Refusal, "cannot read its record") {
		t.Fatalf("status = %+v", status)
	}
	if len(*sent) != 0 {
		t.Fatalf("%d orders sent", len(*sent))
	}
}

// A broker refusal of a line that only waits ends its record when the
// connector knows the order as one it staged, and the next order IDs stay
// above every staged order still followed.
func TestStagedRefusalAndIDFloor(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	rec := srv.orderStaging.snapshot().Orders[0]
	if floor := srv.stagedOrderIDFloor(); floor != rec.OrderID {
		t.Fatalf("order ID floor = %d, want the staged order's %d", floor, rec.OrderID)
	}
	srv.noteStagedOrderLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventError, Staged: true, OrderID: rec.OrderID, ErrorCode: 321}, "DU1234567")
	if got := srv.orderStaging.snapshot().Orders[0]; got.State != rpc.StagedOrderEnded || !strings.Contains(got.BrokerStatus, "code 321") {
		t.Fatalf("after the broker refused the held line = %+v", got)
	}
	if st := srv.stagingStatusView(); st.Waiting != 0 {
		t.Fatalf("a refused line still holds a slot: %+v", st)
	}
}

// A buy stages on a policy that declares no risk capital, with the warning
// in its review (owner, 2026-12-15 17:00 CET); once capital is declared and
// unproven, the same review is refused by the drawdown brake.
func TestStagedBuyWithoutDeclaredCapitalStagesWithAWarning(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	c := testConstitutionV3()
	c.OrderLimits = testOrderLimitsTable(10000)
	declared := c.Capital.DeclaredRiskCapital
	c.Capital.DeclaredRiskCapital = nil
	c.Capital.BaseCurrency = "USD"
	m := newRiskPolicyManager("", time.Minute, nil)
	m.active, m.status, m.source = c, rpc.RiskPolicyStatusActive, "file"
	srv.riskPolicies = m
	srv.riskCapital = newTestRiskCapitalStore(t)

	review := stageReview(t, srv)
	warned := false
	for _, w := range review.Warnings {
		warned = warned || w.Code == capitalNotDeclaredCode
	}
	if !warned || !review.SubmitEligible {
		t.Fatalf("review: eligible %v, warnings %+v; want eligible with capital_not_declared", review.SubmitEligible, review.Warnings)
	}
	res, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: rpc.OrderOriginAgent})
	if err != nil || !res.Staged || len(*sent) != 1 {
		t.Fatalf("stage without declared capital: %v, %+v, %d sent", err, res, len(*sent))
	}

	c.Capital.DeclaredRiskCapital = declared
	_, err = srv.previewOrder(t.Context(), rpc.OrderPreviewParams{
		Action: "buy", Contract: rpc.ContractParams{Symbol: "SYNTHC", SecType: "STK"}, Quantity: 1, LimitPrice: new(100.0), Stage: true,
	})
	if blockers := previewFailureBlockers(err); err == nil || len(blockers) != 1 || blockers[0].Code != drawdownBrakeCode {
		t.Fatalf("a staged buy on declared, unproven capital: %v %+v, want drawdown_brake", err, blockers)
	}
}

// On a configuration that enables no trading, the journal follows a staged
// order a person transmitted: its first openOrder is journalled under the
// staging gate's account and mode, the order shows as open while it works,
// and no report is lost (2026-12-15 17:26 CET, paper: every report of a
// transmitted order failed to append under the mode "disabled").
func TestJournalFollowsATransmittedOrderWithoutATradingTable(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	rec := srv.orderStaging.snapshot().Orders[0]
	openRows := func() []rpc.OrderView {
		t.Helper()
		views, _, err := srv.loadOrderViews()
		if err != nil {
			t.Fatal(err)
		}
		var open []rpc.OrderView
		for _, v := range views {
			if v.Open {
				open = append(open, v)
			}
		}
		return open
	}
	if rows := openRows(); len(rows) != 0 {
		t.Fatalf("open rows while the order waits: %+v", rows)
	}
	report := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: rec.OrderID, PermID: 7001, ClientID: 15, ClientIDPresent: true,
		Account: rec.Account, OrderRef: rec.OrderRef, Status: "Submitted", Symbol: rec.Symbol, SecType: "STK"}
	if !srv.appendOrderLifecycleEvent(report) {
		t.Fatal("the first report of the transmitted order was not journalled")
	}
	if rows := openRows(); len(rows) != 1 || rows[0].OrderRef != rec.OrderRef || rows[0].PermID != 7001 {
		t.Fatalf("open rows after Transmit: %+v, want the staged order", rows)
	}
	if srv.orderLifecyclePersistenceUncertain.Load() {
		t.Fatal("a transmitted staged order left the journal uncertain")
	}
	filled := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventStatus, OrderID: rec.OrderID, PermID: 7001, ClientID: 15, ClientIDPresent: true, Status: "Filled", Filled: 1}
	if !srv.appendOrderLifecycleEvent(filled) {
		t.Fatal("the fill was not journalled")
	}
	if rows := openRows(); len(rows) != 0 {
		t.Fatalf("open rows after the fill: %+v", rows)
	}
}

// A person's off holds against an assistant: only a person at a terminal
// switches staging back on. An assistant's own off it may undo.
func TestAPersonsSwitchOffHoldsAgainstAnAssistant(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	set := func(on bool, origin string) error {
		_, err := srv.setStaging(t.Context(), rpc.StagingSetParams{Enabled: on, Origin: origin})
		return err
	}
	if err := set(false, rpc.OrderOriginAgent); err != nil {
		t.Fatal(err)
	}
	if err := set(true, rpc.OrderOriginAgent); err != nil {
		t.Fatalf("an assistant undoing its own off: %v", err)
	}
	if err := set(false, rpc.OrderOriginHumanTTY); err != nil {
		t.Fatal(err)
	}
	if err := set(true, rpc.OrderOriginAgent); err == nil || !errors.Is(err, errStagingRefused) || !strings.Contains(err.Error(), "in a terminal") {
		t.Fatalf("an assistant switching on after a person's off: %v, want refused", err)
	}
	if st := srv.stagingStatusView(); st.Enabled {
		t.Fatal("staging is on after the refused switch")
	}
	if err := set(true, rpc.OrderOriginHumanTTY); err != nil {
		t.Fatalf("the person switching it back on: %v", err)
	}
	if st := srv.stagingStatusView(); !st.Enabled {
		t.Fatal("staging is off after the person switched it on")
	}
}

// The order-ID floor covers every recorded staged order, however old: a held
// line may outlive the window its record is followed for.
func TestOrderIDFloorKeepsOldRecords(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	id := srv.orderStaging.snapshot().Orders[0].OrderID
	if _, err := srv.orderStaging.update(t.Context(), func(d *orderStagingData) error {
		d.Orders[0].StagedAt = d.Orders[0].StagedAt.Add(-30 * 24 * time.Hour)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if floor := srv.stagedOrderIDFloor(); floor != id {
		t.Fatalf("floor = %d with a month-old record of order %d", floor, id)
	}
}
