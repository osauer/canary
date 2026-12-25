// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotecache

import (
	"errors"
	"time"

	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// HistoryCache memoises the daily bars behind a quote's closed-market
// context per contract. Regular close, prior close, day range, 52-week range,
// volume and liquidity all derive from the same bars, and completed sessions
// do not change until the next one closes, so one broker read serves every
// quote request until then. Without it each quote request on a closed market
// spent one of the connector's sixty historical reads per ten minutes on the
// same bars and starved every other history read.
type HistoryCache struct {
	inner *ttlMap[ContractKey, History]
}

// History is one read of daily bars, or the error it ended with.
type History struct {
	Bars    []ibkrlib.HistoricalBar
	Fetched time.Time
	Until   time.Time // when the bars stop being current; zero when unknown
	Err     error
}

// NewHistoryCache returns an empty cache.
func NewHistoryCache() *HistoryCache {
	return &HistoryCache{inner: newTTLMap[ContractKey, History](historyTTL)}
}

// historyTTL keeps bars until the market's next close (Until), bars of an
// unknown calendar for an hour and a failed read for five minutes, so a refused
// symbol is not asked for on every quote request either. The broker's own "no security definition" verdict is
// kept for thirty minutes, the connector's longest re-resolution backoff.
func historyTTL(e History, _ time.Time) time.Duration {
	switch {
	case errors.Is(e.Err, ibkrlib.ErrContractNoDefinition):
		return 30 * time.Minute
	case e.Err != nil:
		return 5 * time.Minute
	case e.Until.IsZero():
		return time.Hour
	}
	return max(e.Until.Sub(e.Fetched), 0)
}

// Get returns a listing's bars while they are current; a nil cache holds none.
func (c *HistoryCache) Get(key ContractKey, now time.Time) (History, bool) {
	if c == nil || c.inner == nil {
		return History{}, false
	}
	return c.inner.get(key, now)
}

// Put records what the read at now returned; a nil cache keeps nothing.
func (c *HistoryCache) Put(key ContractKey, e History, now time.Time) {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.put(key, e, now)
}
