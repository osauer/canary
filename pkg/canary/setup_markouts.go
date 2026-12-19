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

// SetupMarkoutsParams filters the entry-markout read by order, fill date or symbol.
type SetupMarkoutsParams = canaryrpc.SetupMarkoutsParams

// SetupMarkoutsResult is the entry-markout ledger and its capture clock.
type SetupMarkoutsResult = canaryrpc.SetupMarkoutsResult

// SetupMarkoutTarget is one pending, captured or missing markout target.
type SetupMarkoutTarget = canaryrpc.SetupMarkoutTarget

// SetupMarkouts reads daemon-captured entry markouts. They are an entry
// diagnostic, not realized profit; the read schedules or captures nothing.
func (c *Client) SetupMarkouts(ctx context.Context, in SetupMarkoutsParams) (*SetupMarkoutsResult, error) {
	budget, _ := rpc.LookupMethodTiming(rpc.MethodSetupsMarkouts)
	ctx, cancel := context.WithTimeout(ctx, budget.ClientTimeout(5*time.Second))
	defer cancel()
	conn, err := c.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var out SetupMarkoutsResult
	err = rpc.Call(ctx, conn, api.SetupsMarkouts, in, &out)
	return &out, daemonError(err)
}
