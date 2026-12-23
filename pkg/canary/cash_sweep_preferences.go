// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"context"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// CashSweepPreferences is the daemon's runtime ordering preference and receipt.
type CashSweepPreferences = canaryrpc.CashSweepPreferences

// SetCashSweepPriorityRequest names one immutable ordering-preference edit.
type SetCashSweepPriorityRequest = canaryrpc.SetCashSweepPriorityRequest

// CodeSettingsConflict reports a stale expected settings revision.
const CodeSettingsConflict = "settings_conflict"

// CashSweepPreferences reads runtime ordering preferences independently of
// proposal/risk readiness. This method is outside the MCP catalogue.
func (c *Client) CashSweepPreferences(ctx context.Context) (*CashSweepPreferences, error) {
	var out CashSweepPreferences
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.CashSweepPreferencesGet, rpc.NoParams{}, &out); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetCashSweepPriority is restricted to an ordering preference. It claims no
// human-terminal origin, and cannot change a protection policy or broker gate.
func (c *Client) SetCashSweepPriority(ctx context.Context, in SetCashSweepPriorityRequest) (*CashSweepPreferences, error) {
	var out CashSweepPreferences
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callPrivate), api.CashSweepPrioritySet, in, &out); err != nil {
		return nil, err
	}
	return &out, nil
}
