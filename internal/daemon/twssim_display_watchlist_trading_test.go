// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/dial"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/pkg/ibkr/twssim"
)

// A saved watchlist edit reaches a running display stream: the added name is
// priced from its own live line, and a removed name leaves the frames.
func TestSimulatedTWSDisplayStreamFollowsTheWatchlist(t *testing.T) {
	d := startSimDesk(t, twssim.Options{}, true)
	conn, err := dial.Connect(d.srv.socketPath)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	frames := make(chan rpc.DisplaySnapshot, 1)
	go func() {
		_ = conn.Stream(ctx, rpc.MethodDisplaySubscribe, nil, func(raw json.RawMessage) error {
			var frame rpc.DisplaySnapshot
			if err := json.Unmarshal(raw, &frame); err != nil {
				return err
			}
			select {
			case <-frames:
			default:
			}
			frames <- frame
			return nil
		})
	}()
	await := func(what string, ok func(rpc.DisplaySnapshot) bool) {
		t.Helper()
		deadline := time.After(12 * time.Second)
		for {
			select {
			case frame := <-frames:
				if ok(frame) {
					return
				}
			case <-deadline:
				t.Fatalf("no display frame with %s", what)
			}
		}
	}
	watched := func(frame rpc.DisplaySnapshot) int {
		return slices.IndexFunc(frame.Quotes, func(q rpc.DisplayQuote) bool { return q.Kind == "watched" && q.Key == "SYNB" })
	}
	save := func(revision int64, symbols ...rpc.WatchlistContract) {
		t.Helper()
		if _, rerr := dispatchJSON[rpc.Watchlist](t, d.srv, rpc.MethodWatchlistReplace, map[string]any{
			"symbols": append([]rpc.WatchlistContract{}, symbols...), "expected_revision": revision, "request_id": fmt.Sprintf("display-watch-%d", revision),
		}); rerr != nil {
			t.Fatalf("watchlist.replace: %+v", rerr)
		}
	}
	await("the book", func(f rpc.DisplaySnapshot) bool { return len(f.Quotes) > 0 && watched(f) < 0 })
	save(0, rpc.WatchlistContract{Symbol: "SYNB", SecType: "STK", Currency: "USD", Exchange: "SMART"})
	await("a priced watched name", func(f rpc.DisplaySnapshot) bool {
		i := watched(f)
		return i >= 0 && f.Quotes[i].Price != nil
	})
	save(1)
	await("the removed name gone", func(f rpc.DisplaySnapshot) bool { return watched(f) < 0 })
}
