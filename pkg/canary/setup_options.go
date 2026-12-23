// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"context"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// SetupOptionsParams chooses a listing stage or an exact standard call tuple.
type SetupOptionsParams = canaryrpc.SetupOptionsParams

// SetupOptionsResult is bounded option discovery without execution authority.
type SetupOptionsResult = canaryrpc.SetupOptionsResult

// SetupOptionExpiry is one observed standard-class expiry.
type SetupOptionExpiry = canaryrpc.SetupOptionExpiry

// SetupOptionCall is one strike with optional indicative quote evidence.
type SetupOptionCall = canaryrpc.SetupOptionCall

// SetupOptionQuote is the one dated quote for the exact selected call; its
// bid and ask are present only when its status is quoted.
type SetupOptionQuote = canaryrpc.SetupOptionQuote

// DiscoverSetupOptions lists or resolves standard calls without preparing an order.
func (c *Client) DiscoverSetupOptions(ctx context.Context, in SetupOptionsParams) (*SetupOptionsResult, error) {
	var out SetupOptionsResult
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.SetupsOptions, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
