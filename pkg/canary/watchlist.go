// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"context"

	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	"github.com/osauer/canary/v4/pkg/canaryrpc"
)

// Watchlist is Canary's accepted owner list and current receipt clock.
type Watchlist = canaryrpc.Watchlist

// WatchlistContract is a stock underlying; zero ConID is explicitly unresolved.
type WatchlistContract = canaryrpc.WatchlistContract

// WatchlistReplaceRequest replaces the ordered list under an immutable revision fence.
type WatchlistReplaceRequest = canaryrpc.WatchlistReplaceRequest

// CodeWatchlistConflict identifies an explicit stale-revision or changed-terms rejection.
const CodeWatchlistConflict = "watchlist_conflict"

// Watchlist reads durable owner preferences independently of broker connectivity.
// Model tools remain read-only and never call ReplaceWatchlist.
func (c *Client) Watchlist(ctx context.Context) (*Watchlist, error) {
	conn, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var out Watchlist
	err = rpc.Call(ctx, conn, api.WatchlistList, rpc.NoParams{}, &out)
	return &out, daemonError(err)
}

// ReplaceWatchlist updates the owner's watchlist under an expected-revision
// fence and idempotent request ID. It touches no broker order path.
func (c *Client) ReplaceWatchlist(ctx context.Context, in WatchlistReplaceRequest) (*Watchlist, error) {
	conn, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var out Watchlist
	err = rpc.Call(ctx, conn, api.WatchlistReplace, in, &out)
	return &out, daemonError(err)
}
