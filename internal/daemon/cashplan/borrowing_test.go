// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

// A negative settled balance counts even when trade-date cash is positive:
// the borrowing reads the band's own cash, the lower of the two, and marks
// the currency as borrowed on settled cash alone.
func TestCashSweepBorrowingReadsSettledCash(t *testing.T) {
	in := borrowedSweepInput(map[string]float64{"EUR": 60000, "USD": 500})
	row := in.Ledger["USD"]
	row.Settled = new(-12000.0)
	in.Ledger["USD"] = row
	plan := PlanFor(ownerSizedSweepPolicy(), in, testNow())
	if b := plan.Status.Borrowing; b.State != rpc.CashSweepBorrowingBorrowed || b.Borrowed[0].Cash != -12000 || !b.Borrowed[0].SettledOnly {
		t.Fatalf("borrowing = %+v", b)
	}
}

// Unknown cash in any listed currency cannot prove that nothing is
// borrowed: buys hold with borrowing_unknown, and the status says which.
func TestCashSweepUnknownCashHoldsBuys(t *testing.T) {
	in := borrowedSweepInput(map[string]float64{"EUR": 60000, "USD": 6000})
	in.Ledger["GBP"] = LedgerRow{ExchangeRate: 1.15}
	plan := PlanFor(ownerSizedSweepPolicy(), in, testNow())
	b := plan.Status.Borrowing
	if b.State != rpc.CashSweepBorrowingUnknown || !b.HoldsBuys || len(b.Unknown) != 1 || b.Unknown[0].Currency != "GBP" ||
		!strings.Contains(b.Message, "cannot prove that no currency is borrowed") {
		t.Fatalf("borrowing = %+v", b)
	}
	eur := currencyOf(t, plan, "EUR")
	if eur.Status.State != rpc.CashSweepStateHold || !hasBlocker(eur.Status.Blockers, rpc.CashSweepBlockerBorrowingUnknown) {
		t.Fatalf("EUR = %+v", eur.Status)
	}
}

// no_buy_while_borrowed = false lets buys go ahead; the status still names
// the debit so Desk can show it.
func TestCashSweepBorrowingKeyFalseAllowsBuys(t *testing.T) {
	policy := ownerSizedSweepPolicy()
	policy.Cash.Sweep.NoBuyWhileBorrowed = new(false)
	plan := PlanFor(policy, borrowedSweepInput(map[string]float64{"EUR": 60000, "USD": -20000}), testNow())
	b := plan.Status.Borrowing
	if b.State != rpc.CashSweepBorrowingBorrowed || b.HoldsBuys || !strings.Contains(b.Message, "no_buy_while_borrowed = false") {
		t.Fatalf("borrowing = %+v", b)
	}
	eur := currencyOf(t, plan, "EUR")
	if eur.Side != rpc.CashSweepSideInvest || eur.Status.State != rpc.CashSweepStateInvest || len(eur.Status.Blockers) != 0 || len(eur.Blockers) != 0 {
		t.Fatalf("EUR = %+v", eur.Status)
	}
}
