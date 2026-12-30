// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
)

// attachProposalOpportunityAuthority is the explicit post-publication
// attachment. Server.Start calls it after daemon.db has passed publication and
// opened, but before RPC or broker activity. It never consults legacy files.
func (s *Server) attachProposalOpportunityAuthority(ctx context.Context, core *corestore.Store) error {
	if s == nil || core == nil {
		return fmt.Errorf("proposal/opportunity SQLite authority is unavailable")
	}
	if s.engines.tradeProposals == nil {
		s.installProposalEngine()
	}
	if s.engines.opportunities == nil {
		s.installOpportunityEngine()
	}
	if err := s.engines.tradeProposals.bindCore(ctx, core); err != nil {
		return fmt.Errorf("attach proposal authority: %w", err)
	}
	if err := s.engines.opportunities.bindCore(ctx, core); err != nil {
		return fmt.Errorf("attach opportunity authority: %w", err)
	}
	return nil
}

func (e *proposalEngine) bindCore(ctx context.Context, core *corestore.Store) error {
	snap, events, err := e.store.BindCore(ctx, core)
	if err != nil {
		return err
	}
	ignored := map[string]struct{}{}
	for _, ev := range events {
		if ev.Key == "" {
			continue
		}
		scope := stateio.RecordScope(ev.Broker, ev.AccountID, ev.AccountMode)
		if !brokerScopeConcrete(scope) {
			continue
		}
		switch ev.Type {
		case "ignored":
			ignored[proposallog.IgnoreKey(scope, ev.Key)] = struct{}{}
		case "unignored":
			// An explicit stop request cleared the dismissal; replay in
			// event order so a later re-ignore still wins.
			delete(ignored, proposallog.IgnoreKey(scope, ev.Key))
		}
	}
	if err := restoreCashSweepTrace(ctx, core, &snap); err != nil && e.server != nil && e.server.logger != nil {
		e.server.logger.Warnf("cash sweep decisions not loaded; the first refresh reads them again: %v", err)
	}
	e.mu.Lock()
	if snap.Kind != "" {
		snap.LoadedFromState = true
		e.snapshot = proposalrow.CloneSnapshot(snap)
	}
	e.ignored = ignored
	e.mu.Unlock()
	if e.automatic != nil {
		if err := e.automatic.bindCore(ctx, core); err != nil {
			return fmt.Errorf("attach automatic submission records: %w", err)
		}
	}
	if e.queued != nil {
		e.queued.onSettled(e.Kick)
		if err := e.queued.bindCore(ctx, core); err != nil {
			return fmt.Errorf("attach queued authorisations: %w", err)
		}
	}
	// The sweep's fee rates are evidence, not authority: an unreadable
	// document leaves selection ranking without a fee, as before any WhatIf.
	if err := e.sweepFees.Bind(ctx, core); err != nil && e.server != nil && e.server.logger != nil {
		e.server.logger.Warnf("cash sweep fee rates not loaded: %v", err)
	}
	return nil
}

func (e *opportunityEngine) bindCore(ctx context.Context, core *corestore.Store) error {
	snap, events, err := e.store.BindCore(ctx, core)
	if err != nil {
		return err
	}
	ignored := map[string]struct{}{}
	for _, ev := range events {
		if ev.Type == "ignored" && ev.Key != "" {
			scope := stateio.RecordScope(ev.Broker, ev.AccountID, ev.AccountMode)
			if brokerScopeConcrete(scope) {
				ignored[proposallog.OpportunityIgnoreKey(scope, ev.Key)] = struct{}{}
			}
		}
	}
	e.mu.Lock()
	if snap.Kind != "" {
		snap.LoadedFromState = true
		e.snapshot = cloneOpportunitySnapshot(snap)
	}
	e.ignored = ignored
	e.mu.Unlock()
	return nil
}

func (s *Server) installProposalOutcomeStore() {
	s.engines.proposalOutcomes = proposallog.NewOutcomes(time.Now)
}
