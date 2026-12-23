// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"context"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// SetupMarkoutsParams filters the entry-markout read by order, fill date or symbol.
type SetupMarkoutsParams = canaryrpc.SetupMarkoutsParams

// SetupMarkoutsResult is the entry-markout ledger and its capture clock.
type SetupMarkoutsResult = canaryrpc.SetupMarkoutsResult

// SetupMarkoutTarget is one pending, captured or missing markout target.
type SetupMarkoutTarget = canaryrpc.SetupMarkoutTarget

// SetupMarkouts reads daemon-captured entry markouts. They are an entry
// diagnostic, not realized profit; the read schedules or captures nothing.
func (c *Client) SetupMarkouts(ctx context.Context, in SetupMarkoutsParams) (*SetupMarkoutsResult, error) {
	var out SetupMarkoutsResult
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.SetupsMarkouts, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
