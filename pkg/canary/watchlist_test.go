// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/osauer/canary/v5/pkg/canary"
	"github.com/osauer/canary/v5/pkg/canarytest"
)

func TestWatchlistClientReadsCanonicalEmptyWithoutModelMutation(t *testing.T) {
	s := canarytest.Serve(t)
	s.Handle("watchlist.list", func(_ context.Context, _ json.RawMessage) (json.RawMessage, error) {
		return json.Marshal(canary.Watchlist{Version: 1, Revision: 1, Symbols: []canary.WatchlistContract{}})
	})
	c := canary.New(canary.Options{SocketPath: s.SocketPath()})
	out, err := c.Watchlist(t.Context())
	if err != nil || out.Revision != 1 || out.Symbols == nil || len(out.Symbols) != 0 {
		t.Fatal(out, err)
	}
	for _, tool := range canary.Tools() {
		for _, method := range tool.Methods {
			if method == "watchlist.replace" || method == "watchlist.add" || method == "watchlist.remove" {
				t.Fatal("model mutation exposed")
			}
		}
	}

	s.Handle("watchlist.list", func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return nil, canarytest.Fail("daemon_unavailable", "down")
	})
	if got, err := c.Watchlist(t.Context()); err == nil || got != nil {
		t.Fatalf("Watchlist error returned (%+v, %v), want (nil, err)", got, err)
	}
	s.Handle("watchlist.replace", func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return nil, canarytest.Fail(canary.CodeWatchlistConflict, "stale")
	})
	if got, err := c.ReplaceWatchlist(t.Context(), canary.WatchlistReplaceRequest{ExpectedRevision: 1, RequestID: "req-1"}); err == nil || got != nil {
		t.Fatalf("ReplaceWatchlist error returned (%+v, %v), want (nil, err)", got, err)
	}
}
