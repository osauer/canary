// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
)

const (
	daemonStateScope          = "daemon"
	stateKindPlatformSettings = "platform_settings"
	stateKindRiskCapital      = "risk_capital"
	stateKindNudges           = "governance_nudges"
	stateKindRulesRegimeStage = "rules_regime_stage"
	stateKindProposalOutcomes = "proposal_outcomes"

	coreEventCapital          = "capital_event"
	coreEventRiskPolicy       = "risk_policy_event"
	coreEventRegimeDecision   = "regime_decision"
	coreEventStressDecision   = "stress_decision"
	coreEventRuleTransition   = "rule_transition"
	coreEventProposalOutcome  = "proposal_outcome"
	coreEventPlatformSettings = "platform_settings_update"
	coreEventActionRecord     = "record"
	coreEventActionUpdate     = "update"
	coreEventOriginDaemon     = "daemon_internal"
)

func coreEventKey(prefix string, at time.Time, payload []byte, ordinal int) string {
	digest := sha256.Sum256(payload)
	return fmt.Sprintf("%s:%020d:%06d:%s", prefix, at.UTC().UnixNano(), ordinal, hex.EncodeToString(digest[:8]))
}

func coreStoreEventKey(ctx context.Context, core *corestore.Store, prefix string, at time.Time, payload []byte, offset int) (string, error) {
	head, err := core.AuthorityHead(ctx)
	if err != nil {
		return "", err
	}
	return coreEventKey(prefix, at, payload, int(head.LastEventSeq)+offset+1), nil
}

func loadAllCoreEvents(ctx context.Context, core *corestore.Store, eventType string) ([]corestore.EventRecord, error) {
	var out []corestore.EventRecord
	var after int64
	for {
		page, err := core.LoadEvents(ctx, corestore.EventQuery{
			ScopeKey: daemonStateScope, Type: eventType, AfterEventSeq: after, Limit: 10000,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < 10000 {
			return out, nil
		}
		after = page[len(page)-1].EventSeq
	}
}

// bindAuthoritativeDaemonState is called by Start after the daemon owns the
// process/state locks and before it publishes a socket or touches the broker.
// Every attached store replaces any value loaded by a legacy test/import
// helper and from this point onward has no file fallback.
func (s *Server) bindAuthoritativeDaemonState(ctx context.Context, core *corestore.Store) error {
	if s == nil || core == nil {
		return fmt.Errorf("daemon SQLite authority is unavailable")
	}
	s.coreStore = core
	if s.policies.platformSettings == nil {
		s.policies.platformSettings = &platformSettingsStore{data: platformSettingsData{Version: platformSettingsDocVersion}}
	}
	if err := s.policies.platformSettings.bindCore(ctx, core); err != nil {
		return err
	}
	if s.orders.orderStaging == nil {
		s.orders.orderStaging = &orderStagingStore{}
	}
	if err := s.orders.orderStaging.bindCore(ctx, core); err != nil {
		// A staging record this build cannot read stops staging, not the
		// daemon: the switch is never guessed.
		s.orders.orderStaging.mu.Lock()
		s.orders.orderStaging.unreadable = err
		s.orders.orderStaging.mu.Unlock()
		s.warnf("order staging is unavailable: its stored record cannot be read: %v", err)
	}

	if s.policies.riskCapital == nil {
		s.policies.riskCapital = &riskCapitalStore{now: s.now}
	}
	if err := s.policies.riskCapital.bindCore(ctx, core); err != nil {
		return err
	}
	if s.policies.nudges == nil {
		s.policies.nudges = &nudgeStateStore{now: s.now}
	}
	if err := s.policies.nudges.bindCore(ctx, core); err != nil {
		return err
	}
	s.policies.riskCapital.nudges = s.policies.nudges
	s.policies.riskCapital.observeConfirmedFlows = s.observeConfirmedFlows
	if err := s.flex.flexFetch.bindCore(ctx, core); err != nil {
		return err
	}
	if err := s.accounts.dailyPnLObservations.bindCore(ctx, core); err != nil {
		return err
	}
	if err := s.accounts.dailyPnLCloseCaptures.bindCore(ctx, core); err != nil {
		return err
	}
	if err := s.accounts.accountIntraday.bindCore(ctx, core); err != nil {
		return err
	}
	if err := s.orders.brokerPermissions.bindCore(ctx, core); err != nil {
		return err
	}
	if err := s.accounts.pushDeliveryProof.bindCore(ctx, core); err != nil {
		if !errors.Is(err, errPushDeliveryProofDiscarded) {
			return err
		}
		s.warnf("push delivery proof: %v", err)
	}
	if err := s.bindRulesRegimeStage(ctx, core); err != nil {
		return err
	}
	markouts, err := bindSetupMarkoutStore(ctx, core, s.setupMarkoutNow())
	if err != nil {
		return err
	}
	s.setups.setupMarkouts = newSetupMarkoutRuntime(markouts)
	fillQuotes, err := bindFillQuoteRuntime(ctx, core)
	if err != nil {
		return err
	}
	s.accounts.fillQuotes = fillQuotes
	if err := s.bindDecisionStores(ctx, core); err != nil {
		return err
	}
	// Policy source remains operator TOML, but its status transitions are
	// journaled only after the SQLite risk-capital authority is installed.
	if s.policies.riskPolicies != nil {
		s.policies.riskPolicies.reload()
	}
	return nil
}

func (s *Server) bindDecisionStores(ctx context.Context, core *corestore.Store) error {
	if s.regime.regimeDecisions == nil {
		s.regime.regimeDecisions = &regimeDecisionJournal{}
	}
	if s.regime.stressDecisions == nil {
		s.regime.stressDecisions = &stressDecisionJournal{}
	}
	if s.engines.proposalOutcomes == nil {
		s.engines.proposalOutcomes = &proposalOutcomeStore{}
	}
	s.regime.regimeDecisions.core = core
	s.regime.stressDecisions.core = core
	s.engines.proposalOutcomes.core = core
	s.engines.proposalOutcomes.mu.Lock()
	keys, err := s.engines.proposalOutcomes.loadOutcomeKeysLocked()
	if err == nil {
		s.engines.proposalOutcomes.outcomeKeys = keys
	}
	s.engines.proposalOutcomes.mu.Unlock()
	if err != nil {
		return fmt.Errorf("load proposal outcomes from SQLite: %w", err)
	}
	// Force an early read of each fresh-epoch decision stream so corrupt
	// payloads fail startup rather than appearing as a partial history later.
	for _, kind := range []string{coreEventRegimeDecision, coreEventRuleTransition, coreEventStressDecision} {
		if _, err := loadAllCoreEvents(ctx, core, kind); err != nil {
			return fmt.Errorf("load %s events from SQLite: %w", kind, err)
		}
	}
	return nil
}
