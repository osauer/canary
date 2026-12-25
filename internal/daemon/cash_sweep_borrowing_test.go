// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"slices"
	"strings"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/rpc"
)

// No bill buys while any currency is borrowed. The fixtures mirror the live
// case with synthetic numbers: EUR cash 60,000 and USD cash −20,000 on a
// 200,000 EUR book.

func borrowedSweepInput(cash map[string]float64) cashplan.Input {
	return sizedSweepInput(200000, cash)
}

func hasBlocker(blockers []rpc.TradingBlocker, code string) bool {
	return slices.ContainsFunc(blockers, func(b rpc.TradingBlocker) bool { return b.Code == code })
}

// A borrowed USD holds the EUR buy: the row stays listed and blocked with
// currency_borrowed naming the USD debit, and the status carries it typed.
func TestCashSweepBorrowedUSDHoldsEURBuys(t *testing.T) {
	now := cashSweepTestNow()
	policy := ownerSizedSweepPolicy()
	plan := cashplan.PlanFor(policy, borrowedSweepInput(map[string]float64{"EUR": 60000, "USD": -20000}), now)
	b := plan.Status.Borrowing
	if b == nil || b.State != rpc.CashSweepBorrowingBorrowed || !b.HoldsBuys || b.NoBuyWhileBorrowed == nil || !*b.NoBuyWhileBorrowed ||
		len(b.Borrowed) != 1 || b.Borrowed[0].Currency != "USD" || b.Borrowed[0].Cash != -20000 || b.Borrowed[0].Borrowed != 20000 ||
		b.Borrowed[0].BorrowedBase == nil || !near(*b.Borrowed[0].BorrowedBase, 18000) || len(b.Unknown) != 0 || b.ToleranceUnits != 1 {
		t.Fatalf("borrowing = %+v", b)
	}
	const want = "USD is borrowed: −20,000 USD; bill buys wait until it is repaid"
	if b.Message != want || !strings.Contains(b.Action, "convert") || !strings.Contains(b.Action, "deposit") || !strings.Contains(b.Action, "the sweep never converts") {
		t.Fatalf("words = %q / %q", b.Message, b.Action)
	}
	eur := cashSweepCurrencyOf(t, plan, "EUR")
	if eur.Side != rpc.CashSweepSideInvest || eur.Status.State != rpc.CashSweepStateHold || !strings.HasPrefix(eur.Status.Reason, want) ||
		!hasBlocker(eur.Status.Blockers, rpc.CashSweepBlockerCurrencyBorrowed) {
		t.Fatalf("EUR = %s %+v", eur.Side, eur.Status)
	}
	eur.Bill = &rpc.TradeProposalCashSweepBill{Instrument: policyfiles.SweepDEBubill, ConID: 77, SecType: "BILL", Maturity: "2026-12-30", QuantityUnit: rpc.BondQuantityUnitFace1000, PriceConvention: rpc.BondPriceConventionPer100, QuoteFresh: true}
	eur.Units = 40 // bonds of 1,000 EUR face
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, eur)
	if row.State != rpc.TradeProposalStateBlocked || !hasBlocker(row.Blockers, rpc.CashSweepBlockerCurrencyBorrowed) || row.AutomaticEligible() {
		t.Fatalf("row = %s %+v", row.State, row.Blockers)
	}
	// The same row without the debit is an ordinary proposal.
	clear := cashplan.PlanFor(policy, borrowedSweepInput(map[string]float64{"EUR": 60000, "USD": 6000}), now)
	if c := clear.Status.Borrowing; c == nil || c.State != rpc.CashSweepBorrowingClear || c.HoldsBuys || c.Message != "no currency is borrowed" {
		t.Fatalf("clear = %+v", c)
	}
	if eur := cashSweepCurrencyOf(t, clear, "EUR"); eur.Status.State != rpc.CashSweepStateInvest || len(eur.Status.Blockers) != 0 {
		t.Fatalf("clear EUR = %+v", eur.Status)
	}
	// A debit within the tolerance is dust, not a loan.
	dust := cashplan.PlanFor(policy, borrowedSweepInput(map[string]float64{"EUR": 60000, "USD": -0.6}), now)
	if dust.Status.Borrowing.State != rpc.CashSweepBorrowingClear || cashSweepCurrencyOf(t, dust, "EUR").Status.State != rpc.CashSweepStateInvest {
		t.Fatalf("dust = %+v", dust.Status.Borrowing)
	}
}

// Selling bills to cover cash is still allowed while a currency is
// borrowed: the redemption carries no borrowing blocker.
func TestCashSweepBorrowedStillRedeems(t *testing.T) {
	now := cashSweepTestNow()
	policy := ownerSizedSweepPolicy()
	in := borrowedSweepInput(map[string]float64{"EUR": 60000, "USD": -20000})
	in.Holdings["USD"] = []cashplan.Holding{cashSweepTestBill(801, "USD", policyfiles.SweepUSTBill, 40, 20)}
	plan := cashplan.PlanFor(policy, in, now)
	usd := cashSweepCurrencyOf(t, plan, "USD")
	if usd.Side != rpc.CashSweepSideRedeem || usd.Status.State != rpc.CashSweepStateRedeem || len(usd.Status.Blockers) != 0 || len(usd.Blockers) != 0 {
		t.Fatalf("USD = %s %+v", usd.Side, usd.Status)
	}
	row := cashSweepRow(policy, rpc.ProtectionPolicyStatus{}, rpc.TradeProposalSourceFingerprints{}, now, plan, usd)
	if hasBlocker(row.Blockers, rpc.CashSweepBlockerCurrencyBorrowed) || hasBlocker(row.Blockers, rpc.CashSweepBlockerBorrowingUnknown) {
		t.Fatalf("redemption blocked = %+v", row.Blockers)
	}
	if !hasBlocker(cashSweepCurrencyOf(t, plan, "EUR").Status.Blockers, rpc.CashSweepBlockerCurrencyBorrowed) {
		t.Fatal("EUR buy not held while USD is borrowed")
	}
}

// A file without the key holds the whole sweep at needs_your_number naming
// it, like every other number read from the file only.
func TestCashSweepBorrowingKeyMissingHolds(t *testing.T) {
	policy := ownerSizedSweepPolicy()
	policy.Cash.Sweep.NoBuyWhileBorrowed = nil
	plan := cashplan.PlanFor(policy, borrowedSweepInput(map[string]float64{"EUR": 60000, "USD": 6000}), cashSweepTestNow())
	if !slices.Contains(plan.Status.NeedsYourNumber, "no_buy_while_borrowed") {
		t.Fatalf("needs = %v", plan.Status.NeedsYourNumber)
	}
	eur := cashSweepCurrencyOf(t, plan, "EUR")
	if eur.Side != "" || eur.Status.State != rpc.CashSweepStateNeedsYourNumber || !strings.Contains(eur.Status.Reason, "no_buy_while_borrowed") {
		t.Fatalf("EUR = %+v", eur.Status)
	}
	if b := plan.Status.Borrowing; b == nil || b.NoBuyWhileBorrowed != nil {
		t.Fatalf("borrowing = %+v", b)
	}
	if needs := cashSweepNeedsYourNumber(policy.Cash.Sweep); !slices.ContainsFunc(needs, func(s string) bool { return strings.Contains(s, "no_buy_while_borrowed") }) {
		t.Fatalf("policy status needs = %v", needs)
	}
}
