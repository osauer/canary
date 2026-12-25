// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotecache

import "time"

// LiquidityCache memoises the 20-day volume measured from daily bars.
type LiquidityCache struct {
	inner *ttlMap[ContractKey, Liquidity]
}

// ContractKey names the listing a quote was asked for.
type ContractKey struct {
	Symbol   string
	Market   string
	Exchange string
	Primary  string
	Currency string
}

// Liquidity is one listing's measured volume, or the status that says why there
// is none.
type Liquidity struct {
	AvgVolume       int64
	AvgDollarVolume float64
	Status          string
	Source          string
	SampleDays      int
	AsOf            time.Time
}

// NewLiquidityCache returns an empty cache.
func NewLiquidityCache() *LiquidityCache {
	return &LiquidityCache{
		inner: newTTLMap[ContractKey, Liquidity](func(e Liquidity, _ time.Time) time.Duration {
			if e.Status == "ok" || e.Status == "partial" {
				return 4 * time.Hour
			}
			return 5 * time.Minute
		}),
	}
}

// Get returns a listing's liquidity while it is usable; a nil cache holds none.
func (c *LiquidityCache) Get(key ContractKey, now time.Time) (Liquidity, bool) {
	if c == nil || c.inner == nil {
		return Liquidity{}, false
	}
	return c.inner.get(key, now)
}

// Put records the liquidity measured at now; a nil cache keeps nothing.
func (c *LiquidityCache) Put(key ContractKey, e Liquidity, now time.Time) {
	if c == nil || c.inner == nil {
		return
	}
	c.inner.put(key, e, now)
}
