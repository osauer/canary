// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisioncloses

import (
	"context"
	"testing"
	"time"

	edgecore "github.com/osauer/canary/v5/internal/edge"
)

// An option whose read a stop broke off has not failed: a failure would hold
// it back for an hour after the restart, on its last evening for good.
func TestAStopLeavesTheOptionItInterruptedDue(t *testing.T) {
	now := time.Date(2026, 10, 16, 20, 30, 0, 0, time.UTC)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	cache := NewEdgeCloses()
	var asked int
	_, _, err := RefreshContracts(ctx, cache, []Contract{{ConID: 1, Option: true}, {ConID: 2, Option: true}, {ConID: 3, Option: true}}, now, false,
		func(ctx context.Context, spec Contract, _ int) ([]edgecore.DailyBar, error) {
			asked++
			if spec.ConID == 2 {
				stop()
				return nil, ctx.Err()
			}
			return []edgecore.DailyBar{{ConID: spec.ConID, Day: now.Truncate(24 * time.Hour), Close: 2.4}}, nil
		},
		func(context.Context, EdgeCloses) error { return nil })
	if err == nil || asked != 2 || len(cache.Contracts) != 1 || len(cache.Contracts["1"].Bars) != 1 {
		t.Fatalf("after a stop in the second of three reads: %d asked, stored %+v, %v; want the first series only", asked, cache.Contracts, err)
	}
}
