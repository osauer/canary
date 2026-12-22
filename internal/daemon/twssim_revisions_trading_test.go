// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"encoding/json"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/dial"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/pkg/ibkr/twssim"
)

// Quotes and account figures move many times a second. The revision stream
// compares the book at a bounded rate meanwhile and still reports a change
// afterwards.
func TestSimulatedTWSRevisionStreamIsNotDrivenByPriceTicks(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	var checks atomic.Int64
	d.srv.testSeams.revisionBookCheckForTest = func() { checks.Add(1) }

	conn, err := dial.Connect(d.srv.socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	frames := make(chan rpc.SurfaceRevisionFrame, 64)
	go func() {
		_ = conn.Stream(ctx, rpc.MethodRevisionsSubscribe, nil, func(raw json.RawMessage) error {
			var frame rpc.SurfaceRevisionFrame
			if err := json.Unmarshal(raw, &frame); err != nil {
				return err
			}
			frames <- frame
			return nil
		})
	}()
	select {
	case <-frames:
	case <-time.After(5 * time.Second):
		t.Fatal("no baseline frame")
	}

	start, before := time.Now(), checks.Load()
	for time.Since(start) < 2*time.Second {
		d.sim.PushAccount()
		time.Sleep(2 * time.Millisecond)
	}
	ran := checks.Load() - before
	t.Logf("%d book comparisons in %s of steady account updates", ran, time.Since(start).Round(time.Millisecond))
	if ran > 20 {
		t.Fatalf("%d book comparisons in 2 s: price ticks drive the comparison", ran)
	}

	for len(frames) > 0 {
		<-frames
	}
	d.srv.noteSurfaceRevision("watchlist")
	select {
	case frame := <-frames:
		if !slices.Contains(frame.Changed, "watchlist") {
			t.Fatalf("frame after a change = %+v", frame)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("a change was not reported after the updates")
	}
}
