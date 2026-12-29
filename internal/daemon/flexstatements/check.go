// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package flexstatements

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	stateVersion    = 2
	stateKind       = "flex_fetch"
	stageProjecting = "projecting"
	// RetryAfterFail is the wait after a failed request.
	RetryAfterFail   = 30 * time.Minute
	manualRetryFloor = time.Minute
	// CheckInterval is how often the daemon asks whether a check is due.
	CheckInterval = 5 * time.Minute
)

type stateV1 struct {
	Version            int       `json:"version"`
	Stage              string    `json:"stage,omitempty"`
	LastAttempt        time.Time `json:"last_attempt,omitzero"`
	LastSuccess        time.Time `json:"last_success,omitzero"`
	LastReason         string    `json:"last_reason,omitempty"`
	LastRetryable      bool      `json:"last_retryable,omitempty"`
	ExpectedCoverageTo time.Time `json:"expected_coverage_to,omitzero"`
	CoverageTo         time.Time `json:"coverage_to,omitzero"`
	NextAttempt        time.Time `json:"next_attempt,omitzero"`
}

var _ = corestore.StoredAs[stateV2](stateKind)

type stateV2 struct {
	Version          int       `json:"version"`
	QueryFingerprint string    `json:"query_fingerprint,omitempty"`
	Stage            string    `json:"stage,omitempty"`
	LastAttempt      time.Time `json:"last_attempt,omitzero"`
	LastSuccess      time.Time `json:"last_success,omitzero"`
	LastReason       string    `json:"last_reason,omitempty"`
	LastBrokerCode   string    `json:"last_broker_code,omitempty"`
	LastRetryable    bool      `json:"last_retryable,omitempty"`
	// TargetDate is the latest completed New York reporting date whose one
	// daily broker check is being attempted. CoverageTo is deliberately
	// separate because IBKR may return a shorter range while generation runs.
	TargetDate  time.Time `json:"target_date,omitzero"`
	CoverageTo  time.Time `json:"coverage_to,omitzero"`
	NextAttempt time.Time `json:"next_attempt,omitzero"`
}

// DailyCheck is the daily statement check: its state, which daemon.db keeps
// across restarts, and the one attempt that may be running.
type DailyCheck struct {
	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	state    stateV2
	busy     bool
	done     chan struct{}
	cancel   context.CancelFunc
	stopping bool
	wg       sync.WaitGroup
}

// Bind loads the check's state from core. An attempt the last daemon left
// unfinished becomes a scheduled retry.
func (st *DailyCheck) Bind(ctx context.Context, core *corestore.Store) error {
	if st == nil || core == nil {
		return fmt.Errorf("flex fetch state SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, stateKind)
	if err != nil {
		return fmt.Errorf("load Flex fetch state: %w", err)
	}
	state := stateV2{Version: stateVersion}
	migrated := false
	if ok {
		var header struct {
			Version int `json:"version"`
		}
		if err := json.Unmarshal(doc.JSON, &header); err != nil {
			return fmt.Errorf("decode Flex fetch state: %w", err)
		}
		switch header.Version {
		case 1:
			var legacy stateV1
			if err := json.Unmarshal(doc.JSON, &legacy); err != nil {
				return fmt.Errorf("decode Flex fetch state v1: %w", err)
			}
			state = stateV2{
				Version: stateVersion, Stage: legacy.Stage,
				LastAttempt: legacy.LastAttempt, LastSuccess: legacy.LastSuccess,
				LastReason: legacy.LastReason, LastRetryable: legacy.LastRetryable,
				CoverageTo: legacy.CoverageTo, NextAttempt: legacy.NextAttempt,
			}
			targetSource := legacy.LastAttempt
			if targetSource.IsZero() {
				targetSource = legacy.LastSuccess
			}
			if !targetSource.IsZero() {
				state.TargetDate, _ = DailyWindow(targetSource)
			}
			migrated = true
		case stateVersion:
			if err := json.Unmarshal(doc.JSON, &state); err != nil {
				return fmt.Errorf("decode Flex fetch state v2: %w", err)
			}
		default:
			return fmt.Errorf("decode Flex fetch state: unsupported version %d", header.Version)
		}
	} else {
		raw, _ := json.Marshal(state)
		doc, err = core.SaveStateDocument(ctx, time.Time{}, corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: stateKind, JSON: raw,
		})
		if err != nil {
			return fmt.Errorf("initialize Flex fetch state: %w", err)
		}
	}
	if normalized := flexfetch.BrokerCode(state.LastBrokerCode); normalized != state.LastBrokerCode {
		state.LastBrokerCode = normalized
		migrated = true
	}
	if state.QueryFingerprint != "" && !ValidQueryFingerprint(state.QueryFingerprint) {
		return fmt.Errorf("decode Flex fetch state: invalid query fingerprint")
	}
	// A daemon that stopped mid-request cannot still be checking after a
	// restart. Recover it as an automatic retry without trusting the former
	// process's unfinished stage.
	recoveredProjecting := state.Stage == stageProjecting
	recoveredInterrupted := state.Stage == rpc.ReconReportStateChecking || recoveredProjecting
	if recoveredInterrupted {
		state.Stage = rpc.ReconReportStateRetryScheduled
		state.LastReason = rpc.ReconReportReasonNetworkUnavailable
		state.LastBrokerCode = ""
		if recoveredProjecting || hasReportSince(ctx, state.LastAttempt) {
			state.LastReason = rpc.ReconReportReasonProjectionFailed
		}
		state.LastRetryable = true
		state.NextAttempt = state.LastAttempt.Add(RetryAfterFail)
		if state.LastAttempt.IsZero() {
			state.NextAttempt = time.Now().UTC()
		}
	}
	st.mu.Lock()
	st.core, st.revision, st.state = core, doc.Revision, state
	st.busy, st.done, st.cancel, st.stopping = false, nil, nil, false
	if recoveredInterrupted || migrated {
		if err := st.persistLocked(ctx); err != nil {
			st.mu.Unlock()
			return fmt.Errorf("persist migrated Flex fetch state: %w", err)
		}
	}
	st.mu.Unlock()
	return nil
}

func (st *DailyCheck) persistLocked(ctx context.Context) error {
	if st.core == nil {
		return fmt.Errorf("flex fetch state authority is unavailable")
	}
	st.state.Version = stateVersion
	st.state.LastBrokerCode = flexfetch.BrokerCode(st.state.LastBrokerCode)
	raw, err := json.Marshal(st.state)
	if err != nil {
		return err
	}
	saved, err := st.core.SaveStateDocument(ctx, time.Time{}, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: stateKind,
		ExpectedRevision: st.revision, JSON: raw,
	})
	if err != nil {
		return err
	}
	st.revision = saved.Revision
	return nil
}

// StopAndWait cancels a running attempt, waits for it and lets none follow.
func (st *DailyCheck) StopAndWait() {
	if st == nil {
		return
	}
	st.mu.Lock()
	st.stopping = true
	cancel := st.cancel
	st.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	st.wg.Wait()
}

// Busy reports whether an attempt is running.
func (st *DailyCheck) Busy() bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.busy
}

// LatchRecheckDue reports whether a statement check is due for a drawdown
// latch that waits for the report covering its day. IBKR Flex is daily
// statement truth, not intraday cash-flow telemetry, so attempts back off
// (half-hourly at first, then two-hourly, then six-hourly) until coverage
// reaches the latch day and the provisional latch can be decided. Failure
// and pacing schedules recorded by the fetch state (IBKR error 1018 among
// them) are honored.
func LatchRecheckDue(status rpc.ReconFetchStatus, latchedAt, now time.Time) bool {
	if !status.CoverageTo.IsZero() {
		coverageDay := status.CoverageTo.In(time.Local).Format(time.DateOnly)
		latchDay := latchedAt.In(time.Local).Format(time.DateOnly)
		if coverageDay >= latchDay {
			return false
		}
	}
	if status.Busy || (!status.NextAttempt.IsZero() && now.Before(status.NextAttempt)) {
		return false
	}
	if !status.LastAttempt.IsZero() && !status.LastAttempt.Before(latchedAt.UTC()) &&
		now.Before(status.LastAttempt.Add(latchRecheckInterval(now.Sub(latchedAt)))) {
		return false
	}
	return true
}

// latchRecheckInterval widens the post-latch recheck spacing as the
// latch ages; the ordinary morning schedule keeps running regardless.
func latchRecheckInterval(age time.Duration) time.Duration {
	switch {
	case age <= 2*time.Hour:
		return 30 * time.Minute
	case age <= 24*time.Hour:
		return 2 * time.Hour
	default:
		return 6 * time.Hour
	}
}

// CheckRun is what one statement check needs from the daemon.
type CheckRun struct {
	// Selection is the query the check is for.
	Selection Selection
	Now       func() time.Time
	// Committed reports whether the store holds an accepted statement of the
	// query. It is called with the check's state locked.
	Committed func() bool
	// Retained returns the last day the retained files cover, false when they
	// hold no usable statement.
	Retained func(ctx context.Context) (coverage time.Time, ok bool)
	// Fetch downloads and retains the report for target.
	Fetch func(ctx context.Context, target time.Time) (Outcome, error)
	// Project brings the store's view up to the retained files.
	Project func(ctx context.Context) error
	// Accepted is called once new statements are in the store.
	Accepted     func()
	Infof, Warnf func(format string, args ...any)
}

// Start begins one check under parent, unless one is running, the daemon is
// stopping, the morning window is not open or a manual check comes too soon.
// It reports whether a check began.
func (st *DailyCheck) Start(ctx, parent context.Context, manual bool, run CheckRun) bool {
	now := run.Now()
	targetDate, firstAttempt := DailyWindow(now)
	selection := run.Selection
	st.mu.Lock()
	if st.stopping || st.busy {
		st.mu.Unlock()
		return false
	}
	if !matchesSelection(st.state, selection) {
		st.state = stateV2{Version: stateVersion, QueryFingerprint: selection.ActiveQueryFingerprint}
	}
	if now.Before(firstAttempt) && !(st.state.LastSuccess.IsZero() && !run.Committed()) {
		st.mu.Unlock()
		return false
	}
	if manual && !st.state.LastAttempt.IsZero() && now.Sub(st.state.LastAttempt) < manualRetryFloor {
		st.mu.Unlock()
		return false
	}
	operationCtx, operationCancel := context.WithTimeout(parent, flexfetch.Timeout)
	failedTarget := st.state.TargetDate
	st.busy = true
	st.done = make(chan struct{})
	st.cancel = operationCancel
	st.state.Stage = rpc.ReconReportStateChecking
	st.state.QueryFingerprint = selection.ActiveQueryFingerprint
	st.state.LastAttempt = now.UTC()
	st.state.TargetDate = targetDate
	st.state.LastBrokerCode = ""
	st.state.NextAttempt = time.Time{}
	if err := st.persistLocked(context.WithoutCancel(ctx)); err != nil {
		st.state.Stage = rpc.ReconReportStateUnavailable
		st.state.LastReason = rpc.ReconReportReasonAuthorityUnavailable
		st.state.LastBrokerCode = ""
		st.state.LastRetryable = false
		st.state.NextAttempt = time.Time{}
		st.busy = false
		close(st.done)
		st.done = nil
		st.cancel = nil
		st.mu.Unlock()
		operationCancel()
		run.Warnf("Flex fetch state start failed: %v", err)
		return false
	}
	st.wg.Go(func() {
		defer operationCancel()
		st.check(operationCtx, targetDate, failedTarget, run)
	})
	st.mu.Unlock()
	return true
}

// check is one attempt: fetch the report, or take the one a failed projection
// left on disk, project it and record how it ended.
func (st *DailyCheck) check(ctx context.Context, targetDate, failedTarget time.Time, run CheckRun) {
	coverage, evidenceOK := run.Retained(ctx)
	var outcome Outcome
	var err error
	// Projection failures are retried locally from retained broker evidence on
	// the same daily target; do not redownload a report that was already saved.
	st.mu.Lock()
	localRetry := st.state.LastReason == rpc.ReconReportReasonProjectionFailed &&
		failedTarget.Equal(targetDate) && evidenceOK
	st.mu.Unlock()
	if !localRetry {
		outcome, err = run.Fetch(ctx, targetDate)
		if err == nil {
			coverage = outcome.CoverageTo
			run.Infof("Flex statement ingested: %s", filepath.Base(outcome.Path))
			st.mu.Lock()
			st.state.Stage = stageProjecting
			st.state.CoverageTo = coverage.UTC()
			persistErr := st.persistLocked(context.WithoutCancel(ctx))
			st.mu.Unlock()
			if persistErr != nil {
				err = &flexfetch.Failure{Reason: rpc.ReconReportReasonAuthorityUnavailable, Detail: "Flex fetch progress could not be retained"}
			}
		}
	}
	if err == nil {
		err = run.Project(ctx)
	}
	if err == nil {
		run.Accepted()
	}

	finished := run.Now()
	st.mu.Lock()
	if err != nil {
		reason, retryable := flexfetch.FailureStatus(err)
		st.state.Stage = rpc.ReconReportStateRetryScheduled
		if !retryable {
			st.state.Stage = rpc.ReconReportStateActionRequired
		}
		st.state.LastReason, st.state.LastBrokerCode, st.state.LastRetryable = reason, flexfetch.FailureBrokerCode(err), retryable
		switch {
		case !retryable:
			st.state.NextAttempt = time.Time{}
		case reason == rpc.ReconReportReasonProjectionFailed:
			// Local work on statements already retained: retried on the
			// loop's own cadence, not the download's.
			st.state.NextAttempt = finished.UTC().Add(CheckInterval)
		default:
			st.state.NextAttempt = finished.UTC().Add(retryWait(st.state.LastBrokerCode, finished))
		}
		// The daemon logs at WARN; a failed check at INFO left no line. The detail is the failure's redacted one.
		detail := ""
		if failure, ok := errors.AsType[*flexfetch.Failure](err); ok && failure.Detail != "" {
			detail = ": " + failure.Detail
		}
		run.Warnf("Flex report check failed: %s%s; next attempt %s", reason, detail, st.state.NextAttempt.Format(time.RFC3339))
	} else {
		st.state.Stage = rpc.ReconReportStateCurrent
		st.state.LastReason, st.state.LastBrokerCode, st.state.LastRetryable = "", "", false
		st.state.LastSuccess = finished.UTC()
		st.state.CoverageTo = coverage.UTC()
		st.state.NextAttempt = time.Time{}
	}
	if persistErr := st.persistLocked(context.Background()); persistErr != nil {
		st.state.Stage = rpc.ReconReportStateUnavailable
		st.state.LastReason = rpc.ReconReportReasonAuthorityUnavailable
		st.state.LastBrokerCode = ""
		st.state.LastRetryable = false
		st.state.NextAttempt = time.Time{}
		run.Warnf("Flex fetch state completion failed: %v", persistErr)
	}
	st.busy = false
	st.cancel = nil
	if st.done != nil {
		close(st.done)
		st.done = nil
	}
	st.mu.Unlock()
}

// retryWait is the statement check's wait after a failed attempt. On
// a Saturday 1025 is the service's maintenance, which ends within hours, so
// the check keeps its ordinary pace.
func retryWait(brokerCode string, at time.Time) time.Duration {
	if brokerCode == flexfetch.CodeTooManyFailures && !saturdayMaintenance(at) {
		return flexfetch.LockoutWait
	}
	return RetryAfterFail
}

// Status completes the status of a configured check: status carries what the
// store covers, evidenceOK whether it holds an accepted statement at all.
func (st *DailyCheck) Status(status rpc.ReconFetchStatus, evidenceOK bool, selection Selection, now time.Time) rpc.ReconFetchStatus {
	targetDate, firstAttempt := DailyWindow(now)
	coverage := status.CoverageTo
	st.mu.Lock()
	persisted, busy := st.state, st.busy
	st.mu.Unlock()
	if !matchesSelection(persisted, selection) {
		persisted = stateV2{Version: stateVersion, QueryFingerprint: selection.ActiveQueryFingerprint}
		busy = false
	}
	status.LastAttempt, status.LastSuccess = persisted.LastAttempt, persisted.LastSuccess
	status.BrokerCode = flexfetch.BrokerCode(persisted.LastBrokerCode)
	status.Busy = busy
	if busy {
		status.State = rpc.ReconReportStateChecking
		return status
	}
	initialBootstrap := !evidenceOK && persisted.LastSuccess.IsZero()
	manualWindowOpen := !now.Before(firstAttempt) || initialBootstrap
	canCheckNow := func() bool {
		return manualWindowOpen && (persisted.LastAttempt.IsZero() || now.Sub(persisted.LastAttempt) >= manualRetryFloor)
	}
	if persisted.LastReason == "" && persisted.TargetDate.Equal(targetDate) && !persisted.LastSuccess.IsZero() && evidenceOK {
		status.State = rpc.ReconReportStateCurrent
		status.CanCheckNow = canCheckNow()
		// Nothing is due until the next session day's statement can exist.
		// Short broker coverage leaves the window open so latch rechecks may
		// still ask for the completed target.
		if !coverage.Before(targetDate) {
			status.NextAttempt = nextDailyWindow(targetDate)
		}
		return status
	}
	if persisted.LastReason != "" {
		status.Reason = persisted.LastReason
		status.RetryAutomatic = persisted.LastRetryable
		status.LastError = ReasonMessage(status.Reason)
		if persisted.LastReason == rpc.ReconReportReasonAuthorityUnavailable {
			status.State = rpc.ReconReportStateUnavailable
			status.RetryAutomatic = false
			return status
		}
		if !persisted.LastRetryable {
			status.State = rpc.ReconReportStateActionRequired
			status.CanCheckNow = canCheckNow()
			return status
		}
		// Retry immediately only for the same daily target. On a new
		// calendar day, keep the automatic job behind the 06:30 window.
		if persisted.TargetDate.Equal(targetDate) {
			next := persisted.NextAttempt
			if next.IsZero() {
				next = persisted.LastAttempt.Add(RetryAfterFail)
			}
			if now.Before(next) {
				status.State, status.NextAttempt = rpc.ReconReportStateRetryScheduled, next
				status.CanCheckNow = canCheckNow()
				return status
			}
		}
	}
	if now.Before(firstAttempt) && !initialBootstrap {
		status.State, status.Reason, status.NextAttempt = rpc.ReconReportStateWaiting, rpc.ReconReportReasonBeforeDailyWindow, firstAttempt
		status.RetryAutomatic = true
		status.LastError = ""
		status.CanCheckNow = false
		return status
	}
	status.State, status.Reason = rpc.ReconReportStateDue, rpc.ReconReportReasonCoveragePending
	status.CanCheckNow = canCheckNow()
	return status
}

func matchesSelection(state stateV2, selection Selection) bool {
	return state.QueryFingerprint == selection.ActiveQueryFingerprint
}
