// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// Daily IBKR Flex statement ingestion (internal-docs/design/post-trade-truth.md).
// Read-only toward the broker. The Flex token is read from its own 0600
// file at fetch time and must never appear in any error, log line, journal,
// or redirect. IBKR's documented GET contract necessarily places it in the
// encrypted request URL, so the client refuses redirects and never reports
// request URLs in errors.

const (
	flexSendRequestURL    = "https://ndcdyn.interactivebrokers.com/AccountManagement/FlexWebService/SendRequest"
	flexGetStatementURL   = "https://ndcdyn.interactivebrokers.com/AccountManagement/FlexWebService/GetStatement"
	flexUserAgent         = "canary-flex-reconciliation/1"
	flexStatementsDir     = "statements"
	flexFetchStateVersion = 2
	flexFetchStateKind    = "flex_fetch"
	flexFetchProjecting   = "projecting"
	flexPollInterval      = 10 * time.Second
	flexPollAttempts      = 30
	flexHTTPTimeout       = 30 * time.Second
	// One SendRequest plus every documented GetStatement attempt may each
	// consume the HTTP timeout. Keep the outer budget larger than that exact
	// contract instead of silently cutting the poll loop short.
	flexFetchTimeout     = (flexPollAttempts+1)*flexHTTPTimeout + (flexPollAttempts-1)*flexPollInterval + time.Minute
	flexRetryAfterFail   = 30 * time.Minute
	flexManualRetryFloor = time.Minute
	flexCheckInterval    = 5 * time.Minute
)

type flexFetchStateV1 struct {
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

type flexFetchStateV2 struct {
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

type flexFetchState struct {
	mu       sync.Mutex
	core     *corestore.Store
	revision int64
	state    flexFetchStateV2
	busy     bool
	done     chan struct{}
	cancel   context.CancelFunc
	stopping bool
	wg       sync.WaitGroup
}

type flexFetchOutcome struct {
	Path          string
	CoverageFrom  time.Time
	CoverageTo    time.Time
	WhenGenerated time.Time
}

type flexFetchFailure struct {
	reason     string
	brokerCode string // exact four ASCII digits from a verified service envelope
	retryable  bool
	detail     string // local log only; must already be redacted
}

func (e *flexFetchFailure) Error() string {
	if e == nil || e.detail == "" {
		return "Flex report check failed"
	}
	return e.detail
}

type flexServiceEnvelope struct {
	XMLName       xml.Name `xml:"FlexStatementResponse"`
	Status        string   `xml:"Status"`
	ReferenceCode string   `xml:"ReferenceCode"`
	URL           string   `xml:"Url"`
	ErrorCode     string   `xml:"ErrorCode"`
	ErrorMessage  string   `xml:"ErrorMessage"`
}

func flexStatementsDirPath() (string, error) {
	return stateio.DefaultTradingStatePath(flexStatementsDir)
}

func (st *flexFetchState) bindCore(ctx context.Context, core *corestore.Store) error {
	if st == nil || core == nil {
		return fmt.Errorf("flex fetch state SQLite authority is unavailable")
	}
	doc, ok, err := core.GetStateDocument(ctx, stateio.DaemonStateScope, flexFetchStateKind)
	if err != nil {
		return fmt.Errorf("load Flex fetch state: %w", err)
	}
	state := flexFetchStateV2{Version: flexFetchStateVersion}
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
			var legacy flexFetchStateV1
			if err := json.Unmarshal(doc.JSON, &legacy); err != nil {
				return fmt.Errorf("decode Flex fetch state v1: %w", err)
			}
			state = flexFetchStateV2{
				Version: flexFetchStateVersion, Stage: legacy.Stage,
				LastAttempt: legacy.LastAttempt, LastSuccess: legacy.LastSuccess,
				LastReason: legacy.LastReason, LastRetryable: legacy.LastRetryable,
				CoverageTo: legacy.CoverageTo, NextAttempt: legacy.NextAttempt,
			}
			targetSource := legacy.LastAttempt
			if targetSource.IsZero() {
				targetSource = legacy.LastSuccess
			}
			if !targetSource.IsZero() {
				state.TargetDate, _ = flexDailyWindow(targetSource)
			}
			migrated = true
		case flexFetchStateVersion:
			if err := json.Unmarshal(doc.JSON, &state); err != nil {
				return fmt.Errorf("decode Flex fetch state v2: %w", err)
			}
		default:
			return fmt.Errorf("decode Flex fetch state: unsupported version %d", header.Version)
		}
	} else {
		raw, _ := json.Marshal(state)
		doc, err = core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: flexFetchStateKind, JSON: raw,
		})
		if err != nil {
			return fmt.Errorf("initialize Flex fetch state: %w", err)
		}
	}
	if normalized := normalizeFlexBrokerCode(state.LastBrokerCode); normalized != state.LastBrokerCode {
		state.LastBrokerCode = normalized
		migrated = true
	}
	if state.QueryFingerprint != "" && !validFlexQueryFingerprint(state.QueryFingerprint) {
		return fmt.Errorf("decode Flex fetch state: invalid query fingerprint")
	}
	// A daemon that stopped mid-request cannot still be checking after a
	// restart. Recover it as an automatic retry without trusting the former
	// process's unfinished stage.
	recoveredProjecting := state.Stage == flexFetchProjecting
	recoveredInterrupted := state.Stage == rpc.ReconReportStateChecking || recoveredProjecting
	if recoveredInterrupted {
		state.Stage = rpc.ReconReportStateRetryScheduled
		state.LastReason = rpc.ReconReportReasonNetworkUnavailable
		state.LastBrokerCode = ""
		if recoveredProjecting || retainedFlexEvidenceSince(ctx, state.LastAttempt) {
			state.LastReason = rpc.ReconReportReasonProjectionFailed
		}
		state.LastRetryable = true
		state.NextAttempt = state.LastAttempt.Add(flexRetryAfterFail)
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

func (st *flexFetchState) persistLocked(ctx context.Context) error {
	if st.core == nil {
		return fmt.Errorf("flex fetch state authority is unavailable")
	}
	st.state.Version = flexFetchStateVersion
	st.state.LastBrokerCode = normalizeFlexBrokerCode(st.state.LastBrokerCode)
	raw, err := json.Marshal(st.state)
	if err != nil {
		return err
	}
	saved, err := st.core.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: flexFetchStateKind,
		ExpectedRevision: st.revision, JSON: raw,
	})
	if err != nil {
		return err
	}
	st.revision = saved.Revision
	return nil
}

func (st *flexFetchState) stopAndWait() {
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
	st.wait()
}

// wait returns once no check is running.
func (st *flexFetchState) wait() { st.wg.Wait() }

func (st *flexFetchState) isBusy() bool {
	if st == nil {
		return false
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.busy
}

// runFlexFetchLoop checks a once-per-Berlin-day morning schedule. Durable attempt
// state makes every daemon restart a catch-up opportunity; the paired app's
// standing poll naturally autospawns the short-lived daemon when needed.
func (s *Server) runFlexFetchLoop(ctx context.Context) {
	if s == nil || s.cfg == nil || !s.cfg.Flex.Enabled {
		return
	}
	t := time.NewTicker(flexCheckInterval)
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
// drawdown latch waits for the report covering its day (flexLatchRecheckDue).
// startFlexFetch keeps the manual-retry floor.
func (s *Server) maybeFetchFlexForLatch(ctx context.Context, latchedAt time.Time) bool {
	if s == nil || latchedAt.IsZero() {
		return false
	}
	now := time.Now()
	if s.now != nil {
		now = s.now()
	}
	if !flexLatchRecheckDue(s.flexFetchStatusAt(now), latchedAt, now) {
		return false
	}
	return s.startFlexFetch(ctx, true)
}

// flexLatchRecheckDue reports whether a statement check is due for a drawdown
// latch that waits for the report covering its day. IBKR Flex is daily
// statement truth, not intraday cash-flow telemetry, so attempts back off
// (half-hourly at first, then two-hourly, then six-hourly) until coverage
// reaches the latch day and the provisional latch can be decided. Failure
// and pacing schedules recorded by the fetch state (IBKR error 1018 among
// them) are honored.
func flexLatchRecheckDue(status rpc.ReconFetchStatus, latchedAt, now time.Time) bool {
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
		now.Before(status.LastAttempt.Add(latchFlexRecheckInterval(now.Sub(latchedAt)))) {
		return false
	}
	return true
}

// latchFlexRecheckInterval widens the post-latch recheck spacing as the
// latch ages; the ordinary morning schedule keeps running regardless.
func latchFlexRecheckInterval(age time.Duration) time.Duration {
	switch {
	case age <= 2*time.Hour:
		return 30 * time.Minute
	case age <= 24*time.Hour:
		return 2 * time.Hour
	default:
		return 6 * time.Hour
	}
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
	return s.flex.flexFetch.start(ctx, parent, manual, s.flexCheckRun())
}

// flexCheckRun binds one statement check to this daemon.
func (s *Server) flexCheckRun() flexCheckRun {
	fetch := s.fetchFlexOnce
	if s.testSeams.flexFetchOnceFn != nil {
		fetch = s.testSeams.flexFetchOnceFn
	}
	return flexCheckRun{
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

// flexCheckRun is what one statement check needs from the daemon.
type flexCheckRun struct {
	// Selection is the query the check is for.
	Selection flexEvidenceSelection
	Now       func() time.Time
	// Committed reports whether the store holds an accepted statement of the
	// query. It is called with the check's state locked.
	Committed func() bool
	// Retained returns the last day the retained files cover, false when they
	// hold no usable statement.
	Retained func(ctx context.Context) (coverage time.Time, ok bool)
	// Fetch downloads and retains the report for target.
	Fetch func(ctx context.Context, target time.Time) (flexFetchOutcome, error)
	// Project brings the store's view up to the retained files.
	Project func(ctx context.Context) error
	// Accepted is called once new statements are in the store.
	Accepted     func()
	Infof, Warnf func(format string, args ...any)
}

// start begins one check under parent, unless one is running, the daemon is
// stopping, the morning window is not open or a manual check comes too soon.
// It reports whether a check began.
func (st *flexFetchState) start(ctx, parent context.Context, manual bool, run flexCheckRun) bool {
	now := run.Now()
	targetDate, firstAttempt := flexDailyWindow(now)
	selection := run.Selection
	st.mu.Lock()
	if st.stopping || st.busy {
		st.mu.Unlock()
		return false
	}
	if !flexFetchStateMatchesSelection(st.state, selection) {
		st.state = flexFetchStateV2{Version: flexFetchStateVersion, QueryFingerprint: selection.ActiveQueryFingerprint}
	}
	if now.Before(firstAttempt) && !(st.state.LastSuccess.IsZero() && !run.Committed()) {
		st.mu.Unlock()
		return false
	}
	if manual && !st.state.LastAttempt.IsZero() && now.Sub(st.state.LastAttempt) < flexManualRetryFloor {
		st.mu.Unlock()
		return false
	}
	operationCtx, operationCancel := context.WithTimeout(parent, flexFetchTimeout)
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
func (st *flexFetchState) check(ctx context.Context, targetDate, failedTarget time.Time, run flexCheckRun) {
	coverage, evidenceOK := run.Retained(ctx)
	var outcome flexFetchOutcome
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
			st.state.Stage = flexFetchProjecting
			st.state.CoverageTo = coverage.UTC()
			persistErr := st.persistLocked(context.WithoutCancel(ctx))
			st.mu.Unlock()
			if persistErr != nil {
				err = &flexFetchFailure{reason: rpc.ReconReportReasonAuthorityUnavailable, detail: "Flex fetch progress could not be retained"}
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
		reason, retryable := flexFailureStatus(err)
		st.state.Stage = rpc.ReconReportStateRetryScheduled
		if !retryable {
			st.state.Stage = rpc.ReconReportStateActionRequired
		}
		st.state.LastReason, st.state.LastBrokerCode, st.state.LastRetryable = reason, flexFailureBrokerCode(err), retryable
		switch {
		case !retryable:
			st.state.NextAttempt = time.Time{}
		case reason == rpc.ReconReportReasonProjectionFailed:
			// Local work on statements already retained: retried on the
			// loop's own cadence, not the download's.
			st.state.NextAttempt = finished.UTC().Add(flexCheckInterval)
		default:
			st.state.NextAttempt = finished.UTC().Add(flexCheckRetryWait(st.state.LastBrokerCode, finished))
		}
		// The daemon logs at WARN; a failed check at INFO left no line. The detail is the failure's redacted one.
		detail := ""
		if failure, ok := errors.AsType[*flexFetchFailure](err); ok && failure.detail != "" {
			detail = ": " + failure.detail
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

// projectRetainedStatements re-projects the retained statements into the
// store. It is local work (waiting for the retained-statement gate, a cold
// parse of every retained report, one replacing write), so it runs under the
// whole statement check's budget, never the 30-second HTTP timeout it once
// borrowed, which a slow morning exceeded. A failure
// names its class and elapsed time, never the error text, which can quote
// broker values (fxProjectionFailure).
func (s *Server) projectRetainedStatements(ctx context.Context, what string) error {
	started := time.Now()
	projectionCtx, cancel := context.WithTimeout(ctx, flexFetchTimeout)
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
	failure := &flexFetchFailure{reason: rpc.ReconReportReasonProjectionFailed, retryable: true,
		detail: fmt.Sprintf("%s %s after %s", what, class, time.Since(started).Round(time.Millisecond))}
	return failure
}

// fetchFlexOnce runs the two-step Flex protocol: SendRequest returns a
// reference code, GetStatement is polled until the report is generated.
// The saved raw file is validated through the parser before retention so a
// service envelope can never sit in the statements dir pretending to be a
// week with no activity.
func (s *Server) fetchFlexOnce(ctx context.Context, target time.Time) (flexFetchOutcome, error) {
	to := dateOnlyUTC(target)
	if to.IsZero() {
		to = latestCompletedFlexDate(time.Now())
		if s != nil && s.now != nil {
			to = latestCompletedFlexDate(s.now())
		}
	}
	return s.fetchFlexDateRange(ctx, to.AddDate(0, 0, -(edgeDailyLookbackDays-1)), to)
}

// fetchFlexDateRange requests one explicit inclusive window. The caller owns
// scheduling; this method owns the single broker lane and the fixed endpoint.
func (s *Server) fetchFlexDateRange(ctx context.Context, from, to time.Time) (flexFetchOutcome, error) {
	return s.fetchFlexDateRangeWithPollAttempts(ctx, from, to, flexPollAttempts, false)
}

// historical scopes the generation guard to the requested date range; see
// retainFlexStatementWithGenerationPolicy.
func (s *Server) fetchFlexDateRangeWithPollAttempts(ctx context.Context, from, to time.Time, pollAttempts int, historical bool) (flexFetchOutcome, error) {
	from, to = dateOnlyUTC(from), dateOnlyUTC(to)
	if from.IsZero() || to.IsZero() || from.After(to) || int(to.Sub(from)/(24*time.Hour))+1 > 365 || pollAttempts < 1 {
		return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonQueryInvalid, detail: "Flex date range is invalid"}
	}
	cfg := s.cfg.Flex
	queryID := strings.TrimSpace(cfg.QueryID)
	if queryID == "" {
		return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonQueryMissing, detail: "Flex query id is not configured"}
	}
	var outcome flexFetchOutcome
	query := flexQuery{From: from, To: to, PollAttempts: pollAttempts, QueryID: queryID, TokenPath: cfg.TokenPath, Broker: s.testSeams.flexRawDateRangeLockedFn}
	err := s.flex.lane.report(ctx, query, func(raw []byte) (err error) {
		if s.testSeams.flexRetainRawFn != nil {
			outcome, err = s.testSeams.flexRetainRawFn(raw)
			return err
		}
		outcome, err = s.retainFlexStatementForQuery(ctx, raw, flexQueryFingerprint(queryID), historical)
		return err
	})
	return outcome, err
}

// fetchFlexRawDateRangeWithCredentials performs only the broker protocol and
// returns one complete report in memory. The lane is held around it.
func fetchFlexRawDateRangeWithCredentials(ctx context.Context, from, to time.Time, pollAttempts int, queryID, tokenPath string) ([]byte, error) {
	tokenBytes, err := os.ReadFile(stateio.ExpandUserPath(tokenPath))
	if err != nil {
		return nil, &flexFetchFailure{reason: rpc.ReconReportReasonTokenMissing, detail: "Flex token is unavailable"}
	}
	token := strings.TrimSpace(string(tokenBytes))
	if token == "" {
		return nil, &flexFetchFailure{reason: rpc.ReconReportReasonTokenMissing, detail: "Flex token is unavailable"}
	}
	client := &http.Client{Timeout: flexHTTPTimeout}

	env, err := flexServiceCall(ctx, client, flexSendRequestURL, url.Values{
		"t": {token}, "q": {queryID}, "v": {"3"},
		"fd": {from.Format("20060102")}, "td": {to.Format("20060102")},
	})
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(env.Status, "Success") || strings.TrimSpace(env.ReferenceCode) == "" {
		return nil, flexEnvelopeFailure(env.ErrorCode)
	}

	var raw []byte
	for attempt := range pollAttempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, &flexFetchFailure{reason: rpc.ReconReportReasonNetworkUnavailable, retryable: true, detail: "Flex report check timed out"}
			case <-time.After(flexPollInterval):
			}
		}
		// The response URL is legacy and untrusted. Always use the fixed IBKR
		// endpoint rather than following a broker-authored arbitrary host.
		body, err := flexRawCall(ctx, client, flexGetStatementURL, url.Values{"t": {token}, "q": {env.ReferenceCode}, "v": {"3"}})
		if err != nil {
			return nil, err
		}
		if strings.Contains(string(body), "<FlexStatementResponse") {
			var progress flexServiceEnvelope
			if xml.Unmarshal(body, &progress) == nil && progress.ErrorCode == "1019" {
				continue // statement generation in progress
			}
			var code string
			if xml.Unmarshal(body, &progress) == nil {
				code = progress.ErrorCode
			}
			return nil, flexEnvelopeFailure(code)
		}
		raw = body
		break
	}
	if raw == nil {
		return nil, &flexFetchFailure{reason: rpc.ReconReportReasonReportNotReady, retryable: true, detail: "Flex report is still being generated"}
	}
	return raw, nil
}

func dateOnlyUTC(value time.Time) time.Time {
	if value.IsZero() {
		return time.Time{}
	}
	value = value.UTC()
	return time.Date(value.Year(), value.Month(), value.Day(), 0, 0, 0, 0, time.UTC)
}

func (s *Server) retainFlexStatementForQuery(ctx context.Context, raw []byte, queryFingerprint string, historical bool) (flexFetchOutcome, error) {
	selection := s.flexEvidenceSelection()
	if !validFlexQueryFingerprint(queryFingerprint) || selection.ActiveQueryFingerprint != queryFingerprint {
		return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonAuthorityUnavailable, retryable: true, detail: "Flex query generation changed during retention"}
	}
	return retainFlexStatementAgainst(ctx, raw, selection, historical, s.loadCachedRetainedFlexStatements)
}

// retainFlexStatementAgainst judges raw against the statements already
// retained for selection, which retained returns, and keeps it. The retained
// set is read once: parsing it from XML twice for every historical report
// cost a minute of CPU and tens of gigabytes of allocation on the live store
// for each day the FX backfill asked for after a restart. The
// daemon passes its content-verified cache (loadCachedRetainedFlexStatements).
func retainFlexStatementAgainst(ctx context.Context, raw []byte, selection flexEvidenceSelection, historical bool, retained func(context.Context) ([]flexstmt.Statement, []string, error)) (flexFetchOutcome, error) {
	statements, err := flexstmt.ParseContext(ctx, raw)
	if err != nil {
		return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonReportInvalid, retryable: true, detail: "Flex report did not match the expected format"}
	}
	var coverageFrom, coverageTo, generated time.Time
	for _, statement := range statements {
		// Use the intersection across returned account statements. It is the
		// range the response proves for every included account, rather than a
		// min/max envelope that could hide a gap.
		if coverageFrom.IsZero() || statement.FromDate.After(coverageFrom) {
			coverageFrom = statement.FromDate
		}
		if coverageTo.IsZero() || statement.ToDate.Before(coverageTo) {
			coverageTo = statement.ToDate
		}
		if statement.WhenGenerated.After(generated) {
			generated = statement.WhenGenerated
		}
	}
	if coverageFrom.IsZero() || coverageTo.IsZero() || coverageFrom.After(coverageTo) || generated.IsZero() {
		return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonReportInvalid, retryable: true, detail: "Flex report did not carry a coverage date"}
	}
	// A report Canary already holds is accepted before any generation check:
	// IBKR re-serves the report it generated last when asked again soon
	// after, and that copy is not stale evidence (otherwise a manual refresh
	// is refused as older than reports of other ranges fetched since, and
	// reports the statement as not yet published).
	dir, err := flexStatementsDirPath()
	if err != nil {
		return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonStorageFailed, retryable: true, detail: "Flex report storage is unavailable"}
	}
	if retainedPath, duplicate, err := findRetainedFlexReportSelected(dir, raw, selection); err != nil {
		return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonStorageFailed, retryable: true, detail: "retained Flex reports could not be verified"}
	} else if duplicate {
		return flexFetchOutcome{Path: retainedPath, CoverageFrom: coverageFrom, CoverageTo: coverageTo, WhenGenerated: generated}, nil
	}
	held, problems, heldErr := retained(ctx)
	_, latestGenerated, evidenceOK := latestFlexEvidenceOf(held, problems, heldErr)
	if historical {
		if heldErr != nil {
			return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonStorageFailed, retryable: true, detail: "historical daily generations could not be verified"}
		}
		for _, incoming := range statements {
			for _, old := range held {
				if old.AccountID == incoming.AccountID && old.FromDate.Equal(incoming.FromDate) && old.ToDate.Equal(incoming.ToDate) && incoming.WhenGenerated.Before(old.WhenGenerated) {
					return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonReportNotReady, retryable: true, detail: "IBKR returned an older daily report generation"}
				}
			}
		}
		evidenceOK = false
	}
	if evidenceOK && generated.Before(latestGenerated) {
		return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonReportNotReady, retryable: true, detail: "IBKR returned an older report generation"}
	}
	digest := sha256.Sum256(raw)
	prefix := "flex-"
	if validFlexQueryFingerprint(selection.ActiveQueryFingerprint) {
		prefix += selection.ActiveQueryFingerprint + "-"
	}
	path := filepath.Join(dir, fmt.Sprintf("%s%s-%x.xml", prefix, time.Now().UTC().Format("20060102-150405.000000000"), digest[:6]))
	if err := stateio.WritePrivateStateAtomic(path, raw); err != nil {
		return flexFetchOutcome{}, &flexFetchFailure{reason: rpc.ReconReportReasonStorageFailed, retryable: true, detail: "Flex report could not be retained"}
	}
	return flexFetchOutcome{Path: path, CoverageFrom: coverageFrom, CoverageTo: coverageTo, WhenGenerated: generated}, nil
}

func findRetainedFlexReportSelected(dir string, raw []byte, selection flexEvidenceSelection) (string, bool, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return "", false, nil
		}
		return "", false, err
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".xml") {
			continue
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return "", false, fmt.Errorf("retained report is a symlink")
		}
		included, err := selection.includesRetainedFlexFile(entry.Name())
		if err != nil {
			return "", false, err
		}
		if !included {
			continue
		}
		// A report of another length cannot be this one; reading it whole
		// only to compare cost the size of the store on every fetch.
		if info, err := entry.Info(); err != nil {
			return "", false, err
		} else if info.Size() != int64(len(raw)) {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			return "", false, err
		}
		if bytes.Equal(data, raw) {
			return path, true, nil
		}
	}
	return "", false, nil
}

func retainedFlexEvidenceSince(ctx context.Context, at time.Time) bool {
	if at.IsZero() {
		return false
	}
	dir, err := flexStatementsDirPath()
	if err != nil {
		return false
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".xml") || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(dir, entry.Name())
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.ModTime().Before(at.Add(-time.Second)) {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		if statements, err := flexstmt.ParseContext(ctx, data); err == nil && len(statements) > 0 {
			return true
		}
	}
	return false
}

// flexServiceCall performs one envelope-returning call. IBKR requires query
// parameters on a GET; flexRawCall refuses redirects and errors never include
// the request URL or parameters.
func flexServiceCall(ctx context.Context, client *http.Client, endpoint string, params url.Values) (*flexServiceEnvelope, error) {
	body, err := flexRawCall(ctx, client, endpoint, params)
	if err != nil {
		return nil, err
	}
	var env flexServiceEnvelope
	if err := xml.Unmarshal(body, &env); err != nil {
		return nil, &flexFetchFailure{reason: rpc.ReconReportReasonResponseInvalid, retryable: true, detail: "IBKR returned an unrecognized Flex response"}
	}
	return &env, nil
}

func flexRawCall(ctx context.Context, client *http.Client, endpoint string, params url.Values) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint+"?"+params.Encode(), nil)
	if err != nil {
		return nil, &flexFetchFailure{reason: rpc.ReconReportReasonResponseInvalid, retryable: true, detail: "Flex request could not be built"}
	}
	req.Header.Set("User-Agent", flexUserAgent)
	if client == nil {
		client = &http.Client{}
	}
	redirectSafe := *client
	redirectSafe.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
		return http.ErrUseLastResponse
	}
	resp, err := redirectSafe.Do(req)
	if err != nil {
		return nil, &flexFetchFailure{reason: rpc.ReconReportReasonNetworkUnavailable, retryable: true, detail: "IBKR Flex service could not be reached"}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		reason := rpc.ReconReportReasonNetworkUnavailable
		if resp.StatusCode == http.StatusTooManyRequests {
			reason = rpc.ReconReportReasonRateLimited
		}
		return nil, &flexFetchFailure{reason: reason, retryable: true, detail: fmt.Sprintf("IBKR Flex service returned HTTP %d", resp.StatusCode)}
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<20))
	if err != nil {
		return nil, &flexFetchFailure{reason: rpc.ReconReportReasonNetworkUnavailable, retryable: true, detail: "IBKR Flex response could not be read"}
	}
	return body, nil
}

func flexEnvelopeFailure(code string) error {
	brokerCode := normalizeFlexBrokerCode(code)
	failure := func(reason string, retryable bool, detail string) error {
		return &flexFetchFailure{reason: reason, brokerCode: brokerCode, retryable: retryable, detail: detail}
	}
	switch brokerCode {
	case "1001", "1003", "1004", "1005", "1006", "1007", "1008":
		return failure(rpc.ReconReportReasonReportNotReady, true, "IBKR has not published the complete report yet")
	case "1009", "1019":
		return failure(rpc.ReconReportReasonServiceBusy, true, "IBKR is still preparing the report")
	case "1018":
		return failure(rpc.ReconReportReasonRateLimited, true, "IBKR Flex request limit was reached")
	case "1010":
		return failure(rpc.ReconReportReasonQueryInvalid, false, "IBKR Flex query type is no longer supported")
	case "1011":
		return failure(rpc.ReconReportReasonServiceInactive, false, "IBKR Flex Web Service is inactive")
	case "1012":
		return failure(rpc.ReconReportReasonTokenExpired, false, "IBKR Flex token has expired")
	case "1013":
		return failure(rpc.ReconReportReasonIPRestricted, false, "IBKR Flex token does not allow this network")
	case "1014", "1016":
		return failure(rpc.ReconReportReasonQueryInvalid, false, "IBKR Flex query is not valid for this account")
	case "1015":
		return failure(rpc.ReconReportReasonTokenInvalid, false, "IBKR Flex token is invalid")
	case "1017":
		return failure(rpc.ReconReportReasonResponseInvalid, true, "IBKR rejected the Flex reference code")
	case "1020":
		return failure(rpc.ReconReportReasonResponseInvalid, true, "IBKR could not validate the Flex request")
	case "1021":
		return failure(rpc.ReconReportReasonReportNotReady, true, "IBKR could not retrieve the Flex report yet")
	case flexCodeTooManyFailures:
		return failure(rpc.ReconReportReasonResponseInvalid, true, "IBKR refused the Flex request after too many failed attempts")
	default:
		return failure(rpc.ReconReportReasonResponseInvalid, true, "IBKR returned an unrecognized Flex status")
	}
}

// flexCodeTooManyFailures is IBKR's "Too many failed attempts": a temporary
// lockout that a new token does not lift. The service also answers it during
// its Saturday maintenance (flexSaturdayMaintenance).
const flexCodeTooManyFailures = "1025"

// flexLockoutWait is the wait after IBKR answers 1025, too many failed
// attempts: asking again soon can only add to the count.
const flexLockoutWait = 6 * time.Hour

// flexCheckRetryWait is the statement check's wait after a failed attempt. On
// a Saturday 1025 is the service's maintenance, which ends within hours, so
// the check keeps its ordinary pace.
func flexCheckRetryWait(brokerCode string, at time.Time) time.Duration {
	if brokerCode == flexCodeTooManyFailures && !flexSaturdayMaintenance(at) {
		return flexLockoutWait
	}
	return flexRetryAfterFail
}

func normalizeFlexBrokerCode(code string) string {
	code = strings.TrimSpace(code)
	if len(code) != 4 {
		return ""
	}
	for i := range len(code) {
		if code[i] < '0' || code[i] > '9' {
			return ""
		}
	}
	return code
}

func flexFailureStatus(err error) (string, bool) {
	if failure, ok := err.(*flexFetchFailure); ok && failure != nil {
		return failure.reason, failure.retryable
	}
	return rpc.ReconReportReasonResponseInvalid, true
}

func flexFailureBrokerCode(err error) string {
	if failure, ok := err.(*flexFetchFailure); ok && failure != nil {
		return normalizeFlexBrokerCode(failure.brokerCode)
	}
	return ""
}

func (s *Server) latestFlexEvidence(ctx context.Context) (coverage, generated time.Time, valid bool) {
	return latestFlexEvidenceOf(s.loadCachedRetainedFlexStatements(ctx))
}

// loadCachedRetainedFlexStatements is the active query's retained statements
// from the daemon's parsed cache; every file is still hashed on each call.
func (s *Server) loadCachedRetainedFlexStatements(ctx context.Context) ([]flexstmt.Statement, []string, error) {
	return s.loadActiveRetainedFlexStatementsContext(ctx, nil)
}

func latestFlexEvidenceOf(statements []flexstmt.Statement, problems []string, err error) (coverage, generated time.Time, valid bool) {
	if err != nil || len(problems) > 0 || len(statements) == 0 {
		return time.Time{}, time.Time{}, false
	}
	for _, statement := range statements {
		if statement.ToDate.After(coverage) {
			coverage = statement.ToDate
		}
		if statement.WhenGenerated.After(generated) {
			generated = statement.WhenGenerated
		}
	}
	coverage, generated = coverage.UTC(), generated.UTC()
	return coverage, generated, !coverage.IsZero() && !generated.IsZero()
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
		status.LastError = flexReasonMessage(status.Reason)
		return status
	}
	status.Configured = strings.TrimSpace(s.cfg.Flex.QueryID) != ""
	if !status.Configured {
		status.State, status.Reason = rpc.ReconReportStateActionRequired, rpc.ReconReportReasonQueryMissing
		status.RetryAutomatic = false
		status.LastError = flexReasonMessage(status.Reason)
		return status
	}
	return s.flex.flexFetch.status(status, evidenceOK, s.flexEvidenceSelection(), now)
}

// status completes the status of a configured check: status carries what the
// store covers, evidenceOK whether it holds an accepted statement at all.
func (st *flexFetchState) status(status rpc.ReconFetchStatus, evidenceOK bool, selection flexEvidenceSelection, now time.Time) rpc.ReconFetchStatus {
	targetDate, firstAttempt := flexDailyWindow(now)
	coverage := status.CoverageTo
	st.mu.Lock()
	persisted, busy := st.state, st.busy
	st.mu.Unlock()
	if !flexFetchStateMatchesSelection(persisted, selection) {
		persisted = flexFetchStateV2{Version: flexFetchStateVersion, QueryFingerprint: selection.ActiveQueryFingerprint}
		busy = false
	}
	status.LastAttempt, status.LastSuccess = persisted.LastAttempt, persisted.LastSuccess
	status.BrokerCode = normalizeFlexBrokerCode(persisted.LastBrokerCode)
	status.Busy = busy
	if busy {
		status.State = rpc.ReconReportStateChecking
		return status
	}
	initialBootstrap := !evidenceOK && persisted.LastSuccess.IsZero()
	manualWindowOpen := !now.Before(firstAttempt) || initialBootstrap
	canCheckNow := func() bool {
		return manualWindowOpen && (persisted.LastAttempt.IsZero() || now.Sub(persisted.LastAttempt) >= flexManualRetryFloor)
	}
	if persisted.LastReason == "" && persisted.TargetDate.Equal(targetDate) && !persisted.LastSuccess.IsZero() && evidenceOK {
		status.State = rpc.ReconReportStateCurrent
		status.CanCheckNow = canCheckNow()
		// Nothing is due until the next session day's statement can exist.
		// Short broker coverage leaves the window open so latch rechecks may
		// still ask for the completed target.
		if !coverage.Before(targetDate) {
			status.NextAttempt = nextFlexDailyWindow(targetDate)
		}
		return status
	}
	if persisted.LastReason != "" {
		status.Reason = persisted.LastReason
		status.RetryAutomatic = persisted.LastRetryable
		status.LastError = flexReasonMessage(status.Reason)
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
				next = persisted.LastAttempt.Add(flexRetryAfterFail)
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

func (s *Server) hasCommittedFlexEvidence() bool {
	if s == nil || s.coreStore == nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), unaryDeadline(rpc.MethodStatusHealth))
	defer cancel()
	_, _, evidenceOK, _ := s.coreStore.StatementCoverage(ctx, s.activeStatementProjectionScope())
	return evidenceOK
}

func flexFetchStateMatchesSelection(state flexFetchStateV2, selection flexEvidenceSelection) bool {
	return state.QueryFingerprint == selection.ActiveQueryFingerprint
}

func flexReasonMessage(reason string) string {
	switch reason {
	case rpc.ReconReportReasonReportNotReady, rpc.ReconReportReasonCoveragePending:
		return "IBKR has not published the complete daily report yet"
	case rpc.ReconReportReasonServiceBusy, rpc.ReconReportReasonRateLimited:
		return "IBKR is temporarily busy"
	case rpc.ReconReportReasonNetworkUnavailable:
		return "IBKR Flex service could not be reached"
	case rpc.ReconReportReasonFlexDisabled:
		return "daily Flex report checks are disabled"
	case rpc.ReconReportReasonQueryMissing, rpc.ReconReportReasonQueryInvalid:
		return "the Flex report query needs attention"
	case rpc.ReconReportReasonTokenMissing, rpc.ReconReportReasonTokenInvalid, rpc.ReconReportReasonTokenExpired:
		return "the Flex token needs attention"
	case rpc.ReconReportReasonIPRestricted:
		return "the Flex token does not allow this network"
	case rpc.ReconReportReasonServiceInactive:
		return "IBKR Flex Web Service is inactive"
	case rpc.ReconReportReasonReportInvalid, rpc.ReconReportReasonResponseInvalid:
		return "the IBKR report response could not be verified"
	case rpc.ReconReportReasonStorageFailed, rpc.ReconReportReasonProjectionFailed, rpc.ReconReportReasonAuthorityUnavailable:
		return "the report could not be processed locally"
	default:
		return ""
	}
}

func loadRetainedFlexStatementsWith(ctx context.Context, checkpoint func(string) error, selection flexEvidenceSelection, prepare func([]string), read func(context.Context, string) ([]flexstmt.Statement, error)) ([]flexstmt.Statement, []string, error) {
	check := func(stage string) error {
		if checkpoint != nil {
			return checkpoint(stage)
		}
		return ctx.Err()
	}
	if err := check("retained_statements_start"); err != nil {
		return nil, nil, err
	}
	dir, err := flexStatementsDirPath()
	if err != nil {
		return nil, nil, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			if prepare != nil {
				prepare(nil)
			}
			return nil, nil, nil
		}
		return nil, nil, err
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if err := check("retained_statements_entries"); err != nil {
			return nil, nil, err
		}
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".xml") {
			continue
		}
		if e.Type()&os.ModeSymlink != 0 {
			return nil, nil, fmt.Errorf("retained statement %q is not a regular non-symlink file", e.Name())
		}
		included, err := selection.includesRetainedFlexFile(e.Name())
		if err != nil {
			return nil, nil, err
		}
		if included {
			names = append(names, e.Name())
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(names))) // timestamped names: newest first
	if prepare != nil {
		prepare(names)
	}
	var out []flexstmt.Statement
	var problems []string
	for _, name := range names {
		if err := check("retained_statement_file"); err != nil {
			return nil, nil, err
		}
		sts, err := read(ctx, filepath.Join(dir, name))
		if err != nil {
			problems = append(problems, fmt.Sprintf("%s: %v", name, err))
			continue
		}
		out = append(out, sts...)
	}
	if err := check("retained_statements_complete"); err != nil {
		return nil, nil, err
	}
	return out, problems, nil
}

// flexLane is the one request lane to IBKR's Flex service. IBKR applies the
// Flex Web Service limit above Canary's query identities, so separate workers
// must still share it.
type flexLane struct {
	mu   sync.Mutex
	next time.Time
}

// flexQuery asks for one inclusive date range of a saved query.
type flexQuery struct {
	From, To           time.Time
	PollAttempts       int
	QueryID, TokenPath string
	// Broker replaces the pacing and the broker call in tests.
	Broker func(ctx context.Context, from, to time.Time, pollAttempts int, queryID, tokenPath string) ([]byte, error)
}

// report fetches one complete report and hands it to use. It holds the lane
// until use returns, so active and candidate work cannot interleave on IBKR's
// shared pacing.
func (l *flexLane) report(ctx context.Context, q flexQuery, use func(raw []byte) error) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	var (
		raw []byte
		err error
	)
	if q.Broker != nil {
		raw, err = q.Broker(ctx, q.From, q.To, q.PollAttempts, q.QueryID, q.TokenPath)
	} else if err = l.paceLocked(ctx); err == nil {
		raw, err = fetchFlexRawDateRangeWithCredentials(ctx, q.From, q.To, q.PollAttempts, q.QueryID, q.TokenPath)
	}
	if err != nil {
		return err
	}
	return use(raw)
}

// paceLocked preserves the token's SendRequest budget across FX, ordinary
// reporting and candidate validation. Generation time counts toward the
// ten-second interval; shutdown cancels wait.
func (l *flexLane) paceLocked(ctx context.Context) error {
	if wait := time.Until(l.next); wait > 0 {
		timer := time.NewTimer(wait)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	l.next = time.Now().Add(10 * time.Second)
	return nil
}
