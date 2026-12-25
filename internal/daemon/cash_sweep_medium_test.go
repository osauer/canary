// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The minimum is a whole buy in base; a redemption restores cash and is
// never held to it: it sells the gap.
func TestCashSweepMinimumIsAWholeBuyInBaseAndNeverHoldsARedemption(t *testing.T) {
	policy := cashSweepTestPolicy(rpc.CashSweepModeActive, 100000)
	policy.Cash.Sweep.MinOrderNotional = new(10000.0)
	in := cashSweepTestInput(map[string]float64{"USD": 15500, "EUR": 2000})
	in.Holdings["EUR"] = eurRedeemInput(50000).Holdings["EUR"]
	plan := cashplan.PlanFor(policy, in, cashSweepTestNow())
	usd := cashSweepCurrencyOf(t, plan, "USD")
	if usd.Side != "" {
		t.Fatal("10500 USD is below the EUR-equivalent whole-order floor")
	}
	eur := cashSweepCurrencyOf(t, plan, "EUR")
	// keep_cash 5000 less cash 2000: a 3000 gap, sold as such (the fewest
	// bonds of 995 that cover it), far below the 10000 minimum.
	if eur.Side != rpc.CashSweepSideRedeem || eur.OrderAmount != 3000 || float64(eur.Quantity)*995 < 3000 || float64(eur.Quantity-1)*995 >= 3000 {
		t.Fatalf("a redemption was held to, or raised to, the minimum: %+v", eur)
	}
	prop, preview := sweepFeePreview(30000, 10000, 10)
	prop.CashSweep.MinOrderNotionalBase = 10000
	preview.Draft.Quantity = 10
	preview.Draft.LimitPrice = 99.99
	if got := cashSweepEconomicsBlockers(prop, preview); !hasTradingBlocker(got, "cash_sweep_below_minimum_tranche") {
		t.Fatalf("lot/price rounding lost the floor: %v", got)
	}
	prop.CashSweep.Side = rpc.CashSweepSideRedeem
	prop.CashSweep.MinTranche = 0
	preview.Draft.LimitPrice = 100
	prop.CashSweep.RedemptionTarget = 10000
	if got := cashSweepEconomicsBlockers(prop, preview); len(got) != 0 {
		t.Fatalf("a redemption met a blocker: %v", got)
	}
	if got := cashSweepEconomicsAdvisory(prop, preview); got.State != "partial_restoration" || got.NetProceeds == nil || *got.NetProceeds != 9990 || got.RemainingGap == nil || *got.RemainingGap != 10 {
		t.Fatalf("sale fee or remaining target disappeared: %+v", got)
	}
	preview.Draft.LimitPrice = 100.1
	if got := cashSweepEconomicsBlockers(prop, preview); len(got) != 0 {
		t.Fatalf("whole-order floor failed: %v", got)
	}
	preview.Draft.LimitPrice = 99.99
	if got := cashSweepEconomicsBlockers(prop, preview); len(got) != 0 {
		t.Fatalf("a sale below the buy minimum was held: %v", got)
	}
	preview.Draft.LimitPrice = 100
	preview.WhatIf.Margin.Commission, preview.WhatIf.Margin.MinCommission = nil, nil
	preview.WhatIf.Margin.MaxCommission = new(10000.0)
	if got := cashSweepEconomicsBlockers(prop, preview); !hasTradingBlocker(got, "cash_sweep_net_proceeds_invalid") {
		t.Fatalf("sale cannot restore cash: %v", got)
	}
}

func TestCashSweepPurchaseGainIncludesCashInterestAndSpread(t *testing.T) {
	prop, preview := sweepFeePreview(30000, 990, 1)
	prop.CashSweep.MinTranche = 0
	prop.CashSweep.MinNetGainBase = 25
	prop.CashSweep.Bill.Maturity = bondline.Day(preview.AsOf).AddDate(0, 0, 90).Format(time.DateOnly)
	prop.CashSweep.CashInterest = cashInterestTestSide(0.04)
	preview.Quote.Ask = new(99.0)
	preview.Quote.DataType = rpc.MarketDataLive
	// Ten units, 10000 face. Gross discount 100, fee 1, forgone interest ~98.
	preview.Draft.Quantity = 10
	if got := cashSweepEconomicsBlockers(prop, preview); len(got) > 0 {
		t.Fatalf("advisory cash opportunity cost blocked the order: %v", got)
	}
	if got := cashSweepEconomicsAdvisory(prop, preview); got.State != "below_benchmark" || got.IncrementalGainBase == nil || *got.IncrementalGainBase >= 25 {
		t.Fatalf("ignored cash opportunity cost: %+v", got)
	}
	prop.CashSweep.CashInterest = cashInterestTestSide(0.0)
	if got := cashSweepEconomicsBlockers(prop, preview); len(got) != 0 {
		t.Fatalf("explicit zero interest with worthwhile bill: %v", got)
	}
	if got := cashSweepEconomicsAdvisory(prop, preview); got.State != "estimated" || got.IncrementalGainBase == nil || math.Abs(*got.IncrementalGainBase-99) > 1e-9 {
		t.Fatalf("explicit zero interest was lost: %+v", got)
	}
	// The actual limit is attractive, but an ask including spread is too costly.
	preview.Quote.Ask = new(99.9)
	if got := cashSweepEconomicsAdvisory(prop, preview); got.State != "below_benchmark" || got.IncrementalGainBase == nil || math.Abs(*got.IncrementalGainBase-9) > 1e-9 {
		t.Fatalf("spread was ignored: %+v", got)
	}
	// No rate, a non-finite rate, a stale broker row and a negative broker
	// rate each leave the estimate unavailable, saying "rate unavailable"
	// and why; none blocks the order and none becomes a zero.
	for _, change := range []func(){func() { prop.CashSweep.CashInterest = nil }, func() { prop.CashSweep.CashInterest = cashInterestTestSide(math.NaN()) }, func() {
		prop.CashSweep.CashInterest = &rpc.CashInterestSide{State: rpc.CashInterestStateUnavailable, LastValueDate: "2026-09-24",
			Reason: "the latest USD credit row is dated 2026-09-24, 4 business days ago, so the live rate is unknown"}
	}, func() { prop.CashSweep.CashInterest = cashInterestTestSide(-0.002) }} {
		change()
		if got := cashSweepEconomicsBlockers(prop, preview); len(got) != 0 {
			t.Fatalf("unknown/stale cash interest blocked the order: %v", got)
		}
		if got := cashSweepEconomicsAdvisory(prop, preview); got.State != "unavailable" || got.IncrementalGainBase != nil || !strings.Contains(got.Message, "rate unavailable (") {
			t.Fatalf("unknown/stale cash interest became zero or a claim: %+v", got)
		}
	}
}

func syntheticWorkingBuyFee() (stateio.BrokerScope, ibkrlib.OrderLifecycleEvent, orderbook.OrderJournalEvent, cashplan.SendEvidence) {
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	o := ibkrlib.OrderLifecycleEvent{Type: ibkrlib.OrderLifecycleEventOpenOrder, OrderID: 71, ClientID: 15, ClientIDPresent: true, OrderRef: "synthetic-medium-fee", Account: scope.Account, Status: "Submitted", ConID: 711, SecType: "STK", Exchange: "SMART", Currency: "USD", Action: rpc.OrderActionBuy, OrderType: rpc.OrderTypeLMT, TIF: rpc.OrderTIFDay, TotalQuantity: 10, Filled: 4, Remaining: 6, LimitPrice: 100}
	ev := orderbook.OrderJournalEvent{At: cashSweepTestNow(), Type: orderbook.OrderJournalEventSendAttempted, ReservedOrderID: o.OrderID, ClientID: o.ClientID, Account: scope.Account, Endpoint: "127.0.0.1:4001", Mode: scope.Mode, OrderRef: o.OrderRef, ConID: o.ConID, SecType: o.SecType, Exchange: o.Exchange, Currency: o.Currency, Action: o.Action, OrderType: o.OrderType, TIF: o.TIF, Quantity: o.TotalQuantity, LimitPrice: o.LimitPrice, SendState: orderbook.OrderSendStateSendAttempted}
	attachOrderFeeBound(&ev, rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true, Margin: &rpc.OrderMarginImpact{CommissionCurrency: "USD", MaxCommission: new(10.0)}})
	return scope, o, ev, cashplan.SendEvidence{Now: cashSweepTestNow().Add(time.Minute), Endpoint: ev.Endpoint}
}

func TestCashSweepFeeBoundSurvivesSQLiteRestartAndPartialFill(t *testing.T) {
	scope, o, ev, evidence := syntheticWorkingBuyFee()
	path := filepath.Join(t.TempDir(), "orders.jsonl")
	journal := newTestOrderJournalStore(t, path)
	if err := journal.Append(ev); err != nil {
		t.Fatal(err)
	}
	if err := closeTestOrderJournal(journal); err != nil {
		t.Fatal(err)
	}
	reopened := newTestOrderJournalStore(t, path)
	events, err := reopened.LoadEvents(0)
	if err != nil {
		t.Fatal(err)
	}
	evidence.Events = orderbook.JournalRowsForTest(events...)
	got := cashplan.CommitmentsFrom([]ibkrlib.OrderLifecycleEvent{o}, nil, scope, evidence)
	if len(got.Unknown) != 0 || got.ByCurrency["USD"] != 610 {
		t.Fatalf("restart lost whole commission or counted filled principal: %+v", got)
	}
	for name, change := range map[string]func(*ibkrlib.OrderLifecycleEvent, *cashplan.SendEvidence){
		"changed quantity": func(o *ibkrlib.OrderLifecycleEvent, _ *cashplan.SendEvidence) { o.TotalQuantity++ },
		"changed algorithm": func(o *ibkrlib.OrderLifecycleEvent, _ *cashplan.SendEvidence) {
			o.AlgoKnown = true
			o.AlgoStrategy = "ArrivalPx"
		},
		"changed limit":  func(o *ibkrlib.OrderLifecycleEvent, _ *cashplan.SendEvidence) { o.LimitPrice++ },
		"client unknown": func(o *ibkrlib.OrderLifecycleEvent, _ *cashplan.SendEvidence) { o.ClientIDPresent = false },
		"other endpoint": func(_ *ibkrlib.OrderLifecycleEvent, e *cashplan.SendEvidence) { e.Endpoint = "127.0.0.1:4002" },
		"next day":       func(_ *ibkrlib.OrderLifecycleEvent, e *cashplan.SendEvidence) { e.Now = e.Now.AddDate(0, 0, 1) },
		"unused preview": func(_ *ibkrlib.OrderLifecycleEvent, e *cashplan.SendEvidence) {
			v := ev
			v.Type = orderbook.OrderJournalEventPreviewed
			e.Events = orderbook.JournalRowsForTest(v)
		},
		"unbounded newer modify": func(_ *ibkrlib.OrderLifecycleEvent, e *cashplan.SendEvidence) {
			v := ev
			v.Type = orderbook.OrderJournalEventModifyRequested
			v.FeeUpper = nil
			e.Events = append(e.Events, orderbook.JournalRowsForTest(v)...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			order, proof := o, evidence
			proof.Events = slices.Clone(evidence.Events)
			change(&order, &proof)
			got := cashplan.CommitmentsFrom([]ibkrlib.OrderLifecycleEvent{order}, nil, scope, proof)
			if len(got.Unknown) == 0 {
				t.Fatal("stale or unrelated bound admitted a sweep")
			}
		})
	}
}

func TestCashSweepUnacknowledgedBuyCannotDisappearFromCommitments(t *testing.T) {
	scope, _, ev, evidence := syntheticWorkingBuyFee()
	evidence.Events = orderbook.JournalRowsForTest(ev)
	got := cashplan.CommitmentsFrom(nil, nil, scope, evidence)
	if got.Unknown[""] == "" {
		t.Fatal("empty inventory erased a local buy before broker acknowledgement")
	}
}

func TestCashSweepRetainedPreviewExpirySeparatesAdvisoryFromSettlement(t *testing.T) {
	prop, preview := sweepFeePreview(30000, 1000, 1)
	prop.CashSweep.MinNetGainBase = 25
	prop.CashSweep.CashInterest = cashInterestTestSide(0.0)
	if got := cashSweepCurrentEvidenceBlockers(prop, preview.AsOf); len(got) > 0 {
		t.Fatalf("valid assumption refused: %v", got)
	}
	if got := cashSweepCurrentEvidenceBlockers(prop, preview.AsOf.AddDate(0, 0, 1)); len(got) != 0 {
		t.Fatalf("expired advisory cash-interest assumption blocked order consumption: %v", got)
	}
	prop.CashSweep.SettlementValidThrough = preview.AsOf.Format(time.DateOnly)
	if got := cashSweepCurrentEvidenceBlockers(prop, preview.AsOf.AddDate(0, 0, 1)); !hasTradingBlocker(got, "cash_sweep_settlement_calendar_unknown") {
		t.Fatalf("old preview renewed expired route: %v", got)
	}
}
