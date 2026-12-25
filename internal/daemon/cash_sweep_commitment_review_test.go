// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestCashSweepCommitmentTotalCannotOverflowIntoRedemption(t *testing.T) {
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	order := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, Status: "Submitted", Account: scope.Account,
		Action: rpc.OrderActionBuy, SecType: "STK", Currency: "USD", OrderType: "LMT", TotalQuantity: 1, Remaining: 1, LimitPrice: 1e308}
	queued := queuedAuthRecord{State: rpc.QueuedAuthArmed, Terms: rpc.QueuedAuthTerms{AccountID: scope.Account, AccountMode: scope.Mode, Action: rpc.OrderActionBuy,
		MaxQuantity: 1, WorstPrice: 1e308, Currency: "USD", Contract: rpc.ContractParams{SecType: "STK", Currency: "USD"}}}
	for _, tc := range []struct {
		name   string
		orders []ibkrlib.OrderLifecycleEvent
		queued []queuedAuthRecord
	}{
		{"working", []ibkrlib.OrderLifecycleEvent{order, order}, nil},
		{"queued", nil, []queuedAuthRecord{queued, queued}},
		{"mixed", []ibkrlib.OrderLifecycleEvent{order}, []queuedAuthRecord{queued}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := cashplan.CommitmentsFrom(tc.orders, queuedBuys(tc.queued, scope), scope)
			in := cashSweepTestInput(map[string]float64{"USD": 60000})
			in.Commitments = got
			in.Holdings["USD"] = []cashplan.Holding{cashSweepTestBill(801, "USD", "us_tbill", 10, 60)}
			plan := cashplan.PlanFor(cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9), in, cashSweepTestNow())
			if cp := cashSweepCurrencyOf(t, plan, "USD"); cp.Status.State != rpc.CashSweepStateSettlementUnknown || cp.Side != "" {
				t.Fatalf("overflowing commitments manufactured a redemption: %+v", cp)
			}
			if got.Unknown["USD"] == "" || math.IsInf(got.ByCurrency["USD"], 0) {
				t.Fatalf("nonfinite total was recorded as known: %+v", got)
			}
			if _, err := json.Marshal(plan.Status); err != nil {
				t.Fatalf("unknown commitment corrupted status diagnostics: %v", err)
			}
		})
	}
}

// No journal age can establish when T+2 products or holiday-delayed sales
// settle. The broker's own settled balance remains usable; an estimate does
// not make cash eligible for a sweep.
func TestCashSweepJournalEstimateCannotCertifySettledCash(t *testing.T) {
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	for _, at := range []string{"2026-10-07T09:00:00Z", "2026-10-13T09:00:00Z"} {
		t.Run(at, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, at)
			if err != nil {
				t.Fatal(err)
			}
			srv := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
			srv.startedAt = now.AddDate(0, 0, -14)
			estimate := (&proposalEngine{server: srv}).cashSweepSettlement(scope, now)
			if estimate.Known || !strings.Contains(estimate.Reason, "verified settlement") {
				t.Fatalf("journal certified settlement: %+v", estimate)
			}
			in := cashSweepTestInput(map[string]float64{"USD": 60000})
			in.Settlement = estimate
			policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 1e9)
			if cp := cashSweepCurrencyOf(t, cashplan.PlanFor(policy, in, now), "USD"); cp.Side != "" || cp.Status.State != rpc.CashSweepStateSettlementUnknown {
				t.Fatalf("unverified cash produced a sweep: %+v", cp)
			}
			row := in.Ledger["USD"]
			settled := 60000.0
			row.Settled = &settled
			in.Ledger["USD"] = row
			if cp := cashSweepCurrencyOf(t, cashplan.PlanFor(policy, in, now), "USD"); cp.Side != rpc.CashSweepSideInvest || cp.Status.SettledCashSource != rpc.CashSweepSettledSourceBroker {
				t.Fatalf("broker settled cash was not admitted: %+v", cp)
			}
		})
	}
}
