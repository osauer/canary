// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"strings"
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
	res, err := srv.previewOrder(t.Context(), rpc.OrderPreviewParams{
		Action: "buy", Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK"}, Quantity: 1, LimitPrice: new(100.0), Stage: true,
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
	if pin := srv.orderStaging.snapshot().PinAccount; pin != "DU1234567" {
		t.Fatalf("staging tied to %q, want the connected account", pin)
	}
	res, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: rpc.OrderOriginAgent})
	if err != nil {
		t.Fatalf("stage: %v", err)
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
	review := stageReview(t, srv)
	// On a configuration that enables trading the gates coincide; the scope
	// alone must keep the tokens apart.
	srv.cfg.Trading.Mode = config.TradingModePaper
	srv.cfg.Gateway.Account, srv.cfg.Gateway.ClientID = "DU1234567", new(15)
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
	stage := func() error {
		_, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken})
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
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err == nil || !strings.Contains(err.Error(), "max_staged_waiting") {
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
	if status := set(true); !status.Enabled || status.Refusal != "" || status.Account != "DU1234567" || status.MaxWaiting != 5 || status.MaxPerDay != 20 {
		t.Fatalf("status after on = %+v", status)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); err != nil {
		t.Fatalf("stage after on: %v", err)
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
	srv.orderStageBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
		return ibkrlib.WithSendDisposition(errors.New("write interrupted"), ibkrlib.SendDispositionMayHaveWritten)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err == nil || !strings.Contains(err.Error(), "may have reached TWS") {
		t.Fatalf("an uncertain send: %v", err)
	}
	if n := len(srv.orderStaging.snapshot().Orders); n != 1 {
		t.Fatalf("%d records after an uncertain send, want 1", n)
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
