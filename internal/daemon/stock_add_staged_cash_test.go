// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"math"
	"testing"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A staged buy commits its cost and its commission bound in its own currency,
// an option's at its multiplier, a partly filled one's at what is left. A sale
// commits nothing. One whose currency, cost or bound cannot be read makes the
// currency unknown and is never counted as nothing.
func TestAStagedBuyCommitsItsCostAndItsBound(t *testing.T) {
	t.Parallel()
	fresh := func() cashplan.Commitments {
		return cashplan.Commitments{Known: true, Unknown: map[string]string{}, ByCurrency: map[string]float64{}}
	}
	check := func(name string, c cashplan.Commitments, want float64, unknown bool, currency string) {
		t.Helper()
		if c.ByCurrency["USD"] != want {
			t.Errorf("%s: commits %v, want %g USD", name, c.ByCurrency, want)
		}
		if _, ok := c.Unknown[currency]; ok != unknown || len(c.Unknown) > 1 || !unknown && len(c.Unknown) > 0 {
			t.Errorf("%s: unknown %v, want %t for %q", name, c.Unknown, unknown, currency)
		}
	}
	buy := rpc.StagedOrder{Action: "buy ", Quantity: 60, Currency: " usd", LimitPrice: 120, FeeUpper: new(1.0)}
	for name, tc := range map[string]struct {
		change   func(*rpc.StagedOrder)
		want     float64
		unknown  bool
		currency string
	}{
		"a stock":              {func(*rpc.StagedOrder) {}, 7201, false, "USD"},
		"an option":            {func(o *rpc.StagedOrder) { o.SecType, o.Multiplier, o.Quantity, o.LimitPrice = "OPT", 100, 2, 3 }, 601, false, "USD"},
		"a sale":               {func(o *rpc.StagedOrder) { o.Action = "SELL" }, 0, false, "USD"},
		"no currency":          {func(o *rpc.StagedOrder) { o.Currency = " " }, 0, true, ""},
		"no price":             {func(o *rpc.StagedOrder) { o.LimitPrice = 0 }, 0, true, "USD"},
		"no bound":             {func(o *rpc.StagedOrder) { o.FeeUpper = nil }, 0, true, "USD"},
		"a negative bound":     {func(o *rpc.StagedOrder) { o.FeeUpper = new(-1.0) }, 0, true, "USD"},
		"a bound not a number": {func(o *rpc.StagedOrder) { o.FeeUpper = new(math.NaN()) }, 0, true, "USD"},
	} {
		order := buy
		tc.change(&order)
		c := fresh()
		stagedCommitments(&c, []rpc.StagedOrder{order})
		check("waiting, "+name, c, tc.want, tc.unknown, tc.currency)
	}

	working := ibkrlib.OrderLifecycleEvent{SecType: "STK", Currency: "USD", OrderType: "LMT", LimitPrice: 10, TotalQuantity: 60, Filled: 20, Remaining: 40}
	for name, tc := range map[string]struct {
		change   func(*stagedWorkingBuy)
		want     float64
		unknown  bool
		currency string
	}{
		"partly filled":    {func(*stagedWorkingBuy) {}, 401.5, false, "USD"},
		"an option":        {func(b *stagedWorkingBuy) { b.order.SecType, b.order.Multiplier = "OPT", 100 }, 40001.5, false, "USD"},
		"not a limit":      {func(b *stagedWorkingBuy) { b.order.OrderType = "MKT" }, 0, true, "USD"},
		"no price":         {func(b *stagedWorkingBuy) { b.order.LimitPrice = 0 }, 0, true, "USD"},
		"a negative bound": {func(b *stagedWorkingBuy) { b.fee = -1 }, 0, true, "USD"},
		"an endless bound": {func(b *stagedWorkingBuy) { b.fee = math.Inf(1) }, 0, true, "USD"},
		"no currency":      {func(b *stagedWorkingBuy) { b.order.Currency = "" }, 0, true, ""},
	} {
		b := stagedWorkingBuy{order: working, fee: 1.5}
		tc.change(&b)
		c := fresh()
		transmittedStagedCommitments(&c, []stagedWorkingBuy{b})
		check("transmitted, "+name, c, tc.want, tc.unknown, tc.currency)
	}
}
