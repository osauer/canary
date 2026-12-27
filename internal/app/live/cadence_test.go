// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package live

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// cadenceClient counts the account reads (one per refresh) and the stress
// reads (what alerts need each minute). Its quote streams stay silent.
type cadenceClient struct {
	refreshClient
	accounts, stresses atomic.Int32
}

func (c *cadenceClient) Account(context.Context) (*rpc.AccountResult, error) {
	c.accounts.Add(1)
	return &rpc.AccountResult{}, nil
}

func (c *cadenceClient) StressWithRegime(context.Context) (*rpc.StressResult, *rpc.RegimeMonitorResult, error) {
	c.stresses.Add(1)
	return &rpc.StressResult{}, &rpc.RegimeMonitorResult{}, nil
}

func (c *cadenceClient) StreamQuote(ctx context.Context, _ rpc.ContractParams, _ func(rpc.Frame) error) error {
	<-ctx.Done()
	return ctx.Err()
}

// With nobody watching, the app reads the daemon once a minute, which is what
// alerts need. A viewer gets a refresh at once and then the poll cadence, and
// the minute reads never slip.
func TestRefreshFollowsWhetherAnyoneIsWatching(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := &cadenceClient{refreshClient: refreshClient{answer: "value"}}
		s := New(client, 5*time.Second, time.Minute)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.Start(ctx) }()
		reads := func(d time.Duration) (accounts, stresses int32) {
			a, b := client.accounts.Load(), client.stresses.Load()
			time.Sleep(d)
			synctest.Wait()
			return client.accounts.Load() - a, client.stresses.Load() - b
		}
		if a, b := reads(time.Second); a != 1 || b != 1 {
			t.Fatalf("at start: %d refreshes, %d stress reads, want one of each", a, b)
		}
		if a, b := reads(10 * time.Minute); a != 10 || b != 10 {
			t.Fatalf("unwatched for 10 minutes: %d refreshes, %d stress reads, want 10 of each", a, b)
		}
		time.Sleep(20 * time.Second)

		_, release := s.Subscribe()
		if a, _ := reads(time.Millisecond); a != 1 {
			t.Fatalf("a new viewer started %d refreshes, want one at once", a)
		}
		if a, b := reads(time.Minute); a != 12 || b != 1 {
			t.Fatalf("watched for a minute: %d refreshes, %d stress reads, want 12 and 1", a, b)
		}
		release()
		reads(5 * time.Second)
		if a, b := reads(10 * time.Minute); a != 10 || b != 10 {
			t.Fatalf("after the viewer left: %d refreshes, %d stress reads in 10 minutes, want 10 of each", a, b)
		}
		time.Sleep(20 * time.Second)

		// A page without the event stream asks for the snapshot again and again.
		s.Viewed()
		if a, _ := reads(20 * time.Second); a < 4 {
			t.Fatalf("a page that reads the snapshot got %d refreshes in 20 seconds, want the poll cadence", a)
		}
		cancel()
		<-done
	})
}
