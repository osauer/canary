// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/bondline"
	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The fee per face from an accepted sweep WhatIf survives a daemon restart:
// after the store reopens, bill selection still subtracts it, so a bill that
// beats the cash only before the fee holds the currency and lists no row (a
// losing sweep is never listed).
func TestCashSweepFeeRateSurvivesRestart(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	openEngine := func() (*proposalEngine, *corestore.Store) {
		t.Helper()
		core, err := corestore.Open(t.Context(), corestore.Options{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		if err := proposallog.InitializeEmpty(t.Context(), core, time.Now().UTC()); err != nil {
			t.Fatal(err)
		}
		e := &proposalEngine{store: proposallog.NewProposals(nil, time.Now)}
		if err := e.bindCore(t.Context(), core); err != nil {
			t.Fatal(err)
		}
		return e, core
	}
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 1e9)
	plan := func(e *proposalEngine) cashplan.CurrencyPlan {
		t.Helper()
		in := cashSweepTestInput(map[string]float64{"USD": 60000})
		row := in.Ledger["USD"]
		row.Interest = &rpc.CashInterestRates{Credit: *cashInterestTestSide(0.01)}
		in.Ledger["USD"] = row
		src := usBillSource(cashSweepTestNow())
		src.quotes[7102] = bondline.QuoteForTest(99.0)
		now := cashSweepTestNow()
		p := cashplan.PlanFor(policy, in, now)
		p.FeeRates = e.sweepFees.Snapshot()
		cashplan.ResolveBills(t.Context(), src, policy.Cash.Sweep, &p, now)
		for _, cp := range p.Currencies {
			if cp.Status.Currency == "USD" {
				return cp
			}
		}
		t.Fatal("no USD plan")
		return cashplan.CurrencyPlan{}
	}

	e, core := openEngine()
	if usd := plan(e); usd.Side != rpc.CashSweepSideInvest || usd.Bill == nil {
		t.Fatalf("before any fee the best bill beats the cash, want a row: side %q (%s)", usd.Side, usd.Status.Reason)
	}
	// A 2% fee per face turns every listed bill into a loss against cash.
	const units = 10
	fee := 0.02 * units * 1000
	e.noteSweepFee(t.Context(),
		rpc.TradeProposal{CashSweep: &rpc.TradeProposalCashSweep{Side: rpc.CashSweepSideInvest, Currency: "USD", Instrument: policyfiles.SweepUSTBill}},
		&rpc.OrderPreviewResult{Draft: rpc.OrderDraft{Quantity: units, Bond: &rpc.OrderBondTerms{FacePerUnit: 1000}},
			WhatIf: rpc.OrderWhatIfResult{Status: rpc.OrderWhatIfStatusAccepted, Available: true, Margin: &rpc.OrderMarginImpact{CommissionCurrency: "USD", MaxCommission: new(fee)}}},
		cashSweepTestNow())
	if usd := plan(e); usd.Side != "" || usd.Bill != nil || usd.Status.State != rpc.CashSweepStateHold {
		t.Fatalf("with the fee known the sweep loses, want hold: side %q bill %+v (%s)", usd.Side, usd.Bill, usd.Status.Reason)
	}
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}

	restarted, core := openEngine()
	defer core.Close()
	if usd := plan(restarted); usd.Side != "" || usd.Bill != nil || usd.Status.State != rpc.CashSweepStateHold {
		t.Fatalf("after a restart the fee was forgotten and a losing sweep listed: side %q bill %+v (%s)", usd.Side, usd.Bill, usd.Status.Reason)
	}
}
