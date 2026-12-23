// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"context"
	"encoding/json"

	"github.com/osauer/canary/v5/internal/dial"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
)

func marketReadTool() Tool {
	return Tool{Name: "canary_market_read", Title: "Canary Market Read", ReadOnlyHint: new(true), RPCMethods: []string{rpc.MethodMarketRead},
		Description: "Read today's US stock session against yesterday's: S&P 500 vs prior high/low with 5-minute bars, SPY volume vs prior sessions, VIX vs 25 and prior close, top leaders, Nasdaq-100 `relative` comparison, pre-market `indicated`/`indications` from ES/NQ futures, `tags` & `tag_events` (conditions held for two 5-minute closes; stale bars marked `bars_stale` draw no tags), and up to 12 `held` underlyings (symbols only, with session high/low/mid and `cut` low tracking). Unmeasured values are absent with a reason, never zero. Use `canary_market_tape` for completed-session history, `canary_regime` for the risk regime, or `canary_market_history` for one instrument's chart. Read-only and descriptive; no forecast or order effect.",
		JSONSchema:  schemaObject(nil, nil),
		Handler: func(ctx context.Context, conn *dial.Conn, args json.RawMessage) (json.RawMessage, error) {
			if err := rpc.ValidateMarketReadParams(args); err != nil {
				return nil, err
			}
			return relay(ctx, conn, api.MarketRead, rpc.NoParams{}, nil)
		}}
}
