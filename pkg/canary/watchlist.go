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

// CodeWatchlistConflict identifies an explicit stale-revision or changed-terms rejection.
const CodeWatchlistConflict = rpc.CodeWatchlistConflict

// Watchlist reads durable owner preferences independently of broker connectivity.
// Mutations are intentionally absent from the public client and model tools.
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
