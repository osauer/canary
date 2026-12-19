// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"context"
	"time"

	"github.com/osauer/canary/v4/internal/rpc"
	"github.com/osauer/canary/v4/internal/rpc/api"
	"github.com/osauer/canary/v4/pkg/canaryrpc"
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
	budget, _ := rpc.LookupMethodTiming(rpc.MethodSetupsOptions)
	ctx, cancel := context.WithTimeout(ctx, budget.ClientTimeout(5*time.Second))
	defer cancel()
	conn, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var out SetupOptionsResult
	err = rpc.Call(ctx, conn, api.SetupsOptions, in, &out)
	return &out, daemonError(err)
}
