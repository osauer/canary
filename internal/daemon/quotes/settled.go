// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package quotes

import (
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// burstSettle is how long a quote read waits for the rest of a line's
// opening messages once it has seen the first price.
const burstSettle = 250 * time.Millisecond

// Burst decides when a quote read holds the broker's quote rather than
// the start of it. The broker sends bid, ask and last as separate messages,
// so a read that stops at the first price takes a lone bid as the price
// while the last trade is a moment behind it (an Add read once
// returned 109.99 "bid" with ask 110.01 and last 110 already on the wire).
//
// Nothing is settled while the gateway may still correct a live feed to frozen.
// A complete quote is then settled at once. Anything less waits burstSettle,
// counted from the newest price receipt at first sight: a line that went
// quiet long ago (a closed market may show one side) answers immediately,
// and a line that keeps ticking cannot extend the wait. After the wait the
// read returns what the broker sent, and the quote's price source names the
// field it used.
type Burst struct{ since time.Time }

// Settled reports whether the quote is complete or has waited long enough.
func (b *Burst) Settled(q *rpc.Quote, d *ibkrlib.MarketData, now time.Time, timeout time.Duration) bool {
	if q == nil || d == nil || q.Bid == nil && q.Ask == nil && q.Last == nil {
		return false
	}
	if d.FeedPending {
		return false
	}
	if isComplete(q) {
		return true
	}
	if b.since.IsZero() {
		b.since = d.LastPriceTickAt
	}
	// A short read keeps half its budget, as FallbackReady does.
	return now.Sub(b.since) >= min(burstSettle, timeout/2)
}

// isComplete reports whether the broker has sent every price this kind of
// instrument quotes: a currency pair has no last trade, an index no bid or
// ask.
func isComplete(q *rpc.Quote) bool {
	switch strings.ToUpper(strings.TrimSpace(q.Contract.SecType)) {
	case "CASH":
		return q.Bid != nil && q.Ask != nil
	case "IND":
		return q.Last != nil
	}
	return q.Bid != nil && q.Ask != nil && q.Last != nil
}

// FallbackReady reports whether a read that has only a mark or a previous close
// has waited long enough for a tick.
func FallbackReady(q *rpc.Quote, pollStarted time.Time, timeout time.Duration) bool {
	if q == nil || (q.Mark == nil && q.PrevClose == nil) {
		return false
	}
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	grace := 750 * time.Millisecond
	if timeout < grace {
		grace = timeout / 2
	}
	if grace <= 0 {
		return true
	}
	return time.Since(pollStarted) >= grace
}
