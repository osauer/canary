// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package canary

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	"github.com/osauer/canary/v5/pkg/canaryrpc"
)

// AccountDataScope names one concrete broker account and its paper/live mode.
type AccountDataScope = canaryrpc.AccountDataScope

// SurfaceRevisionFrame carries one coalesced surface-invalidation frame from
// SubscribeRevisions.
type SurfaceRevisionFrame = canaryrpc.SurfaceRevisionFrame

// MarketTapeParams bounds the completed US equity sessions shown.
type MarketTapeParams = canaryrpc.MarketTapeParams

// AddMarketParams identifies an underlying and optionally an exact selected call.
type AddMarketParams = canaryrpc.AddMarketParams

// AddLadderRequest names the expiry whose strikes Add lists and the centre strike.
type AddLadderRequest = canaryrpc.AddLadderRequest

// AddCallSelection refreshes one previously resolved horizon without re-ranking.
type AddCallSelection = canaryrpc.AddCallSelection

// AddSearchParams carries the text the owner typed into Add symbol search.
type AddSearchParams = canaryrpc.AddSearchParams

// AddCallPlanParams sizes an option against an owner budget without submission.
type AddCallPlanParams = canaryrpc.AddCallPlanParams

// AddParams sizes a stock addition against approved limits without submission.
type AddParams = canaryrpc.AddParams

// StrategySpreadsParams names the underlying and long option leg for vertical discovery.
type StrategySpreadsParams = canaryrpc.StrategySpreadsParams

// StrategySpreadPlanParams sizes a debit vertical against a budget without submission.
type StrategySpreadPlanParams = canaryrpc.StrategySpreadPlanParams

// LendingMarketParams selects explicit symbols from the US borrowing feed.
type LendingMarketParams = canaryrpc.LendingMarketParams

// LendingScreenParams bounds borrow-fee discovery outside an optional excluded set.
type LendingScreenParams = canaryrpc.LendingScreenParams

// ShortInterestScreenParams filters the FINRA equity short-interest publication.
type ShortInterestScreenParams = canaryrpc.ShortInterestScreenParams

// HoldingLock is one locked underlying on the owner's keep list.
type HoldingLock = canaryrpc.HoldingLock

// AutomaticLock excludes new automatic orders for one position or underlying.
type AutomaticLock = canaryrpc.AutomaticLock

// AutomaticLocksUpdate changes one automatic exclusion or initializes an older list.
type AutomaticLocksUpdate = canaryrpc.AutomaticLocksUpdate

// HoldingLocksListRequest selects automatic exclusions or the full keep list.
type HoldingLocksListRequest = canaryrpc.HoldingLocksListRequest

// HoldingLocksReplaceRequest updates the keep list or automatic exclusions under a revision fence.
type HoldingLocksReplaceRequest = canaryrpc.HoldingLocksReplaceRequest

// CodeHoldingLocksConflict reports a stale revision or conflicting request ID on holding_locks.replace.
const CodeHoldingLocksConflict = "holding_locks_conflict"

// SubscribeRevisions streams coalesced surface-revision invalidations until ctx
// ends, the daemon closes the stream, or onFrame returns an error. Frames carry
// revision counters and changed surface names only, never payload data or order
// authority.
func (c *Client) SubscribeRevisions(ctx context.Context, onFrame func(SurfaceRevisionFrame) error) error {
	if onFrame == nil {
		return errors.New("canary: SubscribeRevisions needs an onFrame callback")
	}
	conn, err := c.connect(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return daemonError(conn.Stream(ctx, rpc.MethodRevisionsSubscribe, nil, func(raw json.RawMessage) error {
		var frame SurfaceRevisionFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			return err
		}
		return onFrame(frame)
	}))
}

// MarketRead reads the broad-market context snapshot without spawning a CLI child.
func (c *Client) MarketRead(ctx context.Context) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.MarketReadRaw, rpc.NoParams{}, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// MarketTape reads aligned retrospective US equity sessions.
func (c *Client) MarketTape(ctx context.Context, in MarketTapeParams) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.MarketTapeRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// AddMarket performs read-only discovery for the owner's Add composer.
func (c *Client) AddMarket(ctx context.Context, in AddMarketParams) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.AddMarketRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// AddSearch finds stock listings for the owner's Add composer.
func (c *Client) AddSearch(ctx context.Context, in AddSearchParams) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.AddSearchRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// AddCallPlan sizes an option lot against an owner budget without minting a preview token.
func (c *Client) AddCallPlan(ctx context.Context, in AddCallPlanParams) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.AddCallPlanRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// AddPlan sizes a stock addition against approved allocation and risk limits without submission.
func (c *Client) AddPlan(ctx context.Context, in AddParams) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.AddPlanRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// StrategySpreads reads vertical spread candidates for a selected long option.
func (c *Client) StrategySpreads(ctx context.Context, in StrategySpreadsParams) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.StrategySpreadsRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// StrategySpreadPlan sizes a debit vertical against a budget without submission.
func (c *Client) StrategySpreadPlan(ctx context.Context, in StrategySpreadPlanParams) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.StrategySpreadPlanRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// LendingMarket reads stock borrow-rate context for explicit symbols.
func (c *Client) LendingMarket(ctx context.Context, in LendingMarketParams) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.LendingMarketRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// LendingScreen reads the US bulk borrow-fee discovery screen.
func (c *Client) LendingScreen(ctx context.Context, in LendingScreenParams) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.LendingScreenRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ShortInterestScreen reads the cached FINRA equity short-interest screen.
func (c *Client) ShortInterestScreen(ctx context.Context, in ShortInterestScreenParams) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.ShortInterestScreenRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// HoldingLocks reads the owner's keep list or automatic exclusions.
func (c *Client) HoldingLocks(ctx context.Context, in HoldingLocksListRequest) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.HoldingLocksListRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ReplaceHoldingLocks updates the owner's keep list or automatic exclusions under a revision fence.
func (c *Client) ReplaceHoldingLocks(ctx context.Context, in HoldingLocksReplaceRequest) (json.RawMessage, error) {
	var out json.RawMessage
	if err := rpc.Call(ctx, rpc.CallerFunc(c.callTimed), api.HoldingLocksReplaceRaw, in, &out); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) callTimed(ctx context.Context, method string, in, out any) error {
	if budget, ok := rpc.LookupMethodTiming(method); ok && budget.DaemonTimeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, budget.ClientTimeout(5*time.Second))
		defer cancel()
	}
	return c.callPrivate(ctx, method, in, out)
}
