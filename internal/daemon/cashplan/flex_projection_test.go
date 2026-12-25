// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"errors"
	"math"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func syntheticFlexProjectionInputs() (FlexBaseline, stateio.BrokerScope, LedgerRow, Settlement, Commitments) {
	scope := stateio.BrokerScope{Account: "U-SYNTHETIC", Mode: rpc.AccountModeLive}
	day := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	baseline := FlexBaseline{Scope: scope, QueryFingerprint: flexstatements.QueryFingerprint("synthetic-query"), ReportFingerprint: "synthetic-report",
		ToDate: day, ReportDate: day, AcceptedAt: day.Add(30 * time.Hour), ActivityFrom: day,
		Currencies: map[string]FlexBaselineCurrency{"EUR": {EndingCash: new(12000.0), EndingSettledCash: new(10000.0)}}}
	current := LedgerRow{Observed: true, TradeDate: 16000, ExchangeRate: 1}
	known := Settlement{Known: true, PurchaseCosts: map[string]float64{"EUR": 1500}, SaleProceeds: map[string]float64{"EUR": 6000}}
	commitments := Commitments{Known: true, ByCurrency: map[string]float64{"EUR": 500}}
	return baseline, scope, current, known, commitments
}

func TestFlexProjectionDeductsBuysExcludesSalesAndCapsAtLiveCash(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                                                   string
		live, purchases, sales, committed, reserve, cash, free float64
	}{
		{"purchase principal deduction", 16000, 1500, 6000, 500, 1000, 8500, 7000},
		{"larger sales cannot add cash", 12000, 1500, 900000, 500, 1000, 0, 0},
		{"lower live cash excludes sale credits", 6000, 1500, 1000, 500, 1000, 5000, 3500},
		{"negative baseline estimate clamps", 12000, 11000, 6000, 500, 1000, 0, 0},
		{"negative free clamps", 16000, 1500, 6000, 9000, 1000, 8500, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			baseline, scope, current, known, commitments := syntheticFlexProjectionInputs()
			current.TradeDate = tc.live
			known.PurchaseCosts["EUR"] = tc.purchases
			known.SaleProceeds["EUR"] = tc.sales
			commitments.ByCurrency["EUR"] = tc.committed
			p := FlexProjection(baseline, nil, scope, "EUR", current, known, commitments, tc.reserve)
			if p.State != "held" || p.EstimatedCash == nil || *p.EstimatedCash != tc.cash || p.EstimatedFree == nil || *p.EstimatedFree != tc.free || p.KnownExcludedSales == nil || *p.KnownExcludedSales != tc.sales || len(p.CoverageGaps) == 0 {
				t.Fatalf("projection=%+v", p)
			}
			*p.BaselineSettledCash = 1
			p.CoverageGaps[0] = "mutated"
			if *baseline.Currencies["EUR"].EndingSettledCash != 10000 || flexCashProjectionCoverageGaps[0] == "mutated" {
				t.Fatal("projection aliases source evidence")
			}
		})
	}
}

func TestFlexProjectionUnknownEvidenceNeverBecomesZero(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		change   func(*FlexBaseline, *LedgerRow, *Settlement, *Commitments)
		wantCash bool
	}{
		{"unknown purchases", func(_ *FlexBaseline, _ *LedgerRow, k *Settlement, _ *Commitments) {
			k.Known = false
		}, false},
		{"currency purchase gap", func(_ *FlexBaseline, _ *LedgerRow, k *Settlement, _ *Commitments) {
			k.Unknown = map[string]string{"EUR": "missing fees"}
		}, false},
		{"global purchase gap", func(_ *FlexBaseline, _ *LedgerRow, k *Settlement, _ *Commitments) {
			k.Unknown = map[string]string{"": "unknown execution scope"}
		}, false},
		{"unknown commitments", func(_ *FlexBaseline, _ *LedgerRow, _ *Settlement, c *Commitments) {
			c.Known = false
		}, true},
		{"currency commitment gap", func(_ *FlexBaseline, _ *LedgerRow, _ *Settlement, c *Commitments) {
			c.Unknown = map[string]string{"EUR": "working fees unknown"}
		}, true},
		{"missing current observation", func(_ *FlexBaseline, c *LedgerRow, _ *Settlement, _ *Commitments) {
			c.Observed = false
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, s, c, k, commit := syntheticFlexProjectionInputs()
			tc.change(&b, &c, &k, &commit)
			p := FlexProjection(b, nil, s, "EUR", c, k, commit, 1000)
			if p.State != "held" || (p.EstimatedCash != nil) != tc.wantCash || p.EstimatedFree != nil {
				t.Fatalf("projection=%+v", p)
			}
		})
	}
	b, s, c, k, commit := syntheticFlexProjectionInputs()
	b.Currencies["EUR"] = FlexBaselineCurrency{EndingCash: new(0.0), EndingSettledCash: new(0.0)}
	k.PurchaseCosts["EUR"] = 0
	commit.ByCurrency["EUR"] = 0
	p := FlexProjection(b, nil, s, "EUR", c, k, commit, 0)
	if p.State != "held" || p.EstimatedCash == nil || *p.EstimatedCash != 0 || p.EstimatedFree == nil || *p.EstimatedFree != 0 {
		t.Fatal("explicit broker zero became absent")
	}
	b.Currencies["EUR"] = FlexBaselineCurrency{EndingCash: new(0.0)}
	p = FlexProjection(b, nil, s, "EUR", c, k, commit, 0)
	if p.State != "unavailable" || p.EstimatedCash != nil || p.EstimatedFree != nil {
		t.Fatal("missing baseline settled balance became zero")
	}
}

func TestFlexProjectionRejectsNonfiniteOverflowAndWrongScope(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		change    func(*FlexBaseline, *stateio.BrokerScope, *LedgerRow, *Settlement, *Commitments, *float64)
		wantState string
		wantCash  bool
	}{
		{"wrong account", func(b *FlexBaseline, _ *stateio.BrokerScope, _ *LedgerRow, _ *Settlement, _ *Commitments, _ *float64) {
			b.Scope.Account = "U-OTHER"
		}, "unavailable", false},
		{"wrong mode", func(b *FlexBaseline, _ *stateio.BrokerScope, _ *LedgerRow, _ *Settlement, _ *Commitments, _ *float64) {
			b.Scope.Mode = rpc.AccountModePaper
		}, "unavailable", false},
		{"baseline nan", func(b *FlexBaseline, _ *stateio.BrokerScope, _ *LedgerRow, _ *Settlement, _ *Commitments, _ *float64) {
			b.Currencies["EUR"] = FlexBaselineCurrency{EndingCash: new(math.NaN()), EndingSettledCash: new(10000.0)}
		}, "unavailable", false},
		{"current infinite", func(_ *FlexBaseline, _ *stateio.BrokerScope, c *LedgerRow, _ *Settlement, _ *Commitments, _ *float64) {
			c.TradeDate = math.Inf(1)
		}, "held", false},
		{"purchase infinite", func(_ *FlexBaseline, _ *stateio.BrokerScope, _ *LedgerRow, k *Settlement, _ *Commitments, _ *float64) {
			k.PurchaseCosts["EUR"] = math.Inf(1)
		}, "held", false},
		{"sale nan", func(_ *FlexBaseline, _ *stateio.BrokerScope, _ *LedgerRow, k *Settlement, _ *Commitments, _ *float64) {
			k.SaleProceeds["EUR"] = math.NaN()
		}, "held", false},
		{"cash subtraction overflow", func(b *FlexBaseline, _ *stateio.BrokerScope, _ *LedgerRow, k *Settlement, _ *Commitments, _ *float64) {
			b.Currencies["EUR"] = FlexBaselineCurrency{EndingCash: new(10000.0), EndingSettledCash: new(-math.MaxFloat64)}
			k.PurchaseCosts["EUR"] = math.MaxFloat64
		}, "held", false},
		{"reserve nan", func(_ *FlexBaseline, _ *stateio.BrokerScope, _ *LedgerRow, _ *Settlement, _ *Commitments, r *float64) {
			*r = math.NaN()
		}, "held", true},
		{"commitment infinite", func(_ *FlexBaseline, _ *stateio.BrokerScope, _ *LedgerRow, _ *Settlement, c *Commitments, _ *float64) {
			c.ByCurrency["EUR"] = math.Inf(1)
		}, "held", true},
		{"free subtraction overflow", func(b *FlexBaseline, _ *stateio.BrokerScope, c *LedgerRow, k *Settlement, commit *Commitments, r *float64) {
			b.Currencies["EUR"] = FlexBaselineCurrency{EndingCash: new(10000.0), EndingSettledCash: new(-math.MaxFloat64)}
			c.TradeDate = -math.MaxFloat64
			k.PurchaseCosts["EUR"] = 0
			commit.ByCurrency["EUR"] = math.MaxFloat64
			*r = math.MaxFloat64
		}, "held", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b, s, c, k, commit := syntheticFlexProjectionInputs()
			reserve := 1000.0
			tc.change(&b, &s, &c, &k, &commit, &reserve)
			p := FlexProjection(b, nil, s, "EUR", c, k, commit, reserve)
			if p.State != tc.wantState || (p.EstimatedCash != nil) != tc.wantCash || p.EstimatedFree != nil || len(p.CoverageGaps) == 0 {
				t.Fatalf("projection=%+v", p)
			}
		})
	}
	b, s, c, k, commit := syntheticFlexProjectionInputs()
	p := FlexProjection(b, errors.New("synthetic source unavailable"), s, "EUR", c, k, commit, 1000)
	if p.State != "unavailable" || p.EstimatedCash != nil || p.EstimatedFree != nil {
		t.Fatal("unavailable source admitted estimate")
	}
}

func TestFlexProjectionHiddenWithdrawalOffsetBySaleCannotAdmitSweep(t *testing.T) {
	t.Parallel()
	b, s, c, k, commit := syntheticFlexProjectionInputs()
	// An unobserved withdrawal of 1,000 and an unsettled sale of 1,000 leave
	// trade-date cash unchanged. Matching cash is no completeness witness.
	b.Currencies["EUR"] = FlexBaselineCurrency{EndingCash: new(10000.0), EndingSettledCash: new(10000.0)}
	c.TradeDate = 10000
	k.PurchaseCosts["EUR"] = 0
	k.SaleProceeds["EUR"] = 1000
	commit.ByCurrency["EUR"] = 0
	p := FlexProjection(b, nil, s, "EUR", c, k, commit, 1000)
	if p.State != "held" || p.EstimatedCash == nil || *p.EstimatedCash != 9000 || len(p.CoverageGaps) == 0 {
		t.Fatal("hidden offsetting cash movements certified coverage")
	}
	in := testInput(map[string]float64{"EUR": 10000})
	in.Settlement = Settlement{Reason: "complete cash activity coverage is unavailable"}
	in.FlexProjections = map[string]*rpc.CashSweepSettlementProjection{"EUR": p}
	cp := currencyOf(t, PlanFor(testPolicy(rpc.CashSweepModeActive, 1e6), in, testNow()), "EUR")
	if cp.Status.State != rpc.CashSweepStateSettlementUnknown || cp.Side != "" || cp.Status.SettledCash != nil || cp.Status.Cash != nil || cp.Status.Free != nil || in.Ledger["EUR"].Settled != nil {
		t.Fatalf("diagnostic projection supplied cash authority: %+v", cp.Status)
	}
	if cp.Status.SettlementProjection == nil || cp.Status.SettlementProjection.EstimatedFree == nil {
		t.Fatal("held diagnostic estimate not visible separately")
	}
}
