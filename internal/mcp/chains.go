// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/osauer/canary/v3/internal/dial"
	"github.com/osauer/canary/v3/internal/rpc"
	"github.com/osauer/canary/v3/internal/rpc/api"
)

// PartialCLI says, for a CLI command whose MCP tools serve only part of
// what it covers, which part each surface serves. The CLI reference prints it
// in place of "Also available as an MCP tool".
var PartialCLI = map[string]string{
	"chains": "The recorded daily chain panel (`canary chains recorded`: run coverage and a CSV export for research) is CLI only. Live option chains are MCP only: `canary_chains_expiries` lists expiries with at-the-money IV and the implied move, and `canary_chains_live` reads one expiry's strikes with quotes, IV, Greeks and open interest",
}

// chainsLiveDefaultWidth is the strikes either side of the centre a live
// chain read shows when the model names none: eleven strikes, 22 legs.
const chainsLiveDefaultWidth = 5

// chainsLiveMaxWidth mirrors the daemon's cap (internal/daemon chainMaxWidth):
// every leg holds a market-data line while it is read.
const chainsLiveMaxWidth = 15

func chainsExpiriesTool() Tool {
	return Tool{Name: "canary_chains_expiries", Title: "Canary Option Expiries", ReadOnlyHint: new(true), RPCMethods: []string{rpc.MethodChainExpiries},
		Description: "List the listed option expiries of one underlying, live from the broker, each with its date (YYYY-MM-DD) and days to expiry; with IV on (the default) the nearest 12 expiries in range also carry the at-the-money implied volatility (`iv`, a fraction) and the one-sigma implied move by expiry (`implied_move` in price, `implied_move_pct` as a fraction of `spot`). Use it to choose an expiry before canary_chains_live, or to read the term structure of implied volatility. Expiries past the 12th are listed with iv_status `not_requested` unless all_expiries is true, which reads IV for every expiry in range and takes longer. Each IV read opens a short-lived market-data line for the at-the-money call; outside regular US option hours IV is the broker's last model value, and require_live_iv refuses it instead. A missing IV is unobserved (iv_status says why), never zero; `warning_details` name stale spots, repeated IVs and lines that were busy. Not for held option legs (canary_positions, canary_strategies), the recorded daily chain panel (the `canary chains recorded` CLI), or regime skew (canary_brief). IBKR only; on OpenD the result reports `not_applicable`. Reads only.",
		JSONSchema: schemaObject(map[string]json.RawMessage{
			"symbol":          schemaString("Underlying symbol, for example SPY, SPX or a stock ticker; case-insensitive. Use canary_add_search first when unsure of the ticker."),
			"with_iv":         json.RawMessage(`{"type":"boolean","description":"Read at-the-money IV and the implied move for the nearest 12 expiries in range. Default true; false lists dates only and opens no market-data lines."}`),
			"all_expiries":    json.RawMessage(`{"type":"boolean","description":"Read IV for every expiry in range instead of the nearest 12. Default false; slower on long chains."}`),
			"require_live_iv": json.RawMessage(`{"type":"boolean","description":"Return no IV outside regular US option hours rather than the broker's last model value. Default false."}`),
			"min_dte":         json.RawMessage(`{"type":"integer","minimum":0,"description":"Only expiries at least this many calendar days away. Default: no lower bound."}`),
			"max_dte":         json.RawMessage(`{"type":"integer","minimum":0,"description":"Only expiries at most this many calendar days away. Default: no upper bound."}`),
			"target_dte":      json.RawMessage(`{"type":"integer","minimum":0,"description":"Return only the one expiry nearest this many calendar days away (within min_dte and max_dte). Default: every expiry in range."}`),
		}, []string{"symbol"}),
		Handler: func(ctx context.Context, conn *dial.Conn, args json.RawMessage) (json.RawMessage, error) {
			var a struct {
				Symbol        string `json:"symbol"`
				WithIV        *bool  `json:"with_iv"`
				AllExpiries   bool   `json:"all_expiries"`
				RequireLiveIV bool   `json:"require_live_iv"`
				MinDTE        int    `json:"min_dte"`
				MaxDTE        int    `json:"max_dte"`
				TargetDTE     int    `json:"target_dte"`
			}
			if err := decodeStrict(args, &a, "chain expiries"); err != nil {
				return nil, err
			}
			p := rpc.ChainExpiriesParams{Symbol: strings.ToUpper(strings.TrimSpace(a.Symbol)), WithIV: a.WithIV == nil || *a.WithIV, AllExpiries: a.AllExpiries, RequireLiveIV: a.RequireLiveIV, MinDTE: a.MinDTE, MaxDTE: a.MaxDTE, TargetDTE: a.TargetDTE}
			if p.Symbol == "" {
				return nil, fmt.Errorf("symbol is required")
			}
			return relay(ctx, conn, api.ChainExpiries, p, nil)
		}}
}

func chainsLiveTool() Tool {
	return Tool{Name: "canary_chains_live", Title: "Canary Live Option Chain", ReadOnlyHint: new(true), RPCMethods: []string{rpc.MethodChainFetch},
		Description: "Read one expiry of an underlying's option chain live from the broker: for each strike in a window, the call and put bid, ask, last, implied volatility (fraction), delta, gamma, theta and vega (per share, from the broker's model), open interest, today's volume and the contract id, plus the spot, a tradability census (`tradable_summary`) and liquidity facts (`liquidity_summary`, spreads near the money). Use it to choose a strike and read premium, spread, IV, Greeks and open interest before asking Canary to stage an option order; choose the expiry first with canary_chains_expiries. The window is `width` listed strikes either side of the strike nearest the spot, or nearest `center_strike` when given (for example 5 to 15 percent out of the money for premium selling or wing buying); `is_atm` always marks the strike nearest the spot. To stage a leg, pass canary_staging_order the answer's `symbol` (the underlying), `expiry` (YYYY-MM-DD as returned), the row's `strike`, `right` C for the call_* fields or P for the put_* fields, and the answer's `trading_class` (SPX and SPXW share expiry dates and differ in settlement). Each call opens one short-lived market-data line per leg, held at most about three seconds; width is capped at 15 and a read may be refused while the lines kept free for quotes and order entry are in use (a timeout: try again in a moment). Outside regular US option hours `data_type` is `closed` and prices are closing values, not executable quotes. A missing value is null: unobserved, never zero; per-leg statuses and `warning_details` say why. Not for held option legs and their Greeks (canary_positions, canary_strategies), the recorded daily chain panel (the `canary chains recorded` CLI), or regime skew (canary_brief). IBKR only; on OpenD the result reports `not_applicable`. Reads only; it places nothing.",
		JSONSchema: schemaObject(map[string]json.RawMessage{
			"symbol":        schemaString("Underlying symbol, for example SPY, SPX or a stock ticker; case-insensitive."),
			"expiry":        schemaString("Expiry date as YYYY-MM-DD (YYYYMMDD also accepted); one of the dates canary_chains_expiries lists."),
			"width":         json.RawMessage(fmt.Sprintf(`{"type":"integer","minimum":0,"maximum":%d,"description":"Listed strikes either side of the centre strike. Default %d (eleven strikes); 0 reads the centre strike alone."}`, chainsLiveMaxWidth, chainsLiveDefaultWidth)),
			"side":          schemaEnum([]string{"calls", "puts", "both"}, "Which legs to read. Default both; one side halves the market-data lines the read uses."),
			"center_strike": json.RawMessage(`{"type":"number","exclusiveMinimum":0,"description":"Centre the window on the listed strike nearest this price instead of the spot, for example 0.9 times the spot for puts 10 percent out of the money. Default: the spot."}`),
			"trading_class": schemaString("Optional trading class when an expiry date lists more than one, for example SPX (monthly, AM-settled) or SPXW (weekly, PM-settled); omit and Canary picks one and says so in warning_details."),
		}, []string{"symbol", "expiry"}),
		Handler: func(ctx context.Context, conn *dial.Conn, args json.RawMessage) (json.RawMessage, error) {
			var a struct {
				Symbol       string   `json:"symbol"`
				Expiry       string   `json:"expiry"`
				Width        *int     `json:"width"`
				Side         string   `json:"side"`
				CenterStrike *float64 `json:"center_strike"`
				TradingClass string   `json:"trading_class"`
			}
			if err := decodeStrict(args, &a, "live chain"); err != nil {
				return nil, err
			}
			p := rpc.ChainFetchParams{Symbol: strings.ToUpper(strings.TrimSpace(a.Symbol)), Width: chainsLiveDefaultWidth, Side: strings.ToLower(strings.TrimSpace(a.Side)), TradingClass: strings.ToUpper(strings.TrimSpace(a.TradingClass))}
			if p.Symbol == "" {
				return nil, fmt.Errorf("symbol is required")
			}
			expiry, err := chainExpiryArg(a.Expiry)
			if err != nil {
				return nil, err
			}
			p.Expiry = expiry
			if a.Width != nil {
				if *a.Width < 0 || *a.Width > chainsLiveMaxWidth {
					return nil, fmt.Errorf("width must be 0 to %d strikes each side of the centre", chainsLiveMaxWidth)
				}
				p.Width = *a.Width
			}
			if p.Side == "" {
				p.Side = "both"
			}
			if a.CenterStrike != nil {
				if *a.CenterStrike <= 0 {
					return nil, fmt.Errorf("center_strike must be a positive strike price; omit it to centre on the spot")
				}
				p.CenterStrike = *a.CenterStrike
			}
			return relay(ctx, conn, api.ChainFetch, p, nil)
		}}
}

// chainExpiryArg accepts YYYY-MM-DD or YYYYMMDD and returns YYYY-MM-DD, the
// form the answer carries and an option order takes back.
func chainExpiryArg(s string) (string, error) {
	s = strings.TrimSpace(s)
	for _, layout := range []string{"2006-01-02", "20060102"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.Format("2006-01-02"), nil
		}
	}
	return "", fmt.Errorf("expiry must be a date as YYYY-MM-DD or YYYYMMDD, got %q", s)
}

// decodeStrict decodes one argument object and refuses unknown fields, so a
// misspelt parameter is an error rather than a silent default.
func decodeStrict(args json.RawMessage, dst any, what string) error {
	if len(bytes.TrimSpace(args)) == 0 || string(bytes.TrimSpace(args)) == "null" {
		args = json.RawMessage(`{}`)
	}
	d := json.NewDecoder(bytes.NewReader(args))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		return fmt.Errorf("invalid %s arguments: %w", what, err)
	}
	if d.Decode(new(any)) != io.EOF {
		return fmt.Errorf("one %s argument object is required", what)
	}
	return nil
}
