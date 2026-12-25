// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package datahealth

import (
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// ArmChecks opens the worker's wake channel; until then a requested check is
// refused.
func (state *Ledger) ArmChecks() <-chan struct{} {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.wake = make(chan struct{}, 1)
	return state.wake
}

// SetCheck publishes the check's result and drops the report built before it.
func (state *Ledger) SetCheck(result rpc.DataCheckResult) {
	state.mu.Lock()
	defer state.mu.Unlock()
	state.latest = rpc.DataHealthResult{}
	state.checkResult = result
}

// HistoryProbeDue reports whether the reference history read may go out now,
// and counts it as sent when it may: once per observation window.
func (state *Ledger) HistoryProbeDue(now time.Time) bool {
	state.mu.Lock()
	defer state.mu.Unlock()
	recent := !state.historyProbedAt.IsZero() && now.Sub(state.historyProbedAt) < FeedValidity
	if !recent {
		state.historyProbedAt = now
	}
	return !recent
}

// RequestCheck wakes the worker, or answers with the check that is running or
// has just finished.
func (state *Ledger) RequestCheck(clock func() time.Time) (rpc.DataCheckResult, error) {
	state.mu.Lock()
	defer state.mu.Unlock()
	if state.wake == nil {
		return rpc.DataCheckResult{}, &rpc.BadRequest{Message: "data check worker unavailable"}
	}
	result := state.checkResult
	if !result.Running {
		// A recently completed check is an explicit reuse, not an unbounded probe.
		if !result.CompletedAt.IsZero() && clock().Sub(result.CompletedAt) < 30*time.Second {
			return result, nil
		}
		select {
		case state.wake <- struct{}{}:
		default:
		}
		result = rpc.DataCheckResult{StartedAt: clock(), Running: true, Detail: "Required-data check queued"}
		state.checkResult = result
	}
	return result, nil
}
