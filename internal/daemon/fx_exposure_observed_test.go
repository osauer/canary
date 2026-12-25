// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/holdings"
	"github.com/osauer/canary/v5/internal/daemon/rulefacts"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Rule 14 (fx_exposure) sums the net liquidation held outside the base
// currency. A currency row whose net liquidation the broker did not send is
// not a row worth nothing: with cash or stock in it the sum is unknown, and
// the rule must not read 0% and pass.
func TestNonBaseExposureIsUnknownWithoutAnObservedNetLiquidation(t *testing.T) {
	exposure := func(row broker.CurrencyLedger) (*float64, []string) {
		acct := &rpc.AccountResult{BaseCurrency: "EUR"}
		acct.CurrencyExposure = holdings.CurrencyExposure(map[string]broker.CurrencyLedger{"EUR": {ExchangeRate: 1}, "USD": row}, "EUR")
		return rulefacts.NonBaseExposure(acct, &rpc.PositionsResult{})
	}
	for _, tc := range []struct {
		name string
		row  broker.CurrencyLedger
	}{
		{"cash", broker.CurrencyLedger{ExchangeRate: 0.9, CashBalance: 50000}},
		{"short cash", broker.CurrencyLedger{ExchangeRate: 0.9, CashBalance: -50000}},
		{"stock", broker.CurrencyLedger{ExchangeRate: 0.9, StockMarketValue: 50000}},
	} {
		if got, _ := exposure(tc.row); got != nil {
			t.Errorf("%s in a currency whose net liquidation was never sent: exposure reads %v, want unknown", tc.name, *got)
		}
	}
	// The broker's own figure is summed as before, a zero included.
	if got, ccys := exposure(broker.CurrencyLedger{ExchangeRate: 0.9, NetLiquidationObserved: true, NetLiquidationByCurrency: 50000, CashBalance: 50000}); got == nil || *got != 45000 || len(ccys) != 1 {
		t.Errorf("an observed net liquidation of 50000 at 0.9: %v %v, want 45000 in USD", got, ccys)
	}
	if got, _ := exposure(broker.CurrencyLedger{ExchangeRate: 0.9, NetLiquidationObserved: true}); got == nil || *got != 0 {
		t.Errorf("an observed net liquidation of zero: %v, want 0", got)
	}
	// A row with nothing in it and no figure adds nothing and hides nothing.
	if got, _ := exposure(broker.CurrencyLedger{ExchangeRate: 0.9}); got == nil || *got != 0 {
		t.Errorf("an empty currency row: %v, want 0", got)
	}
}
