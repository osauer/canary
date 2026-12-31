// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package ibkr

import (
	"context"
	"errors"
	"testing"
	"time"
)

// A Gateway that takes a request and never answers holds a caller for the
// request's whole budget. A caller whose context ends leaves at once instead:
// at the option-chain request, and at the contract lookup in front of it and
// of a subscription. The lookup itself goes on for whoever else waits on it.
func TestCancelledCallerLeavesASilentGateway(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		symbol string // SYNX is resolved, OMEGA needs a lookup first
		waits  int    // the inbound message whose handler shows the caller is waiting
		call   func(*Connector, context.Context, string) error
	}{
		{"option chain", "SYNX", msgSecurityDefinitionOptionalParameter, func(c *Connector, ctx context.Context, symbol string) error {
			_, err := c.FetchOptionExpiryStrikesClassedContext(ctx, symbol, time.Minute)
			return err
		}},
		{"contract lookup before the option chain", "OMEGA", msgContractData, func(c *Connector, ctx context.Context, symbol string) error {
			_, err := c.FetchOptionExpiryStrikesClassedContext(ctx, symbol, time.Minute)
			return err
		}},
		{"contract lookup before a subscription", "OMEGA", msgContractData, func(c *Connector, ctx context.Context, symbol string) error {
			return c.SubscribeMarketData(ctx, symbol, nil)
		}},
		{"contract lookup before a refresh", "OMEGA", msgContractData, func(c *Connector, ctx context.Context, symbol string) error {
			_, err := c.EnsureMarketDataSubscription(ctx, symbol, nil, 0)
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, conn, g := histTExpiryFixture(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- tc.call(c, ctx, tc.symbol) }()
			waitForHandlerReqID(t, conn, tc.waits)

			start := time.Now()
			cancel()
			if err := <-done; !errors.Is(err, context.Canceled) {
				t.Fatalf("cancelled call = %v, want context.Canceled", err)
			}
			if waited := time.Since(start); waited > time.Second {
				t.Fatalf("the cancelled call stayed another %s", waited)
			}
			if n := len(g.framesByID(reqMktData)); n != 0 {
				t.Fatalf("a cancelled call still opened %d market-data lines", n)
			}
		})
	}
}
