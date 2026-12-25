// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotecache

import (
	"time"

	"github.com/osauer/canary/v5/internal/marketcal"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// GreeksCache memoises per-option model-computation Greeks so the
// positions handler doesn't churn a fresh option subscription for every
// held leg on every invocation. The keys are the OPRA-style option
// market-data keys (the same shape SubscribeOption returns), so callers
// in handlePositionsList build the same key from the position's contract
// fields and look up directly.
//
// TTL is tuned for actionability — Greeks shift slowly relative to spot
// (delta drifts on the order of minutes for liquid names), and a stale
// cached value is far better than nil for the portfolio-aggregate
// rendering. 60 s strikes the balance: short enough that an aggressive
// `watch -n 60 canary positions` re-warms each cycle, long enough that
// back-to-back invocations during a decision pause cost zero gateway
// round trips.
//
// Negative caching is essential. The model-computation tick (msg 21
// tickType 13) silently drops for far-OTM and illiquid OOH legs; we
// still want to remember "we tried and got nothing" so we don't re-
// poll a dead stream on the next call.
//
// Negative entries use a much shorter TTL than positive entries. A
// cold-daemon prewarm commonly fails to receive model ticks within
// the 2.5 s budget — the option-tick pipeline takes a few seconds to
// settle on a fresh connector. Under a single 60 s TTL, that one
// transient miss locked retries out for a full minute, well past the
// point the gateway started delivering ticks. A short negative TTL
// lets the next prewarm re-subscribe and capture the live values
// promptly, while still protecting the gateway from rapid re-poll
// loops within a few seconds.
type GreeksCache struct {
	inner *ttlMap[string, Greeks]
}

// Greeks is one captured model tick, or the memory that none came.
type Greeks struct {
	Value      ibkrlib.Greeks
	Underlying float64 // model-computation underlying price, 0 if unavailable
	OK         bool    // false → negative cache: we tried and got nothing valid
}

const (
	// greeksTTL bounds positive entries — captured Greeks shift slowly
	// relative to spot (delta drifts on the order of minutes for liquid
	// names), and a stale cached value is far better than nil for the
	// portfolio aggregate. 60 s is short enough that an aggressive
	// `watch -n 60 canary positions` re-warms each cycle, long enough that
	// back-to-back invocations during a decision pause cost zero gateway
	// round trips.
	greeksTTL = 60 * time.Second

	// greeksNegativeTTL bounds ok=false entries. Held short so a single
	// cold-handshake miss doesn't lock out retries for a full minute —
	// see GreeksCache. Long enough to suppress a tight retry loop
	// from a misbehaving caller within the same RPC tick.
	greeksNegativeTTL = 10 * time.Second
	// greeksNegativeClosedTTL prevents 10s closed-market option resubscribe
	// churn all night and weekend when IBKR stops emitting model Greeks.
	greeksNegativeClosedTTL = 5 * time.Minute
)

// NewGreeksCache returns an empty cache.
func NewGreeksCache() *GreeksCache {
	return &GreeksCache{
		inner: newTTLMap[string, Greeks](func(e Greeks, now time.Time) time.Duration {
			if !e.OK {
				if ses, err := marketcal.New().SessionAt(marketcal.MarketUSOptions, now); err == nil && ses.State != marketcal.StateUnknown && !ses.IsOpen {
					return greeksNegativeClosedTTL
				}
				return greeksNegativeTTL
			}
			return greeksTTL
		}),
	}
}

// Get returns the entry for an option's market-data key while it is usable.
func (c *GreeksCache) Get(key string, now time.Time) (Greeks, bool) {
	return c.inner.get(key, now)
}

// Put records what a capture at now returned.
func (c *GreeksCache) Put(key string, e Greeks, now time.Time) {
	c.inner.put(key, e, now)
}
