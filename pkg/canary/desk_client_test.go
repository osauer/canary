// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/osauer/canary/v4/pkg/canary"
	"github.com/osauer/canary/v4/pkg/canarytest"
)

func TestDeskClientMethodsAndRevisionsRoundTrip(t *testing.T) {
	srv := canarytest.Serve(t)
	now := time.Now().UTC().Truncate(time.Second)
	srv.Handle("watchlist.replace", func(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
		var in canary.WatchlistReplaceRequest
		if err := json.Unmarshal(raw, &in); err != nil || in.RequestID != "req-1" || len(in.Symbols) != 1 {
			t.Fatalf("unexpected watchlist.replace params: %s (%v)", raw, err)
		}
		return json.Marshal(canary.Watchlist{Version: 1, Revision: 2, Symbols: in.Symbols, AsOf: now})
	})
	srv.Handle("market.read", func(context.Context, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"version":1,"status":"ok"}`), nil
	})
	srv.Handle("market.tape", func(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
		var in canary.MarketTapeParams
		if json.Unmarshal(raw, &in) != nil || in.Sessions != 10 {
			t.Fatalf("unexpected market.tape params: %s", raw)
		}
		return json.RawMessage(`{"sessions":10}`), nil
	})
	srv.Handle("add.search", func(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
		var in canary.AddSearchParams
		if json.Unmarshal(raw, &in) != nil || in.Pattern != "SYN" {
			t.Fatalf("unexpected add.search params: %s", raw)
		}
		return json.RawMessage(`{"listings":[]}`), nil
	})
	srv.Handle("holding_locks.list", func(_ context.Context, raw json.RawMessage) (json.RawMessage, error) {
		var in canary.HoldingLocksListRequest
		if json.Unmarshal(raw, &in) != nil || !in.AutomaticOnly {
			t.Fatalf("unexpected holding_locks.list params: %s", raw)
		}
		return json.RawMessage(`{"version":1,"revision":3,"locks":[]}`), nil
	})

	client := canary.New(canary.Options{SocketPath: srv.SocketPath()})
	wl, err := client.ReplaceWatchlist(t.Context(), canary.WatchlistReplaceRequest{
		Symbols:          []canary.WatchlistContract{{Symbol: "SYN", SecType: "STK", Currency: "USD", Exchange: "SMART"}},
		ExpectedRevision: 1,
		RequestID:        "req-1",
	})
	if err != nil || wl.Revision != 2 {
		t.Fatalf("ReplaceWatchlist = %+v, %v", wl, err)
	}
	if raw, err := client.MarketRead(t.Context()); err != nil || string(raw) != `{"version":1,"status":"ok"}` {
		t.Fatalf("MarketRead = %s, %v", raw, err)
	}
	if raw, err := client.MarketTape(t.Context(), canary.MarketTapeParams{Sessions: 10}); err != nil || string(raw) != `{"sessions":10}` {
		t.Fatalf("MarketTape = %s, %v", raw, err)
	}
	if raw, err := client.AddSearch(t.Context(), canary.AddSearchParams{Pattern: "SYN"}); err != nil || string(raw) != `{"listings":[]}` {
		t.Fatalf("AddSearch = %s, %v", raw, err)
	}
	if raw, err := client.HoldingLocks(t.Context(), canary.HoldingLocksListRequest{AutomaticOnly: true}); err != nil || string(raw) != `{"version":1,"revision":3,"locks":[]}` {
		t.Fatalf("HoldingLocks = %s, %v", raw, err)
	}
	if err := client.SubscribeRevisions(t.Context(), nil); err == nil {
		t.Fatal("nil callback must fail")
	}
}
