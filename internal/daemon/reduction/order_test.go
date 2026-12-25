// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package reduction

import (
	"testing"

	"github.com/osauer/canary/v5/internal/rpc"
)

func TestReduceAdaptivePriorityResolves(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, want string
		refused  bool
	}{
		{"", "Normal", false}, {"Normal", "Normal", false}, {"patient", "Patient", false}, {"URGENT", "Urgent", false},
		{"none", "", false}, {"off", "", false}, {"fast", "", true}, {"Adaptive", "", true},
	} {
		got, blockers := AdaptivePriority(tc.in)
		if got != tc.want || (len(blockers) > 0) != tc.refused || (tc.refused && blockers[0].Code != "bad_request") {
			t.Errorf("reduceAdaptivePriority(%q) = %q %+v, want %q refused=%v", tc.in, got, blockers, tc.want, tc.refused)
		}
	}
}

// Adaptive rides only on the one shape the broker layer sends it for: a US
// stock or ETF limit routed SMART. An option, a non-USD line or a directed
// route sends a plain limit at the mid.
func TestReduceAdaptiveSupportedPerContract(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		contract rpc.ContractParams
		want     bool
	}{
		{"us stock smart", rpc.ContractParams{SecType: "STK", Exchange: "SMART", Currency: "USD"}, true},
		{"us etf smart", rpc.ContractParams{SecType: "ETF", Exchange: "SMART", Currency: "USD"}, true},
		{"us option", rpc.ContractParams{SecType: "OPT", Exchange: "SMART", Currency: "USD"}, false},
		{"german stock", rpc.ContractParams{SecType: "STK", Exchange: "SMART", PrimaryExch: "IBIS", Currency: "EUR", Market: "de"}, false},
		{"directed route", rpc.ContractParams{SecType: "STK", Exchange: "ARCA", Currency: "USD"}, false},
		{"a dollar line on Singapore", rpc.ContractParams{SecType: "STK", Exchange: "SMART", PrimaryExch: "SGX", Currency: "USD"}, false},
		{"a dollar line routed to Hong Kong", rpc.ContractParams{SecType: "STK", Exchange: "SEHK", PrimaryExch: "SEHK", Currency: "USD"}, false},
		{"us stock with its listing named", rpc.ContractParams{SecType: "STK", Exchange: "SMART", PrimaryExch: "NASDAQ", Currency: "USD"}, true},
		{"bond", rpc.ContractParams{SecType: "BOND", Exchange: "SMART", Currency: "USD"}, false},
	} {
		if got := adaptiveSupported(tc.contract); got != tc.want {
			t.Errorf("%s: reduceAdaptiveSupported = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestBuildPreparedReduceCarriesAdaptiveOnlyWhereSupported(t *testing.T) {
	t.Parallel()
	stock := Prepare(stockRow(100), 50, 0, "Normal", 1)
	if stock.Params.AdaptivePriority != "Normal" || stock.AlgoNote != "" {
		t.Fatalf("stock prepared = priority %q note %q, want Adaptive Normal with no note", stock.Params.AdaptivePriority, stock.AlgoNote)
	}
	plain := Prepare(stockRow(100), 50, 0, "", 1)
	if plain.Params.AdaptivePriority != "" || plain.AlgoNote != "" {
		t.Fatalf("plain prepared = priority %q note %q, want a plain limit with no note", plain.Params.AdaptivePriority, plain.AlgoNote)
	}
	option := Prepare(optionRow(5), 2, 0, "Normal", 5)
	if option.Params.AdaptivePriority != "" || option.AlgoNote != AdaptiveNote {
		t.Fatalf("option prepared = priority %q note %q, want a plain limit that says Adaptive is not supported", option.Params.AdaptivePriority, option.AlgoNote)
	}
	if option.Params.Strategy != rpc.OrderStrategyAllowanceLimit || option.Params.Allowance == nil || option.Params.Allowance.Pct != 5 || option.Params.OrderType != rpc.OrderTypeLMT || option.Params.TIF != rpc.OrderTIFDay {
		t.Fatalf("option prepared order = %+v, want an LMT DAY priced 5%% beyond the touch", option.Params)
	}
}
