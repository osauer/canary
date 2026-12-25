// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisioncloses

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/flexstmt"
)

// The broker keeps an option's daily closes only while the contract is
// alive, so Edge fetches them for live contracts and never for expired ones.
func TestEdgeContractsIncludeLiveOptionsOnly(t *testing.T) {
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	traded := now.AddDate(0, 0, -5)
	statement := flexstmt.Statement{
		Instruments: []flexstmt.Instrument{{ConID: 2, Expiry: "2026-03-20"}, {ConID: 3, Expiry: "20260227"}, {ConID: 4, Expiry: "2026-03-02"}},
		Trades: []*flexstmt.Trade{
			{ConID: 1, Symbol: "SYNX", AssetClass: "STK", Currency: "USD", ExecutedAt: traded},
			{ConID: 2, Symbol: "SYNX 260320C00100000", AssetClass: "OPT", Currency: "USD", ExecutedAt: traded},
			{ConID: 3, Symbol: "SYNX 260227C00100000", AssetClass: "OPT", Currency: "USD", ExecutedAt: traded},
			{ConID: 4, Symbol: "SYNX 260302C00100000", AssetClass: "OPT", Currency: "USD", ExecutedAt: traded},
			{ConID: 5, Symbol: "SYNX 260320P00090000", AssetClass: "OPT", Currency: "USD", ExecutedAt: traded},
		},
	}
	got := TradedContracts([]flexstmt.Statement{statement}, now.AddDate(0, 0, -30), now)
	want := []Contract{{ConID: 1, Symbol: "SYNX", Currency: "USD"}, {ConID: 2, Symbol: "SYNX 260320C00100000", Currency: "USD", Option: true}, {ConID: 4, Symbol: "SYNX 260302C00100000", Currency: "USD", Option: true}}
	if len(got) != len(want) {
		t.Fatalf("contracts=%+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("contract %d=%+v want %+v", i, got[i], want[i])
		}
	}
}

// An option stays on the list through its expiry day in New York. Counted in
// UTC it left at 19:00 New York, three hours after the close its last bar
// forms at.
func TestEdgeContractsKeepAnOptionThroughItsExpiryDayInNewYork(t *testing.T) {
	traded := time.Date(2026, 2, 25, 15, 0, 0, 0, time.UTC)
	statement := flexstmt.Statement{
		Instruments: []flexstmt.Instrument{{ConID: 4, Expiry: "2026-03-02"}},
		Trades:      []*flexstmt.Trade{{ConID: 4, Symbol: "SYNX 260302C00100000", AssetClass: "OPT", Currency: "USD", ExecutedAt: traded}},
	}
	evening := time.Date(2026, 3, 3, 2, 0, 0, 0, time.UTC) // 21:00 on 2 March in New York
	if got := TradedContracts([]flexstmt.Statement{statement}, traded.AddDate(0, 0, -30), evening); len(got) != 1 || !got[0].Option {
		t.Fatalf("the option left the list on its expiry evening: %+v", got)
	}
	nextDay := time.Date(2026, 3, 3, 6, 0, 0, 0, time.UTC) // 01:00 on 3 March in New York
	if got := TradedContracts([]flexstmt.Statement{statement}, traded.AddDate(0, 0, -30), nextDay); len(got) != 0 {
		t.Fatalf("an expired option is still listed: %+v", got)
	}
}
