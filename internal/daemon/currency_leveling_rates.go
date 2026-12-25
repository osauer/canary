// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashinterest"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// currencyLevelingRatesTTL is how long measured rates are reused: the
// statements arrive once a day.
const currencyLevelingRatesTTL = time.Hour

// currencyLevelingRatesCache keeps the measured rates for an hour per broker
// scope: reading the statements reads every retained file.
type currencyLevelingRatesCache struct {
	mu      sync.Mutex
	scope   stateio.BrokerScope
	at      time.Time
	rates   map[string]cashinterest.MeasuredRate
	through string
	reason  string
}

// currencyLevelingRates returns the measured rates for scope, the latest day
// they read, and why none are available.
func (e *proposalEngine) currencyLevelingRates(ctx context.Context, scope stateio.BrokerScope, toBase func(string) (float64, bool), now time.Time) (map[string]cashinterest.MeasuredRate, string, string) {
	if e.levelingRatesForTest != nil {
		return e.levelingRatesForTest(now)
	}
	c := &e.levelingRates
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.at.IsZero() && sameBrokerScope(c.scope, scope) && now.Sub(c.at) >= 0 && now.Sub(c.at) < currencyLevelingRatesTTL {
		return c.rates, c.through, c.reason
	}
	rates, through, reason := map[string]cashinterest.MeasuredRate(nil), "", ""
	if e.server == nil {
		reason = "no daemon is attached, so the broker's statements cannot be read"
	} else if statements, err := e.server.fxStatements(ctx); err != nil {
		reason = "the broker's daily statements are unavailable (" + err.Error() + "), so what each currency costs and earns is unknown"
	} else if rates, through = cashinterest.MeasureRates(statements, toBase, now); len(rates) == 0 {
		reason = "the broker's daily statements show no interest yet, so what each currency costs and earns is unknown"
	}
	c.scope, c.at, c.rates, c.through, c.reason = scope, now, rates, through, reason
	return rates, through, reason
}
