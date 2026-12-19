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

	"github.com/osauer/canary/v4/internal/dial"
	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
)

func addSearchTool() Tool {
	return Tool{Name: "canary_add_search", Title: "Canary Listing Search", ReadOnlyHint: new(true), RPCMethods: []string{rpc.MethodAddSearch},
		Description: "Find the exact stock or ETF listing for a company name or an uncertain ticker, as the broker lists it: symbol, con_id, name, currency, primary_exchange, exchange (where Canary asks about it) and market (its calendar). Use it before canary_staging_order, canary_add, canary_technical, canary_market_history, canary_chains_expiries or canary_chains_live whenever the user names a company rather than a ticker, or the ticker could be listed in more than one place; pass the returned symbol, and con_id or currency where the next tool takes them. At most 12 listings, exact symbol matches first; `truncated` says more matched, so search more precisely. Stocks and ETFs only: not for option contracts (use the chain tools) and not for what is already held (canary_positions). The broker answers one search at a time: a busy or timeout answer means try again in a moment. IBKR only. Reads only; it places nothing and adds nothing to a watchlist.",
		JSONSchema:  schemaObject(map[string]json.RawMessage{"query": json.RawMessage(`{"type":"string","minLength":1,"maxLength":32,"description":"A ticker or company name, 1 to 32 letters, digits, dots, spaces or hyphens, for example \"SYNA\" or \"synthetic a\"; case-insensitive."}`)}, []string{"query"}),
		Handler: func(ctx context.Context, conn *dial.Conn, args json.RawMessage) (json.RawMessage, error) {
			var a struct {
				Query string `json:"query"`
			}
			d := json.NewDecoder(bytes.NewReader(args))
			d.DisallowUnknownFields()
			if err := d.Decode(&a); err != nil {
				return nil, err
			}
			if d.Decode(new(any)) != io.EOF {
				return nil, fmt.Errorf("one search argument object is required")
			}
			if strings.TrimSpace(a.Query) == "" {
				return nil, fmt.Errorf("query is required: a ticker or company name")
			}
			return relay(ctx, conn, api.AddSearch, rpc.AddSearchParams{Pattern: a.Query}, nil)
		}}
}
