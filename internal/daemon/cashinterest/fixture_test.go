// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cashinterest

import (
	"os"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// interestSide is an available broker credit rate for a sweep test.
func interestSide(rate float64) *rpc.CashInterestSide {
	return &rpc.CashInterestSide{State: rpc.CashInterestStateAvailable, Rate: new(rate), Tier: "2", ValueDate: "2026-09-29",
		Balance: new(30000.0), BalanceSource: rpc.CashInterestBalanceLedger}
}

// interestFixture parses the synthetic tiers statement the
// parser tests use: USD credit tiers on 2026-10-08 and 2026-10-09, an EUR
// debit tier and a negative CHF credit tier on 2026-10-09.
func interestFixture(t *testing.T) []flexstmt.Statement {
	t.Helper()
	data, err := os.ReadFile("../../flexstmt/testdata/interest-tiers-synthetic.xml")
	if err != nil {
		t.Fatal(err)
	}
	statements, err := flexstmt.Parse(data)
	if err != nil {
		t.Fatal(err)
	}
	return statements
}

// Monday after the fixture's Friday value date: one business day apart.
var interestNow = time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC)

// rateToBase is each synthetic currency's ledger rate (EUR per unit).
var rateToBase = map[string]float64{"EUR": 1, "USD": 1 / 1.17, "CHF": 1.07, "AUD": 0.565, "GBP": 1.15, "JPY": 0.0058}
