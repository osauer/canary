// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotecache

import "time"

// PrevCloseCache memoises previous-regular-session-close prices by the
// explicit symbol, currency and security kind (prevCloseContractKey)
// so positions / quote calls don't issue a fresh market-data subscribe
// for every held underlying on every invocation. The value (tick 9 in
// IBKR's protocol) is static across a full trading day — the cache TTL
// just has to be longer than typical session lengths and short enough
// that an overnight value can refresh on the next morning's first call.
//
// Negative caching is essential: an inactive symbol (delisted, halted)
// produces a zero-Close subscription that we still want to remember so
// the next 19 positions calls in the same session don't re-poll the same
// dead stream. The TTL applies symmetrically.
type PrevCloseCache struct {
	inner *ttlMap[string, PrevClose]
}

// PrevClose is one contract's previous regular-session close.
type PrevClose struct {
	Value float64 // 0 → negative cache (subscription returned no Close)
}

// prevCloseTTL is the maximum age of a cached prev-close before the next
// caller is forced to re-fetch. 12 hours covers the longest natural
// trading-session gap (Friday close ~21:00 UTC → Monday pre-market ~09:00
// UTC) while ensuring overnight values do refresh by morning. Daemons
// restarted between sessions repopulate naturally on first use.
const prevCloseTTL = 12 * time.Hour

// NewPrevCloseCache returns an empty cache.
func NewPrevCloseCache() *PrevCloseCache {
	return &PrevCloseCache{
		inner: newTTLMap[string, PrevClose](func(_ PrevClose, _ time.Time) time.Duration {
			return prevCloseTTL
		}),
	}
}

// Get returns the close recorded for a contract while it is usable.
func (c *PrevCloseCache) Get(symbol string, now time.Time) (PrevClose, bool) {
	return c.inner.get(symbol, now)
}

// Put records the close read at now.
func (c *PrevCloseCache) Put(symbol string, e PrevClose, now time.Time) {
	c.inner.put(symbol, e, now)
}
