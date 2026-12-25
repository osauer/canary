// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"context"
	"sync"
	"time"
)

// Lane is the one request lane to IBKR's Flex service. IBKR applies the
// Flex Web Service limit above Canary's query identities, so separate workers
// must still share it.
type Lane struct {
	mu   sync.Mutex
	next time.Time
}

// Query asks for one inclusive date range of a saved query.
type Query struct {
	From, To           time.Time
	PollAttempts       int
	QueryID, TokenPath string
	// Broker replaces the pacing and the broker call in tests.
	Broker func(ctx context.Context, from, to time.Time, pollAttempts int, queryID, tokenPath string) ([]byte, error)
}

// Report fetches one complete report and hands it to use. It holds the lane
// until use returns, so active and candidate work cannot interleave on IBKR's
// shared pacing.
func (l *Lane) Report(ctx context.Context, q Query, use func(raw []byte) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var (
		raw []byte
		err error
	)
	if q.Broker != nil {
		raw, err = q.Broker(ctx, q.From, q.To, q.PollAttempts, q.QueryID, q.TokenPath)
	} else if err = l.paceLocked(ctx); err == nil {
		raw, err = fetchReport(ctx, q.From, q.To, q.PollAttempts, q.QueryID, q.TokenPath)
	}
	if err != nil {
		return err
	}
	return use(raw)
}

// paceLocked preserves the token's SendRequest budget across FX, ordinary
// reporting and candidate validation. Generation time counts toward the
// ten-second interval; shutdown cancels wait.
func (l *Lane) paceLocked(ctx context.Context) error {
	if wait := time.Until(l.next); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.next = time.Now().Add(10 * time.Second)
	return nil
}
