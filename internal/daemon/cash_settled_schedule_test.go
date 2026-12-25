// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func settledScheduleFixture(ccy string, amounts ...float64) ibkrlib.SettledCashSchedule {
	s := ibkrlib.SettledCashSchedule{Currency: ccy, Status: "observed", ReceivedAt: time.Date(2026, 10, 2, 7, 38, 0, 0, time.UTC)}
	for i, amount := range amounts {
		s.Points = append(s.Points, ibkrlib.SettledCashPoint{Date: time.Date(2026, 10, 2+3*i, 0, 0, 0, 0, time.UTC), Amount: amount})
	}
	return s
}

func settledScheduleCapture(status string, schedules ...ibkrlib.SettledCashSchedule) *ibkrlib.SettledCashScheduleCapture {
	out := &ibkrlib.SettledCashScheduleCapture{StreamStatus: status, Schedules: map[string]ibkrlib.SettledCashSchedule{}}
	for _, s := range schedules {
		out.Schedules[s.Currency] = s
	}
	return out
}

func TestCashLedgerPlanningRechecksSettledScheduleAgainstFills(t *testing.T) {
	now := time.Date(2026, 10, 2, 10, 0, 2, 0, time.UTC)
	stamp, filledAt := now.Add(-2*time.Second), now.Add(-time.Second)
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	for _, tc := range []struct {
		name        string
		twsAt       time.Time
		uncertain   bool
		foreignFill bool
		wantState   string
		wantReason  string
	}{
		{"post-fill snapshot keeps its schedule", now, false, false, rpc.CashSweepStateInvest, ""},
		{"pre-fill snapshot cannot fund a sweep", stamp, false, false, rpc.CashSweepStateCashUnavailable, "predates a confirmed fill"},
		{"unknown fill continuity drops the schedule", now, true, false, rpc.CashSweepStateSettlementUnknown, "cannot be checked against cash-affecting fills"},
		{"other-account fill does not retire the schedule", stamp, false, true, rpc.CashSweepStateInvest, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
			srv.now = func() time.Time { return now }
			srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
				return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: now}, scope, nil
			}
			schedule := &rpc.SettledCashSchedule{Status: rpc.SettledCashScheduleAdmitted, ReceivedAt: now, Low: new(52000.0),
				Points: []rpc.SettledCashPoint{{Date: "2026-10-02", Amount: 52000}, {Date: "2026-10-05", Amount: 60000}}}
			acct := &rpc.AccountResult{AccountID: scope.Account, BaseCurrency: "USD", AsOf: tc.twsAt,
				Authority: &rpc.AccountDataAuthority{Scope: accountDataScope(scope), Availability: rpc.AccountDataAvailable,
					Freshness: rpc.AccountDataFreshnessCurrent, AsOf: tc.twsAt, Fields: &rpc.AccountFieldAvailability{BaseCurrency: true, CurrencyExposure: true}},
				BaseCurrencyLedger: &rpc.CurrencyExposure{Currency: "USD", CashObserved: true, CashCcy: 60000, ExchangeRate: 1, SettledCashSchedule: schedule}}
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
			if cp.Status.State != tc.wantState || !strings.Contains(cp.Status.Reason, tc.wantReason) || tc.wantState != rpc.CashSweepStateInvest && cp.Side != "" {
				t.Fatalf("schedule posture = %+v, want %s %q", cp.Status, tc.wantState, tc.wantReason)
			}
			if tc.wantState == rpc.CashSweepStateInvest && (cp.Side != rpc.CashSweepSideInvest || cp.Cash != 52000) {
				t.Fatalf("schedule low lost its bound: side %q cash %v", cp.Side, cp.Cash)
			}
			if acct.BaseCurrencyLedger.SettledCashSchedule != schedule || schedule.Status != rpc.SettledCashScheduleAdmitted {
				t.Fatal("planner mutated the retained account source snapshot")
			}
		})
	}
}

// Equal trade-date cash is not proof that a retained settlement schedule still
// covers the account: an earlier-settling buy and later-settling sale can net
// to zero while temporarily consuming most of the settled cash.
func TestCashLedgerPlanningOffsettingFillsRequireCurrentSchedule(t *testing.T) {
	now := time.Date(2026, 10, 2, 10, 0, 3, 0, time.UTC)
	oldAt, latestFill := now.Add(-3*time.Second), now.Add(-time.Second)
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	for _, base := range []string{"USD", "EUR"} {
		for _, tc := range []struct {
			name       string
			scheduleAt time.Time
			low        float64
			native     *float64
			webAt      time.Time
			noFills    bool
			wantState  string
			wantCash   float64
			wantReason string
		}{
			{"pre-fill schedule with unchanged cash", oldAt, 60000, nil, time.Time{}, false, rpc.CashSweepStateSettlementUnknown, 0, "predates a confirmed fill"},
			{"schedule without receipt time", time.Time{}, 60000, nil, time.Time{}, false, rpc.CashSweepStateSettlementUnknown, 0, "no receipt time"},
			{"schedule without receipt time or local fills", time.Time{}, 60000, nil, time.Time{}, true, rpc.CashSweepStateSettlementUnknown, 0, "no receipt time"},
			{"schedule at the fill frontier", latestFill, 10000, nil, time.Time{}, false, rpc.CashSweepStateInvest, 10000, ""},
			{"post-fill schedule retains interim debit", now, 10000, nil, time.Time{}, false, rpc.CashSweepStateInvest, 10000, ""},
			{"independent native cash survives old schedule", oldAt, 60000, new(7000.0), time.Time{}, false, rpc.CashSweepStateInvest, 7000, ""},
			{"independent Web cash survives old schedule", oldAt, 60000, nil, now, false, rpc.CashSweepStateInvest, 9000, ""},
			{"native and Web retain their lower bound", oldAt, 60000, new(7000.0), now, false, rpc.CashSweepStateInvest, 7000, ""},
			{"old Web cannot repair old schedule", oldAt, 60000, nil, oldAt, false, rpc.CashSweepStateSettlementUnknown, 0, "predates a confirmed fill"},
		} {
			t.Run(base+"/"+tc.name, func(t *testing.T) {
				srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
				srv.now = func() time.Time { return now }
				srv.testSeams.openOrderInventoryForTest = func(context.Context, bool) (ibkrlib.OpenOrderSnapshot, stateio.BrokerScope, error) {
					return ibkrlib.OpenOrderSnapshot{Complete: true, AsOf: now}, scope, nil
				}
				if !tc.noFills {
					for i, side := range []string{rpc.OrderActionBuy, rpc.OrderActionSell} {
						fill := originTestOrder("offsetting-"+side, 801+i, oldAt.Add(time.Duration(i+1)*time.Second))
						fill.Type, fill.Status, fill.SendState = orderbook.OrderJournalEventStatusUpdated, "Filled", orderbook.OrderSendStateTerminal
						fill.Action, fill.Quantity, fill.Filled, fill.LimitPrice = side, 10, 10, 5000
						if err := srv.orders.orderJournal.Append(fill); err != nil {
							t.Fatal(err)
						}
					}
					if cutoff, err := srv.cashLedgerFillCutoff(scope); err != nil || !cutoff.Equal(latestFill) {
						t.Fatal("offsetting fills did not establish the durable frontier", cutoff, err)
					}
				}
				row := rpc.CurrencyExposure{Currency: "USD", CashObserved: true, CashCcy: 60000, ExchangeRate: 1, SettledCashCcy: tc.native}
				if !tc.webAt.IsZero() {
					row.WebCash = &rpc.WebCashObservation{Currency: "USD", Scope: accountDataScope(scope), CashBalance: 60000, SettledCash: 9000, AsOf: tc.webAt}
				}
				acct := &rpc.AccountResult{AccountID: scope.Account, BaseCurrency: base, AsOf: now,
					Authority: &rpc.AccountDataAuthority{Scope: accountDataScope(scope), Availability: rpc.AccountDataAvailable,
						Freshness: rpc.AccountDataFreshnessCurrent, AsOf: now, Fields: &rpc.AccountFieldAvailability{BaseCurrency: true, CurrencyExposure: true}}}
				if base == "USD" {
					acct.BaseCurrencyLedger = &row
				} else {
					acct.CurrencyExposure = []rpc.CurrencyExposure{row}
				}
				schedule := settledScheduleFixture("USD", 60000, tc.low, 60000)
				schedule.ReceivedAt = tc.scheduleAt
				cashplan.AnnotateSettledSchedules(acct, settledScheduleCapture("initial_complete", schedule))
				retained := acct.BaseCurrencyLedger
				if base != "USD" {
					retained = &acct.CurrencyExposure[0]
				}
				if retained.SettledCashSchedule.Status != rpc.SettledCashScheduleAdmitted {
					t.Fatal("fixture must reconcile the same final trade-date cash before the fill check")
				}
				engine := &proposalEngine{server: srv, queued: &queuedAuthStore{}}
				policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
				in := engine.cashSweepInput(context.Background(), policy, acct, &rpc.PositionsResult{}, scope, now)
				cp := cashSweepCurrencyOf(t, cashplan.PlanFor(policy, in, now), "USD")
				if cp.Status.State != tc.wantState || !strings.Contains(cp.Status.Reason, tc.wantReason) {
					t.Fatalf("settlement posture = %+v, want %s %q", cp.Status, tc.wantState, tc.wantReason)
				}
				if tc.wantState == rpc.CashSweepStateInvest {
					if cp.Side != rpc.CashSweepSideInvest || cp.Cash != tc.wantCash {
						t.Fatalf("cash authority = %v, side %q; want %v", cp.Cash, cp.Side, tc.wantCash)
					}
				} else if cp.Side != "" || cp.Status.SettledCash != nil || cp.Status.Cash != nil {
					t.Fatal("unavailable schedule authorized settled cash or an action")
				}
				if retained.SettledCashSchedule.Status != rpc.SettledCashScheduleAdmitted || !retained.SettledCashSchedule.ReceivedAt.Equal(tc.scheduleAt) || retained.WebCash != row.WebCash {
					t.Fatal("planning changed the original account evidence")
				}
			})
		}
	}
}
