// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package strategymonth

import (
	"slices"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/quotes"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The window: the first five sessions after the decision on the line's
// calendar that the US also trades. July 2026 skips Independence Day as
// observed on Friday 3 July; the London line's August 2026 decision is the
// 28th and its window skips Labor Day.
func TestCoreWindowSkipsSessionsTheUSIsClosed(t *testing.T) {
	if got := window("2026-06-30", marketcal.MarketDEXetra, mandateTestNow); !slices.Equal(got, []string{"2026-07-01", "2026-07-02", "2026-07-06", "2026-07-07", "2026-07-08"}) {
		t.Fatalf("Xetra, July 2026: %v", got)
	}
	if got := window("2026-08-28", marketcal.MarketUKLSE, mandateTestNow); !slices.Equal(got, []string{"2026-09-01", "2026-09-02", "2026-09-03", "2026-09-04", "2026-09-08"}) {
		t.Fatalf("London, September 2026: %v", got)
	}
	if got := window("2026-09-30", marketcal.MarketDEXetra, mandateTestNow); !slices.Equal(got, coreWindowSessions) {
		t.Fatalf("Xetra, October 2026: %v", got)
	}
	// Xetra's second segment (IBIS2, the trend fund's EUR line) quotes on
	// the Xetra calendar; it once fell through to the US one.
	if market := quotes.StockMarket(rpc.ContractParams{Symbol: "SYNX", SecType: "STK", Exchange: "SMART", PrimaryExch: "IBIS2", Currency: "EUR"}); market != marketcal.MarketDEXetra {
		t.Fatalf("an IBIS2 line quotes on %s", market)
	}
	if market := quotes.StockMarket(rpc.ContractParams{Symbol: "IXSE", SecType: "STK", Exchange: "SMART", PrimaryExch: "LSEETF", Currency: "EUR"}); market != marketcal.MarketUKLSE {
		t.Fatalf("a London line reads the %s calendar", market)
	}
}
