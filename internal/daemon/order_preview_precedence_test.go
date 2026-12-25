// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/settingsdoc"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The tests in this file pin the order in which an order preview works: which
// refusal wins when two apply, which broker reads have happened by then, and
// what a granted preview signs, records and warns about. Each refusal case
// makes two refusals true at once and names the one a caller sees.

// previewOrderOfWorkServer is a paper-trading preview server whose quote,
// position and WhatIf reads append their name to the returned log.
func previewOrderOfWorkServer(t *testing.T) (*Server, *[]string) {
	t.Helper()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	return srv, recordPreviewReads(srv)
}

// recordPreviewReads replaces the three broker reads of a preview with ones
// that answer a plain accepted order and log their name.
func recordPreviewReads(srv *Server) *[]string {
	calls := &[]string{}
	srv.testSeams.orderPreviewPositionImpact = func(context.Context, rpc.ContractParams, string, int) (rpc.OrderPositionImpact, error) {
		*calls = append(*calls, "position")
		return rpc.OrderPositionImpact{Before: 0, After: 10, Effect: rpc.OrderPositionEffectOpen}, nil
	}
	srv.testSeams.orderPreviewQuote = func(ctx context.Context, c rpc.ContractParams, d time.Duration) (rpc.OrderQuoteSnapshot, error) {
		*calls = append(*calls, "quote")
		return fixedPreviewQuote(100, 101)(ctx, c, d)
	}
	srv.testSeams.orderPreviewWhatIf = func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
		*calls = append(*calls, "whatif")
		return rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true}, nil
	}
	return calls
}

func plainStockBuy() rpc.OrderPreviewParams {
	return rpc.OrderPreviewParams{Action: "buy", Contract: rpc.ContractParams{Symbol: "SYNTHB", SecType: "STK", Currency: "USD"}, Quantity: 10, LimitPrice: new(100.0)}
}

func failingPosition(calls *[]string) func(context.Context, rpc.ContractParams, string, int) (rpc.OrderPositionImpact, error) {
	return func(context.Context, rpc.ContractParams, string, int) (rpc.OrderPositionImpact, error) {
		*calls = append(*calls, "position")
		return rpc.OrderPositionImpact{}, errors.New("positions are not readable")
	}
}

func failingQuote(calls *[]string) func(context.Context, rpc.ContractParams, time.Duration) (rpc.OrderQuoteSnapshot, error) {
	return func(context.Context, rpc.ContractParams, time.Duration) (rpc.OrderQuoteSnapshot, error) {
		*calls = append(*calls, "quote")
		return rpc.OrderQuoteSnapshot{}, errors.New("no quote arrived")
	}
}

func failingWhatIf(calls *[]string) func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
	return func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
		*calls = append(*calls, "whatif")
		return rpc.OrderWhatIfResult{}, errors.New("the broker did not answer")
	}
}

// bumpTradingControls gives the server a settings store and returns a
// function that moves its trading-control generation on.
func bumpTradingControls(srv *Server) func() {
	store := &platformSettingsStore{}
	srv.policies.platformSettings = store
	return func() {
		store.mu.Lock()
		store.data.TradingControlGeneration++
		store.mu.Unlock()
	}
}

// closedOnSaturday moves the server to a Saturday and lets it read the
// embedded calendars, which a server with replaced broker reads leaves alone.
func closedOnSaturday(srv *Server) {
	closed := time.Date(2026, 5, 30, 12, 0, 0, 0, time.UTC)
	srv.now = func() time.Time { return closed }
	srv.testSeams.previewSessionAt = func(market marketcal.Market, at time.Time) (marketcal.Session, error) {
		return marketcal.New().SessionAt(market, at)
	}
	srv.testSeams.orderStockPhaseAt = func(at time.Time) (marketcal.Phase, bool) {
		phase, _, known := marketcal.New().USEquityPhaseAt(at)
		return phase, known
	}
}

func waitingStagedSale(srv *Server, symbol string) *orderStagingStore {
	return &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{{OrderRef: "w", Account: "DU1234567",
		Action: "SELL", Quantity: 100, Symbol: symbol, Currency: "USD", StagedAt: srv.orderNow().Add(-time.Minute), State: rpc.StagedOrderWaiting}}}}
}

func TestOrderPreviewRefusalPrecedence(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		// arrange makes two refusals apply and returns the request.
		arrange func(t *testing.T, srv *Server, calls *[]string) rpc.OrderPreviewParams
		// wantCode is the first blocker's code, wantText a part of the error.
		// notText is a part of the refusal that lost.
		wantCode, wantText, notText string
		wantCalls                   []string
	}{
		{
			name: "trading disabled before a bad action",
			arrange: func(_ *testing.T, srv *Server, _ *[]string) rpc.OrderPreviewParams {
				srv.cfg.Trading.Mode = config.TradingModeDisabled
				p := plainStockBuy()
				p.Action = "hold"
				return p
			},
			wantCode: "trading_disabled", wantText: "set [trading].mode to paper or live",
		},
		{
			name: "a blocked gateway before a missing token signer",
			arrange: func(_ *testing.T, srv *Server, _ *[]string) rpc.OrderPreviewParams {
				srv.testSeams.gatewayReadyForTrading = func() bool { return false }
				srv.orders.orderTokens = nil
				return plainStockBuy()
			},
			wantCode: "gateway_unavailable", wantText: "require a connected IBKR Gateway/TWS session",
		},
		{
			name: "a missing token signer before a bad action",
			arrange: func(_ *testing.T, srv *Server, _ *[]string) rpc.OrderPreviewParams {
				srv.orders.orderTokens = nil
				p := plainStockBuy()
				p.Action = "hold"
				return p
			},
			wantCode: previewTokenUnavailableCode, wantText: "order preview token signer is unavailable",
		},
		{
			name: "an unknown replacement target before a bad action",
			arrange: func(_ *testing.T, _ *Server, _ *[]string) rpc.OrderPreviewParams {
				p := plainStockBuy()
				p.ReplaceID, p.Action = "no-such-order", "hold"
				return p
			},
			wantCode: previewGenericFailureCode, notText: "action must be buy or sell",
		},
		{
			name: "a bad action before a bad contract",
			arrange: func(_ *testing.T, _ *Server, _ *[]string) rpc.OrderPreviewParams {
				p := plainStockBuy()
				p.Action, p.Contract = "hold", rpc.ContractParams{SecType: "STK"}
				return p
			},
			wantCode: previewGenericFailureCode, wantText: "action must be buy or sell",
		},
		{
			name: "a bad contract before a bad quantity",
			arrange: func(_ *testing.T, _ *Server, _ *[]string) rpc.OrderPreviewParams {
				p := plainStockBuy()
				p.Contract, p.Quantity = rpc.ContractParams{SecType: "STK"}, 0
				return p
			},
			wantCode: previewGenericFailureCode, wantText: "symbol",
		},
		{
			name: "a bad quantity before conversion terms on a stock",
			arrange: func(_ *testing.T, _ *Server, _ *[]string) rpc.OrderPreviewParams {
				p := plainStockBuy()
				p.Quantity, p.FX = 0, &rpc.OrderFXTerms{}
				return p
			},
			wantCode: previewGenericFailureCode, wantText: "quantity must be positive",
		},
		{
			name: "conversion terms on a stock before a closed market",
			arrange: func(_ *testing.T, srv *Server, _ *[]string) rpc.OrderPreviewParams {
				closedOnSaturday(srv)
				p := plainStockBuy()
				p.LimitPrice, p.FX = nil, &rpc.OrderFXTerms{}
				return p
			},
			wantCode: previewGenericFailureCode, wantText: "conversion terms apply to a CASH preview only",
		},
		{
			name: "a closed market before the outside-hours rule",
			arrange: func(_ *testing.T, srv *Server, _ *[]string) rpc.OrderPreviewParams {
				closedOnSaturday(srv)
				p := plainStockBuy()
				p.LimitPrice, p.OutsideRTH = nil, true
				return p
			},
			wantCode: previewMarketClosedCode, wantText: "requires an open market session",
		},
		{
			name: "the outside-hours rule before the position read",
			arrange: func(_ *testing.T, srv *Server, calls *[]string) rpc.OrderPreviewParams {
				closedOnSaturday(srv)
				srv.testSeams.orderPreviewPositionImpact = failingPosition(calls)
				p := plainStockBuy()
				p.OutsideRTH = true
				return p
			},
			wantCode: previewOutsideHoursCode, wantText: "outside regular hours",
		},
		{
			name: "an unreadable position before an unsupported order type",
			arrange: func(_ *testing.T, srv *Server, calls *[]string) rpc.OrderPreviewParams {
				srv.testSeams.orderPreviewPositionImpact = failingPosition(calls)
				p := plainStockBuy()
				p.OrderType = "MKT"
				return p
			},
			wantCode: previewPositionUnavailableCode, wantText: "positions are not readable",
			wantCalls: []string{"position"},
		},
		{
			name: "an unsupported order type before Adaptive's own rule",
			arrange: func(_ *testing.T, _ *Server, _ *[]string) rpc.OrderPreviewParams {
				p := plainStockBuy()
				p.OrderType, p.AdaptivePriority = "MKT", "Hasty"
				return p
			},
			wantCode: previewGenericFailureCode, wantText: "order preview supports LMT, TRAIL, and TRAIL LIMIT orders only",
			wantCalls: []string{"position"},
		},
		{
			name: "Adaptive's own rule before a bad time in force",
			arrange: func(_ *testing.T, _ *Server, _ *[]string) rpc.OrderPreviewParams {
				p := plainStockBuy()
				p.AdaptivePriority, p.TIF = "Hasty", "GTC"
				return p
			},
			wantCode: previewGenericFailureCode, wantText: "Adaptive requires a limit order",
			wantCalls: []string{"position"},
		},
		{
			name: "a bad time in force before the quote read",
			arrange: func(_ *testing.T, srv *Server, calls *[]string) rpc.OrderPreviewParams {
				srv.testSeams.orderPreviewQuote = failingQuote(calls)
				p := plainStockBuy()
				p.TIF = "GTC"
				return p
			},
			wantCode: previewGenericFailureCode, wantText: "order preview supports DAY time-in-force",
			wantCalls: []string{"position"},
		},
		{
			name: "a failed quote before a pricing refusal",
			arrange: func(_ *testing.T, srv *Server, calls *[]string) rpc.OrderPreviewParams {
				srv.testSeams.orderPreviewQuote = failingQuote(calls)
				p := plainStockBuy()
				p.OrderType, p.Bounded, p.LimitPrice = "TRAIL", &rpc.OrderBoundedLimit{}, nil
				return p
			},
			wantCode: previewQuoteUnavailableCode, wantText: "no quote arrived",
			wantCalls: []string{"position", "quote"},
		},
		{
			name: "a pricing refusal before the order cap",
			arrange: func(_ *testing.T, _ *Server, _ *[]string) rpc.OrderPreviewParams {
				p := plainStockBuy()
				p.OrderType, p.Bounded, p.LimitPrice, p.Quantity = "TRAIL", &rpc.OrderBoundedLimit{}, nil, 100000
				return p
			},
			wantCode: previewGenericFailureCode, wantText: "bounded-limit strategy prices LMT orders only",
			wantCalls: []string{"position", "quote"},
		},
		{
			name: "the order cap before the broker's WhatIf",
			arrange: func(_ *testing.T, srv *Server, calls *[]string) rpc.OrderPreviewParams {
				srv.testSeams.orderPreviewWhatIf = failingWhatIf(calls)
				p := plainStockBuy()
				p.Quantity = 100000
				return p
			},
			wantCode: previewRiskLimitCode, wantText: "exceeds the order cap in force",
			wantCalls: []string{"position", "quote"},
		},
		{
			name: "a failed WhatIf before a staged order already waiting",
			arrange: func(_ *testing.T, srv *Server, calls *[]string) rpc.OrderPreviewParams {
				srv.orders.orderStaging = waitingStagedSale(srv, "SYNTHB")
				srv.testSeams.orderPreviewWhatIf = failingWhatIf(calls)
				p := plainStockBuy()
				p.HandPlaced = true
				return p
			},
			wantCode: previewWhatIfFailedCode, wantText: "the broker did not answer",
			wantCalls: []string{"position", "quote", "whatif"},
		},
		{
			name: "a staged order already waiting before an attached stop without Add",
			arrange: func(_ *testing.T, srv *Server, _ *[]string) rpc.OrderPreviewParams {
				srv.orders.orderStaging = waitingStagedSale(srv, "SYNTHB")
				p := plainStockBuy()
				p.HandPlaced, p.AttachedStop = true, &rpc.AttachedStockStop{}
				return p
			},
			wantCode: stagedOrderWaitingCode, wantText: "already waits in TWS",
			wantCalls: []string{"position", "quote", "whatif"},
		},
		{
			name: "an attached stop without Add before changed trading controls",
			arrange: func(_ *testing.T, srv *Server, calls *[]string) rpc.OrderPreviewParams {
				bump := bumpTradingControls(srv)
				srv.testSeams.orderPreviewWhatIf = func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
					*calls = append(*calls, "whatif")
					bump()
					return rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true}, nil
				}
				p := plainStockBuy()
				p.AttachedStop = &rpc.AttachedStockStop{}
				return p
			},
			wantCode: previewGenericFailureCode, wantText: "attached stop requires a new stock Add review",
			wantCalls: []string{"position", "quote", "whatif", "position"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv, calls := previewOrderOfWorkServer(t)
			p := tc.arrange(t, srv, calls)
			res, err := srv.previewOrder(t.Context(), p)
			if err == nil {
				t.Fatalf("preview granted (scope %s), want refused with %s", res.PreviewTokenScope, tc.wantCode)
			}
			blockers := previewFailureBlockers(err)
			if blockers[0].Code != tc.wantCode || !strings.Contains(err.Error(), tc.wantText) || (tc.notText != "" && strings.Contains(err.Error(), tc.notText)) {
				t.Fatalf("refusal = %s: %v, want %s containing %q", blockers[0].Code, err, tc.wantCode, tc.wantText)
			}
			if !slices.Equal(*calls, tc.wantCalls) {
				t.Fatalf("broker reads before the refusal = %v, want %v", *calls, tc.wantCalls)
			}
			if events := previewedJournalEvents(t, srv); len(events) != 0 {
				t.Fatalf("a refused preview left %d journal events", len(events))
			}
		})
	}
}

// The staging review judges its own draft rule and the one-per-underlying
// rule only after the broker's WhatIf answered, and a failed WhatIf wins.
func TestStagingReviewRefusalPrecedence(t *testing.T) {
	t.Parallel()
	t.Run("a failed WhatIf before a staged order on the same underlying", func(t *testing.T) {
		t.Parallel()
		srv, _ := newOrderStagingTestServer(t)
		calls := recordPreviewReads(srv)
		srv.orders.orderStaging = waitingStagedSale(srv, "SYNTHB")
		srv.testSeams.orderPreviewWhatIf = failingWhatIf(calls)
		p := plainStockBuy()
		p.Stage = true
		_, err := srv.previewOrder(t.Context(), p)
		if code := previewFailureCode(err); err == nil || code != previewWhatIfFailedCode {
			t.Fatalf("refusal = %s: %v, want %s", code, err, previewWhatIfFailedCode)
		}
		if want := []string{"position", "quote", "whatif"}; !slices.Equal(*calls, want) {
			t.Fatalf("broker reads = %v, want %v", *calls, want)
		}
	})
	t.Run("a staged order on the same underlying before changed trading controls", func(t *testing.T) {
		t.Parallel()
		srv, _ := newOrderStagingTestServer(t)
		calls := recordPreviewReads(srv)
		srv.orders.orderStaging = waitingStagedSale(srv, "SYNTHB")
		bump := bumpTradingControls(srv)
		srv.testSeams.orderPreviewWhatIf = func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
			*calls = append(*calls, "whatif")
			bump()
			return rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true}, nil
		}
		p := plainStockBuy()
		p.Stage = true
		_, err := srv.previewOrder(t.Context(), p)
		if code := previewFailureCode(err); err == nil || code != orderStagingRefusedCode || !errors.Is(err, errStagingRefused) {
			t.Fatalf("refusal = %s: %v, want %s", code, err, orderStagingRefusedCode)
		}
		if want := []string{"position", "quote", "whatif"}; !slices.Equal(*calls, want) {
			t.Fatalf("broker reads = %v, want %v", *calls, want)
		}
	})
	t.Run("a replacement before the staging shape", func(t *testing.T) {
		t.Parallel()
		srv, _ := newOrderStagingTestServer(t)
		p := plainStockBuy()
		p.Stage, p.ReplaceID, p.TIF = true, "no-such-order", "GTC"
		_, err := srv.previewOrder(t.Context(), p)
		if err == nil || errors.Is(err, errStagingRefused) || strings.Contains(err.Error(), "staged") {
			t.Fatalf("refusal = %v, want the replacement refused first", err)
		}
	})
	t.Run("the staging shape before a bad action", func(t *testing.T) {
		t.Parallel()
		srv, _ := newOrderStagingTestServer(t)
		p := plainStockBuy()
		p.Stage, p.TIF, p.Action = true, "GTC", "hold"
		_, err := srv.previewOrder(t.Context(), p)
		if err == nil || strings.Contains(err.Error(), "action must be buy or sell") {
			t.Fatalf("refusal = %v, want the staging shape refused first", err)
		}
	})
}

// A latched drawdown brake is judged after the order cap and before the
// broker is asked for a WhatIf.
func TestOrderPreviewJudgesTheCapThenTheBrakeThenAsksTheBroker(t *testing.T) {
	srv, st, c, now := brakeTestServer(t)
	st.Observe(260000, now.Add(-3*time.Minute), c, testLiveObserveScope, true)
	st.Observe(240000, now.Add(-2*time.Minute), c, testLiveObserveScope, true)
	calls := recordPreviewReads(srv)
	srv.testSeams.orderPreviewQuote = func(ctx context.Context, c rpc.ContractParams, d time.Duration) (rpc.OrderQuoteSnapshot, error) {
		*calls = append(*calls, "quote")
		return fixedPreviewQuote(2.4, 2.6)(ctx, c, d)
	}
	srv.testSeams.orderPreviewWhatIf = failingWhatIf(calls)

	overCap := brakeStockBuy()
	overCap.Quantity = 1000000
	_, err := srv.previewOrder(t.Context(), overCap)
	if code := previewFailureCode(err); err == nil || code != previewRiskLimitCode {
		t.Fatalf("over the cap under a latched brake = %s: %v, want %s", code, err, previewRiskLimitCode)
	}
	*calls = nil
	_, err = srv.previewOrder(t.Context(), brakeStockBuy())
	if code := previewFailureCode(err); err == nil || code != drawdownBrakeCode {
		t.Fatalf("within the cap under a latched brake = %s: %v, want %s", code, err, drawdownBrakeCode)
	}
	if want := []string{"position", "quote"}; !slices.Equal(*calls, want) {
		t.Fatalf("broker reads before the brake's refusal = %v, want %v", *calls, want)
	}
}

// Trading controls that change while the broker is asked refuse the preview:
// no token is minted and nothing is recorded.
func TestOrderPreviewRefusesWhenTradingControlsChangeDuringIt(t *testing.T) {
	t.Parallel()
	srv, calls := previewOrderOfWorkServer(t)
	bump := sync.OnceFunc(bumpTradingControls(srv))
	srv.testSeams.orderPreviewWhatIf = func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
		*calls = append(*calls, "whatif")
		bump()
		return rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true}, nil
	}
	_, err := srv.previewOrder(t.Context(), plainStockBuy())
	if code := previewFailureCode(err); err == nil || code != tradingControlsChangedBlockerCode || !errors.Is(err, ErrTradingDisabled) {
		t.Fatalf("refusal = %s: %v, want %s", code, err, tradingControlsChangedBlockerCode)
	}
	if events := previewedJournalEvents(t, srv); len(events) != 0 {
		t.Fatalf("a refused preview left %d journal events", len(events))
	}
	// A preview on settled controls signs the generation it started under.
	res, err := srv.previewOrder(t.Context(), plainStockBuy())
	if err != nil {
		t.Fatalf("preview on settled controls: %v", err)
	}
	payload, err := srv.orders.orderTokens.verify(res.PreviewToken)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if payload.TradingControlGeneration != 1 {
		t.Fatalf("signed control generation = %d, want 1", payload.TradingControlGeneration)
	}
}

// Engaging trading.freeze during the rulebook warning read refuses the
// preview rather than returning a submit-eligible token after the freeze took
// effect.
func TestOrderPreviewRefusesWhenFreezeEngagesDuringRulebookRead(t *testing.T) {
	t.Parallel()
	srv, _ := previewOrderOfWorkServer(t)
	store, err := newPlatformSettingsStore(t.TempDir() + "/platform-settings.json")
	if err != nil {
		t.Fatal(err)
	}
	srv.policies.platformSettings = store

	whatIfDone := make(chan struct{})
	srv.testSeams.orderPreviewWhatIf = func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
		close(whatIfDone)
		return rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true}, nil
	}

	// Hold the rulebook single-flight lock so rulesForPreview blocks until the
	// freeze is committed after previewMintToken and previewRecord have run.
	srv.rules.rulesEvaluationMu.Lock()
	type previewOutcome struct {
		res *rpc.OrderPreviewResult
		err error
	}
	done := make(chan previewOutcome, 1)
	go func() {
		res, previewErr := srv.previewOrder(t.Context(), plainStockBuy())
		done <- previewOutcome{res: res, err: previewErr}
	}()

	<-whatIfDone
	// Give previewOrder one lock-poll tick after WhatIf answers so it is parked
	// inside rulesForPreview's lockRulesEvaluation loop when the freeze lands.
	time.Sleep(20 * time.Millisecond)
	if err := store.updateWithAudit(t.Context(), time.Now(), rpc.OrderOriginHumanTTY, []string{"trading.freeze"}, func(d *settingsdoc.Data) error {
		d.Trading.Freeze = new(true)
		return nil
	}); err != nil {
		srv.rules.rulesEvaluationMu.Unlock()
		t.Fatalf("set trading.freeze: %v", err)
	}
	srv.rules.rulesEvaluationMu.Unlock()

	got := <-done
	if code := previewFailureCode(got.err); got.err == nil || code != tradingControlsChangedBlockerCode || !errors.Is(got.err, ErrTradingDisabled) {
		t.Fatalf("preview outcome res=%+v err=%v (code=%s), want %s refusal", got.res, got.err, code, tradingControlsChangedBlockerCode)
	}
	if events := previewedJournalEvents(t, srv); len(events) != 0 {
		t.Fatalf("a preview refused by a mid-preview freeze left %d journal events", len(events))
	}
}

// Engaging trading.freeze after previewOrder mints a token but while proposal
// post-preview checks run must block the proposal preview rather than returning
// an accepted preparation.
func TestProposalPreviewRefusesWhenFreezeEngagesAfterOrderPreview(t *testing.T) {
	t.Parallel()
	srv, _ := previewOrderOfWorkServer(t)
	srv.testSeams.orderPreviewPositionImpact = fixedPreviewPosition(10, 0, rpc.OrderPositionEffectClose)
	store, err := newPlatformSettingsStore(t.TempDir() + "/platform-settings.json")
	if err != nil {
		t.Fatal(err)
	}
	srv.policies.platformSettings = store

	srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
		if updateErr := store.updateWithAudit(t.Context(), time.Now(), rpc.OrderOriginHumanTTY, []string{"trading.freeze"}, func(d *settingsdoc.Data) error {
			d.Trading.Freeze = new(true)
			return nil
		}); updateErr != nil {
			t.Errorf("set trading.freeze: %v", updateErr)
		}
		return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow()}, stateio.BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}, nil
	}

	prop := rpc.TradeProposal{
		Key:         "prop-mid-freeze",
		Revision:    "rev-1",
		Bucket:      rpc.TradeProposalBucketBudgetReduction,
		State:       rpc.TradeProposalStateGenerated,
		Action:      rpc.OrderActionSell,
		Symbol:      "SYNTHB",
		Contract:    rpc.ContractParams{ConID: 7001, Symbol: "SYNTHB", SecType: "STK", Exchange: "SMART", Currency: "USD"},
		Quantity:    10,
		MaxQuantity: 10,
		OrderType:   rpc.OrderTypeLMT,
		LimitPrice:  new(100.0),
		TIF:         rpc.OrderTIFDay,
	}
	engine := &proposalEngine{
		server: srv,
		now:    srv.now,
		resolve: func(context.Context, string, string) (rpc.TradeProposal, []rpc.TradingBlocker, error) {
			return prop, nil, nil
		},
	}

	retained := false
	out, err := engine.preview(t.Context(), rpc.TradeProposalPreviewParams{Key: prop.Key, Revision: prop.Revision}, nil, func(rpc.TradeProposal, *rpc.OrderPreviewResult) error {
		retained = true
		return nil
	})
	if err != nil {
		t.Fatalf("proposal preview err: %v", err)
	}
	if out.Accepted || out.SubmitEligible || out.Preview != nil || retained {
		t.Fatalf("proposal preview accepted=%v eligible=%v preview=%+v retained=%v after mid-preview freeze", out.Accepted, out.SubmitEligible, out.Preview, retained)
	}
	if !hasTradingBlocker(out.Blockers, tradingControlsChangedBlockerCode) {
		t.Fatalf("blockers = %+v, want %s", out.Blockers, tradingControlsChangedBlockerCode)
	}
}

// A granted preview reads the position, then the quote, then asks the broker
// once; it signs what it returns and records one previewed event.
func TestOrderPreviewGrantsInOneOrderOfWork(t *testing.T) {
	t.Parallel()
	srv, calls := previewOrderOfWorkServer(t)
	var asked rpc.OrderDraft
	srv.testSeams.orderPreviewWhatIf = func(_ context.Context, d rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
		*calls = append(*calls, "whatif")
		asked = d
		return rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true}, nil
	}
	p := plainStockBuy()
	p.HandPlaced, p.Source = true, " desk "
	res, err := srv.previewOrder(t.Context(), p)
	if err != nil {
		t.Fatalf("previewOrder: %v", err)
	}
	// The second position read is the broker-permission note's, after the
	// WhatIf answered.
	if want := []string{"position", "quote", "whatif", "position"}; !slices.Equal(*calls, want) {
		t.Fatalf("broker reads = %v, want %v", *calls, want)
	}
	if !res.TokenMinted || !res.SubmitEligible || !res.Executable || res.PreviewTokenScope != rpc.OrderTokenScopePlace {
		t.Fatalf("result = minted %v eligible %v executable %v scope %s", res.TokenMinted, res.SubmitEligible, res.Executable, res.PreviewTokenScope)
	}
	if res.Draft.Action != rpc.OrderActionBuy || res.Draft.OrderType != rpc.OrderTypeLMT || res.Draft.TIF != rpc.OrderTIFDay ||
		res.Draft.LimitPrice != 100 || res.Draft.OpenClose != "O" || res.Draft.Source != "desk" || res.Draft.OrderRef == "" ||
		res.Draft.Strategy != rpc.OrderStrategyExplicitLimit || res.Notional != 1000 || res.MaxNotional != 10000 {
		t.Fatalf("draft = %+v notional %.2f cap %.2f", res.Draft, res.Notional, res.MaxNotional)
	}
	if asked.OrderRef != res.Draft.OrderRef || asked.LimitPrice != res.Draft.LimitPrice || asked.Quantity != res.Draft.Quantity {
		t.Fatalf("the broker was asked about %+v, the preview returns %+v", asked, res.Draft)
	}
	now := srv.now()
	if !res.AsOf.Equal(now) || !res.PreviewTokenExpiresAt.Equal(now.Add(orderPreviewTokenTTL)) {
		t.Fatalf("as of %s expires %s, want %s and ten minutes later", res.AsOf, res.PreviewTokenExpiresAt, now)
	}

	payload, err := srv.orders.orderTokens.verify(res.PreviewToken)
	if err != nil {
		t.Fatalf("verify: %v", err)
	}
	if payload.TokenID != res.PreviewTokenID || payload.Scope != rpc.OrderTokenScopePlace || !payload.HandPlaced ||
		payload.Mode != res.Mode || payload.Account != "DU1234567" || payload.Endpoint != res.Endpoint || payload.ClientID != 31 ||
		payload.Notional != 1000 || payload.NotionalAuthority.BaseNotional != res.NotionalBase ||
		payload.WhatIf.Status != rpc.OrderWhatIfStatusAccepted || payload.WhatIfStatus != rpc.OrderWhatIfStatusAccepted ||
		payload.Position != res.Position || payload.Replace != (orderPreviewReplaceTarget{}) || payload.BaseCurrency != res.BaseCurrency {
		t.Fatalf("token payload = %+v", payload)
	}
	if payload.Draft.OrderRef != res.Draft.OrderRef || payload.Draft.LimitPrice != 100 || payload.Draft.Quantity != 10 || payload.Draft.Contract != res.Draft.Contract {
		t.Fatalf("signed draft = %+v, returned %+v", payload.Draft, res.Draft)
	}
	if payload.Quote.Bid == nil || *payload.Quote.Bid != 100 || payload.Quote.Ask == nil || *payload.Quote.Ask != 101 {
		t.Fatalf("signed quote = %+v", payload.Quote)
	}

	events := previewedJournalEvents(t, srv)
	if len(events) != 1 {
		t.Fatalf("journal holds %d previewed events, want 1", len(events))
	}
	e := events[0]
	if e.PreviewTokenID != res.PreviewTokenID || e.OrderRef != res.Draft.OrderRef || !e.At.Equal(now) || e.Symbol != "SYNTHB" ||
		e.Action != rpc.OrderActionBuy || e.Quantity != 10 || e.LimitPrice != 100 || e.Account != "DU1234567" || e.ClientID != 31 || e.Source != "desk" {
		t.Fatalf("journal event = %+v", e)
	}
}

// Warnings keep their order: the quote's, the broker's WhatIf answer, the
// outside-hours note, the rulebook's, then the drawdown brake's.
func TestOrderPreviewWarningOrder(t *testing.T) {
	warned := func(calls *[]string) func(context.Context, rpc.ContractParams, time.Duration) (rpc.OrderQuoteSnapshot, error) {
		return func(ctx context.Context, c rpc.ContractParams, d time.Duration) (rpc.OrderQuoteSnapshot, error) {
			*calls = append(*calls, "quote")
			q, err := fixedPreviewQuote(100, 101)(ctx, c, d)
			q.Warnings = []rpc.DataWarning{{Code: "quote_note_one"}, {Code: "quote_note_two"}}
			return q, err
		}
	}
	unavailable := func(calls *[]string) func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
		return func(context.Context, rpc.OrderDraft) (rpc.OrderWhatIfResult, error) {
			*calls = append(*calls, "whatif")
			return rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusUnavailable}, nil
		}
	}
	codes := func(res *rpc.OrderPreviewResult) []string {
		var out []string
		for _, w := range res.Warnings {
			out = append(out, w.Code)
		}
		return out
	}
	t.Run("placed outside regular hours", func(t *testing.T) {
		srv, calls := previewOrderOfWorkServer(t)
		srv.testSeams.orderPreviewQuote = warned(calls)
		srv.testSeams.orderPreviewWhatIf = unavailable(calls)
		p := plainStockBuy()
		p.OutsideRTH = true
		res, err := srv.previewOrder(t.Context(), p)
		if err != nil {
			t.Fatalf("previewOrder: %v", err)
		}
		if want := []string{"quote_note_one", "quote_note_two", "broker_what_if_unavailable", "outside_rth_requested", "rulebook_unavailable"}; !slices.Equal(codes(res), want) {
			t.Fatalf("warnings = %v, want %v", codes(res), want)
		}
		// A WhatIf the broker did not accept still mints a token, which no
		// send accepts.
		if !res.TokenMinted || res.SubmitEligible || res.Executable {
			t.Fatalf("minted %v eligible %v executable %v, want a token that is not eligible", res.TokenMinted, res.SubmitEligible, res.Executable)
		}
	})
	t.Run("staged without declared capital", func(t *testing.T) {
		srv, _ := newOrderStagingTestServer(t)
		calls := recordPreviewReads(srv)
		srv.policies.riskCapital = newTestRiskCapitalStore(t)
		srv.testSeams.orderPreviewQuote = warned(calls)
		srv.testSeams.orderPreviewWhatIf = unavailable(calls)
		p := plainStockBuy()
		p.Stage = true
		res, err := srv.previewOrder(t.Context(), p)
		if err != nil {
			t.Fatalf("previewOrder: %v", err)
		}
		if want := []string{"quote_note_one", "quote_note_two", "broker_what_if_unavailable", "rulebook_unavailable", "capital_not_declared"}; !slices.Equal(codes(res), want) {
			t.Fatalf("warnings = %v, want %v", codes(res), want)
		}
	})
}

func previewedJournalEvents(t *testing.T, srv *Server) []orderbook.OrderJournalEvent {
	t.Helper()
	events, err := srv.orders.orderJournal.LoadEvents(0)
	if err != nil {
		t.Fatalf("load order journal: %v", err)
	}
	var out []orderbook.OrderJournalEvent
	for _, e := range events {
		if e.Type == orderbook.OrderJournalEventPreviewed {
			out = append(out, e)
		}
	}
	return out
}

// previewFailureCode is the first refusal code, empty for a granted preview.
func previewFailureCode(err error) string {
	if b := previewFailureBlockers(err); len(b) > 0 {
		return b[0].Code
	}
	return ""
}
