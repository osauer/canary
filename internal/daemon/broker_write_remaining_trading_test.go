// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func journalContainsEventType(t *testing.T, srv *Server, eventType string) bool {
	t.Helper()
	events, err := srv.orders.orderJournal.LoadEvents(0)
	if err != nil {
		t.Fatalf("LoadEvents: %v", err)
	}
	for _, event := range events {
		if event.Type == eventType {
			return true
		}
	}
	return false
}

func mintModifyPreviewTokenForWriteTest(t *testing.T, srv *Server, view rpc.OrderView, draft rpc.OrderDraft) string {
	t.Helper()
	token, _, _, err := srv.orders.orderTokens.mint(orderPreviewTokenPayload{
		Scope:    rpc.OrderTokenScopeModify,
		Mode:     "paper",
		Account:  "DU1234567",
		Endpoint: "127.0.0.1:4002",
		ClientID: 31,
		Draft:    draft,
		Quote:    rpc.OrderQuoteSnapshot{Symbol: draft.Contract.Symbol},
		Position: rpc.OrderPositionImpact{
			Before: 0,
			After:  float64(draft.Quantity),
			Effect: rpc.OrderPositionEffectOpen,
		},
		Notional: 100,
		WhatIf: rpc.OrderWhatIfResult{
			Status:    rpc.OrderWhatIfStatusAccepted,
			Available: true,
		},
		WhatIfStatus: rpc.OrderWhatIfStatusAccepted,
		Replace:      replaceTargetFromView(view),
	})
	if err != nil {
		t.Fatalf("mint modify preview token: %v", err)
	}
	return token
}

func opportunityTestRTH() time.Time {
	return time.Date(2026, 6, 12, 15, 0, 0, 0, time.UTC)
}

func TestOptionExercisePreviewMintsExactOneShotAuthority(t *testing.T) {
	t.Parallel()
	now := opportunityTestRTH()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	e := &opportunityEngine{server: srv, now: func() time.Time { return now }}
	opp := testOptionExerciseOpportunity()
	opp.Key, opp.Revision = "option_exercise:test", "sha256:test"
	opp.UnderlyingQuantityBefore, opp.UnderlyingQuantityAfter = -100, 0

	res := e.previewRevalidatedOpportunity(rpc.OpportunityExercisePreviewParams{
		Key: opp.Key, Revision: opp.Revision, Quantity: 1, Origin: rpc.OrderOriginHumanTTY,
	}, opp, nil, now)
	if !res.Accepted || !res.SubmitEligible || !res.TokenMinted || res.PreviewToken == "" || res.PreviewTokenID == "" || res.PreviewTokenExpiresAt.IsZero() {
		t.Fatalf("preview did not mint exercise authority: %+v", res)
	}
	payload, err := srv.orders.orderTokens.verify(res.PreviewToken)
	if err != nil {
		t.Fatalf("verify exercise token: %v", err)
	}
	if payload.Scope != rpc.OrderTokenScopeExercise || payload.ExerciseKey != opp.Key || payload.ExerciseRevision != opp.Revision || payload.Draft.Quantity != 1 || payload.Position.Effect != rpc.ExercisePositionEffectClose {
		t.Fatalf("exercise token payload = %+v", payload)
	}
}

func TestOptionExerciseAuthorityFailureAfterStageMakesZeroBrokerCalls(t *testing.T) {
	t.Parallel()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	brokerCalls := 0
	srv.testSeams.optionExerciseBroker = func(context.Context, ibkrlib.OptionExerciseRequest) error {
		brokerCalls++
		return nil
	}
	installAuthorityFailureAfterStage(t, srv)
	opp := testOptionExerciseOpportunity()
	payload := testOptionExercisePayload(t, srv, opp, "exercise-authority-failure")
	err := srv.submitOptionExercise(context.Background(), payload, opp, 1, rpc.OrderOriginHumanTTY)
	if !errors.Is(err, ErrTradingDisabled) || !strings.Contains(err.Error(), "storage") {
		t.Fatalf("submitOptionExercise err = %v, want fresh authority-health refusal", err)
	}
	if brokerCalls != 0 {
		t.Fatalf("broker_calls=%d, want 0", brokerCalls)
	}
	if !journalContainsEventType(t, srv, orderbook.OrderJournalEventSendAttempted) {
		t.Fatal("authority-failure exercise did not reach the durable pre-transmit stage")
	}
}

func TestOptionExerciseConsumesOneShotTokenAndSendsExactInstruction(t *testing.T) {
	t.Parallel()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	opp := testOptionExerciseOpportunity()
	payload := testOptionExercisePayload(t, srv, opp, "exercise-one-shot")
	var requests []ibkrlib.OptionExerciseRequest
	srv.testSeams.optionExerciseBroker = func(_ context.Context, req ibkrlib.OptionExerciseRequest) error {
		requests = append(requests, req)
		return nil
	}
	if err := srv.submitOptionExercise(context.Background(), payload, opp, 1, rpc.OrderOriginHumanTTY); err != nil {
		t.Fatalf("first submitOptionExercise: %v", err)
	}
	if err := srv.submitOptionExercise(context.Background(), payload, opp, 1, rpc.OrderOriginHumanTTY); !errors.Is(err, ErrTradingDisabled) {
		t.Fatalf("second submitOptionExercise err = %v, want consumed-token refusal", err)
	}
	if len(requests) != 1 || requests[0].Contract.ConID != opp.Contract.ConID || requests[0].ExerciseQuantity != 1 || requests[0].Account != "DU1234567" {
		t.Fatalf("broker requests = %+v, want one exact exercise", requests)
	}
}

func TestOrderPlaceAuthorityFailureAfterStageMakesZeroBrokerCalls(t *testing.T) {
	t.Parallel()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	srv.testSeams.orderReserveBrokerID = func(context.Context) (int, error) { return 1001, nil }
	brokerCalls := 0
	srv.testSeams.orderPlaceBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
		brokerCalls++
		return nil
	}
	installAuthorityFailureAfterStage(t, srv)
	token := mintPreviewTokenForConfirmTest(t, srv, rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true})

	_, err := srv.placeOrder(context.Background(), rpc.OrderPlaceParams{PreviewToken: token})
	if !errors.Is(err, ErrTradingDisabled) || !strings.Contains(err.Error(), "storage") {
		t.Fatalf("placeOrder err = %v, want fresh authority-health refusal", err)
	}
	if brokerCalls != 0 {
		t.Fatalf("broker calls = %d, want zero after authority failure", brokerCalls)
	}
	if !journalContainsEventType(t, srv, orderbook.OrderJournalEventSendAttempted) {
		t.Fatal("authority-failure place did not reach the durable pre-transmit stage")
	}
}

func TestOrderCancelAuthorityFailureAfterStageMakesZeroBrokerCalls(t *testing.T) {
	t.Parallel()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	if err := srv.orders.orderJournal.Append(orderbook.OrderJournalEvent{
		At: srv.orderNow().Add(-time.Minute), Type: orderbook.OrderJournalEventBrokerAcknowledged,
		OrderRef: "authority-cancel", ReservedOrderID: 1001, ClientID: 31,
		Account: "DU1234567", Endpoint: "127.0.0.1:4002", Mode: rpc.AccountModePaper,
		Symbol: "SYNTHB", SecType: "STK", Action: rpc.OrderActionBuy,
		OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay, Quantity: 1,
		LimitPrice: 100, Status: "Submitted", SendState: orderbook.OrderSendStateBrokerAcknowledged,
	}); err != nil {
		t.Fatalf("seed cancel row: %v", err)
	}
	brokerCalls := 0
	srv.testSeams.orderCancelBroker = func(context.Context, int) error {
		brokerCalls++
		return nil
	}
	installAuthorityFailureAfterStage(t, srv)

	_, err := srv.cancelOrder(context.Background(), rpc.OrderCancelParams{ID: "authority-cancel", Origin: rpc.OrderOriginHumanTTY})
	if !errors.Is(err, ErrTradingDisabled) || !strings.Contains(err.Error(), "storage") {
		t.Fatalf("cancelOrder err = %v, want storage-health refusal (freeze-only cancel exception must not strip storage)", err)
	}
	if brokerCalls != 0 {
		t.Fatalf("cancel broker calls = %d, want zero after authority failure", brokerCalls)
	}
	if !journalContainsEventType(t, srv, orderbook.OrderJournalEventCancelRequested) {
		t.Fatal("authority-failure cancel did not reach the durable cancel-requested stage")
	}
}

func installAuthorityFailureAfterStage(t *testing.T, srv *Server) {
	t.Helper()
	authority, err := corestore.Open(t.Context(), corestore.Options{
		Path: filepath.Join(privateTestDir(t), "failing-daemon.db"),
		CommitObserver: func(corestore.AuthorityHead) error {
			return errors.New("injected authority watermark failure")
		},
	})
	if err != nil {
		t.Fatalf("open injected authority: %v", err)
	}
	if health := authority.Health(); !health.Ready {
		t.Fatalf("injected authority precondition is unhealthy: %+v", health)
	}
	t.Cleanup(func() { _ = authority.Close() })
	srv.coreStore = authority
	srv.testSeams.orderWriteBeforeBrokerSend = func() {
		_, mutateErr := authority.CompareAndSwapStateDocument(context.Background(), corestore.StateDocumentCAS{
			ScopeKey: "test", Kind: "post-stage-authority-failure", JSON: []byte(`{"version":1}`),
		})
		if mutateErr == nil {
			t.Fatal("injected authority mutation unexpectedly succeeded")
		}
		if health := authority.Health(); health.Ready {
			t.Fatalf("authority remained ready after injected failure: %+v", health)
		}
	}
}

// An exercise opportunity read without a broker session mints nothing: its
// token could bind no session and every submit would refuse it.
func TestOptionExercisePreviewWithoutABrokerSessionMintsNothing(t *testing.T) {
	t.Parallel()
	now := opportunityTestRTH()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	e := &opportunityEngine{server: srv, now: func() time.Time { return now }}
	opp := testOptionExerciseOpportunity()
	opp.Key, opp.Revision, opp.BrokerSession = "option_exercise:test", "sha256:test", ""
	opp.UnderlyingQuantityBefore, opp.UnderlyingQuantityAfter = -100, 0
	res := e.previewRevalidatedOpportunity(rpc.OpportunityExercisePreviewParams{
		Key: opp.Key, Revision: opp.Revision, Quantity: 1, Origin: rpc.OrderOriginHumanTTY,
	}, opp, nil, now)
	if res.Accepted || res.TokenMinted || res.PreviewToken != "" {
		t.Fatalf("a preview without a broker session minted authority: %+v", res)
	}
}

func testOptionExerciseOpportunity() rpc.Opportunity {
	return rpc.Opportunity{
		Symbol:              "SPY",
		SecType:             "OPT",
		Action:              rpc.OrderActionBuy,
		ExerciseAction:      rpc.ExerciseActionExercise,
		Quantity:            1,
		MaxQuantity:         1,
		PositionQuantity:    1,
		PositionEffect:      rpc.ExercisePositionEffectClose,
		PortfolioGeneration: 7,
		PortfolioAccount:    "DU1234567",
		BrokerSession:       "test-session",
		Contract: rpc.ContractParams{
			ConID:        756733611,
			Symbol:       "SPY",
			SecType:      "OPT",
			Exchange:     "SMART",
			Currency:     "USD",
			LocalSymbol:  "SPY   260821C00600000",
			TradingClass: "SPY",
			Expiry:       "20260821",
			Strike:       600,
			Right:        "C",
			Multiplier:   100,
		},
		UnderlyingContract:       rpc.ContractParams{ConID: 756733, Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD", Multiplier: 1},
		UnderlyingQuantityBefore: -100,
		UnderlyingQuantityAfter:  0,
	}
}

func testOptionExercisePayload(t *testing.T, srv *Server, opp rpc.Opportunity, tokenID string) orderPreviewTokenPayload {
	t.Helper()
	installExerciseSnapshotFixture(srv, opp)
	head, err := srv.orders.orderJournal.AuthorityHead()
	if err != nil {
		t.Fatalf("authority head: %v", err)
	}
	return orderPreviewTokenPayload{
		AuthorityEpoch: head.AuthorityEpoch, SignerGeneration: head.SignerGeneration,
		TokenID: tokenID, Scope: rpc.OrderTokenScopeExercise,
		Mode: rpc.AccountModePaper, Account: "DU1234567", Endpoint: "127.0.0.1:4002", ClientID: 31,
		Draft:               exerciseOrderDraft(opp, 1, srv.orderNow()),
		Position:            rpc.OrderPositionImpact{Before: opp.UnderlyingQuantityBefore, After: opp.UnderlyingQuantityAfter, Effect: opp.PositionEffect},
		PortfolioGeneration: opp.PortfolioGeneration, PortfolioAccount: opp.PortfolioAccount,
	}
}

func seedProtectiveTrailJournal(t *testing.T, srv *Server, now time.Time) {
	t.Helper()
	seedProtectiveTrailJournalPlacedThrough(t, srv, now, "127.0.0.1:4002")
}

// seedProtectiveTrailJournalPlacedThrough seeds the stop as placed through
// endpoint; the test server itself is connected to 127.0.0.1:4002.
func seedProtectiveTrailJournalPlacedThrough(t *testing.T, srv *Server, now time.Time, endpoint string) {
	t.Helper()
	amount := 8.5
	if err := srv.orders.orderJournal.Append(orderbook.OrderJournalEvent{
		At:              now.Add(-time.Minute),
		Type:            orderbook.OrderJournalEventBrokerAcknowledged,
		OrderRef:        "ord-prot",
		PreviewTokenID:  "tok-prot",
		ReservedOrderID: 1002,
		ClientID:        31,
		Account:         "DU1234567",
		Endpoint:        endpoint,
		Mode:            "paper",
		Source:          orderbook.SourceProposals,
		OpenClose:       "C",
		Symbol:          "SYW",
		SecType:         "STK",
		ConID:           910001,
		Exchange:        "SMART",
		Currency:        "USD",
		Action:          rpc.OrderActionSell,
		OrderType:       rpc.OrderTypeTRAIL,
		TIF:             rpc.OrderTIFGTC,
		Quantity:        100,
		Remaining:       100,
		Trail:           &rpc.OrderTrailSpec{TrailingAmount: &amount, InitialStopPrice: 90},
		Status:          "Submitted",
		SendState:       orderbook.OrderSendStateBrokerAcknowledged,
	}); err != nil {
		t.Fatalf("seed journal: %v", err)
	}
}

func protectiveReduceDraft(quantity int) rpc.OrderDraft {
	amount := 8.5
	return rpc.OrderDraft{
		Action:    rpc.OrderActionSell,
		Contract:  rpc.ContractParams{ConID: 910001, Symbol: "SYW", SecType: "STK", Exchange: "SMART", Currency: "USD"},
		Quantity:  quantity,
		OrderType: rpc.OrderTypeTRAIL,
		TIF:       rpc.OrderTIFGTC,
		Strategy:  rpc.OrderStrategyBrokerTrail,
		OrderRef:  "ord-prot",
		OpenClose: "C",
		Source:    orderbook.SourceProposals,
		Trail:     &rpc.OrderTrailSpec{TrailingAmount: &amount, InitialStopPrice: 90},
	}
}

func protectiveViewForToken(quantity float64) rpc.OrderView {
	return rpc.OrderView{
		OrderRef:        "ord-prot",
		ReservedOrderID: 1002,
		ClientID:        31,
		Account:         "DU1234567",
		Endpoint:        "127.0.0.1:4002",
		Mode:            "paper",
		Source:          orderbook.SourceProposals,
		OpenClose:       "C",
		Symbol:          "SYW",
		SecType:         "STK",
		ConID:           910001,
		Exchange:        "SMART",
		Currency:        "USD",
		Action:          rpc.OrderActionSell,
		OrderType:       rpc.OrderTypeTRAIL,
		TIF:             rpc.OrderTIFGTC,
		Quantity:        quantity,
		Remaining:       quantity,
		Trail:           &rpc.OrderTrailSpec{TrailingAmount: new(8.5), InitialStopPrice: 90},
		Status:          "Submitted",
		LifecycleStatus: rpc.OrderLifecycleSubmitted,
		SendState:       orderbook.OrderSendStateBrokerAcknowledged,
	}
}

func TestOrderModifyMismatchAcceptsExactReduceOnly(t *testing.T) {
	t.Parallel()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper, AllowStockShort: new(true)})
	now := time.Date(2026, 7, 19, 9, 0, 0, 0, time.UTC)
	srv.now = func() time.Time { return now }
	seedProtectiveTrailJournal(t, srv, now)
	srv.testSeams.orderPreviewPositionImpact = func(context.Context, rpc.ContractParams, string, int) (rpc.OrderPositionImpact, error) {
		return rpc.OrderPositionImpact{Before: 50, Effect: rpc.OrderPositionEffectClose}, nil
	}
	var sent *ibkrlib.RawOrder
	srv.testSeams.orderPlaceBroker = func(_ context.Context, _ *ibkrlib.Contract, order *ibkrlib.RawOrder) error {
		copied := *order
		sent = &copied
		return nil
	}

	// Wrong quantity (full old size) is rejected at write time.
	token := mintModifyPreviewTokenForWriteTest(t, srv, protectiveViewForToken(100), protectiveReduceDraft(100))
	if _, err := srv.modifyOrder(context.Background(), rpc.OrderModifyParams{ID: "ord-prot", PreviewToken: token}); err == nil {
		t.Fatal("oversized modify on mismatched protective order must be rejected")
	} else if !strings.Contains(err.Error(), "exactly 50") {
		t.Fatalf("rejection should name the coverage, got %v", err)
	}
	if sent != nil {
		t.Fatalf("rejected modify still reached the broker: %+v", sent)
	}

	// Exact reduce-to-coverage passes.
	token = mintModifyPreviewTokenForWriteTest(t, srv, protectiveViewForToken(100), protectiveReduceDraft(50))
	res, err := srv.modifyOrder(context.Background(), rpc.OrderModifyParams{ID: "ord-prot", PreviewToken: token})
	if err != nil {
		t.Fatalf("reduce-to-coverage modify err = %v", err)
	}
	if !res.Accepted || sent == nil || sent.OrderID != 1002 || sent.TotalQty != 50 {
		t.Fatalf("modify result = %+v sent = %+v, want re-transmit of qty 50 on broker order 1002", res, sent)
	}
}

func TestOrderModifyMismatchFailsClosedWithoutPositions(t *testing.T) {
	t.Parallel()
	srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
	now := time.Date(2026, 7, 19, 9, 0, 0, 0, time.UTC)
	srv.now = func() time.Time { return now }
	seedProtectiveTrailJournal(t, srv, now)
	srv.testSeams.orderPreviewPositionImpact = func(context.Context, rpc.ContractParams, string, int) (rpc.OrderPositionImpact, error) {
		return rpc.OrderPositionImpact{}, fmt.Errorf("positions unavailable")
	}
	called := false
	srv.testSeams.orderPlaceBroker = func(context.Context, *ibkrlib.Contract, *ibkrlib.RawOrder) error {
		called = true
		return nil
	}

	token := mintModifyPreviewTokenForWriteTest(t, srv, protectiveViewForToken(100), protectiveReduceDraft(50))
	if _, err := srv.modifyOrder(context.Background(), rpc.OrderModifyParams{ID: "ord-prot", PreviewToken: token}); err == nil {
		t.Fatal("protective modify without position evidence must fail closed")
	}
	if called {
		t.Fatal("failed-closed modify still reached the broker")
	}
}
