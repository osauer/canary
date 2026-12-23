// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package cli

import (
	"context"
	"encoding/json"
	"flag"
	"strings"

	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
)

func runMarket(ctx context.Context, env *Env, args []string) int {
	if idx := firstPositionalIndex("market", args); idx >= 0 && args[idx] == "tape" {
		return runMarketTape(ctx, env, append(append([]string{}, args[:idx]...), args[idx+1:]...))
	}
	if idx := firstPositionalIndex("market", args); idx >= 0 && args[idx] == "read" {
		return runMarketRead(ctx, env, append(append([]string{}, args[:idx]...), args[idx+1:]...))
	}
	fs := flagSet(env, "market")
	jsonOut := fs.Bool("json", false, "emit machine-readable JSON")
	watch := fs.Bool("watch", false, "stream complete display snapshots as NDJSON")
	symbol := fs.String("symbol", "", "underlying symbol for history; with --type BILL or BOND, an ISIN or CUSIP")
	r := fs.String("range", "1D", "history range: 1D, 5D, 1M, 6M, YTD, 1Y, 5Y")
	exchange := fs.String("exchange", "SMART", "exact quote exchange")
	sec := fs.String("type", "STK", "security type: STK, IND, CASH; BILL or BOND resolves and quotes one bill or bond (read-only)")
	currency := fs.String("currency", "USD", "quote currency; with --type BILL or BOND, defaults to the identifier's own")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	if secType := strings.ToUpper(strings.TrimSpace(*sec)); secType == "BILL" || secType == "BOND" {
		if *watch || *symbol == "" {
			return fail(env, "market: --type %s needs --symbol <ISIN|CUSIP> and cannot --watch", secType)
		}
		explicit := ""
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "currency" {
				explicit = *currency
			}
		})
		return runMarketBond(ctx, env, *symbol, secType, explicit, *jsonOut)
	}
	if *watch {
		if *symbol != "" {
			return fail(env, "market: --watch cannot select history")
		}
		enc := json.NewEncoder(env.Stdout)
		if err := env.Conn.Stream(ctx, rpc.MethodDisplaySubscribe, nil, func(raw json.RawMessage) error { return enc.Encode(raw) }); err != nil && ctx.Err() == nil {
			return fail(env, "market stream: %v", err)
		}
		return 0
	}
	if *symbol != "" {
		var result rpc.MarketHistoryResult
		if err := rpc.Call(ctx, env.Conn, api.MarketHistory, rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: *symbol, SecType: *sec, Exchange: *exchange, Currency: *currency}, Range: *r}, &result); err != nil {
			return fail(env, "market history: %v", err)
		}
		return printJSON(env, result)
	}
	var result rpc.MarketSnapshotResult
	if err := rpc.Call(ctx, env.Conn, api.MarketSnapshot, rpc.NoParams{}, &result); err != nil {
		return fail(env, "market: %v", err)
	}
	return printJSON(env, result)
}

func runPortfolio(ctx context.Context, env *Env, args []string) int {
	fs := flagSet(env, "portfolio")
	jsonOut := fs.Bool("json", false, "emit JSON")
	if err := fs.Parse(args); err != nil {
		return parseExit(err)
	}
	var res rpc.PortfolioSnapshotResult
	if fs.NArg() == 1 && fs.Arg(0) == "plan" {
		return runPortfolioPlan(ctx, env, *jsonOut)
	}
	if fs.NArg() != 0 {
		return fail(env, "usage: canary portfolio [plan] [--json]")
	}
	if err := rpc.Call(ctx, env.Conn, api.PortfolioSnapshot, rpc.NoParams{}, &res); err != nil {
		return fail(env, "portfolio: %v", err)
	}
	return printJSON(env, res)
}
