// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/decisioncloses"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Daily IBKR Flex statement ingestion (internal-docs/design/post-trade-truth.md).

// runFlexFetchLoop checks a once-per-Berlin-day morning schedule. Durable attempt
// state makes every daemon restart a catch-up opportunity; the paired app's
// standing poll naturally autospawns the short-lived daemon when needed.
func (s *Server) runFlexFetchLoop(ctx context.Context) {
	if s == nil || s.cfg == nil || !s.cfg.Flex.Enabled {
		return
	}
	t := time.NewTicker(flexstatements.CheckInterval)
	defer t.Stop()
	for {
		s.maybeFetchFlex(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (s *Server) maybeFetchFlex(ctx context.Context) {
	now := time.Now()
	if s != nil && s.now != nil {
		now = s.now()
	}
	status := s.flexFetchStatusAt(now)
	if status.State == rpc.ReconReportStateDue {
		s.startFlexFetch(ctx, false)
	}
}

// kickFlexFetch requests one user-initiated check. It remains single-flight
// and enforces a short local cooldown independently of IBKR's pacing limit.
func (s *Server) kickFlexFetch(ctx context.Context) bool {
	return s.startFlexFetch(ctx, true)
}

// maybeFetchFlexForLatch schedules bounded statement rechecks while a
// drawdown latch waits for the report covering its day (flexstatements.LatchRecheckDue).
// startFlexFetch keeps the manual-retry floor.
func (s *Server) maybeFetchFlexForLatch(ctx context.Context, latchedAt time.Time) bool {
	if s == nil || latchedAt.IsZero() {
		return false
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	if !flexstatements.LatchRecheckDue(s.flexFetchStatusAt(now), latchedAt, now) {
		return false
	}
	return s.startFlexFetch(ctx, true)
}

func (s *Server) startFlexFetch(ctx context.Context, manual bool) bool {
	if s == nil || s.cfg == nil || !s.cfg.Flex.Enabled || strings.TrimSpace(s.cfg.Flex.QueryID) == "" {
		return false
	}
	parent := context.WithoutCancel(ctx)
	s.mu.Lock()
	if s.serverCtx != nil {
		parent = s.serverCtx
	}
	s.mu.Unlock()
	return s.flex.flexFetch.Start(ctx, parent, manual, s.flexCheckRun())
}

// flexstatements.CheckRun binds one statement check to this daemon.
func (s *Server) flexCheckRun() flexstatements.CheckRun {
	fetch := s.fetchFlexOnce
	if s.testSeams.flexFetchOnceFn != nil {
		fetch = s.testSeams.flexFetchOnceFn
	}
	return flexstatements.CheckRun{
		Selection: s.flexEvidenceSelection(),
		Now: func() time.Time {
			if s.now != nil {
				return s.now()
			}
			return time.Now()
		},
		Committed: s.hasCommittedFlexEvidence,
		Retained: func(ctx context.Context) (time.Time, bool) {
			coverage, _, ok := s.latestFlexEvidence(ctx)
			return coverage, ok
		},
		Fetch: fetch,
		Project: func(ctx context.Context) error {
			return s.projectRetainedStatements(ctx, "statement projection refresh")
		},
		Accepted: func() {
			s.flex.cashInterest.invalidate()
			s.evaluateRiskPolicyV3Reconciliation()
			s.kickEdgeRebuild()
		},
		Infof: s.infof,
		Warnf: s.warnf,
	}
}

// projectRetainedStatements re-projects the retained statements into the
// store. It is local work (waiting for the retained-statement gate, a cold
// parse of every retained report, one replacing write), so it runs under the
// whole statement check's budget, never the 30-second HTTP timeout it once
// borrowed, which a slow morning exceeded. A failure
// names its class and elapsed time, never the error text, which can quote
// broker values (projectionFailure).
func (s *Server) projectRetainedStatements(ctx context.Context, what string) error {
	started := time.Now()
	projectionCtx, cancel := context.WithTimeout(ctx, flexfetch.Timeout)
	defer cancel()
	var err error
	if s.testSeams.flexProjectionFn != nil {
		err = s.testSeams.flexProjectionFn(projectionCtx)
	} else {
		err = s.refreshStatementProjection(projectionCtx)
	}
	if err == nil {
		return nil
	}
	class := "failed"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		class = "ran out of time"
	case errors.Is(err, context.Canceled):
		class = "was cancelled"
	case errors.Is(err, corestore.ErrBlocked):
		class = "was blocked by the store"
	}
	failure := &flexfetch.Failure{Reason: rpc.ReconReportReasonProjectionFailed, Retryable: true,
		Detail: fmt.Sprintf("%s %s after %s", what, class, time.Since(started).Round(time.Millisecond))}
	return failure
}

// fetchFlexOnce runs the two-step Flex protocol: SendRequest returns a
// reference code, GetStatement is polled until the report is generated.
// The saved raw file is validated through the parser before retention so a
// service envelope can never sit in the statements dir pretending to be a
// week with no activity.
func (s *Server) fetchFlexOnce(ctx context.Context, target time.Time) (flexstatements.Outcome, error) {
	to := marketcal.UTCDay(target)
	if to.IsZero() {
		to = flexstatements.LatestCompletedDate(time.Now())
		if s != nil && s.now != nil {
			to = flexstatements.LatestCompletedDate(s.now())
		}
	}
	return s.fetchFlexDateRange(ctx, to.AddDate(0, 0, -(decisioncloses.DailyLookbackDays-1)), to)
}

// fetchFlexDateRange requests one explicit inclusive window. The caller owns
// scheduling; this method owns the single broker lane and the fixed endpoint.
func (s *Server) fetchFlexDateRange(ctx context.Context, from, to time.Time) (flexstatements.Outcome, error) {
	return s.fetchFlexDateRangeWithPollAttempts(ctx, from, to, flexfetch.PollAttempts, false)
}

// historical scopes the generation guard to the requested date range; see
// flexstatements.Retain.
func (s *Server) fetchFlexDateRangeWithPollAttempts(ctx context.Context, from, to time.Time, pollAttempts int, historical bool) (flexstatements.Outcome, error) {
	from, to = marketcal.UTCDay(from), marketcal.UTCDay(to)
	if from.IsZero() || to.IsZero() || from.After(to) || int(to.Sub(from)/(24*time.Hour))+1 > 365 || pollAttempts < 1 {
		return flexstatements.Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonQueryInvalid, Detail: "Flex date range is invalid"}
	}
	cfg := s.cfg.Flex
	queryID := strings.TrimSpace(cfg.QueryID)
	if queryID == "" {
		return flexstatements.Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonQueryMissing, Detail: "Flex query id is not configured"}
	}
	var outcome flexstatements.Outcome
	query := flexfetch.Query{From: from, To: to, PollAttempts: pollAttempts, QueryID: queryID, TokenPath: cfg.TokenPath, Broker: s.testSeams.flexRawDateRangeLockedFn}
	err := s.flex.lane.Report(ctx, query, func(raw []byte) (err error) {
		if s.testSeams.flexRetainRawFn != nil {
			outcome, err = s.testSeams.flexRetainRawFn(raw)
			return err
		}
		outcome, err = s.retainFlexStatementForQuery(ctx, raw, flexstatements.QueryFingerprint(queryID), historical)
		return err
	})
	return outcome, err
}

func (s *Server) retainFlexStatementForQuery(ctx context.Context, raw []byte, queryFingerprint string, historical bool) (flexstatements.Outcome, error) {
	selection := s.flexEvidenceSelection()
	if !flexstatements.ValidQueryFingerprint(queryFingerprint) || selection.ActiveQueryFingerprint != queryFingerprint {
		return flexstatements.Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonAuthorityUnavailable, Retryable: true, Detail: "Flex query generation changed during retention"}
	}
	return flexstatements.Retain(ctx, raw, selection, historical, s.loadCachedRetainedFlexStatements)
}

func (s *Server) latestFlexEvidence(ctx context.Context) (coverage, generated time.Time, valid bool) {
	return flexstatements.Latest(s.loadCachedRetainedFlexStatements(ctx))
}

// loadCachedRetainedFlexStatements is the active query's retained statements
// from the daemon's parsed cache; every file is still hashed on each call.
func (s *Server) loadCachedRetainedFlexStatements(ctx context.Context) ([]flexstmt.Statement, []string, error) {
	return s.loadActiveRetainedFlexStatementsContext(ctx, nil)
}

func (s *Server) flexFetchStatusAt(now time.Time) rpc.ReconFetchStatus {
	// This is a status read, not ingestion. Re-reading all retained XML here
	// lets ordinary health polling create unbounded, uncancellable parse work.
	var coverage time.Time
	var evidenceOK bool
	if s != nil && s.coreStore != nil {
		ctx, cancel := context.WithTimeout(context.Background(), unaryDeadline(rpc.MethodStatusHealth))
		defer cancel()
		coverage, _, evidenceOK, _ = s.coreStore.StatementCoverage(ctx, s.activeStatementProjectionScope())
	}
	status := rpc.ReconFetchStatus{
		CoverageTo: coverage, RetryAutomatic: true,
	}
	if s == nil || s.cfg == nil || !s.cfg.Flex.Enabled {
		status.State, status.Reason = rpc.ReconReportStateActionRequired, rpc.ReconReportReasonFlexDisabled
		status.RetryAutomatic = false
		status.LastError = flexstatements.ReasonMessage(status.Reason)
		return status
	}
	status.Configured = strings.TrimSpace(s.cfg.Flex.QueryID) != ""
	if !status.Configured {
		status.State, status.Reason = rpc.ReconReportStateActionRequired, rpc.ReconReportReasonQueryMissing
		status.RetryAutomatic = false
		status.LastError = flexstatements.ReasonMessage(status.Reason)
		return status
	}
	return s.flex.flexFetch.Status(status, evidenceOK, s.flexEvidenceSelection(), now)
}

func (s *Server) hasCommittedFlexEvidence() bool {
	if s == nil || s.coreStore == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), unaryDeadline(rpc.MethodStatusHealth))
	defer cancel()
	_, _, evidenceOK, _ := s.coreStore.StatementCoverage(ctx, s.activeStatementProjectionScope())
	return evidenceOK
}
