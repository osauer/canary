// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexfetch"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/fxcontrib"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
)

// fxStatements binds reads to the accepted, active-query inventory and current
// account. Neither uploaded files nor unaccepted disk bytes certify FX values.
func (s *Server) fxStatements(ctx context.Context) ([]flexstmt.Statement, error) {
	if s == nil || s.cfg == nil || s.coreStore == nil || !s.cfg.Flex.Enabled {
		return nil, fmt.Errorf("reporting_authority_unavailable")
	}
	scope := s.currentBrokerStateScope()
	selection := s.flexEvidenceSelection()
	if !brokerScopeConcrete(scope) || !flexstatements.ValidQueryFingerprint(selection.ActiveQueryFingerprint) {
		return nil, fmt.Errorf("reporting_scope_unavailable")
	}
	accepted, err := s.flex.retainedFlex.Accepted(ctx, s.coreStore, selection)
	if err != nil {
		return nil, err
	}
	defer accepted.Close()
	out, err := accepted.Parse(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("accepted_statement_invalid")
	}
	if !accepted.Current(ctx) || selection != s.flexEvidenceSelection() || !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		return nil, fxcontrib.ErrAuthorityChanged
	}
	out, _ = flexstatements.ForAccount(out, scope)
	return out, nil
}

func (s *Server) handleFX(ctx context.Context) (*rpc.FXResult, error) {
	now := time.Now()
	if s != nil && s.now != nil {
		now = s.now()
	}
	rows, err := s.fxStatements(ctx)
	result := fxcontrib.Build(rows, now)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		result.State = "unavailable"
		result.Reason = err.Error()
	}
	if s != nil {
		result.Backfill.Running, result.Backfill.Reason = s.flex.fxBackfill.Progress()
	}
	return &result, rpc.ValidateFXResult(result)
}

// startFXWorker starts the backfill worker, or wakes the running one.
func (s *Server) startFXWorker(ctx context.Context) {
	if s == nil || s.cfg == nil || !s.cfg.Flex.Enabled || ctx == nil {
		return
	}
	s.flex.fxBackfill.Start(ctx, fxcontrib.BackfillDeps{
		Go: s.bgWG.Go,
		Now: func() time.Time {
			if s.now != nil {
				return s.now()
			}
			return time.Now()
		},
		Query:      func() string { return s.flexEvidenceSelection().ActiveQueryFingerprint },
		Statements: s.fxStatements,
		Refresh:    s.refreshStatementProjection,
		Fetch: func(ctx context.Context, from, to time.Time) error {
			_, err := s.fetchFXStatement(ctx, from, to)
			return err
		},
		Warnf:  s.warnf,
		Debugf: s.debugf,
	})
}

// fetchFXStatement retains only a broker-authenticated response matching
// the requested historical range. It serializes on the same lane as ordinary Flex fetches.
func (s *Server) fetchFXStatement(ctx context.Context, from, to time.Time) (flexstatements.Outcome, error) {
	if from.IsZero() || to.IsZero() || from.After(to) || int(to.Sub(from)/(24*time.Hour))+1 > 365 {
		return flexstatements.Outcome{}, &flexfetch.Failure{Reason: rpc.ReconReportReasonQueryInvalid, Detail: "historical FX request range invalid"}
	}
	query := s.cfg.Flex.QueryID
	var outcome flexstatements.Outcome
	err := s.flex.lane.Report(ctx, flexfetch.Query{From: from, To: to, PollAttempts: flexfetch.PollAttempts, QueryID: query, TokenPath: s.cfg.Flex.TokenPath, Broker: s.testSeams.flexRawDateRangeLockedFn}, func(raw []byte) error {
		rows, err := flexstmt.Parse(raw)
		if err != nil {
			return &flexfetch.Failure{Reason: rpc.ReconReportReasonReportInvalid, Detail: "daily FX report could not be parsed"}
		}
		for _, row := range rows {
			if !row.FromDate.Equal(from) || !row.ToDate.Equal(to) {
				return &flexfetch.Failure{Reason: rpc.ReconReportReasonReportInvalid, Detail: "historical FX report does not match requested range"}
			}
		}
		outcome, err = flexstatements.Retain(ctx, raw, flexstatements.Selection{ActiveQueryFingerprint: flexstatements.QueryFingerprint(query)}, true, s.loadCachedRetainedFlexStatements)
		return err
	})
	return outcome, err
}

func (s *Server) handleFXBackfill(ctx context.Context) (*rpc.FXResult, error) {
	if s.serverCtx == nil || s.serverCtx.Err() != nil {
		return nil, fmt.Errorf("daemon lifecycle unavailable")
	}
	s.startFXWorker(s.serverCtx)
	return s.handleFX(ctx)
}
