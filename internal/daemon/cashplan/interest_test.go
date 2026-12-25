// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashplan

import (
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestCashInterestRatesPickTheTierOfTheCurrentBalance(t *testing.T) {
	rows, seen := InterestTiersFrom(interestFixture(t))
	if !seen || len(rows) != 6 {
		t.Fatalf("rows=%d seen=%v", len(rows), seen)
	}
	readAt := interestNow.Add(-time.Minute)
	usd := InterestRatesFor(rows, seen, "", "USD", new(52000.0), readAt, interestNow)
	c := usd.Credit
	if usd.Source != rpc.CashInterestSourceFlexTiers || !usd.ReadAt.Equal(readAt) || c.State != rpc.CashInterestStateAvailable || c.Rate == nil || math.Abs(*c.Rate-0.0338) > 1e-12 ||
		c.Tier != "2" || c.ValueDate != "2026-10-09" || c.LastValueDate != "" || c.BalanceSource != rpc.CashInterestBalanceLedger || *c.Balance != 52000 ||
		!c.GeneratedAt.Equal(time.Date(2026, 10, 10, 5, 10, 0, 0, time.UTC)) || len(c.Tiers) != 2 || *c.Tiers[1].Threshold != 10000 || *c.Tiers[1].Principal != 42000 {
		t.Fatalf("USD credit at 52,000: %+v", c)
	}
	if d := usd.Debit; d.State != rpc.CashInterestStateUnavailable || !strings.Contains(d.Reason, "has not borrowed USD") || d.Rate != nil || d.LastValueDate != "" {
		t.Fatalf("USD debit with no loan: %+v", d)
	}
	// The first slice earns the broker's real zero, not an unavailable.
	if c := InterestRatesFor(rows, seen, "", "USD", new(5000.0), readAt, interestNow).Credit; c.State != rpc.CashInterestStateAvailable || *c.Rate != 0 || c.Tier != "1" {
		t.Fatalf("USD credit at 5,000: %+v", c)
	}
	// Without an observed balance the statement's own balance picks the tier.
	if c := InterestRatesFor(rows, seen, "", "USD", nil, readAt, interestNow).Credit; c.State != rpc.CashInterestStateAvailable || c.Tier != "2" || c.BalanceSource != rpc.CashInterestBalanceStatement || *c.Balance != 52000 {
		t.Fatalf("USD credit without a ledger balance: %+v", c)
	}
	// A loan reads the debit side for the amount borrowed; the credit side
	// has no row to read.
	eur := InterestRatesFor(rows, seen, "", "EUR", new(-30000.0), readAt, interestNow)
	if d := eur.Debit; d.State != rpc.CashInterestStateAvailable || math.Abs(*d.Rate-0.03482) > 1e-12 || *d.Balance != 30000 || d.Tier != "1" || *d.Tiers[0].Principal != -30000 {
		t.Fatalf("EUR debit: %+v", d)
	}
	if c := eur.Credit; c.State != rpc.CashInterestStateUnavailable || !strings.Contains(c.Reason, "held no EUR cash") {
		t.Fatalf("EUR credit: %+v", c)
	}
	// A negative broker rate is kept as the broker wrote it; a balance below
	// every listed threshold reads the lowest listed tier.
	if c := InterestRatesFor(rows, seen, "", "CHF", new(5000.0), readAt, interestNow).Credit; c.State != rpc.CashInterestStateAvailable || math.Abs(*c.Rate+0.00206) > 1e-12 || c.Tier != "2" {
		t.Fatalf("CHF credit: %+v", c)
	}
	// Another account's currency is not this account's evidence.
	if c := InterestRatesFor(rows, seen, "", "GBP", new(1000.0), readAt, interestNow).Credit; c.State != rpc.CashInterestStateUnavailable || !strings.Contains(c.Reason, "no GBP credit row") {
		t.Fatalf("GBP credit: %+v", c)
	}
}

func TestCashInterestRatesAreUnavailableWhenStaleMissingOrUnread(t *testing.T) {
	rows, seen := InterestTiersFrom(interestFixture(t))
	readAt := interestNow
	// Wednesday 2026-10-14 is three business days after Friday 2026-10-09.
	stale := InterestRatesFor(rows, seen, "", "USD", new(52000.0), readAt, time.Date(2026, 10, 14, 8, 0, 0, 0, time.UTC)).Credit
	if stale.State != rpc.CashInterestStateUnavailable || stale.Rate != nil || stale.LastValueDate != "2026-10-09" || !strings.Contains(stale.Reason, "3 business days ago") || len(stale.Tiers) != 0 {
		t.Fatalf("stale value date was served as live: %+v", stale)
	}
	// Two business days (the Tuesday after a Friday) still counts as live.
	if c := InterestRatesFor(rows, seen, "", "USD", new(52000.0), readAt, time.Date(2026, 10, 13, 8, 0, 0, 0, time.UTC)).Credit; c.State != rpc.CashInterestStateAvailable {
		t.Fatalf("two business days read stale: %+v", c)
	}
	// Statements without the section cannot certify any rate.
	plain := interestFixture(t)
	plain[0].InterestTiers = &flexstmt.InterestTiersStatement{}
	rows, seen = InterestTiersFrom(plain)
	if seen || len(rows) != 0 {
		t.Fatal("an absent section was read as evidence")
	}
	if c := InterestRatesFor(rows, seen, "", "USD", new(52000.0), readAt, interestNow).Credit; c.State != rpc.CashInterestStateUnavailable || !strings.Contains(c.Reason, "no retained statement carries the Interest Details (Tiers) section") {
		t.Fatalf("missing section: %+v", c)
	}
	// An unreadable statement set carries its reason to every currency.
	if c := InterestRatesFor(nil, false, "the broker's statements are unavailable (reporting_scope_unavailable)", "USD", new(1.0), readAt, interestNow).Debit; c.State != rpc.CashInterestStateUnavailable || !strings.Contains(c.Reason, "reporting_scope_unavailable") {
		t.Fatalf("unreadable statements: %+v", c)
	}
}

func TestCashInterestTiersLatestGenerationWins(t *testing.T) {
	first := interestFixture(t)
	data, _ := os.ReadFile("../../flexstmt/testdata/interest-tiers-synthetic.xml")
	revised, err := flexstmt.Parse([]byte(strings.Replace(strings.Replace(string(data), `whenGenerated="20261010;051000"`, `whenGenerated="20261010;091000"`, 1), `rate="3.38"`, `rate="3.30"`, 1)))
	if err != nil {
		t.Fatal(err)
	}
	for _, order := range [][]flexstmt.Statement{{first[0], revised[0]}, {revised[0], first[0]}} {
		rows, seen := InterestTiersFrom(order)
		c := InterestRatesFor(rows, seen, "", "USD", new(52000.0), interestNow, interestNow).Credit
		if len(rows) != 6 || math.Abs(*c.Rate-0.033) > 1e-12 || !c.GeneratedAt.Equal(time.Date(2026, 10, 10, 9, 10, 0, 0, time.UTC)) {
			t.Fatalf("an older generation won: %+v", c)
		}
	}
}

func TestCashInterestTierSideFollowsTheBrokersSigns(t *testing.T) {
	for name, tc := range map[string]struct {
		tier flexstmt.InterestTier
		side string
	}{
		"positive principal":   {flexstmt.InterestTier{Type: "IBKR Interest", Principal: new(10.0)}, sideCredit},
		"negative principal":   {flexstmt.InterestTier{Type: "IBKR Interest", Principal: new(-10.0)}, sideDebit},
		"negative interest":    {flexstmt.InterestTier{Type: "IBKR Interest", Principal: new(0.0), Interest: new(-0.5)}, sideDebit},
		"type names the side":  {flexstmt.InterestTier{Type: "IBKR Debit Interest"}, sideDebit},
		"short sale interest":  {flexstmt.InterestTier{Type: "Short Credit Interest", Principal: new(10.0)}, ""},
		"nothing to classify":  {flexstmt.InterestTier{Type: "IBKR Interest"}, ""},
		"zero credit tier one": {flexstmt.InterestTier{Type: "IBKR Credit Interest", Principal: new(10000.0), Interest: new(0.0)}, sideCredit},
	} {
		if got := tierSide(tc.tier); got != tc.side {
			t.Errorf("%s: side %q, want %q", name, got, tc.side)
		}
	}
}

// The sweep's benefit estimate and policy check read the credit side; a
// negative or missing rate makes no claim.
func TestCashInterestRateReadsOnlyAnAvailableNonnegativeRate(t *testing.T) {
	if rate, reason := policyfiles.UsableCashRate(nil, "USD"); rate != nil || !strings.Contains(reason, "not read with the account") {
		t.Fatalf("nil side: %v %q", rate, reason)
	}
	if rate, reason := policyfiles.UsableCashRate(&rpc.CashInterestSide{State: rpc.CashInterestStateUnavailable, Reason: "no USD credit row"}, "USD"); rate != nil || reason != "no USD credit row" {
		t.Fatalf("unavailable side: %v %q", rate, reason)
	}
	if rate, reason := policyfiles.UsableCashRate(interestSide(-0.002), "CHF"); rate != nil || !strings.Contains(reason, "negative") {
		t.Fatalf("negative rate: %v %q", rate, reason)
	}
	if rate, reason := policyfiles.UsableCashRate(interestSide(0), "USD"); rate == nil || *rate != 0 || reason != "" {
		t.Fatalf("a real zero was refused: %v %q", rate, reason)
	}
	if words := CreditWords(interestSide(0.0338), "USD"); words != "cash rate 3.38% a year (broker, tier 2, value date 2026-09-29)" {
		t.Fatalf("words: %q", words)
	}
	if words := CreditWords(nil, "USD"); !strings.HasPrefix(words, "cash rate unavailable: ") {
		t.Fatalf("words: %q", words)
	}
}

// A negative trade-date balance that has not settled pays no interest yet:
// the broker charges on settled cash, so the debit side names the day the
// settlement schedule first shows the settled balance below zero instead of
// calling a days-old rate stale (a USD loan from a trade on Friday read
// "rate unavailable" until it settled on Monday).
func TestCashInterestDebitIsNotChargedUntilTheLoanSettles(t *testing.T) {
	rows, seen := InterestTiersFrom(interestFixture(t))
	sunday := time.Date(2026, 10, 18, 9, 0, 0, 0, time.UTC)
	schedule := func(status string, points ...rpc.SettledCashPoint) *rpc.SettledCashSchedule {
		return &rpc.SettledCashSchedule{Status: status, Points: points}
	}
	read := func(sched *rpc.SettledCashSchedule) rpc.CashInterestSide {
		res := &rpc.AccountResult{BaseCurrency: "EUR", CurrencyExposure: []rpc.CurrencyExposure{
			{Currency: "USD", CashCcy: -4000, CashObserved: true, SettledCashSchedule: sched}}}
		AnnotateInterest(res, rows, seen, "", sunday, sunday)
		return res.CurrencyExposure[0].Interest.Debit
	}
	pending := read(schedule(rpc.SettledCashScheduleAdmitted, rpc.SettledCashPoint{Date: "2026-10-19", Amount: -4000}, rpc.SettledCashPoint{Date: "2026-10-18", Amount: 1200}))
	if pending.State != rpc.CashInterestStateUnavailable || pending.ChargedFrom != "2026-10-19" ||
		pending.Reason != "not charged yet: the broker charges interest on settled cash, and USD settles below zero on 2026-10-19" {
		t.Fatalf("an unsettled loan: %+v", pending)
	}
	for name, sched := range map[string]*rpc.SettledCashSchedule{
		"no schedule":      nil,
		"held schedule":    schedule(rpc.SettledCashScheduleHeld, rpc.SettledCashPoint{Date: "2026-10-18", Amount: 1200}, rpc.SettledCashPoint{Date: "2026-10-19", Amount: -4000}),
		"already settled":  schedule(rpc.SettledCashScheduleAdmitted, rpc.SettledCashPoint{Date: "2026-10-18", Amount: -4000}),
		"never below zero": schedule(rpc.SettledCashScheduleAdmitted, rpc.SettledCashPoint{Date: "2026-10-18", Amount: 1200}, rpc.SettledCashPoint{Date: "2026-10-19", Amount: 300}),
	} {
		if side := read(sched); side.ChargedFrom != "" || strings.Contains(side.Reason, "not charged yet") {
			t.Fatalf("%s: %+v", name, side)
		}
	}
}
