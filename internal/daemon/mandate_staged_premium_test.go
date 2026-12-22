// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/stateio"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkr "github.com/osauer/canary/v4/pkg/ibkr"
)

// A staged option buy waiting in TWS is in neither the broker's open orders
// nor an open journal row, yet a person can transmit it at any moment: its
// premium is committed like a working order's. The premium limits count it
// for the name and the book, for a placed review and a staged one alike,
// and never count the order being judged twice.
func TestMandatePremiumCountsWaitingStagedOptionBuys(t *testing.T) {
	s, _ := mandateTestOverLossServer(t)
	result, input, _, _ := s.engines.mandateVerdicts.current()
	exposure := *result.Exposure
	exposure.Names = nil
	exposure.Book.PremiumAtRiskBase = new(104000.0)
	judged := *result
	judged.Exposure = &exposure
	s.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkr.OpenOrderSnapshot, stateio.BrokerScope, error) {
		return ibkr.OpenOrderSnapshot{Complete: true, AsOf: s.orderNow()}, s.currentBrokerStateScope(), nil
	}
	scope := s.currentBrokerStateScope()
	now := s.orderNow()
	waiting := rpc.StagedOrder{OrderRef: "staged-synb", OrderID: 501, Account: scope.Account, Mode: scope.Mode, Action: "BUY", Quantity: 1,
		Symbol: "SYNB", Currency: "EUR", SecType: "OPT", ConID: 9010, Expiry: "20300118", Strike: 100, Right: "C", Multiplier: 100,
		LimitPrice: 8, TIF: "DAY", StagedAt: now.Add(-time.Hour), State: rpc.StagedOrderWaiting}
	s.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{waiting}}}
	draft := rpc.OrderDraft{Action: "BUY", OrderRef: "next", Quantity: 1, OrderType: "LMT", LimitPrice: 8, Contract: rpc.ContractParams{ConID: 9009, Symbol: "SYNA", SecType: "OPT", Currency: "EUR", Multiplier: 100}}

	// The book: 104,000 held, 800 waiting on SYNB and 800 for this order is
	// over the budget; without the staged order it is not.
	if blocker := s.mandatePremiumGate(draft, &judged, input, "EUR", ""); blocker == nil || !strings.Contains(blocker.Message, "book's premium at risk would be 105,600") {
		t.Fatalf("a waiting staged option buy on another name was not counted against the book: %+v", blocker)
	}
	pending, err := s.mandatePendingPremium(draft, input, &exposure, "EUR")
	if err != nil || math.Abs(pending["SYNB"]-800) > 1e-8 {
		t.Fatalf("pending = %v, %v; want 800 on SYNB", pending, err)
	}

	for name, tc := range map[string]struct {
		mutate func(*rpc.StagedOrder, *rpc.OrderDraft)
		want   float64
	}{
		// The order being staged is in the record before its frame is
		// written; the final checks must not count it as well.
		"the order being judged": {mutate: func(o *rpc.StagedOrder, d *rpc.OrderDraft) { d.OrderRef = o.OrderRef }},
		"a transmitted order":    {mutate: func(o *rpc.StagedOrder, _ *rpc.OrderDraft) { o.State = rpc.StagedOrderTransmitted }},
		"an ended order":         {mutate: func(o *rpc.StagedOrder, _ *rpc.OrderDraft) { o.State = rpc.StagedOrderEnded }},
		"older than the window":  {mutate: func(o *rpc.StagedOrder, _ *rpc.OrderDraft) { o.StagedAt = now.Add(-25 * time.Hour) }},
		"another account":        {mutate: func(o *rpc.StagedOrder, _ *rpc.OrderDraft) { o.Account = "DU7654321" }},
		"a sale":                 {mutate: func(o *rpc.StagedOrder, _ *rpc.OrderDraft) { o.Action = "SELL" }},
		"a stock": {mutate: func(o *rpc.StagedOrder, _ *rpc.OrderDraft) {
			o.SecType, o.Multiplier, o.Expiry, o.Strike, o.Right = "", 0, "", 0, ""
		}},
		"two contracts":     {mutate: func(o *rpc.StagedOrder, _ *rpc.OrderDraft) { o.Quantity = 2 }, want: 1600},
		"a mini multiplier": {mutate: func(o *rpc.StagedOrder, _ *rpc.OrderDraft) { o.Multiplier = 10 }, want: 80},
	} {
		t.Run(name, func(t *testing.T) {
			o, d := waiting, draft
			tc.mutate(&o, &d)
			s.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{o}}}
			got, err := s.mandatePendingPremium(d, input, &exposure, "EUR")
			if err != nil || math.Abs(got["SYNB"]-tc.want) > 1e-8 {
				t.Fatalf("pending = %v, %v; want %g on SYNB", got, err, tc.want)
			}
		})
	}

	// A waiting buy in another currency is converted at the gate's rate, and
	// without a rate the premium cannot be measured: refused, never passed.
	usd := waiting
	usd.Currency = "USD"
	s.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{usd}}}
	rate, known := input.FXNow["USD"]
	got, err := s.mandatePendingPremium(draft, input, &exposure, "EUR")
	switch {
	case known && rate > 0:
		if err != nil || math.Abs(got["SYNB"]-800*rate) > 1e-6 {
			t.Fatalf("USD staged premium = %v, %v; want %g", got, err, 800*rate)
		}
	default:
		if err == nil {
			t.Fatalf("a staged premium with no exchange rate was measured: %v", got)
		}
	}

	// A record Canary cannot read leaves the waiting premium unknown: an
	// option buy is refused, not judged without it.
	s.orders.orderStaging = &orderStagingStore{unreadable: errTestUnreadableStaging}
	if _, err := s.mandatePendingPremium(draft, input, &exposure, "EUR"); err == nil || !strings.Contains(err.Error(), "staged") {
		t.Fatalf("an unreadable staging record: %v, want the premium unmeasured", err)
	}
}

var errTestUnreadableStaging = errors.New("newer document version")

// Through the gate that review, admission and the final send check share
// (mandateBudgetGate): the book has room for 1,850 EUR of premium; two SYNA
// calls at 8 USD (1,440 EUR) fit alone, and not beside a waiting staged call
// on SYNC (720 EUR). The staged order judged at its own send check does not
// count itself.
func TestMandateBudgetGateHoldsWaitingStagedPremium(t *testing.T) {
	srv, _ := mandateTestServer(t, testMandateConstitution())
	seedMandateHistory(t, srv, 0)
	srv.testSeams.mandatePositionsForTest = func(context.Context) (*rpc.PositionsResult, error) { return mandateTestLongOptionBook(t, srv, 50), nil }
	srv.evaluateMandate(t.Context(), false)
	srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkr.OpenOrderSnapshot, stateio.BrokerScope, error) {
		return ibkr.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow()}, srv.currentBrokerStateScope(), nil
	}
	call := rpc.OrderDraft{Action: rpc.OrderActionBuy, OrderRef: "placed-syna", Quantity: 2, LimitPrice: 8, OrderType: "LMT",
		Contract: rpc.ContractParams{Symbol: "SYNA", SecType: "OPT", Currency: "USD", Right: "C", Strike: 100, Expiry: "20300118", Multiplier: 100}}
	srv.orders.orderStaging = &orderStagingStore{}
	if blocker := srv.mandateBudgetGate(call, mandateOpen); blocker != nil && blocker.Code == rpc.MandatePremiumBlockerCode {
		t.Fatalf("two calls with nothing staged: %+v, want inside the premium budget", blocker)
	}
	scope := srv.currentBrokerStateScope()
	staged := rpc.StagedOrder{OrderRef: "staged-sync", OrderID: 77, Account: scope.Account, Mode: scope.Mode, Action: "BUY", Quantity: 1,
		Symbol: "SYNC", Currency: "USD", SecType: "OPT", ConID: 9020, Expiry: "20300118", Strike: 50, Right: "C", Multiplier: 100,
		LimitPrice: 8, TIF: "DAY", StagedAt: srv.orderNow().Add(-time.Minute), State: rpc.StagedOrderWaiting}
	srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{staged}}}
	blocker := srv.mandateBudgetGate(call, mandateOpen)
	if blocker == nil || blocker.Code != rpc.MandatePremiumBlockerCode || !strings.Contains(blocker.Message, "book's premium at risk would be") {
		t.Fatalf("two calls beside a waiting staged call: %+v, want the premium budget's refusal", blocker)
	}
	// The staged call itself, judged again at its own send check: counted
	// once, not twice.
	self := call
	self.OrderRef, self.Quantity, self.Contract.Symbol = staged.OrderRef, 1, "SYNC"
	if blocker := srv.mandateBudgetGate(self, mandateOpen); blocker != nil && blocker.Code == rpc.MandatePremiumBlockerCode {
		t.Fatalf("the staged call at its own send check: %+v", blocker)
	}
}

// A put bought to protect shares is protection only up to the shares held,
// net of puts and share sales already pending (pendingPutCover). A staged
// put buy or a staged share sale that waits in TWS is pending too: a placed
// put on the same name may not reuse the shares it covers or sells.
func TestProtectivePutCountsWaitingStagedOrders(t *testing.T) {
	srv, _ := mandateTestServer(t, testMandateConstitution())
	seedMandateHistory(t, srv, 0)
	srv.testSeams.mandatePositionsForTest = func(context.Context) (*rpc.PositionsResult, error) { return mandateTestLongOptionBook(t, srv, 60), nil }
	srv.evaluateMandate(t.Context(), false)
	srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkr.OpenOrderSnapshot, stateio.BrokerScope, error) {
		return ibkr.OpenOrderSnapshot{Complete: true, AsOf: srv.orderNow()}, srv.currentBrokerStateScope(), nil
	}
	srv.orders.orderStaging = &orderStagingStore{}
	put := rpc.OrderDraft{Action: rpc.OrderActionBuy, OrderRef: "placed-put", Quantity: 1, LimitPrice: 3, OrderType: "LMT",
		Contract: rpc.ContractParams{Symbol: "SYNB", SecType: "OPT", Currency: "EUR", Right: "P", Strike: 75, Expiry: "20300118", Multiplier: 100}}
	if !srv.protectivePut(put) {
		t.Fatal("fixture: one put on 100 held SYNB shares is not protective")
	}
	scope := srv.currentBrokerStateScope()
	waiting := func(o rpc.StagedOrder) {
		o.OrderRef, o.OrderID, o.Account, o.Mode, o.Symbol, o.Currency = "staged-synb", 88, scope.Account, scope.Mode, "SYNB", "EUR"
		o.TIF, o.StagedAt, o.State = "DAY", srv.orderNow().Add(-time.Minute), rpc.StagedOrderWaiting
		srv.orders.orderStaging = &orderStagingStore{data: orderStagingData{Version: orderStagingDocVersion, Orders: []rpc.StagedOrder{o}}}
	}
	for name, o := range map[string]rpc.StagedOrder{
		"a waiting staged put buy": {Action: "BUY", Quantity: 1, LimitPrice: 3, SecType: "OPT", ConID: 9030, Expiry: "20300118", Strike: 70, Right: "P", Multiplier: 100},
		"a waiting staged sale":    {Action: "SELL", Quantity: 100, LimitPrice: 80, ConID: 9002},
	} {
		waiting(o)
		if srv.protectivePut(put) {
			t.Errorf("beside %s, a placed put still reads as protecting the same 100 shares", name)
		}
	}
	// The staged put itself, judged at its own send check, is protection.
	waiting(rpc.StagedOrder{Action: "BUY", Quantity: 1, LimitPrice: 3, SecType: "OPT", ConID: 9030, Expiry: "20300118", Strike: 75, Right: "P", Multiplier: 100})
	self := put
	self.OrderRef = "staged-synb"
	if !srv.protectivePut(self) {
		t.Fatal("the staged put at its own send check counted itself")
	}
	srv.orders.orderStaging = &orderStagingStore{unreadable: errTestUnreadableStaging}
	if srv.protectivePut(put) {
		t.Fatal("an unreadable staging record left a put protective")
	}
}
