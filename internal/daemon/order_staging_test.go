// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/bookdelta"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/settingsdoc"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/discover"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// newOrderStagingTestServer is a daemon as a fresh install leaves it: trading
// not enabled in config.toml, no account pinned there, TWS on its paper port.
// sent collects what reaches the stage-only sender.
func newOrderStagingTestServer(t *testing.T) (*Server, *[]*ibkrlib.RawOrder) {
	t.Helper()
	srv := newOrderPreviewTestServer(t, config.Trading{})
	srv.cfg.Gateway = config.Gateway{Host: "127.0.0.1", Port: new(7497)}
	srv.endpoint = discover.Endpoint{Host: "127.0.0.1", Port: 7497, ClientID: 15, Account: "DU1234567", PortOrigin: discover.OriginPinned}
	srv.orders.orderStaging = &orderStagingStore{}
	srv.testSeams.orderPreviewQuote = fixedPreviewQuote(100, 101)
	srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(0, 1, rpc.OrderPositionEffectOpen)
	srv.testSeams.orderPreviewWhatIf = func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
		return rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true,
			Margin: &rpc.OrderMarginImpact{MaxCommission: new(1.0), CommissionCurrency: "USD"}}, nil
	}
	sent := &[]*ibkrlib.RawOrder{}
	nextID := 100
	srv.testSeams.orderStageBroker = func(_ context.Context, _ *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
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
	if pin := srv.orders.orderStaging.snapshot().PinAccount; pin != "" {
		t.Fatalf("a review tied staging to %q; only staging an order may", pin)
	}
	res, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: rpc.OrderOriginAgent})
	if err != nil {
		t.Fatalf("stage: %v", err)
	}
	if d := srv.orders.orderStaging.snapshot(); d.PinAccount != "DU1234567" || d.PinnedBy != rpc.OrderOriginAgent {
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
	first := srv.orders.orderStaging.snapshot().Orders[0]
	srv.noteStagedOrderLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: first.OrderID,
		ClientID: 15, ClientIDPresent: true, OrderRef: first.OrderRef, Status: "Submitted"}, "DU1234567")
	if got := srv.orders.orderStaging.snapshot().Orders[0]; got.State != rpc.StagedOrderTransmitted || got.BrokerStatus != "Submitted" {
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
	srv.policies.platformSettings = &platformSettingsStore{data: settingsdoc.Data{Version: settingsdoc.Version}}
	srv.policies.platformSettings.data.Trading.Freeze = new(true)
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); !errors.Is(err, errTradingFrozen) {
		t.Fatalf("stage while frozen: %v, want the freeze", err)
	}
	if len(*sent) != 0 {
		t.Fatalf("%d orders sent while frozen", len(*sent))
	}
}

// Only a plain limit day order for a stock or one option contract is
// reviewed for staging; every other shape is refused before any broker work.
func TestStageReviewRefusesOtherShapes(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	brokerWork := 0
	srv.testSeams.orderPreviewQuote = func(context.Context, rpc.ContractParams, time.Duration) (rpc.OrderQuoteSnapshot, error) {
		brokerWork++
		return fixedPreviewQuote(100, 101)(t.Context(), rpc.ContractParams{}, 0)
	}
	base := func() rpc.OrderPreviewParams {
		return rpc.OrderPreviewParams{Action: "buy", Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK"}, Quantity: 1, LimitPrice: new(100.0), Stage: true}
	}
	option := rpc.ContractParams{Symbol: "SYNTHB", SecType: "OPT", Expiry: "20300118", Strike: 100, Right: "C"}
	for name, mutate := range map[string]func(*rpc.OrderPreviewParams){
		"no limit":             func(p *rpc.OrderPreviewParams) { p.LimitPrice = nil },
		"good till":            func(p *rpc.OrderPreviewParams) { p.TIF = "GTC" },
		"outside hours":        func(p *rpc.OrderPreviewParams) { p.OutsideRTH = true },
		"trail":                func(p *rpc.OrderPreviewParams) { p.OrderType = "TRAIL" },
		"a price Canary picks": func(p *rpc.OrderPreviewParams) { p.Bounded = &rpc.OrderBoundedLimit{} },
		"future": func(p *rpc.OrderPreviewParams) {
			p.Contract = rpc.ContractParams{Symbol: "SYNTHF", SecType: "FUT", Expiry: "203003"}
		},
		"combination":             func(p *rpc.OrderPreviewParams) { p.Contract = rpc.ContractParams{Symbol: "SYNTHB", SecType: "BAG"} },
		"currency":                func(p *rpc.OrderPreviewParams) { p.Contract = rpc.ContractParams{Symbol: "EUR", SecType: "CASH"} },
		"bond":                    func(p *rpc.OrderPreviewParams) { p.Contract = rpc.ContractParams{SecType: "BOND", ConID: 5} },
		"option on a future":      func(p *rpc.OrderPreviewParams) { p.Contract = option; p.Contract.SecType = "FOP" },
		"option without a strike": func(p *rpc.OrderPreviewParams) { p.Contract = option; p.Contract.Strike = 0 },
		"option without a right":  func(p *rpc.OrderPreviewParams) { p.Contract = option; p.Contract.Right = "" },
		"option without expiry":   func(p *rpc.OrderPreviewParams) { p.Contract = option; p.Contract.Expiry = "" },
		"option market order":     func(p *rpc.OrderPreviewParams) { p.Contract = option; p.OrderType = "MKT" },
		"option adaptive":         func(p *rpc.OrderPreviewParams) { p.Contract = option; p.AdaptivePriority = "Normal" },
		"option attached stop":    func(p *rpc.OrderPreviewParams) { p.Contract = option; p.AttachedStop = &rpc.AttachedStockStop{} },
	} {
		p := base()
		mutate(&p)
		if _, err := srv.previewOrder(t.Context(), p); err == nil {
			t.Errorf("%s: reviewed for staging", name)
		}
	}
	if brokerWork != 0 {
		t.Fatalf("%d quote reads for shapes refused on the request", brokerWork)
	}
	// A draft the token signs is held to the same rule: an option that is not
	// one exactly resolved contract never stages.
	for name, mutate := range map[string]func(*rpc.OrderDraft){
		"unresolved option": func(d *rpc.OrderDraft) { d.Contract.ConID = 0 },
		"strategy group":    func(d *rpc.OrderDraft) { d.StrategyGroup = &rpc.StrategyOrderDraft{} },
		"OCA group":         func(d *rpc.OrderDraft) { d.OCAGroup = "g" },
		"combination":       func(d *rpc.OrderDraft) { d.Contract.SecType = "BAG" },
	} {
		d := rpc.OrderDraft{Action: "BUY", Quantity: 1, OrderType: "LMT", LimitPrice: 2.5, TIF: "DAY",
			Contract: rpc.ContractParams{ConID: 9001, Symbol: "SYNTHB", SecType: "OPT", Expiry: "20300118", Strike: 100, Right: "C", Multiplier: 100}}
		if err := validateStageOrderDraft(d); err != nil {
			t.Fatalf("the plain option draft is refused: %v", err)
		}
		mutate(&d)
		if err := validateStageOrderDraft(d); err == nil {
			t.Errorf("draft with %s admitted", name)
		}
	}
}

// stagingOptionServer is the staging test server with an exact contract
// resolver: every option resolves to one contract ID by its strike and
// right, with the multiplier the broker names.
func stagingOptionServer(t *testing.T) (*Server, *[]*ibkrlib.RawOrder, *[]*ibkrlib.Contract) {
	t.Helper()
	srv, sent := newOrderStagingTestServer(t)
	srv.testSeams.orderPreviewQuote = fixedPreviewQuote(2.40, 2.60)
	srv.testSeams.orderContractResolverForTest = func(_ context.Context, c rpc.ContractParams, _ time.Duration) (rpc.ContractParams, error) {
		switch strings.ToUpper(c.SecType) {
		case "OPT":
			c.ConID = 900000 + int(c.Strike)
			if c.Right == "P" {
				c.ConID += 500
			}
			c.Multiplier, c.TradingClass, c.Exchange, c.Currency = 100, c.Symbol, "SMART", "USD"
		default:
			c.ConID = 800001
		}
		return c, nil
	}
	contracts := &[]*ibkrlib.Contract{}
	next := srv.testSeams.orderStageBroker
	srv.testSeams.orderStageBroker = func(ctx context.Context, contract *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
		*contracts = append(*contracts, contract)
		return next(ctx, contract, order)
	}
	return srv, sent, contracts
}

func stageOptionReview(srv *Server, action, symbol string, strike float64, right string, qty int, limit float64) (*rpc.OrderPreviewResult, error) {
	return srv.previewOrder(context.Background(), rpc.OrderPreviewParams{Action: action, Stage: true, Quantity: qty, LimitPrice: &limit,
		Contract: rpc.ContractParams{Symbol: symbol, SecType: "OPT", Expiry: "20300118", Strike: strike, Right: right}})
}

// One option contract stages: the review prices it per contract, the sender
// gets the exact contract, and the record names the contract a person finds
// in TWS.
func TestStageAnOptionContract(t *testing.T) {
	srv, sent, contracts := stagingOptionServer(t)
	review, err := stageOptionReview(srv, "buy", "SYNTHB", 100, "C", 2, 2.50)
	if err != nil {
		t.Fatalf("option review: %v", err)
	}
	if review.PreviewTokenScope != rpc.OrderTokenScopeStage || !review.SubmitEligible || review.Notional != 500 || review.Draft.Contract.ConID != 900100 || review.Draft.OpenClose != "O" {
		t.Fatalf("option review: scope %q eligible %v notional %g contract %+v open/close %q", review.PreviewTokenScope, review.SubmitEligible, review.Notional, review.Draft.Contract, review.Draft.OpenClose)
	}
	res, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: rpc.OrderOriginAgent})
	if err != nil {
		t.Fatalf("stage option: %v", err)
	}
	if len(*sent) != 1 || len(*contracts) != 1 {
		t.Fatalf("%d orders and %d contracts sent", len(*sent), len(*contracts))
	}
	if c := (*contracts)[0]; c.SecType != "OPT" || c.ConID != 900100 || c.Expiry != "20300118" || c.Strike != 100 || c.Right != "C" || c.Multiplier != 100 || len(c.ComboLegs) != 0 {
		t.Fatalf("contract sent = %+v", c)
	}
	if o := (*sent)[0]; o.Action != "BUY" || o.TotalQty != 2 || o.OrderType != "LMT" || o.LmtPrice != 2.5 || o.TIF != "DAY" || o.OpenClose != "O" {
		t.Fatalf("order sent = %+v", o)
	}
	rec := res.Order
	if rec.SecType != "OPT" || rec.ConID != 900100 || rec.Expiry != "20300118" || rec.Strike != 100 || rec.Right != "C" || rec.Multiplier != 100 || rec.TradingClass != "SYNTHB" || rec.Symbol != "SYNTHB" {
		t.Fatalf("record = %+v", rec)
	}
	if !strings.Contains(res.Where, "BUY SYNTHB 2030-01-18 100 C line") {
		t.Fatalf("result does not name the contract that waits: %q", res.Where)
	}
}

// One order per underlying waits: while an option waits, another option on
// the name and a stock order on it are refused, naming what waits; an
// option on another name stages.
func TestOneStagedOrderPerUnderlyingWaits(t *testing.T) {
	srv, sent, _ := stagingOptionServer(t)
	first, err := stageOptionReview(srv, "buy", "SYNTHB", 100, "C", 1, 2.50)
	if err != nil {
		t.Fatal(err)
	}
	stock := stageReview(t, srv) // SYNTHB shares, reviewed while nothing waits
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: first.PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	if _, err := stageOptionReview(srv, "buy", "SYNTHB", 110, "C", 1, 1.50); err == nil || !strings.Contains(err.Error(), "SYNTHB 2030-01-18 100 C (BUY 1) already waits in TWS") {
		t.Fatalf("a second option on the underlying: %v", err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stock.PreviewToken}); err == nil || !strings.Contains(err.Error(), "SYNTHB 2030-01-18 100 C (BUY 1) already waits in TWS") {
		t.Fatalf("a stock order on the underlying: %v", err)
	}
	other, err := stageOptionReview(srv, "buy", "SYNTHC", 100, "P", 1, 2.50)
	if err != nil {
		t.Fatalf("an option on another underlying: %v", err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: other.PreviewToken}); err != nil {
		t.Fatalf("stage on another underlying: %v", err)
	}
	if len(*sent) != 2 {
		t.Fatalf("%d orders sent, want 2", len(*sent))
	}
}

// The order gates judge a staged option as they judge a placed one: a sale
// that opens a short is refused unless the policy allows it, a sale that
// closes a held option stages, and the option-contract cap holds.
func TestStagedOptionKeepsTheOrderGates(t *testing.T) {
	srv, _, _ := stagingOptionServer(t)
	srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(0, -1, rpc.OrderPositionEffectOpenShort)
	if _, err := stageOptionReview(srv, "sell", "SYNTHB", 100, "C", 1, 2.50); err == nil || !strings.Contains(err.Error(), "allow_option_sell_to_open") {
		t.Fatalf("a staged sell-to-open under the default policy: %v", err)
	}
	setTestOrderLimits(srv, func(o *risk.ConstitutionOrderLimits) { o.AllowOptionSellToOpen = new(true) })
	if review, err := stageOptionReview(srv, "sell", "SYNTHB", 100, "C", 1, 2.50); err != nil || !review.SubmitEligible {
		t.Fatalf("a staged sell-to-open the policy allows: %v", err)
	}
	setTestOrderLimits(srv, func(o *risk.ConstitutionOrderLimits) { o.AllowOptionSellToOpen = new(false) })
	srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(1, 0, rpc.OrderPositionEffectClose)
	if review, err := stageOptionReview(srv, "sell", "SYNTHB", 100, "C", 1, 2.50); err != nil || review.Draft.OpenClose != "C" {
		t.Fatalf("a staged sale that closes a held option: %v", err)
	}
	srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(0, 1, rpc.OrderPositionEffectOpen)
	setTestOrderLimits(srv, func(o *risk.ConstitutionOrderLimits) { o.MaxOptionContracts = new(2) })
	if _, err := stageOptionReview(srv, "buy", "SYNTHB", 100, "C", 3, 0.50); err == nil || !strings.Contains(err.Error(), "max_option_contracts") {
		t.Fatalf("a staged option over the contract cap: %v", err)
	}
}

// A send that certainly wrote nothing leaves no record; one that may have
// written keeps it, so the order still counts.
func TestStageOrderRecordFollowsTheSend(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	srv.testSeams.orderStageBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
		return ibkrlib.WithSendDisposition(errors.New("socket closed"), ibkrlib.SendDispositionDefinitelyUnsent)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err == nil {
		t.Fatal("an unsent order reported staged")
	}
	if n := len(srv.orders.orderStaging.snapshot().Orders); n != 0 {
		t.Fatalf("%d records after a definite non-send", n)
	}
	if pin := srv.orders.orderStaging.snapshot().PinAccount; pin != "" {
		t.Fatalf("an order that was not sent left staging tied to %q", pin)
	}
	srv.testSeams.orderStageBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
		return ibkrlib.WithSendDisposition(errors.New("write interrupted"), ibkrlib.SendDispositionMayHaveWritten)
	}
	srv.testSeams.orderStageBroker = func(_ context.Context, _ *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
		order.OrderID = 77
		return ibkrlib.WithSendDisposition(errors.New("write interrupted"), ibkrlib.SendDispositionMayHaveWritten)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err == nil || !strings.Contains(err.Error(), "may have reached TWS") {
		t.Fatalf("an uncertain send: %v", err)
	}
	// The record keeps the claimed order ID, so a later broker report finds it.
	if orders := srv.orders.orderStaging.snapshot().Orders; len(orders) != 1 || orders[0].OrderID != 77 {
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
	if waiting, today := d.counts("", now); waiting != 1 || today != 2 {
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
	srv.testSeams.gatewayAccountForTrading = func() string { return *connected.Load() }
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
	if pin := srv.orders.orderStaging.snapshot().PinAccount; pin != "DU1234567" {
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
	rec := srv.orders.orderStaging.snapshot().Orders[0]
	state := func() rpc.StagedOrder { return srv.orders.orderStaging.snapshot().Orders[0] }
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
	refused := srv.orders.orderStaging.snapshot().Orders[1]
	refusal := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventError, OrderID: refused.OrderID, ErrorCode: 201, Message: "broker prose"}
	srv.noteStagedOrderLifecycle(refusal, "DU1234567")
	if got := srv.orders.orderStaging.snapshot().Orders[1]; got.State != rpc.StagedOrderWaiting {
		t.Fatalf("an error by ID alone moved a waiting record: %+v", got)
	}
	srv.noteStagedOrderLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: refused.OrderID, ClientID: 15, ClientIDPresent: true, OrderRef: refused.OrderRef, Status: "PreSubmitted"}, "DU1234567")
	srv.noteStagedOrderLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventError, OrderID: refused.OrderID, ErrorCode: 201, Message: "broker prose"}, "DU1234567")
	if got := srv.orders.orderStaging.snapshot().Orders[1]; got.State != rpc.StagedOrderEnded || !strings.Contains(got.BrokerStatus, "code 201") || strings.Contains(got.BrokerStatus, "prose") {
		t.Fatalf("after a refusal = %+v", got)
	}

	// An order ID reused after a TWS reset never reaches an aged-out record.
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReviewOf(t, srv, "SYNTHD").PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	old := srv.orders.orderStaging.snapshot().Orders[2]
	if _, err := srv.orders.orderStaging.update(t.Context(), func(d *orderStagingData) error {
		d.Orders[2].StagedAt = d.Orders[2].StagedAt.Add(-4 * 24 * time.Hour)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	srv.noteStagedOrderLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: old.OrderID, ClientID: 15, ClientIDPresent: true, OrderRef: old.OrderRef, Status: "Submitted"}, "DU1234567")
	if got := srv.orders.orderStaging.snapshot().Orders[2]; got.State != rpc.StagedOrderWaiting {
		t.Fatalf("an aged-out record followed a report: %+v", got)
	}
}

// The switch, the tie and the staged orders survive a restart.
func TestStagingRecordSurvivesARestart(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	if err := srv.orders.orderStaging.bindCore(t.Context(), srv.coreStore); err != nil {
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

// A record a newer build wrote is not guessed at: the store itself keeps the
// failure of the bind and refuses to stage or to change the switch.
func TestStagingRefusesARecordTheBindCouldNotRead(t *testing.T) {
	core := newStateStore(t)
	raw := fmt.Appendf(nil, `{"version":%d}`, orderStagingDocVersion+1)
	if _, err := core.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: orderStagingKind, JSON: raw}); err != nil {
		t.Fatal(err)
	}
	store := &orderStagingStore{}
	if err := store.bindCore(t.Context(), core); err == nil {
		t.Fatal("a record of a newer version was read")
	}
	if err := store.unreadableRefusal(); !errors.Is(err, errStagingRefused) || !strings.Contains(err.Error(), "version") {
		t.Fatalf("refusal after the failed bind = %v, want the version named", err)
	}
	if _, err := store.update(t.Context(), func(*orderStagingData) error { return nil }); !errors.Is(err, errStagingRefused) {
		t.Fatalf("a change over the unread record: %v, want refused", err)
	}
}

// TWS's Read-Only API setting rejects every order frame; staging says so and
// names the setting instead of writing a frame TWS will refuse.
func TestStagingRefusedWhileTWSIsReadOnly(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	review := stageReview(t, srv)
	srv.gateway.gatewaySetup.set(srv.connectorEpoch, ibkrlib.APIConfigDiagnostic{State: "observed", Settings: &ibkrlib.APISettings{ReadOnly: new(true)}})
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
	if pin := srv.orders.orderStaging.snapshot().PinAccount; pin != "" {
		t.Fatalf("a refused request tied staging to %q", pin)
	}
	review := stageReview(t, srv)
	srv.orders.orderStaging.mu.Lock()
	srv.orders.orderStaging.unreadable = errors.New("newer document version")
	srv.orders.orderStaging.mu.Unlock()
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
	rec := srv.orders.orderStaging.snapshot().Orders[0]
	if floor := srv.stagedOrderIDFloor(); floor != rec.OrderID {
		t.Fatalf("order ID floor = %d, want the staged order's %d", floor, rec.OrderID)
	}
	srv.noteStagedOrderLifecycle(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventError, Staged: true, OrderID: rec.OrderID, ErrorCode: 321}, "DU1234567")
	if got := srv.orders.orderStaging.snapshot().Orders[0]; got.State != rpc.StagedOrderEnded || !strings.Contains(got.BrokerStatus, "code 321") {
		t.Fatalf("after the broker refused the held line = %+v", got)
	}
	if st := srv.stagingStatusView(); st.Waiting != 0 {
		t.Fatalf("a refused line still holds a slot: %+v", st)
	}
}

// A buy stages on a policy that declares no risk capital, with the warning
// in its review; once capital is declared and unproven, the same review is
// refused by the drawdown brake.
func TestStagedBuyWithoutDeclaredCapitalStagesWithAWarning(t *testing.T) {
	srv, sent := newOrderStagingTestServer(t)
	c := testConstitutionV3()
	c.OrderLimits = testOrderLimitsTable(10000)
	declared := c.Capital.DeclaredRiskCapital
	c.Capital.DeclaredRiskCapital = nil
	c.Capital.BaseCurrency = "USD"
	m := newRiskPolicyManager("", time.Minute, nil)
	m.active, m.status, m.source = c, rpc.RiskPolicyStatusActive, "file"
	srv.policies.riskPolicies = m
	srv.policies.riskCapital = newTestRiskCapitalStore(t)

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
// and no report is lost (on paper, every report of a transmitted order once
// failed to append under the mode "disabled").
func TestJournalFollowsATransmittedOrderWithoutATradingTable(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err != nil {
		t.Fatalf("stage: %v", err)
	}
	rec := srv.orders.orderStaging.snapshot().Orders[0]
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
	if srv.orders.orderLifecyclePersistenceUncertain.Load() {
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
	id := srv.orders.orderStaging.snapshot().Orders[0].OrderID
	if _, err := srv.orders.orderStaging.update(t.Context(), func(d *orderStagingData) error {
		d.Orders[0].StagedAt = d.Orders[0].StagedAt.Add(-30 * 24 * time.Hour)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if floor := srv.stagedOrderIDFloor(); floor != id {
		t.Fatalf("floor = %d with a month-old record of order %d", floor, id)
	}
}

// A staged stock buy on a policy that has approved stock-entry admission
// (position_add.admission_contract = stock-entry-v1) carries its Add review
// in the draft; staging it passes the same admission at the stage step as a
// placed Add does at place.
func TestStagedStockBuyUnderStockEntryAdmission(t *testing.T) {
	s, _ := stockAddTestServer(t)
	s.policies.riskPolicies.active.PositionAdd = &risk.StockAddPolicy{AdmissionContract: risk.StockAddAdmissionV1, MaxStockPctNLV: new(60.), MaxUnderlyingStockPctNLV: new(10.)}
	s.cfg.Gateway.Port, s.endpoint.Port = new(7497), 7497
	s.orders.orderStaging = &orderStagingStore{}
	var sent []*ibkrlib.RawOrder
	s.testSeams.orderStageBroker = func(_ context.Context, _ *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
		order.OrderID = 101 + len(sent)
		sent = append(sent, order)
		return nil
	}
	review, err := s.previewOrder(t.Context(), rpc.OrderPreviewParams{Action: "buy", Stage: true, Quantity: 3, LimitPrice: new(100.0),
		Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Currency: "USD", Exchange: "SMART", ConID: 101}})
	if err != nil {
		t.Fatalf("staging review under stock-entry admission: %v", err)
	}
	if review.Draft.Add == nil || review.PreviewTokenScope != rpc.OrderTokenScopeStage || len(review.Draft.Add.Plan.Warnings) != 0 {
		t.Fatalf("review: add %+v, scope %q", review.Draft.Add, review.PreviewTokenScope)
	}
	if _, err := s.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken, Origin: rpc.OrderOriginAgent}); err != nil {
		t.Fatalf("staging a reviewed stock buy under stock-entry admission: %v", err)
	}
	if len(sent) != 1 || sent[0].TotalQty != 3 {
		t.Fatalf("orders sent = %+v", sent)
	}
}

// The option fields of a staged record are additive under document version
// 1: this build reads them back after a restart, a stock record carries
// none of the option fields, and the previous release's record type (v3.54.1, copied
// below field for field) decodes a document that carries them without an
// error, as its loader does: plain json.Unmarshal, no unknown-field check.
func TestStagingRecordOptionFieldsAreAdditive(t *testing.T) {
	srv, _, _ := stagingOptionServer(t)
	if err := srv.orders.orderStaging.bindCore(t.Context(), srv.coreStore); err != nil {
		t.Fatalf("bind: %v", err)
	}
	review, err := stageOptionReview(srv, "buy", "SYNTHB", 100, "C", 1, 2.50)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); err != nil {
		t.Fatalf("stage option: %v", err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReviewOf(t, srv, "SYNTHC").PreviewToken}); err != nil {
		t.Fatalf("stage stock: %v", err)
	}
	doc, ok, err := srv.coreStore.GetStateDocument(t.Context(), stateio.DaemonStateScope, orderStagingKind)
	if err != nil || !ok {
		t.Fatalf("stored document: %v %v", ok, err)
	}
	restarted := &orderStagingStore{}
	if err := restarted.bindCore(t.Context(), srv.coreStore); err != nil {
		t.Fatalf("bind after restart: %v", err)
	}
	got := restarted.snapshot()
	if got.Version != 1 || len(got.Orders) != 2 {
		t.Fatalf("record after restart = %+v", got)
	}
	if o := got.Orders[0]; !o.IsOption() || o.ConID != 900100 || o.Expiry != "20300118" || o.Strike != 100 || o.Right != "C" || o.Multiplier != 100 || o.TradingClass != "SYNTHB" {
		t.Fatalf("option record after restart = %+v", o)
	}
	stock, err := json.Marshal(got.Orders[1])
	if err != nil {
		t.Fatal(err)
	}
	// A stock record carries its contract ID and commission bound (both
	// counted by stock-entry admission), none of the option fields.
	for _, key := range []string{"sec_type", "expiry", "strike", "right", "trading_class", "local_symbol", "multiplier", "position_before", "buy_back_of"} {
		if strings.Contains(string(stock), `"`+key+`"`) {
			t.Fatalf("a stock record carries %s: %s", key, stock)
		}
	}
	if !strings.Contains(string(stock), `"con_id":800001`) || !strings.Contains(string(stock), `"fee_upper":1`) {
		t.Fatalf("a stock record lacks its contract ID or commission bound: %s", stock)
	}
	// v3.54.1's document and record types.
	type previousStagedOrder struct {
		OrderRef     string    `json:"order_ref"`
		OrderID      int       `json:"order_id"`
		ClientID     int       `json:"client_id"`
		Account      string    `json:"account"`
		Mode         string    `json:"mode"`
		Endpoint     string    `json:"endpoint,omitempty"`
		Action       string    `json:"action"`
		Quantity     int       `json:"quantity"`
		Symbol       string    `json:"symbol"`
		Currency     string    `json:"currency,omitempty"`
		LimitPrice   float64   `json:"limit_price"`
		TIF          string    `json:"tif"`
		Origin       string    `json:"origin,omitempty"`
		StagedAt     time.Time `json:"staged_at"`
		State        string    `json:"state"`
		BrokerStatus string    `json:"broker_status,omitempty"`
		SeenAt       time.Time `json:"seen_at,omitzero"`
	}
	var previous struct {
		Version    int                   `json:"version"`
		Disabled   bool                  `json:"disabled,omitempty"`
		SwitchedAt time.Time             `json:"switched_at,omitzero"`
		SwitchedBy string                `json:"switched_by,omitempty"`
		PinAccount string                `json:"pin_account,omitempty"`
		PinnedAt   time.Time             `json:"pinned_at,omitzero"`
		PinnedBy   string                `json:"pinned_by,omitempty"`
		Orders     []previousStagedOrder `json:"orders,omitempty"`
	}
	if err := json.Unmarshal(doc.JSON, &previous); err != nil {
		t.Fatalf("the previous release's types refuse the document: %v", err)
	}
	if previous.Version != orderStagingDocVersion || len(previous.Orders) != 2 || previous.Orders[0].Symbol != "SYNTHB" || previous.Orders[0].State != rpc.StagedOrderWaiting {
		t.Fatalf("the previous release reads %+v", previous)
	}
}

// A staged option a person transmitted is followed like a staged stock on a
// configuration that enables no trading: its first openOrder is journalled
// with the option's contract, the record moves to transmitted and then
// filled on the contracts the order named.
func TestJournalFollowsATransmittedOptionWithoutATradingTable(t *testing.T) {
	srv, _, _ := stagingOptionServer(t)
	review, err := stageOptionReview(srv, "buy", "SYNTHB", 100, "C", 2, 2.50)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); err != nil {
		t.Fatalf("stage option: %v", err)
	}
	rec := srv.orders.orderStaging.snapshot().Orders[0]
	report := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: rec.OrderID, PermID: 7101, ClientID: 15, ClientIDPresent: true,
		Account: rec.Account, OrderRef: rec.OrderRef, Status: "Submitted", Symbol: rec.Symbol, SecType: "OPT", ConID: rec.ConID, Currency: "USD",
		Expiry: rec.Expiry, Strike: rec.Strike, Right: rec.Right, Multiplier: rec.Multiplier, Action: "BUY", OrderType: "LMT", LimitPrice: rec.LimitPrice,
		TotalQuantity: 2, Remaining: 2}
	if !srv.appendOrderLifecycleEvent(report) {
		t.Fatal("the first report of the transmitted option was not journalled")
	}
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
	if len(open) != 1 || open[0].OrderRef != rec.OrderRef || open[0].SecType != "OPT" || open[0].Multiplier != 100 || open[0].ConID != rec.ConID {
		t.Fatalf("open rows after Transmit: %+v", open)
	}
	if got := srv.orders.orderStaging.snapshot().Orders[0]; got.State != rpc.StagedOrderTransmitted {
		t.Fatalf("record after Transmit = %+v", got)
	}
	partial := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventStatus, OrderID: rec.OrderID, PermID: 7101, ClientID: 15, ClientIDPresent: true, Status: "Submitted", Filled: 1, Remaining: 1}
	srv.appendOrderLifecycleEvent(partial)
	if got := srv.orders.orderStaging.snapshot().Orders[0]; got.State != rpc.StagedOrderTransmitted {
		t.Fatalf("record after one of two contracts filled = %+v", got)
	}
	filled := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventStatus, OrderID: rec.OrderID, PermID: 7101, ClientID: 15, ClientIDPresent: true, Status: "Filled", Filled: 2}
	if !srv.appendOrderLifecycleEvent(filled) {
		t.Fatal("the fill was not journalled")
	}
	if got := srv.orders.orderStaging.snapshot().Orders[0]; got.State != rpc.StagedOrderFilled {
		t.Fatalf("record after the fill = %+v", got)
	}
}

// What waits in TWS and no other reader sees: waiting inside the window, on
// this account, not the order judged, not one the broker or an open journal
// row already lists; an unreadable record is an error.
func TestWaitingStagedOrdersFilter(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	now := srv.orderNow()
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	rec := func(ref string, mutate func(*rpc.StagedOrder)) rpc.StagedOrder {
		o := rpc.StagedOrder{OrderRef: ref, Account: "DU1234567", Action: "BUY", Quantity: 1, Symbol: "SYNTH" + ref, Currency: "USD", LimitPrice: 10, StagedAt: now.Add(-time.Hour), State: rpc.StagedOrderWaiting}
		if mutate != nil {
			mutate(&o)
		}
		return o
	}
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{
		rec("A", nil),
		rec("B", func(o *rpc.StagedOrder) { o.State = rpc.StagedOrderTransmitted }),
		rec("C", func(o *rpc.StagedOrder) { o.StagedAt = now.Add(-25 * time.Hour) }),
		rec("D", func(o *rpc.StagedOrder) { o.Account = "U7654321" }),
		rec("E", nil), // the order judged
		rec("F", nil), // listed by the broker
		rec("G", nil), // an open journal row
	}}}
	listed := stagedOrderListedRefs(
		[]ibkrlib.OrderLifecycleEvent{{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderRef: "F", Status: "Submitted", TotalQuantity: 1, Remaining: 1}},
		[]rpc.OrderView{{OrderRef: "G", Open: true}, {OrderRef: "A", Open: false}})
	got, err := srv.waitingStagedOrders(scope, "E", listed)
	if err != nil || len(got) != 1 || got[0].OrderRef != "A" {
		t.Fatalf("waiting staged orders = %+v, %v; want only A", got, err)
	}
	srv.orders.orderStaging = &orderStagingStore{unreadable: errTestUnreadableStaging}
	if _, err := srv.waitingStagedOrders(scope, "", nil); err == nil {
		t.Fatal("an unreadable record read as nothing waiting")
	}
}

// Stock-entry admission counts a waiting staged order as the working order
// it becomes on Transmit: a buy's cost and commission bound are committed
// cash and its shares are in the book; a staged sale or option holds the
// Add as a working one does; a buy without a recorded commission bound
// leaves committed cash unknown.
func TestStockAddCountsWaitingStagedOrders(t *testing.T) {
	buy := rpc.StagedOrder{OrderRef: "s1", OrderID: 5, ClientID: 15, Account: "DU1234567", Action: "BUY", Quantity: 60, Symbol: "SYNB", Currency: "USD",
		ConID: 102, LimitPrice: 120, TIF: "DAY", FeeUpper: new(1.0), State: rpc.StagedOrderWaiting}
	c := cashplan.Commitments{Known: true, Unknown: map[string]string{}, ByCurrency: map[string]float64{}}
	cashplan.StagedCommitments(&c, []rpc.StagedOrder{buy})
	if len(c.Unknown) != 0 || c.ByCurrency["USD"] != 7201 {
		t.Fatalf("commitments of a waiting buy = %+v, want 7,201 USD", c)
	}
	legacy := buy
	legacy.FeeUpper = nil
	c = cashplan.Commitments{Known: true, Unknown: map[string]string{}, ByCurrency: map[string]float64{}}
	cashplan.StagedCommitments(&c, []rpc.StagedOrder{legacy})
	if c.Unknown["USD"] == "" {
		t.Fatalf("a waiting buy without a commission bound counted as known: %+v", c)
	}

	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	ledger := map[string]cashplan.LedgerRow{"USD": {ExchangeRate: 1}}
	syna := rpc.ContractParams{Symbol: "SYNA", SecType: "STK", Currency: "USD", ConID: 101}
	in := stockAddTestInput()
	if err := stockAddPending(&in, stagedOrderEvents([]rpc.StagedOrder{buy}), ledger, syna, scope); err != nil {
		t.Fatalf("a waiting staged buy on another name: %v", err)
	}
	if in.StockValueBase != 7200 || !slices.ContainsFunc(in.Rules.Names, func(n risk.NameInput) bool { return n.Symbol == "SYNB" && n.StockQuantity == 60 }) {
		t.Fatalf("the waiting buy is not in the book: stock value %g, names %+v", in.StockValueBase, in.Rules.Names)
	}
	same := buy
	same.Symbol, same.ConID = "SYNA", 101
	in = stockAddTestInput()
	if err := stockAddPending(&in, stagedOrderEvents([]rpc.StagedOrder{same}), ledger, syna, scope); err != nil || in.PendingQuantity != 60 || in.UnderlyingStockBase != 7200 {
		t.Fatalf("a waiting staged buy of the same stock: %v, pending %g", err, in.PendingQuantity)
	}
	sale := buy
	sale.Action = "SELL"
	in = stockAddTestInput()
	if err := stockAddPending(&in, stagedOrderEvents([]rpc.StagedOrder{sale}), ledger, syna, scope); err == nil || !strings.Contains(err.Error(), "pending sale") {
		t.Fatalf("a waiting staged sale: %v, want the Add held", err)
	}
	option := buy
	option.SecType, option.Expiry, option.Strike, option.Right, option.Multiplier = "OPT", "20300118", 100, "C", 100
	in = stockAddTestInput()
	if err := stockAddPending(&in, stagedOrderEvents([]rpc.StagedOrder{option}), ledger, syna, scope); err == nil || !strings.Contains(err.Error(), "non-stock") {
		t.Fatalf("a waiting staged option: %v, want the Add held", err)
	}
}

// A staged buy a person transmitted is counted in stock-entry admission from
// its record's commission bound: its remainder at its limit plus the whole
// bound, once. Its journal events leave the cash count's evidence so its
// open row is not read as unreconciled. A record without a bound, another
// client's order on the ID, or an order still waiting stays with the rest.
func TestTransmittedStagedBuyCountsFromItsRecord(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	now := srv.orderNow()
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	rec := rpc.StagedOrder{OrderRef: "s1", OrderID: 5, ClientID: 15, Account: "DU1234567", Action: "BUY", Quantity: 60, Symbol: "SYNB", Currency: "USD",
		ConID: 102, LimitPrice: 119.5, TIF: "DAY", FeeUpper: new(1.0), StagedAt: now.Add(-time.Hour), State: rpc.StagedOrderTransmitted}
	working := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 5, ClientID: 15, ClientIDPresent: true, Account: "DU1234567",
		OrderRef: "s1", Symbol: "SYNB", SecType: "STK", ConID: 102, Currency: "USD", Action: "BUY", OrderType: "LMT", LimitPrice: 119.5, TIF: "DAY",
		AlgoKnown: true, TotalQuantity: 60, Filled: 20, Remaining: 40, Status: "Submitted"}
	other := working
	other.OrderID, other.OrderRef, other.Symbol, other.ConID = 9, "hand", "SYNC", 103
	events := orderbook.JournalRowsForTest(orderbook.OrderJournalEvent{OrderRef: "s1"}, orderbook.OrderJournalEvent{OrderRef: "hand"})
	split := func(r rpc.StagedOrder, o ibkrlib.OrderLifecycleEvent) ([]ibkrlib.OrderLifecycleEvent, []cashplan.StagedWorkingBuy, orderbook.OrderJournalRows) {
		srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{r}}}
		return srv.transmittedStagedBuys([]ibkrlib.OrderLifecycleEvent{o, other}, events, scope, now)
	}
	rest, matched, kept := split(rec, working)
	if len(rest) != 1 || rest[0].OrderRef != "hand" || len(matched) != 1 || len(kept) != 1 || kept[0].Body.OrderRef != "hand" {
		t.Fatalf("split = rest %+v, matched %+v, events %+v", rest, matched, kept)
	}
	c := cashplan.Commitments{Known: true, Unknown: map[string]string{}, ByCurrency: map[string]float64{}}
	cashplan.TransmittedStagedCommitments(&c, matched)
	if len(c.Unknown) != 0 || c.ByCurrency["USD"] != 40*119.5+1 {
		t.Fatalf("a partly filled transmitted staged buy commits %+v, want its remainder plus the bound", c)
	}
	// Not counted from the record, so a working order of unknown fee as before.
	noFee := rec
	noFee.FeeUpper = nil
	waiting := rec
	waiting.State = rpc.StagedOrderWaiting
	anotherClient := working
	anotherClient.ClientID = 0
	editedQty := working
	editedQty.TotalQuantity = 100
	editedLimit := working
	editedLimit.LimitPrice = 120.5
	editedOrderType := working
	editedOrderType.OrderType = "MKT"
	editedTIF := working
	editedTIF.TIF = "GTC"
	editedRTH := working
	editedRTH.OutsideRth = true
	editedAlgo := working
	editedAlgo.AlgoStrategy = "Adaptive"
	editedAdaptive := working
	editedAdaptive.AdaptivePriority = "Normal"
	editedConID := working
	editedConID.ConID = 999
	priorDay := rec
	priorDay.StagedAt = now.Add(-25 * time.Hour)
	optRec := rec
	optRec.SecType, optRec.Expiry, optRec.Strike, optRec.Right, optRec.Multiplier = "OPT", "20300118", 100, "C", 100
	optEditedMult := working
	optEditedMult.SecType, optEditedMult.Multiplier = "OPT", 10
	for name, tc := range map[string]struct {
		r rpc.StagedOrder
		o ibkrlib.OrderLifecycleEvent
	}{
		"no bound in the record":     {noFee, working},
		"a record still waiting":     {waiting, working},
		"another client on the ID":   {rec, anotherClient},
		"quantity edited in TWS":     {rec, editedQty},
		"limit edited in TWS":        {rec, editedLimit},
		"order type edited in TWS":   {rec, editedOrderType},
		"TIF edited in TWS":          {rec, editedTIF},
		"outside RTH enabled":        {rec, editedRTH},
		"algo attached in TWS":       {rec, editedAlgo},
		"adaptive priority attached": {rec, editedAdaptive},
		"contract id mismatch":       {rec, editedConID},
		"staged on a prior day":      {priorDay, working},
		"option multiplier mismatch": {optRec, optEditedMult},
	} {
		if rest, matched, _ := split(tc.r, tc.o); len(matched) != 0 || len(rest) != 2 {
			t.Errorf("%s: counted from the record (%+v)", name, matched)
		}
	}
	// A transmitted record is no longer waiting: cashplan.StagedCommitments never
	// counts it a second time.
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{rec}}}
	if w, err := srv.waitingStagedOrders(scope, "", nil); err != nil || len(w) != 0 {
		t.Fatalf("a transmitted record read as waiting: %+v, %v", w, err)
	}
}

// placingStagingServer is the option staging server on a configuration that
// enables placing too, so a hand-placed placing review and a staged order can
// meet on one underlying.
func placingStagingServer(t *testing.T) (*Server, *[]*ibkrlib.RawOrder) {
	t.Helper()
	srv, sent, _ := stagingOptionServer(t)
	srv.cfg.Trading.Mode = config.TradingModePaper
	srv.cfg.Gateway.Account, srv.cfg.Gateway.ClientID = "DU1234567", new(15)
	return srv, sent
}

// While a staged order waits on an underlying, a hand-placed placing review
// on it is refused, naming the waiting line. A waiting staged sale of a
// holding and a placed sale of the same holding would each be judged a close
// and together open the short the policy forbids (probe B). Stock and option
// alike; a review the daemon makes for itself is not judged by this rule.
func TestHandPlacedReviewRefusedWhileAStagedOrderWaits(t *testing.T) {
	for _, tc := range []struct {
		name     string
		contract rpc.ContractParams
		qty      int
		limit    float64
	}{
		{"stock", rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK"}, 100, 100},
		{"option", rpc.ContractParams{Symbol: "SYNTHB", SecType: "OPT", Expiry: "20300118", Strike: 100, Right: "C"}, 1, 2.5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := placingStagingServer(t)
			q := float64(tc.qty)
			srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(q, 0, rpc.OrderPositionEffectClose)
			sale := func(stage, hand bool) (*rpc.OrderPreviewResult, error) {
				limit := tc.limit
				return srv.previewOrder(t.Context(), rpc.OrderPreviewParams{Action: "sell", Contract: tc.contract, Quantity: tc.qty, LimitPrice: &limit, Stage: stage, HandPlaced: hand})
			}
			staged, err := sale(true, true)
			if err != nil {
				t.Fatalf("staging review of the sale: %v", err)
			}
			if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: staged.PreviewToken, Origin: rpc.OrderOriginAgent}); err != nil {
				t.Fatalf("stage the sale: %v", err)
			}
			_, err = sale(false, true)
			if err == nil || !strings.Contains(err.Error(), "already waits in TWS") || !strings.Contains(err.Error(), "canary staging clear") {
				t.Fatalf("a hand-placed sale of the holding while a staged sale of it waits: %v, want refused", err)
			}
			if _, err := sale(false, false); err != nil {
				t.Fatalf("a review the daemon makes for itself: %v, want not judged by this rule", err)
			}
			// What waits cannot be read: the hand-placed review is refused.
			srv.orders.orderStaging.mu.Lock()
			srv.orders.orderStaging.unreadable = errTestUnreadableStaging
			srv.orders.orderStaging.mu.Unlock()
			if _, err := sale(false, true); err == nil || !strings.Contains(err.Error(), "cannot be read") {
				t.Fatalf("a hand-placed review on an unreadable staging record: %v, want refused", err)
			}
		})
	}
}

// The rule's exemptions: a modification that does not raise the order's
// quantity, and a staging review, are never refused by it; a placing or
// protected-add review, and a modification that raises the quantity, are.
func TestHandPlacedStagedRefusalScopes(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{{OrderRef: "w", Account: "DU1234567",
		Action: "SELL", Quantity: 100, Symbol: "SYNTHB", Currency: "USD", StagedAt: srv.orderNow().Add(-time.Minute), State: rpc.StagedOrderWaiting}}}}
	draft := rpc.OrderDraft{Action: "SELL", Quantity: 50, Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK", Currency: "USD"}}
	for scope, want := range map[string]bool{rpc.OrderTokenScopePlace: true, rpc.OrderTokenScopeProtectedAdd: true, rpc.OrderTokenScopeStage: false} {
		if err := srv.handPlacedStagedRefusal(draft, scope, 0); (err != nil) != want {
			t.Errorf("scope %s: %v, want refused %v", scope, err, want)
		}
	}
	if err := srv.handPlacedStagedRefusal(draft, rpc.OrderTokenScopeModify, 50); err != nil {
		t.Errorf("a modification that keeps the quantity: %v", err)
	}
	if err := srv.handPlacedStagedRefusal(draft, rpc.OrderTokenScopeModify, 80); err != nil {
		t.Errorf("a modification that shrinks the quantity: %v", err)
	}
	if err := srv.handPlacedStagedRefusal(draft, rpc.OrderTokenScopeModify, 20); err == nil {
		t.Error("a modification that raises the quantity was not refused")
	}
	other := draft
	other.Contract.Symbol = "SYNTHC"
	if err := srv.handPlacedStagedRefusal(other, rpc.OrderTokenScopePlace, 0); err != nil {
		t.Errorf("another underlying: %v", err)
	}
}

// Probe A2: a sold call that is working at the broker, or waiting staged,
// needs the shares as a held one does, though its contract is not held yet.
// A hand-placed sale of those shares is refused; with no pending sold call
// it is not.
func TestShareSaleKeepsCoverForPendingSoldCalls(t *testing.T) {
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	status := srv.tradingStatus(srv.endpoint)
	srv.testSeams.orderDeltaPositionsForTest = func(context.Context) (*rpc.PositionsResult, error) {
		pos := deltaTestPositions()
		pos.Stocks = []rpc.PositionView{{Symbol: "SYNB", SecType: rpc.SecTypeStock, ConID: deltaTestStock, Currency: "EUR", Quantity: 100, Multiplier: 1}}
		pos.Options = nil
		return pos, nil
	}
	inventory := func(orders ...ibkrlib.OrderLifecycleEvent) {
		srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
			return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow(), Orders: orders}, deltaTestScope, nil
		}
	}
	sale := deltaTestStockDraft(rpc.OrderActionSell, 100)
	judge := func() error {
		return srv.uncoveredShortRefusal(t.Context(), status, sale, rpc.OrderPositionImpact{Before: 100, After: 0, Effect: rpc.OrderPositionEffectClose}, true, orderPreviewReplaceTarget{})
	}
	inventory()
	srv.orders.orderStaging = &orderStagingStore{}
	if err := judge(); err != nil {
		t.Fatalf("a sale of shares no call needs: %v", err)
	}
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{{OrderRef: "w", OrderID: 9, Account: "DU1234567",
		Action: "SELL", Quantity: 1, Symbol: "SYNB", Currency: "EUR", SecType: "OPT", ConID: deltaTestShortCalls, Expiry: "20301220", Strike: 75, Right: "C", Multiplier: 100,
		LimitPrice: 2, StagedAt: srv.orderNow().Add(-time.Minute), State: rpc.StagedOrderWaiting}}}}
	if err := judge(); err == nil || !strings.Contains(err.Error(), "short call") {
		t.Fatalf("the shares under a waiting staged sold call: %v, want refused", err)
	}
	srv.orders.orderStaging = &orderStagingStore{}
	inventory(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 9, ClientIDPresent: true, Account: "DU1234567",
		Symbol: "SYNB", SecType: "OPT", ConID: deltaTestShortCalls, Currency: "EUR", Right: "C", Strike: 75, Expiry: "20301220", Multiplier: 100,
		Action: "SELL", OrderType: "LMT", LimitPrice: 2, TotalQuantity: 1, Remaining: 1, Status: "Submitted"})
	if err := judge(); err == nil || !strings.Contains(err.Error(), "short call") {
		t.Fatalf("the shares under a working sold call not yet held: %v, want refused", err)
	}
	// A sold put needs no shares: not this rule's.
	inventory(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 9, ClientIDPresent: true, Account: "DU1234567",
		Symbol: "SYNB", SecType: "OPT", ConID: deltaTestShortPuts, Currency: "EUR", Right: "P", Strike: 75, Expiry: "20301220", Multiplier: 100,
		Action: "SELL", OrderType: "LMT", LimitPrice: 2, TotalQuantity: 1, Remaining: 1, Status: "Submitted"})
	if err := judge(); err != nil {
		t.Fatalf("the shares beside a working sold put: %v", err)
	}
}

// coverTestServer holds 100 SYNB shares (listed in EUR) and judges a
// hand-placed sale of n of them by the cover rule.
func coverTestServer(t *testing.T) (*Server, func(n int) error, func(orders ...ibkrlib.OrderLifecycleEvent)) {
	t.Helper()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	status := srv.tradingStatus(srv.endpoint)
	srv.orders.orderStaging = &orderStagingStore{}
	srv.testSeams.orderDeltaPositionsForTest = func(context.Context) (*rpc.PositionsResult, error) {
		pos := deltaTestPositions()
		pos.Stocks = []rpc.PositionView{{Symbol: "SYNB", SecType: rpc.SecTypeStock, ConID: deltaTestStock, Currency: "EUR", Quantity: 100, Multiplier: 1}}
		pos.Options = nil
		return pos, nil
	}
	inventory := func(orders ...ibkrlib.OrderLifecycleEvent) {
		srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
			return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow(), Orders: orders}, deltaTestScope, nil
		}
	}
	inventory()
	judge := func(n int) error {
		return srv.uncoveredShortRefusal(t.Context(), status, deltaTestStockDraft(rpc.OrderActionSell, n),
			rpc.OrderPositionImpact{Before: 100, After: float64(100 - n), Effect: rpc.OrderPositionEffectReduce}, true, orderPreviewReplaceTarget{})
	}
	return srv, judge, inventory
}

// A working sold call whose broker report carries no multiplier needs 100
// shares, as the positions' own fallback reads an option without one
// (reviewer finding 3).
func TestPendingSoldCallWithoutMultiplierNeedsAHundredShares(t *testing.T) {
	_, judge, inventory := coverTestServer(t)
	inventory(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 9, ClientIDPresent: true, Account: "DU1234567",
		Symbol: "SYNB", SecType: "OPT", ConID: deltaTestShortCalls, Currency: "EUR", Right: "C", Strike: 75, Expiry: "20301220",
		Action: "SELL", OrderType: "LMT", LimitPrice: 2, TotalQuantity: 1, Remaining: 1, Status: "Submitted"})
	if err := judge(50); err == nil || !strings.Contains(err.Error(), "short call") {
		t.Fatalf("a sale of 50 of 100 shares under a working sold call with no multiplier: %v, want refused", err)
	}
}

// The waiting key stays symbol and currency: the cross-currency case is the
// cover rule's, which counts a pending sold call by its symbol. A waiting
// staged USD call and a sale of the same underlying's EUR-listed shares:
// refused.
func TestCoverRuleSeesAStagedCallInAnotherCurrency(t *testing.T) {
	srv, judge, _ := coverTestServer(t)
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{{OrderRef: "w", OrderID: 9, Account: "DU1234567",
		Action: "SELL", Quantity: 1, Symbol: "SYNB", Currency: "USD", SecType: "OPT", ConID: deltaTestShortCalls, Expiry: "20301220", Strike: 75, Right: "C", Multiplier: 100,
		LimitPrice: 2, StagedAt: srv.orderNow().Add(-time.Minute), State: rpc.StagedOrderWaiting}}}}
	if err := judge(100); err == nil || !strings.Contains(err.Error(), "short call") {
		t.Fatalf("the EUR shares under a waiting staged USD call: %v, want refused", err)
	}
}

// A staged order on another account (the daemon switched between a paper
// and a live session on one state) neither blocks a staging review nor a
// hand-placed review on this account (reviewer finding 4).
func TestWaitingKeyIsThisAccounts(t *testing.T) {
	srv, _ := placingStagingServer(t)
	other := rpc.StagedOrder{OrderRef: "w", OrderID: 9, Account: "U7654321", Action: "SELL", Quantity: 100, Symbol: "SYNTHB", Currency: "USD",
		LimitPrice: 100, StagedAt: srv.orderNow().Add(-time.Minute), State: rpc.StagedOrderWaiting}
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{other}}}
	srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(100, 0, rpc.OrderPositionEffectClose)
	limit := 100.0
	sale := rpc.OrderPreviewParams{Action: "sell", Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK"}, Quantity: 100, LimitPrice: &limit, HandPlaced: true}
	if _, err := srv.previewOrder(t.Context(), sale); err != nil {
		t.Fatalf("a hand-placed review beside another account's staged order: %v", err)
	}
	sale.Stage = true
	review, err := srv.previewOrder(t.Context(), sale)
	if err != nil {
		t.Fatalf("a staging review beside another account's staged order: %v", err)
	}
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: review.PreviewToken}); err != nil {
		t.Fatalf("staging beside another account's staged order: %v", err)
	}
	// This account's own waiting order still blocks.
	sale.Stage = false
	if _, err := srv.previewOrder(t.Context(), sale); err == nil || !strings.Contains(err.Error(), "already waits in TWS") {
		t.Fatalf("a hand-placed review beside this account's staged order: %v, want refused", err)
	}
}

// The cash sweep's plan counts what waiting staged buys commit, as an Add
// does: cost and commission bound per currency, an option at its
// multiplier; a transmitted staged buy from its recorded bound, once,
// beside its broker order; an unreadable record leaves commitments unknown
// (reviewer finding 1).
func TestCashSweepCountsStagedBuys(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	scope := srv.currentBrokerStateScope()
	inventory := func(orders ...ibkrlib.OrderLifecycleEvent) {
		srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
			return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow(), Orders: orders}, scope, nil
		}
	}
	inventory()
	now := srv.orderNow()
	stock := rpc.StagedOrder{OrderRef: "s1", OrderID: 5, ClientID: 15, Account: scope.Account, Action: "BUY", Quantity: 60, Symbol: "SYNTHB", Currency: "USD",
		ConID: 102, LimitPrice: 120, TIF: "DAY", FeeUpper: new(1.0), StagedAt: now.Add(-time.Minute), State: rpc.StagedOrderWaiting}
	option := rpc.StagedOrder{OrderRef: "s2", OrderID: 6, ClientID: 15, Account: scope.Account, Action: "BUY", Quantity: 2, Symbol: "SYNTHC", Currency: "USD",
		ConID: 9001, SecType: "OPT", Expiry: "20300118", Strike: 100, Right: "C", Multiplier: 100, LimitPrice: 2.5, TIF: "DAY", FeeUpper: new(2.0),
		StagedAt: now.Add(-time.Minute), State: rpc.StagedOrderWaiting}
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{stock, option}}}
	e := &proposalEngine{server: srv, now: srv.orderNow}
	c := e.cashSweepCommitments(t.Context(), scope)
	if !c.Known || len(c.Unknown) != 0 || c.ByCurrency["USD"] != 60*120+1+2*2.5*100+2 {
		t.Fatalf("commitments beside two waiting staged buys = %+v, want %g USD", c, 60*120+1+2*2.5*100+2.0)
	}
	// Transmitted: working at the broker with no journal send attempt;
	// counted once from the record's bound.
	stock.State = rpc.StagedOrderTransmitted
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{stock}}}
	inventory(ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 5, ClientID: 15, ClientIDPresent: true, Account: scope.Account,
		OrderRef: "s1", Symbol: "SYNTHB", SecType: "STK", ConID: 102, Currency: "USD", Action: "BUY", OrderType: "LMT", LimitPrice: 120, TIF: "DAY",
		AlgoKnown: true, TotalQuantity: 60, Remaining: 60, Status: "Submitted"})
	c = e.cashSweepCommitments(t.Context(), scope)
	if !c.Known || len(c.Unknown) != 0 || c.ByCurrency["USD"] != 60*120+1 {
		t.Fatalf("commitments beside a transmitted staged buy = %+v, want 7,201 USD once", c)
	}
	srv.orders.orderStaging = &orderStagingStore{unreadable: errTestUnreadableStaging}
	inventory()
	if c = e.cashSweepCommitments(t.Context(), scope); c.Known && len(c.Unknown) == 0 && c.Reason == "" {
		t.Fatalf("commitments on an unreadable staging record = %+v, want unknown", c)
	}
}

// A person's `canary reduce` of a line is refused while a staged order
// waits on its underlying, as a hand-placed order is (reviewer finding 2): a
// staged and a reduced sale of one holding would each read as a close.
func TestReduceRefusedWhileAStagedOrderWaits(t *testing.T) {
	srv, _ := newReducePreviewTestServer(t, reduceTestStockRow(100), reduceTestOptionRow(2))
	scope := srv.currentBrokerStateScope()
	wait := func(o rpc.StagedOrder) {
		o.OrderRef, o.OrderID, o.Account, o.Currency, o.TIF = "w", 9, scope.Account, "USD", "DAY"
		o.StagedAt, o.State = srv.orderNow().Add(-time.Minute), rpc.StagedOrderWaiting
		srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{o}}}
	}
	for name, tc := range map[string]struct {
		conID  int
		staged rpc.StagedOrder
	}{
		"stock":  {reduceTestStockConID, rpc.StagedOrder{Action: "SELL", Quantity: 100, Symbol: "SYN", LimitPrice: 25}},
		"option": {reduceTestOptionConID, rpc.StagedOrder{Action: "SELL", Quantity: 2, Symbol: "SYN", SecType: "OPT", Expiry: "20301218", Strike: 30, Right: "C", Multiplier: 100, LimitPrice: 2.5}},
	} {
		srv.orders.orderStaging = &orderStagingStore{}
		if res, err := srv.tradeProposalReducePreview(t.Context(), rpc.TradeProposalReduceParams{ConID: tc.conID, Percent: 50}); err != nil || !res.Accepted {
			t.Fatalf("%s: a reduce with nothing staged: %+v %v", name, res, err)
		}
		wait(tc.staged)
		res, err := srv.tradeProposalReducePreview(t.Context(), rpc.TradeProposalReduceParams{ConID: tc.conID, Percent: 50})
		if err != nil || res.Accepted || len(res.Blockers) == 0 || !strings.Contains(res.Blockers[0].Message, "already waits in TWS") {
			t.Fatalf("%s: a reduce while a staged sale of the line waits: %+v %v, want refused", name, res, err)
		}
	}
}

// Currency leveling counts waiting staged stock and option buys (principal)
// against funding-currency cash so conversions do not turn the funding
// currency into a debit when the user transmits the waiting line; an
// unreadable staging record leaves commitments unknown.
func TestCurrencyLevelingCountsStagedBuys(t *testing.T) {
	srv, _ := newOrderStagingTestServer(t)
	scope := srv.currentBrokerStateScope()
	srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
		return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow()}, scope, nil
	}
	now := srv.orderNow()
	eurStock := rpc.StagedOrder{OrderRef: "l1", OrderID: 5, ClientID: 15, Account: scope.Account, Action: "BUY", Quantity: 100, Symbol: "SYNTHE", Currency: "EUR",
		ConID: 201, LimitPrice: 150, TIF: "DAY", StagedAt: now.Add(-time.Minute), State: rpc.StagedOrderWaiting}
	eurOpt := rpc.StagedOrder{OrderRef: "l2", OrderID: 6, ClientID: 15, Account: scope.Account, Action: "BUY", Quantity: 2, Symbol: "SYNTHF", Currency: "EUR",
		ConID: 202, SecType: "OPT", Expiry: "20300118", Strike: 50, Right: "C", Multiplier: 100, LimitPrice: 5, TIF: "DAY",
		StagedAt: now.Add(-time.Minute), State: rpc.StagedOrderWaiting}
	otherAccount := eurStock
	otherAccount.OrderRef, otherAccount.Account = "l3", "U7654321"
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{eurStock, eurOpt, otherAccount}}}
	acct := &rpc.AccountResult{
		AccountID:          scope.Account,
		BaseCurrency:       "EUR",
		CurrencyExposure:   []rpc.CurrencyExposure{{Currency: "USD", CashCcy: -20000, CashObserved: true, ExchangeRate: 0.92}},
		BaseCurrencyLedger: &rpc.CurrencyExposure{Currency: "EUR", CashCcy: 60000, CashObserved: true, ExchangeRate: 1},
		Authority: &rpc.AccountDataAuthority{
			Scope: rpc.AccountDataScope{AccountID: scope.Account, AccountMode: scope.Mode}, Availability: rpc.AccountDataAvailable,
			Freshness: rpc.AccountDataFreshnessCurrent, AsOf: now, Fields: &rpc.AccountFieldAvailability{BaseCurrency: true, CurrencyExposure: true},
		},
	}
	e := &proposalEngine{server: srv, now: srv.orderNow}
	in := e.currencyLevelingInput(t.Context(), acct, scope, now)
	wantEUR := 100*150.0 + 2*5.0*100
	if len(in.CommittedUnknown) != 0 || in.Committed["EUR"] != wantEUR {
		t.Fatalf("leveling committed = %+v unknown = %+v, want EUR=%g", in.Committed, in.CommittedUnknown, wantEUR)
	}
	srv.orders.orderStaging = &orderStagingStore{unreadable: errTestUnreadableStaging}
	in = e.currencyLevelingInput(t.Context(), acct, scope, now)
	if len(in.CommittedUnknown) == 0 {
		t.Fatalf("leveling on an unreadable staging record left CommittedUnknown empty: %+v", in)
	}
}

// Single reduce, portfolio/scoped reduce, and stock trailing-stop proposals
// hold back shares needed to cover pending (working or waiting staged) sold
// calls so reducing shares cannot leave a pending short call uncovered.
func TestReduceAndTrailingStopRespectPendingSoldCalls(t *testing.T) {
	srv, _ := newReducePreviewTestServer(t, reduceTestStockRow(100))
	scope := srv.currentBrokerStateScope()
	workingCall := ibkrlib.OrderLifecycleEvent{
		Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 41, ClientID: 15, ClientIDPresent: true,
		Account: scope.Account, OrderRef: "sc1", Symbol: "SYN", SecType: "OPT", ConID: 9901,
		Right: "C", Expiry: "20301220", Multiplier: 100, Action: "SELL", OrderType: "LMT",
		LimitPrice: 2.5, TotalQuantity: 1, Remaining: 1, Status: "Submitted",
	}
	srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
		return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow(), Orders: []ibkrlib.OrderLifecycleEvent{workingCall}}, scope, nil
	}
	// Single reduce of 100 shares under 1 working sold call: refused.
	res, err := srv.tradeProposalReducePreview(t.Context(), rpc.TradeProposalReduceParams{ConID: reduceTestStockConID, Percent: 100})
	if err != nil || res.Accepted || !hasBlocker(res.Blockers, previewUncoveredShortCode) {
		t.Fatalf("single reduce under working sold call = %+v err=%v, want %s blocker", res, err, previewUncoveredShortCode)
	}
	// Portfolio net and scoped longs sweeps hold back SYN's 100 covered shares.
	other := reduceTestStockRow(100)
	other.ConID, other.Symbol = 7777, "SYNO"
	pos := reduceTestPortfolio([]rpc.PositionView{reduceTestStockRow(100), other}, nil)
	srv.testSeams.positionsForTest = func(context.Context) (*rpc.PositionsResult, error) { return pos, nil }
	for _, mode := range []string{rpc.ReduceModeNet, rpc.ReduceModeLongs} {
		pRes := &rpc.TradeProposalReducePortfolioResult{}
		cands, blockers := srv.reducePortfolioSelect(t.Context(), rpc.TradeProposalReducePortfolioParams{Mode: mode, Percent: 50}, pos, pRes)
		if len(blockers) != 0 {
			t.Fatalf("%s sweep blockers = %+v", mode, blockers)
		}
		if _, found := reduceFindCandidate(cands, reduceTestStockConID); found {
			t.Fatalf("%s sweep selected SYN shares that cover a working sold call: %+v", mode, cands)
		}
		if _, found := reduceFindCandidate(cands, other.ConID); !found {
			t.Fatalf("%s sweep dropped uncovered SYNO: %+v", mode, cands)
		}
	}
	// Trailing-stop sizing holds back shares covering both a working sold call
	// and a waiting staged sold call.
	coverPos, err := srv.positionsWithPendingSoldCalls(t.Context(), pos, scope, nil)
	if err != nil {
		t.Fatalf("positionsWithPendingSoldCalls: %v", err)
	}
	if covered := bookdelta.SharesCoveringShortOptions(coverPos, reduceTestStockRow(100)); covered != 100 {
		t.Fatalf("covered shares under working sold call = %g, want 100", covered)
	}
	srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
		return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow()}, scope, nil
	}
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{{
		OrderRef: "st1", OrderID: 42, ClientID: 15, Account: scope.Account, Action: "SELL", Quantity: 1,
		Symbol: "SYN", Currency: "USD", SecType: "OPT", ConID: 9902, Expiry: "20301220", Strike: 30, Right: "C", Multiplier: 100,
		LimitPrice: 2.5, StagedAt: srv.orderNow().Add(-time.Minute), State: rpc.StagedOrderWaiting,
	}}}}
	coverPos, err = srv.positionsWithPendingSoldCalls(t.Context(), pos, scope, nil)
	if err != nil {
		t.Fatalf("positionsWithPendingSoldCalls (staged): %v", err)
	}
	if covered := bookdelta.SharesCoveringShortOptions(coverPos, reduceTestStockRow(100)); covered != 100 {
		t.Fatalf("covered shares under waiting staged sold call = %g, want 100", covered)
	}
	// Unreadable staging store fails closed.
	srv.orders.orderStaging = &orderStagingStore{unreadable: errTestUnreadableStaging}
	if _, err := srv.positionsWithPendingSoldCalls(t.Context(), pos, scope, nil); err == nil {
		t.Fatal("positionsWithPendingSoldCalls on unreadable staging record succeeded, want error")
	}
}

// Staging caps, status view and clear are scoped to the active account so
// prior paper-account test lines never exhaust a live account's waiting or
// daily caps or get mixed into its status.
func TestStagingCountsStatusAndClearAreAccountScoped(t *testing.T) {
	srv, _ := placingStagingServer(t)
	now := srv.orderNow()
	var paperOrders []rpc.StagedOrder
	for i := range 5 {
		paperOrders = append(paperOrders, rpc.StagedOrder{
			OrderRef: fmt.Sprintf("other-%d", i), OrderID: 100 + i, Account: "U7654321",
			Action: "BUY", Quantity: 1, Symbol: fmt.Sprintf("SYNP%d", i), Currency: "USD",
			LimitPrice: 10, StagedAt: now.Add(-time.Minute), State: rpc.StagedOrderWaiting,
		})
	}
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: paperOrders}}
	view := srv.stagingStatusView()
	if view.Waiting != 0 || view.Today != 0 || len(view.Orders) != 0 {
		t.Fatalf("status view leaked another account's orders: waiting=%d today=%d orders=%d", view.Waiting, view.Today, len(view.Orders))
	}
	// Staging on DU1234567 succeeds despite 5 waiting lines on U7654321.
	if _, err := srv.stageOrder(t.Context(), rpc.OrderStageParams{PreviewToken: stageReview(t, srv).PreviewToken}); err != nil {
		t.Fatalf("staging on this account was blocked by another account's cap: %v", err)
	}
	view = srv.stagingStatusView()
	if view.Waiting != 1 || view.Today != 1 || len(view.Orders) != 1 {
		t.Fatalf("status view after staging = waiting=%d today=%d orders=%d, want 1/1/1", view.Waiting, view.Today, len(view.Orders))
	}
	// Clearing on DU1234567 clears only DU1234567 and leaves U7654321 intact.
	if _, err := srv.clearStagedWaiting(t.Context(), rpc.StagingClearParams{Origin: rpc.OrderOriginHumanTTY}); err != nil {
		t.Fatalf("clear: %v", err)
	}
	if w, _ := srv.orders.orderStaging.snapshot().counts("DU1234567", now); w != 0 {
		t.Fatalf("DU1234567 waiting after clear = %d, want 0", w)
	}
	if w, _ := srv.orders.orderStaging.snapshot().counts("U7654321", now); w != 5 {
		t.Fatalf("U7654321 waiting after DU1234567 clear = %d, want 5", w)
	}
}
