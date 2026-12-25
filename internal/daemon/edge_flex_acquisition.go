// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/decisioncloses"
	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

const (
	edgeFlexAcquisitionStateKind = "edge_flex_acquisition"
	edgeFlexAcquisitionVersion   = 2
	edgeFlexChunkCount           = 4
	edgeFlexPace                 = time.Minute
	edgeFlexRetryAfter           = 30 * time.Minute
	edgeFlexSchemaBasis          = "daily-window-v1"
	edgeFlexReceiptMaxAge        = 24 * time.Hour
	edgeFlexReceiptMaxSpan       = 2 * time.Hour
	// Initial execution-detail ranges are materially heavier than the daily
	// 35-day refresh. Keep the same ten-second cadence but allow 15 minutes
	// before falling back to the durable retry schedule.
	edgeFlexPollAttempts = 90
)

type edgeFlexAcquisition struct {
	Version              int       `json:"version"`
	ScopeFingerprint     string    `json:"scope_fingerprint"`
	QueryFingerprint     string    `json:"query_fingerprint,omitempty"`
	SchemaFingerprint    string    `json:"schema_fingerprint,omitempty"`
	SchemaBasis          string    `json:"schema_basis,omitempty"`
	AnchorDate           time.Time `json:"anchor_date,omitzero"`
	NextChunk            int       `json:"next_chunk"`
	NextAttempt          time.Time `json:"next_attempt,omitzero"`
	LastReason           string    `json:"last_reason,omitempty"`
	LastFullRevalidation time.Time `json:"last_full_revalidation,omitzero"`
}

type edgeFlexAcquisitionProgress struct {
	Pending              bool
	State                string
	Reason               string
	LastFullRevalidation time.Time
}

// advanceEdgeFlexAcquisition performs at most one broker request. Four
// durable date chunks cover the inclusive trailing 365 days; completion of a
// chunk is committed before the next one is scheduled, so a daemon restart
// resumes rather than restarts the backfill.
func (s *Server) advanceEdgeFlexAcquisition(ctx context.Context, scopeFingerprint string) (edgeFlexAcquisitionProgress, error) {
	progress := edgeFlexAcquisitionProgress{State: rpc.EdgeStateBackfilling, Reason: "statement_backfill_pending"}
	state, err := s.loadEdgeFlexAcquisition(ctx)
	if err != nil {
		return progress, err
	}
	now := s.edgeNow()
	queryFingerprint := ""
	if s.cfg != nil {
		queryFingerprint = flexstatements.QueryFingerprint(s.cfg.Flex.QueryID)
	}
	schemaFingerprint, schemaObservedAt, err := s.latestReportingSchemaEvidence(ctx)
	if err != nil {
		return progress, err
	}
	if state.ScopeFingerprint != scopeFingerprint || state.QueryFingerprint != queryFingerprint {
		state = edgeFlexAcquisition{
			Version:           edgeFlexAcquisitionVersion,
			ScopeFingerprint:  scopeFingerprint,
			QueryFingerprint:  queryFingerprint,
			SchemaFingerprint: schemaFingerprint,
			SchemaBasis:       edgeFlexSchemaBasis,
		}
	} else {
		if state.SchemaBasis != edgeFlexSchemaBasis {
			receiptAt, proved, receiptErr := s.recentCompletedEdgeFlexReceipt(ctx, queryFingerprint, schemaObservedAt, now)
			if receiptErr != nil {
				return progress, receiptErr
			}
			if proved {
				state = edgeFlexAcquisition{
					Version: edgeFlexAcquisitionVersion, ScopeFingerprint: scopeFingerprint,
					QueryFingerprint: queryFingerprint, SchemaFingerprint: schemaFingerprint,
					SchemaBasis: edgeFlexSchemaBasis, LastFullRevalidation: receiptAt,
				}
				if err := s.saveEdgeFlexAcquisition(ctx, state); err != nil {
					return progress, err
				}
			}
		}
		if edgeFlexSchemaChanged(state, schemaFingerprint) {
			state = edgeFlexAcquisition{
				Version:           edgeFlexAcquisitionVersion,
				ScopeFingerprint:  scopeFingerprint,
				QueryFingerprint:  queryFingerprint,
				SchemaFingerprint: schemaFingerprint,
				SchemaBasis:       edgeFlexSchemaBasis,
			}
		} else if state.LastFullRevalidation.IsZero() && state.SchemaFingerprint == "" {
			state.SchemaFingerprint = schemaFingerprint
			state.SchemaBasis = edgeFlexSchemaBasis
		}
	}
	progress.LastFullRevalidation = state.LastFullRevalidation
	fullDue := state.LastFullRevalidation.IsZero() || now.Sub(state.LastFullRevalidation) >= decisioncloses.FullRevalidateAfter
	if !fullDue {
		return progress, nil
	}
	progress.Pending = true
	if state.AnchorDate.IsZero() {
		state.AnchorDate = flexstatements.LatestCompletedDate(now)
		state.NextChunk = 0
		state.NextAttempt = time.Time{}
		state.LastReason = ""
		if err := s.saveEdgeFlexAcquisition(ctx, state); err != nil {
			return progress, err
		}
	}
	if !state.NextAttempt.IsZero() && now.Before(state.NextAttempt) {
		progress.Reason = firstNonEmptyEdgeReason(state.LastReason, "statement_backfill_paced")
		s.scheduleEdgeRebuildAfter(state.NextAttempt.Sub(now))
		return progress, nil
	}
	if s.flex.flexFetch.Busy() {
		progress.Reason = "statement_fetch_busy"
		s.scheduleEdgeRebuildAfter(edgeFlexPace)
		return progress, nil
	}
	ranges := edgeFlexRanges(state.AnchorDate)
	if state.NextChunk < 0 || state.NextChunk >= len(ranges) {
		return progress, fmt.Errorf("invalid Edge Flex acquisition chunk %d", state.NextChunk)
	}
	current := ranges[state.NextChunk]
	var outcome flexstatements.Outcome
	if s.testSeams.edgeFlexFetchRangeFn != nil {
		outcome, err = s.testSeams.edgeFlexFetchRangeFn(ctx, current.From, current.To)
	} else {
		outcome, err = s.fetchFlexDateRangeWithPollAttempts(ctx, current.From, current.To, edgeFlexPollAttempts, true)
	}
	if err == nil && !flexOutcomeCoversRange(outcome, current) {
		err = &flexfetch.Failure{Reason: rpc.ReconReportReasonReportNotReady, Retryable: true, Detail: "IBKR Flex response did not prove the requested date range"}
	}
	if err == nil {
		err = s.projectRetainedStatements(ctx, "Edge statement projection refresh")
	}
	if err != nil {
		reason, retryable := flexfetch.FailureStatus(err)
		state.LastReason = reason
		state.NextAttempt = time.Time{}
		if retryable {
			state.NextAttempt = now.Add(edgeFlexRetryAfter)
			progress.State = rpc.EdgeStateBackfilling
			s.scheduleEdgeRebuildAfter(edgeFlexRetryAfter)
		} else {
			progress.State = rpc.EdgeStateActionRequired
		}
		progress.Reason = reason
		if saveErr := s.saveEdgeFlexAcquisition(context.WithoutCancel(ctx), state); saveErr != nil {
			return progress, saveErr
		}
		return progress, nil
	}

	state.NextChunk++
	state.LastReason = ""
	if state.NextChunk < edgeFlexChunkCount {
		state.NextAttempt = now.Add(edgeFlexPace)
		progress.Reason = "statement_backfill_paced"
		if err := s.saveEdgeFlexAcquisition(context.WithoutCancel(ctx), state); err != nil {
			return progress, err
		}
		s.scheduleEdgeRebuildAfter(edgeFlexPace)
		return progress, nil
	}
	state.LastFullRevalidation = now
	schemaFingerprint, err = s.latestReportingSchemaFingerprint(ctx)
	if err != nil {
		return progress, err
	}
	state.SchemaFingerprint = schemaFingerprint
	state.SchemaBasis = edgeFlexSchemaBasis
	state.AnchorDate = time.Time{}
	state.NextChunk = 0
	state.NextAttempt = time.Time{}
	progress.Pending = false
	progress.Reason = ""
	progress.LastFullRevalidation = now
	if err := s.saveEdgeFlexAcquisition(context.WithoutCancel(ctx), state); err != nil {
		return progress, err
	}
	return progress, nil
}

func flexOutcomeCoversRange(outcome flexstatements.Outcome, requested edgeFlexRange) bool {
	from := marketcal.UTCDay(outcome.CoverageFrom)
	to := marketcal.UTCDay(outcome.CoverageTo)
	return !from.IsZero() && !to.IsZero() && !from.After(marketcal.UTCDay(requested.From)) && !to.Before(marketcal.UTCDay(requested.To))
}

type edgeFlexRange struct {
	From time.Time
	To   time.Time
}

func edgeFlexRanges(anchor time.Time) []edgeFlexRange {
	anchor = marketcal.UTCDay(anchor)
	start := anchor.AddDate(0, 0, -364)
	sizes := [...]int{92, 91, 91, 91}
	ranges := make([]edgeFlexRange, 0, len(sizes))
	cursor := start
	for _, size := range sizes {
		to := cursor.AddDate(0, 0, size-1)
		ranges = append(ranges, edgeFlexRange{From: cursor, To: to})
		cursor = to.AddDate(0, 0, 1)
	}
	return ranges
}

func (s *Server) loadEdgeFlexAcquisition(ctx context.Context) (edgeFlexAcquisition, error) {
	out := edgeFlexAcquisition{Version: edgeFlexAcquisitionVersion}
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, edgeFlexAcquisitionStateKind)
	if err != nil || !ok {
		return out, err
	}
	if err := json.Unmarshal(doc.JSON, &out); err != nil {
		return out, fmt.Errorf("decode Edge Flex acquisition: %w", err)
	}
	if out.Version != 1 && out.Version != edgeFlexAcquisitionVersion {
		return out, fmt.Errorf("unsupported Edge Flex acquisition version")
	}
	// Version 1 had no observed-schema binding. Leaving the new field empty
	// deliberately makes a completed v1 acquisition due once current report
	// evidence is available.
	out.Version = edgeFlexAcquisitionVersion
	return out, nil
}

func (s *Server) saveEdgeFlexAcquisition(ctx context.Context, state edgeFlexAcquisition) error {
	state.Version = edgeFlexAcquisitionVersion
	raw, err := json.Marshal(state)
	if err != nil {
		return err
	}
	return s.replaceEdgeStateDocument(ctx, edgeFlexAcquisitionStateKind, raw)
}

func (s *Server) scheduleEdgeRebuildAfter(delay time.Duration) {
	if delay < 0 {
		delay = 0
	}
	if s.testSeams.edgeScheduleRebuildFn != nil {
		s.testSeams.edgeScheduleRebuildFn(delay)
		return
	}
	s.mu.Lock()
	ctx := s.serverCtx
	s.mu.Unlock()
	if ctx == nil {
		return
	}
	s.background.start(ctx, func(ctx context.Context) {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		select {
		case <-ctx.Done():
		case <-timer.C:
			s.kickEdgeRebuild()
		}
	})
}

func firstNonEmptyEdgeReason(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func edgeFlexSchemaChanged(state edgeFlexAcquisition, current string) bool {
	return current != "" && !state.LastFullRevalidation.IsZero() && state.AnchorDate.IsZero() && state.SchemaFingerprint != current
}

// recentCompletedEdgeFlexReceipt proves a just-completed four-chunk acquisition
// from query-bound projection metadata. It is used only to migrate schema-basis
// semantics without repeating broker work; ranges that predate the current
// schema evidence, are stale, partial, or widely separated never qualify.
func (s *Server) recentCompletedEdgeFlexReceipt(ctx context.Context, queryFingerprint string, schemaObservedAt, now time.Time) (time.Time, bool, error) {
	if s == nil || s.coreStore == nil || queryFingerprint == "" || schemaObservedAt.IsZero() {
		return time.Time{}, false, nil
	}
	records, err := s.coreStore.LoadStatementRecords(ctx, s.activeStatementProjectionScope(), []string{corestore.StatementRecordMetadata}, flexstatements.MaxRows)
	if err != nil {
		return time.Time{}, false, err
	}
	if len(records) == flexstatements.MaxRows {
		return time.Time{}, false, fmt.Errorf("edge Flex receipt projection exceeds supported size")
	}
	want := edgeFlexRanges(flexstatements.LatestCompletedDate(now))
	generations := make([]time.Time, len(want))
	for _, record := range records {
		var item flexstatements.Metadata
		if err := json.Unmarshal(record.RawJSON, &item); err != nil || item.Version != flexstatements.ProjectionVersion {
			return time.Time{}, false, fmt.Errorf("decode edge Flex receipt metadata projection")
		}
		if item.QueryFingerprint != queryFingerprint {
			continue
		}
		for i, expected := range want {
			if marketcal.UTCDay(item.FromDate).Equal(expected.From) && marketcal.UTCDay(item.ToDate).Equal(expected.To) && record.GeneratedAt.After(generations[i]) {
				generations[i] = record.GeneratedAt.UTC()
			}
		}
	}
	oldest, newest := time.Time{}, time.Time{}
	for _, generated := range generations {
		if generated.IsZero() {
			return time.Time{}, false, nil
		}
		if oldest.IsZero() || generated.Before(oldest) {
			oldest = generated
		}
		if generated.After(newest) {
			newest = generated
		}
	}
	if oldest.Before(schemaObservedAt) || newest.After(now.Add(5*time.Minute)) || now.Sub(newest) > edgeFlexReceiptMaxAge || newest.Sub(oldest) > edgeFlexReceiptMaxSpan {
		return time.Time{}, false, nil
	}
	return newest, true, nil
}
