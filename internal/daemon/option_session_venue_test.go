// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/policyfiles"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

func hasFreshOptionQuoteBlocker(p rpc.TradeProposal) bool {
	return slices.ContainsFunc(p.Blockers, func(b rpc.TradingBlocker) bool { return b.Code == "fresh_option_quote_required" })
}

// The closed US options session blocks a budget reduction only on an option
// that trades on the US options calendar. A Eurex option in the European
// morning is not held until New York opens; its own stale mark still blocks.
func TestBudgetReductionUSSessionBlockSparesNonUSOptions(t *testing.T) {
	t.Parallel()
	europeanMorning := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC) // 10:00 CET, 04:00 ET
	if marketcal.USOptionsOpen(europeanMorning) {
		t.Fatal("fixture: the US options session should be closed")
	}
	for _, tc := range []struct {
		name  string
		stale bool
		want  bool
	}{{"fresh Eurex option", false, false}, {"stale Eurex option", true, true}} {
		policy := budgetTestPolicy(rpc.BudgetReductionModeActive, 20, 15)
		pos := budgetTestBook()
		pos.Options[2].Currency, pos.Options[2].Exchange, pos.Options[2].Stale = "EUR", "EUREX", tc.stale // AAA, con 601
		rows, _ := (&proposalEngine{}).budgetReductionProposals(policy, rpc.ProtectionPolicyStatus{}, budgetLatchedInput(), nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, stateio.BrokerScope{}, europeanMorning)
		byID := budgetRowsByConID(rows)
		eurex, okEurex := byID[601]
		us, okUS := byID[602]
		if !okEurex || !okUS {
			t.Fatalf("%s: rows %+v, want one for 601 and one for 602", tc.name, rows)
		}
		if got := hasFreshOptionQuoteBlocker(eurex); got != tc.want {
			t.Fatalf("%s: fresh_option_quote_required = %v, want %v (blockers %+v)", tc.name, got, tc.want, eurex.Blockers)
		}
		if !hasFreshOptionQuoteBlocker(us) {
			t.Fatalf("%s: the USD option beside it lost its closed-session block: %+v", tc.name, us.Blockers)
		}
	}
}

// The same rule in the mandate reduction.
func TestMandateReductionUSSessionBlockSparesNonUSOptions(t *testing.T) {
	t.Parallel()
	europeanMorning := time.Date(mandateTestNow.Year(), mandateTestNow.Month(), mandateTestNow.Day(), 8, 0, 0, 0, time.UTC)
	if marketcal.USOptionsOpen(europeanMorning) {
		t.Fatal("fixture: the US options session should be closed")
	}
	for _, tc := range []struct {
		name               string
		currency, exchange string
		stale              bool
		want               bool
	}{
		{"fresh Eurex option", "EUR", "EUREX", false, false},
		{"stale Eurex option", "EUR", "EUREX", true, true},
		{"fresh USD option", "USD", "SMART", false, true},
		{"fresh option on a US venue", "EUR", "AMEX", false, true},
		{"fresh option of unknown currency", "", "", false, true},
	} {
		call := mandateReductionCall("SYNB", 9005, 20, 79, 80, 2.4, "20261016")
		pos := mandateReductionBook(mandateReductionStock("SYNA", 9001, 3000, 100), call)
		in := mandateReductionFixture(t, pos, 1.1, 1e7, 2)
		// The verdict's book is the fixture's; only the row the reduction
		// reads for the order changes its venue.
		pos.Options[0].Currency, pos.Options[0].Exchange, pos.Options[0].Stale = tc.currency, tc.exchange, tc.stale
		rows, st := (&proposalEngine{}).mandateReductionProposals(policyfiles.DefaultProtection(), rpc.ProtectionPolicyStatus{}, in, nil, pos, rpc.TradeProposalSourceFingerprints{}, nil, europeanMorning)
		opt, ok := mandateRowFor(rows, 9005)
		if !ok {
			t.Fatalf("%s: no option row (status %+v)", tc.name, st)
		}
		if got := hasFreshOptionQuoteBlocker(opt); got != tc.want {
			t.Fatalf("%s: fresh_option_quote_required = %v, want %v (blockers %+v)", tc.name, got, tc.want, opt.Blockers)
		}
	}
}
