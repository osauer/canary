// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotes

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Each remembered answer stays usable for its own time and not a moment
// longer; a refusal is remembered for less, or a dead line would be asked
// again on every request.
func TestRememberedAnswersExpire(t *testing.T) {
	ny := marketcal.NewYork()
	open := time.Date(2026, 11, 18, 11, 0, 0, 0, ny)     // a Wednesday session
	evening := time.Date(2026, 11, 18, 20, 0, 0, 0, ny)  // after it
	saturday := time.Date(2026, 11, 21, 11, 0, 0, 0, ny) // no session
	key := ContractKey{Symbol: "SYNX", Exchange: "SMART", Currency: "USD"}
	until := open.Add(5 * time.Hour)

	iv := func(at time.Time) func(time.Time) bool {
		c := NewExpiryIVCache()
		c.Put("SYNX", "2026-12-18", ExpiryIV{IV: 0.3, Status: "ok"}, at)
		return func(now time.Time) bool { _, ok := c.Get("SYNX", "2026-12-18", now); return ok }
	}
	greeks := func(at time.Time, got bool) func(time.Time) bool {
		c := NewGreeksCache()
		c.Put("leg", Greeks{OK: got}, at)
		return func(now time.Time) bool { _, ok := c.Get("leg", now); return ok }
	}
	liquidity := func(status string) func(time.Time) bool {
		c := NewLiquidityCache()
		c.Put(key, Liquidity{Status: status}, open)
		return func(now time.Time) bool { _, ok := c.Get(key, now); return ok }
	}
	bars := func(h History) func(time.Time) bool {
		c := NewHistoryCache()
		h.Fetched = open
		c.Put(key, h, open)
		return func(now time.Time) bool { _, ok := c.Get(key, now); return ok }
	}
	closes := NewPrevCloseCache()
	closes.Put("STK:USD:SYNX", PrevClose{Value: 100}, open)

	for _, tc := range []struct {
		name  string
		holds func(time.Time) bool
		at    time.Time
		keeps time.Duration
	}{
		{"volatility in the session", iv(open), open, time.Minute},
		{"volatility after the session", iv(evening), evening, 4 * time.Hour},
		{"volatility on a weekend", iv(saturday), saturday, 4 * time.Hour},
		{"captured Greeks", greeks(open, true), open, time.Minute},
		{"missing Greeks in the session", greeks(open, false), open, 10 * time.Second},
		{"missing Greeks on a weekend", greeks(saturday, false), saturday, 5 * time.Minute},
		{"measured liquidity", liquidity("ok"), open, 4 * time.Hour},
		{"partly measured liquidity", liquidity("partial"), open, 4 * time.Hour},
		{"refused liquidity", liquidity("unavailable"), open, 5 * time.Minute},
		{"bars until the close", bars(History{Until: until}), open, 5 * time.Hour},
		{"bars of an unknown calendar", bars(History{}), open, time.Hour},
		{"a failed bar read", bars(History{Until: until, Err: errors.New("refused")}), open, 5 * time.Minute},
		{"a contract without a definition", bars(History{Until: until, Err: fmt.Errorf("read: %w", ibkrlib.ErrContractNoDefinition)}), open, 30 * time.Minute},
		{"a previous close", func(now time.Time) bool { _, ok := closes.Get("STK:USD:SYNX", now); return ok }, open, 12 * time.Hour},
	} {
		if !tc.holds(tc.at.Add(tc.keeps)) {
			t.Errorf("%s: forgotten before %s", tc.name, tc.keeps)
		}
		if tc.holds(tc.at.Add(tc.keeps + time.Second)) {
			t.Errorf("%s: still served after %s", tc.name, tc.keeps)
		}
	}
}

// An answer belongs to the listing it was given for: another currency or venue
// of the same symbol is another contract.
func TestRememberedAnswersBelongToTheirListing(t *testing.T) {
	now := time.Date(2026, 11, 18, 16, 0, 0, 0, time.UTC)
	c := NewLiquidityCache()
	c.Put(ContractKey{Symbol: "SYNX", Exchange: "SMART", Currency: "USD"}, Liquidity{Status: "ok", AvgVolume: 7}, now)
	if got, ok := c.Get(ContractKey{Symbol: "SYNX", Exchange: "SMART", Currency: "USD"}, now); !ok || got.AvgVolume != 7 {
		t.Fatalf("own listing: %+v %t", got, ok)
	}
	for _, other := range []ContractKey{{Symbol: "SYNX", Exchange: "SMART", Currency: "EUR"}, {Symbol: "SYNX", Exchange: "SMART", Primary: "IBIS", Currency: "USD"}} {
		if _, ok := c.Get(other, now); ok {
			t.Errorf("%+v is served another listing's answer", other)
		}
	}
	var none *LiquidityCache
	none.Put(ContractKey{}, Liquidity{}, now)
	if _, ok := none.Get(ContractKey{}, now); ok {
		t.Error("a missing cache holds something")
	}
}
