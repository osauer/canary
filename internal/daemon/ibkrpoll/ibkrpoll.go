// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

// Package ibkrpoll reads the IBKR connector's market data for callers that need
// an answer within a budget, and says what the gateway means when it does not
// deliver. The first is the poll loop, the typed broker rejection that ends it
// early and the bounded fan-out over many contracts; the second the names of
// the gateway's data types, what refused an option line and which services its
// data-farm notices impair. The daemon and its subpackages share it; it holds
// no state and opens no subscription.
package ibkrpoll

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Cadence is the shared 75 ms cadence at which short-lived snapshot
// polls re-read the IBKR market-data / option cache. Previously inlined
// at seven call sites; now changing the cadence is a one-line edit.
const Cadence = 75 * time.Millisecond

// SubscriptionRejectedError is returned by MarketData (and helpers
// that thread the subscription's reject channel) when the IBKR gateway
// pushed a terminal subscription error (codes 200/320/321/322/354/10197)
// for the reqID being polled. Callers use errors.As to inspect the
// rejection code so they can distinguish "no such contract" from a
// budget timeout without waiting out the full deadline.
type SubscriptionRejectedError struct {
	Key       string
	Rejection ibkrlib.SubscriptionRejection
}

// Error formats the subscription key and broker rejection details.
func (e *SubscriptionRejectedError) Error() string {
	return fmt.Sprintf("subscription %q rejected by gateway: code=%d msg=%s", e.Key, e.Rejection.Code, e.Rejection.Message)
}

// IsSubscriptionRejected reports whether err is a SubscriptionRejectedError.
// Convenience for the common "gateway said no" branch in fan-out callers.
func IsSubscriptionRejected(err error) bool {
	var rej *SubscriptionRejectedError
	return errors.As(err, &rej)
}

// Until drives a polling loop on the standard cadence until fn signals
// done, the context is cancelled, or the deadline passes. Returns nil iff
// fn returned true; otherwise the cancellation reason (ctx.Err() or
// context.DeadlineExceeded).
//
// The IBKR Subscribe/Unsubscribe call is the caller's responsibility — this
// helper only owns the loop.
func Until(ctx context.Context, deadline time.Time, fn func() (done bool)) error {
	return UntilWithReject(ctx, deadline, nil, "", fn)
}

// UntilWithReject is Until that also selects on a subscription
// reject channel. When the gateway pushes a terminal error for the
// subscription, the poll exits with a [SubscriptionRejectedError]
// carrying the original code/message — typically within a few ms of the
// error frame arriving on the wire, instead of running out the deadline.
//
// Pass rejectCh = nil to fall back to plain Until semantics; a nil
// channel in a select blocks forever, so the rejection branch is dormant.
// key is only used to label the returned error so fan-out callers can
// log which leg was rejected.
func UntilWithReject(ctx context.Context, deadline time.Time, rejectCh <-chan ibkrlib.SubscriptionRejection, key string, fn func() (done bool)) error {
	if fn() {
		return nil
	}
	poll := time.NewTicker(Cadence)
	defer poll.Stop()
	for {
		if time.Now().After(deadline) {
			return context.DeadlineExceeded
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case rej := <-rejectCh:
			return &SubscriptionRejectedError{Key: key, Rejection: rej}
		case <-poll.C:
		}
		if fn() {
			return nil
		}
	}
}

// MarketData is the common case of Until: poll
// c.MarketDataSnapshot()[key] until predicate returns true. Predicate is invoked
// only when the cache has an entry for key.
//
// Automatically threads the subscription's reject channel
// ([ibkrlib.Connector.SubscriptionRejectCh]) so a terminal gateway error
// for this reqID aborts the poll within milliseconds with a
// [SubscriptionRejectedError]. Callers that need to distinguish "gateway
// rejected" from "budget timeout" can use [IsSubscriptionRejected].
func MarketData(ctx context.Context, c *ibkrlib.Connector, key string, deadline time.Time, predicate func(*ibkrlib.MarketData) bool) error {
	return UntilWithReject(ctx, deadline, c.SubscriptionRejectCh(key), key, func() bool {
		data, ok := c.MarketDataSnapshot()[key]
		if !ok {
			return false
		}
		return predicate(data)
	})
}

// RunBounded runs fn(jobs[i]) concurrently with at most workers in flight.
// The fn closure is responsible for ctx-cancellation observation if it does
// any blocking work; this helper only bounds parallelism.
func RunBounded[T any](jobs []T, workers int, fn func(T)) {
	if len(jobs) == 0 {
		return
	}
	if workers < 1 {
		workers = 1
	}
	if workers > len(jobs) {
		workers = len(jobs)
	}
	ch := make(chan T, len(jobs))
	for _, j := range jobs {
		ch <- j
	}
	close(ch)

	var wg sync.WaitGroup
	for range workers {
		wg.Go(func() {
			for j := range ch {
				fn(j)
			}
		})
	}
	wg.Wait()
}

// DataTypeName maps the gateway's numeric data-type notice
// (1=RealTime, 2=Frozen, 3=Delayed, 4=DelayedFrozen) to a stable
// lower-case string used on the wire and in the CLI badge. Empty for
// unknown so callers can omit the field via omitempty.
func DataTypeName(t int) string {
	switch t {
	case 1:
		return rpc.MarketDataLive
	case 2:
		return rpc.MarketDataFrozen
	case 3:
		return rpc.MarketDataDelayed
	case 4:
		return rpc.MarketDataDelayedFrozen
	default:
		return ""
	}
}
