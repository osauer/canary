// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestCashLedgerPlanningUsesConsumptionTimeForReceiptFreshness(t *testing.T) {
	started := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	consumed := started.Add(2 * time.Second)
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	for _, tc := range []struct {
		name      string
		webAt     time.Time
		wantState string
	}{
		{"receipt arrived during refresh", started.Add(time.Second), rpc.CashSweepStateInvest},
		{"receipt at maximum age", consumed.Add(-time.Minute), rpc.CashSweepStateInvest},
		{"genuinely future receipt", consumed.Add(time.Second), rpc.CashSweepStateSettlementUnknown},
		{"receipt became stale during refresh", started.Add(-59 * time.Second), rpc.CashSweepStateSettlementUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
			current := started
			srv.now = func() time.Time { return current }
			srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
				// Account and positions reads have completed; the final broker read
				// consumes more time before cash is used by the planner.
				current = consumed
				return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: current}, scope, nil
			}
			acct := &rpc.AccountResult{AccountID: scope.Account, BaseCurrency: "USD", AsOf: consumed,
				Authority: &rpc.AccountDataAuthority{Scope: accountDataScope(scope), Availability: rpc.AccountDataAvailable,
					Freshness: rpc.AccountDataFreshnessCurrent, AsOf: consumed, Fields: &rpc.AccountFieldAvailability{BaseCurrency: true, CurrencyExposure: true}},
				BaseCurrencyLedger: &rpc.CurrencyExposure{Currency: "USD", CashObserved: true, CashCcy: 60000, ExchangeRate: 1,
					WebCash: &rpc.WebCashObservation{Currency: "USD", Scope: accountDataScope(scope), CashBalance: 60000, SettledCash: 60000, AsOf: tc.webAt}}}
			engine := &proposalEngine{server: srv, queued: &queuedAuthStore{}}
			policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
			in := engine.cashSweepInput(context.Background(), policy, acct, &rpc.PositionsResult{}, scope, started)
			cp := cashSweepCurrencyOf(t, cashplan.PlanFor(policy, in, started), "USD")
			if cp.Status.State != tc.wantState || tc.wantState != rpc.CashSweepStateInvest && cp.Side != "" {
				t.Fatalf("receipt freshness used refresh start instead of consumption: %+v, want %s", cp.Status, tc.wantState)
			}
			if !current.Equal(consumed) || !acct.BaseCurrencyLedger.WebCash.AsOf.Equal(tc.webAt) {
				t.Fatal("fixture did not advance time or the original broker timestamp was changed")
			}
		})
	}
}

func TestCashLedgerPlanningRechecksFillsAfterAccountRead(t *testing.T) {
	now := time.Date(2026, 10, 1, 10, 0, 2, 0, time.UTC)
	stamp, filledAt := now.Add(-2*time.Second), now.Add(-time.Second)
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	for _, tc := range []struct {
		name         string
		twsAt, webAt time.Time
		native       *float64
		uncertain    bool
		foreignFill  bool
		wantState    string
		wantCash     float64
	}{
		{"retained TWS and Web before terminal BUY", stamp, stamp, nil, false, false, rpc.CashSweepStateCashUnavailable, 0},
		{"fresh Web cannot repair pre-fill TWS", stamp, now, nil, false, false, rpc.CashSweepStateCashUnavailable, 0},
		{"post-fill TWS and pre-fill Web only", now, stamp, nil, false, false, rpc.CashSweepStateSettlementUnknown, 0},
		{"post-fill native survives pre-fill supplement", now, stamp, new(7000.0), false, false, rpc.CashSweepStateInvest, 7000},
		{"both receipts post-fill", now, now, nil, false, false, rpc.CashSweepStateInvest, 60000},
		{"unknown continuity cannot certify Web-only cash", now, now, nil, true, false, rpc.CashSweepStateSettlementUnknown, 0},
		{"independent native survives unknown supplement continuity", now, now, new(7000.0), true, false, rpc.CashSweepStateInvest, 7000},
		{"other-account fill does not retire selected-account cash", stamp, stamp, nil, false, true, rpc.CashSweepStateInvest, 60000},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
			srv.now = func() time.Time { return now }
			srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
				return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: now}, scope, nil
			}
			web := &rpc.WebCashObservation{Currency: "USD", Scope: accountDataScope(scope), CashBalance: 60000, SettledCash: 60000, AsOf: tc.webAt}
			acct := &rpc.AccountResult{AccountID: scope.Account, BaseCurrency: "USD", AsOf: tc.twsAt,
				Authority: &rpc.AccountDataAuthority{Scope: accountDataScope(scope), Availability: rpc.AccountDataAvailable,
					Freshness: rpc.AccountDataFreshnessCurrent, AsOf: tc.twsAt, Fields: &rpc.AccountFieldAvailability{BaseCurrency: true, CurrencyExposure: true}},
				BaseCurrencyLedger: &rpc.CurrencyExposure{Currency: "USD", CashObserved: true, CashCcy: 60000, ExchangeRate: 1, WebCash: web, SettledCashCcy: tc.native}}
			// Account returned first. A terminal BUY is then durably observed while
			// subsequent positions/open-order work completes. No buy remains working.
			fill := originTestOrder("filled-between-account-and-plan", 801, filledAt)
			fill.Type, fill.Status, fill.SendState = orderbook.OrderJournalEventStatusUpdated, "Filled", orderbook.OrderSendStateTerminal
			fill.Action, fill.Quantity, fill.Filled = rpc.OrderActionBuy, 10, 10
			if tc.foreignFill {
				fill.Account = "DU7654321"
			}
			if err := srv.orders.orderJournal.Append(fill); err != nil {
				t.Fatal(err)
			}
			srv.orders.orderLifecyclePersistenceUncertain.Store(tc.uncertain)
			engine := &proposalEngine{server: srv, queued: &queuedAuthStore{}}
			policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
			in := engine.cashSweepInput(context.Background(), policy, acct, &rpc.PositionsResult{}, scope, now)
			cp := cashSweepCurrencyOf(t, cashplan.PlanFor(policy, in, now), "USD")
			if cp.Status.State != tc.wantState || tc.wantState != rpc.CashSweepStateInvest && cp.Side != "" {
				t.Fatalf("post-fill input posture = %+v, want %s", cp.Status, tc.wantState)
			}
			if tc.wantState == rpc.CashSweepStateInvest && (cp.Side != rpc.CashSweepSideInvest || cp.Cash != tc.wantCash) {
				t.Fatalf("independent current cash lost its bound: side %q cash %v, want %v", cp.Side, cp.Cash, tc.wantCash)
			}
			if acct.BaseCurrencyLedger.WebCash != web {
				t.Fatal("planner mutated the retained account source snapshot")
			}
		})
	}
}

func TestCashLedgerFillCutoffRejectsMissingOrUnreadableJournal(t *testing.T) {
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	for _, server := range []*Server{nil, {}, {orders: orderRuntime{orderJournal: orderbook.NewOrderJournalStore("")}}} {
		if at, err := server.cashLedgerFillCutoff(scope); err == nil || !at.IsZero() {
			t.Fatal("unavailable journal certified a no-fill frontier", at, err)
		}
	}
	if _, err := (*Server)(nil).cashLedgerFillCutoff(scope); !errors.Is(err, ErrTradingDisabled) {
		t.Fatal("absence lost its build/journal diagnostic", err)
	}
}

func TestCashLedgerFillCutoffRechecksNewFillsAndPersistenceUncertainty(t *testing.T) {
	now := time.Date(2026, 10, 1, 10, 0, 0, 0, time.UTC)
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	server := &Server{
		now: func() time.Time { return now },
		orders: orderRuntime{
			orderJournal: newTestOrderJournalStore(t, filepath.Join(t.TempDir(), "orders")),
		},
	}
	if at, err := server.cashLedgerFillCutoff(scope); err != nil || !at.IsZero() {
		t.Fatal("available empty local journal was not readable", at, err)
	}
	appendFill := func(ref string, id int, at time.Time) {
		t.Helper()
		event := originTestOrder(ref, id, at)
		event.Type, event.Status = orderbook.OrderJournalEventStatusUpdated, "Filled"
		event.Filled, event.Quantity, event.SendState = 10, 10, orderbook.OrderSendStateTerminal
		if err := server.orders.orderJournal.Append(event); err != nil {
			t.Fatal(err)
		}
	}
	first := now.Add(-time.Minute)
	appendFill("first-known-fill", 801, first)
	cutoff, err := server.cashLedgerFillCutoff(scope)
	if err != nil || !cutoff.Equal(first) {
		t.Fatal("confirmed terminal fill was lost", cutoff, err)
	}
	// A cached Web receipt at first cannot survive a later confirmed fill after
	// that order disappears from working-order commitments.
	second := now.Add(-time.Second)
	appendFill("later-known-fill", 802, second)
	cutoff, err = server.cashLedgerFillCutoff(scope)
	if err != nil || !cutoff.Equal(second) || !first.Before(cutoff) {
		t.Fatal("cached pre-fill cash remained eligible", cutoff, err)
	}
	server.orders.orderLifecyclePersistenceUncertain.Store(true)
	if _, err := server.cashLedgerFillCutoff(scope); err == nil {
		t.Fatal("known lost lifecycle receipts were ignored")
	}
	server.orders.orderLifecyclePersistenceUncertain.Store(false)
	if err := closeTestOrderJournal(server.orders.orderJournal); err != nil {
		t.Fatal(err)
	}
	if _, err := server.cashLedgerFillCutoff(scope); err == nil {
		t.Fatal("closed authoritative store became a no-fill frontier")
	}
}
