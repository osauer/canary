// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// cashInterestTestSide is an available broker credit rate for a sweep test.
func cashInterestTestSide(rate float64) *rpc.CashInterestSide {
	return &rpc.CashInterestSide{State: rpc.CashInterestStateAvailable, Rate: new(rate), Tier: "2", ValueDate: "2026-09-29",
		Balance: new(30000.0), BalanceSource: rpc.CashInterestBalanceLedger}
}

// cashInterestFixtureStatements parses the synthetic tiers statement the
// parser tests use: USD credit tiers on 2026-10-08 and 2026-10-09, an EUR
// debit tier and a negative CHF credit tier on 2026-10-09.
func cashInterestFixtureStatements(t *testing.T) []flexstmt.Statement {
	t.Helper()
	data, err := os.ReadFile("../flexstmt/testdata/interest-tiers-synthetic.xml")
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
var cashInterestTestNow = time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC)

// The account read carries every currency's rates, picked for the ledger's
// observed cash; the cache serves the last read while it refreshes and says
// so before the first read, and a Flex fetch marks it for a re-read.
func TestAccountReadCarriesBrokerCashInterestRates(t *testing.T) {
	srv := &Server{}
	srv.now = func() time.Time { return cashInterestTestNow }
	var reads atomic.Int32
	fixture := cashInterestFixtureStatements(t)
	srv.flex.cashInterest.statements = func(context.Context) ([]flexstmt.Statement, error) {
		reads.Add(1)
		return fixture, nil
	}
	settled := func() {
		t.Helper()
		for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
			srv.flex.cashInterest.mu.Lock()
			busy := srv.flex.cashInterest.busy
			srv.flex.cashInterest.mu.Unlock()
			if !busy {
				return
			}
			if time.Now().After(deadline) {
				t.Fatal("the background read did not finish")
			}
		}
	}
	res := &rpc.AccountResult{BaseCurrency: "EUR",
		BaseCurrencyLedger: &rpc.CurrencyExposure{Currency: "EUR", CashObserved: true, CashCcy: -30000, ExchangeRate: 1},
		CurrencyExposure:   []rpc.CurrencyExposure{{Currency: "CHF", ExchangeRate: 1.06}, {Currency: "USD", CashObserved: true, CashCcy: 52000, ExchangeRate: 0.85}}}
	// The first read starts in the background; the read in hand says so.
	srv.annotateCashInterest(res)
	if c := res.CurrencyExposure[1].Interest; c == nil || c.Credit.State != rpc.CashInterestStateUnavailable || !strings.Contains(c.Credit.Reason, "not been read") || !c.ReadAt.IsZero() {
		t.Fatalf("before the first read: %+v", c)
	}
	settled()
	srv.annotateCashInterest(res)
	usd, chf, eur := res.CurrencyExposure[1].Interest, res.CurrencyExposure[0].Interest, res.BaseCurrencyLedger.Interest
	if usd == nil || usd.Credit.State != rpc.CashInterestStateAvailable || *usd.Credit.Rate != 0.0338 || *usd.Credit.Balance != 52000 || !usd.ReadAt.Equal(cashInterestTestNow) {
		t.Fatalf("USD: %+v", usd)
	}
	if chf == nil || chf.Credit.State != rpc.CashInterestStateAvailable || chf.Credit.BalanceSource != rpc.CashInterestBalanceStatement {
		t.Fatalf("CHF without observed cash: %+v", chf)
	}
	if eur == nil || eur.Debit.State != rpc.CashInterestStateAvailable || *eur.Debit.Balance != 30000 || eur.Credit.State != rpc.CashInterestStateUnavailable {
		t.Fatalf("EUR base ledger: %+v", eur)
	}
	// A new statement marks the cache for a re-read; the last rates stay
	// served meanwhile.
	srv.flex.cashInterest.invalidate()
	srv.flex.cashInterest.mu.Lock()
	srv.flex.cashInterest.busy = true // a read is in flight: no second one starts
	srv.flex.cashInterest.mu.Unlock()
	before := reads.Load()
	srv.annotateCashInterest(res)
	if c := res.CurrencyExposure[1].Interest; c.Credit.State != rpc.CashInterestStateAvailable || reads.Load() != before {
		t.Fatalf("stale cache was not served while refreshing: %+v reads=%d", c, reads.Load()-before)
	}
	srv.flex.cashInterest.mu.Lock()
	srv.flex.cashInterest.busy = false
	srv.flex.cashInterest.mu.Unlock()
	// An unreadable statement set reads unavailable with its reason, never a
	// remembered rate.
	srv.flex.cashInterest.statements = func(context.Context) ([]flexstmt.Statement, error) {
		return nil, errors.New("accepted_inventory_changed")
	}
	srv.readCashInterestTiers(context.Background(), srv.currentBrokerStateScope())
	srv.annotateCashInterest(res)
	if c := res.CurrencyExposure[1].Interest; c.Credit.State != rpc.CashInterestStateUnavailable || !strings.Contains(c.Credit.Reason, "accepted_inventory_changed") || c.Credit.Rate != nil {
		t.Fatalf("unreadable statements kept a rate: %+v", c)
	}
}
