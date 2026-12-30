// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/osauer/canary/v5/internal/core"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/decisioncloses"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/scorecard"
)

// The decision scorecard (internal-docs/design/decision-scorecard.md): an
// append-only ledger of position changes per sleeve in daemon.db, a bounded
// history cache, and the evaluation the read serves. The worker owns every
// write; the read returns the saved publication.
const (
	scorecardLedgerScopePrefix    = "scorecard/ledger/"
	scorecardDecisionKind         = "scorecard.decision.v1"
	scorecardSource               = "scorecard"
	scorecardBarsStateKind        = "scorecard_bars"
	scorecardPublicationStateKind = "scorecard_publication"

	// scorecardPublicationVersion 4 reads an option close to close from its
	// statement mark on the entry day, with the wrapper interval over runs
	// and the no-skill band beside realised-vs-implied; an older publication
	// read the option from its fill, or the week-cluster gate before that,
	// and is not served.
	scorecardPublicationVersion = 4

	scorecardLedgerPage = 10000
)

type scorecardPublication struct {
	Version             int                 `json:"version"`
	ScopeFingerprint    string              `json:"scope_fingerprint"`
	EvidenceFingerprint string              `json:"evidence_fingerprint,omitempty"`
	Result              rpc.ScorecardResult `json:"result"`
	UpdatedAt           time.Time           `json:"updated_at"`
}

func (s *Server) startScorecardWorker(ctx context.Context) {
	if s == nil || ctx == nil {
		return
	}
	s.mu.Lock()
	if s.edge.scorecardWake != nil {
		s.mu.Unlock()
		return
	}
	s.edge.scorecardWake = make(chan struct{}, 1)
	wake := s.edge.scorecardWake
	s.edge.scorecardWorkerWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.edge.scorecardWorkerWG.Done()
		ticker := time.NewTicker(decisioncloses.ScorecardPassInterval)
		defer ticker.Stop()
		for {
			s.edge.scorecardBusy.Store(true)
			if err := s.rebuildScorecard(ctx); err != nil && ctx.Err() == nil {
				s.warnf("decision scorecard pass failed: %v", err)
				s.publishScorecardState(context.WithoutCancel(ctx), rpc.ScorecardStateUnavailable, "authority_unavailable")
			}
			s.edge.scorecardBusy.Store(false)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			case <-wake:
			}
		}
	}()
}

func (s *Server) kickScorecardRebuild() {
	if s == nil {
		return
	}
	s.mu.Lock()
	wake := s.edge.scorecardWake
	s.mu.Unlock()
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

// rebuildScorecard is one pass: derive the ledger from the retained
// statements, append what is new, fetch the history still missing within the
// budget, evaluate and save the publication.
func (s *Server) rebuildScorecard(ctx context.Context) error {
	if s == nil || s.coreStore == nil {
		return fmt.Errorf("scorecard SQLite authority is unavailable")
	}
	if !s.flexQueryConfigured() && !s.simulatorLocalStatementsLoaded(ctx) {
		return s.publishScorecardState(ctx, rpc.ScorecardStateUnavailable, "flex_configuration_required")
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return s.publishScorecardState(ctx, rpc.ScorecardStateUnavailable, "account_scope_unavailable")
	}
	scopeFingerprint := edgeScopeFingerprint(scope)
	loadCtx, cancel := context.WithTimeout(ctx, edgeStatementLoadTimeout)
	projected, err := s.loadEdgeProjectionEvidence(loadCtx, scope, scopeFingerprint)
	cancel()
	if err != nil {
		return err
	}
	if len(projected.Statements) == 0 {
		return s.saveScorecardPublication(ctx, scorecardPublication{ScopeFingerprint: scopeFingerprint, Result: scorecardStateOnlyResult(rpc.ScorecardStateBackfilling, "statement_account_pending")})
	}
	base := flexstatements.BaseCurrency(projected.Statements)
	evidence, err := edgecore.PositionChanges(projected.Statements, base)
	if err != nil {
		return err
	}
	localEvents, localProposals, _ := s.edgeProtectionEvidence(ctx, scope)
	ledger, skipped := scorecard.BuildLedger(evidence, scorecardSleeveResolver(localEvents, localProposals))
	ledgerScope := scorecardLedgerScopePrefix + scopeFingerprint
	persisted, err := s.loadScorecardLedger(ctx, ledgerScope)
	if err != nil {
		return err
	}
	if err := s.appendScorecardDecisions(ctx, ledgerScope, persisted, ledger); err != nil {
		return err
	}
	current := map[string]bool{}
	for _, d := range ledger {
		current[d.ID] = true
	}
	superseded := 0
	for id := range persisted {
		if !current[id] {
			superseded++
		}
	}

	now := s.edgeNow()
	cache, err := s.loadScorecardBarCache(ctx)
	if err != nil {
		return err
	}
	if cache.ScopeFingerprint != scopeFingerprint {
		cache = decisioncloses.NewScorecardCloses()
		cache.ScopeFingerprint = scopeFingerprint
	}
	sectorFunds, sectorNames := scorecardSectorMap(ledger, nil)
	pending, err := cache.Fill(ctx, ledger, sectorFunds, now, decisioncloses.ScorecardReads{Contract: s.fetchEdgeBars, Symbol: s.fetchEdgeMarketBars, Save: s.saveScorecardBarCache, Warnf: s.warnf})
	if err != nil {
		return err
	}
	history, state := decisioncloses.ScorecardHistory(cache, pending)
	history.SectorFunds, history.SectorNames = sectorFunds, sectorNames
	result := scorecard.Evaluate(scorecard.Input{
		AsOf: now, EvidenceTo: scorecardEvidenceTo(projected), BaseCurrency: base, Decisions: ledger, History: history,
		Marks: evidence.Marks, Events: evidence.Events, Costs: s.scorecardFillCosts(ledger), Skipped: skipped, Superseded: superseded, HistoryState: state,
	})
	switch {
	case pending > 0:
		result.State, result.Reason = rpc.ScorecardStateBackfilling, "history_backfill_pending"
	case len(state.Failures) > 0 || state.Missing > 0:
		result.Reason = "history_partial"
	}
	if !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		return nil
	}
	return s.saveScorecardPublication(ctx, scorecardPublication{ScopeFingerprint: scopeFingerprint, EvidenceFingerprint: projected.Fingerprint, Result: result})
}

func scorecardEvidenceTo(projected flexstatements.Evidence) time.Time {
	var out time.Time
	for _, statement := range projected.Statements {
		if statement.ToDate.After(out) {
			out = statement.ToDate
		}
	}
	return out
}

// loadScorecardLedger returns the persisted decision ids for one scope.
func (s *Server) loadScorecardLedger(ctx context.Context, scopeKey string) (map[string]bool, error) {
	out := map[string]bool{}
	var after int64
	for {
		page, err := s.coreStore.ListObservations(ctx, corestore.ObservationQuery{ScopeKey: scopeKey, Source: scorecardSource, Kind: scorecardDecisionKind, AfterObservationID: after, Limit: scorecardLedgerPage})
		if err != nil {
			return nil, fmt.Errorf("load scorecard ledger: %w", err)
		}
		for _, row := range page {
			var d scorecard.Decision
			if err := json.Unmarshal(row.Payload, &d); err != nil {
				return nil, fmt.Errorf("decode scorecard decision %d: %w", row.ID, err)
			}
			out[d.ID] = true
			after = max(after, row.ID)
		}
		if len(page) < scorecardLedgerPage {
			return out, nil
		}
	}
}

// appendScorecardDecisions appends the decisions not yet persisted, in ledger
// order, as immutable non-decision observations. Known ids are never
// rewritten.
func (s *Server) appendScorecardDecisions(ctx context.Context, scopeKey string, known map[string]bool, ledger []scorecard.Decision) error {
	var inputs []corestore.ObservationInput
	for _, d := range ledger {
		if known[d.ID] {
			continue
		}
		payload, err := json.Marshal(d)
		if err != nil {
			return err
		}
		inputs = append(inputs, corestore.ObservationInput{ScopeKey: scopeKey, Source: scorecardSource, Kind: scorecardDecisionKind, ObservedAt: d.ExecutedAt, ContentType: "application/json", Payload: payload, DecisionEligible: false})
		known[d.ID] = true
	}
	for start := 0; start < len(inputs); start += 500 {
		end := min(len(inputs), start+500)
		if _, err := s.coreStore.AppendObservations(ctx, inputs[start:end]); err != nil {
			return fmt.Errorf("append scorecard ledger: %w", err)
		}
	}
	return nil
}

func (s *Server) loadScorecardBarCache(ctx context.Context) (decisioncloses.ScorecardCloses, error) {
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, scorecardBarsStateKind)
	if err != nil || !ok {
		return decisioncloses.NewScorecardCloses(), err
	}
	return decisioncloses.DecodeScorecardCloses(doc.JSON)
}

func (s *Server) saveScorecardBarCache(ctx context.Context, cache decisioncloses.ScorecardCloses) error {
	raw, err := cache.Encode()
	if err != nil {
		return err
	}
	return s.replaceEdgeStateDocument(ctx, scorecardBarsStateKind, raw)
}

func (s *Server) loadScorecardPublication(ctx context.Context) (scorecardPublication, bool, error) {
	doc, ok, err := s.coreStore.NewestStateDocument(ctx, stateio.DaemonStateScope, scorecardPublicationStateKind)
	if err != nil || !ok {
		return scorecardPublication{}, ok, err
	}
	var out scorecardPublication
	if err := json.Unmarshal(doc.JSON, &out); err != nil {
		return out, false, fmt.Errorf("decode scorecard publication: %w", err)
	}
	if out.Version != scorecardPublicationVersion {
		return scorecardPublication{}, false, nil
	}
	return out, true, nil
}

func (s *Server) saveScorecardPublication(ctx context.Context, publication scorecardPublication) error {
	publication.Version = scorecardPublicationVersion
	publication.UpdatedAt = s.edgeNow()
	if publication.Result.AsOf.IsZero() {
		publication.Result.AsOf = publication.UpdatedAt
	}
	raw, err := json.Marshal(publication)
	if err != nil {
		return err
	}
	return s.replaceEdgeStateDocument(ctx, scorecardPublicationStateKind, raw)
}

func (s *Server) publishScorecardState(ctx context.Context, state, reason string) error {
	if s == nil || s.coreStore == nil {
		return nil
	}
	publication, ok, _ := s.loadScorecardPublication(ctx)
	if !ok {
		publication = scorecardPublication{Result: scorecardStateOnlyResult(state, reason)}
	} else {
		publication.Result.State, publication.Result.Reason = state, reason
	}
	return s.saveScorecardPublication(ctx, publication)
}

func scorecardStateOnlyResult(state, reason string) rpc.ScorecardResult {
	return rpc.ScorecardResult{
		SchemaVersion: scorecard.SchemaVersion, State: state, Reason: reason, PrimaryHorizon: scorecard.PrimaryHorizon, Horizons: append([]int(nil), scorecard.Horizons[:]...),
		Sleeves: []rpc.ScorecardSleeve{}, Decisions: []rpc.ScorecardDecision{},
		Coverage: rpc.ScorecardCoverage{RuleOriginated: map[string]int{}, Skipped: map[string]int{}, ScoredByHorizon: map[int]int{}, UnknownByReason: map[string]int{}},
		History:  rpc.ScorecardHistory{MarketSymbol: "SPY"}, NotExecution: true,
	}
}

// scorecardSleeveResolver reads Canary's own order journal and proposal
// records: a fill whose execution the journal matches to a protection or
// automatic proposal bucket, or to a daemon-originated write, is the rule
// sleeve with that origin. Every other fill (hand, TWS, console, or any fill
// the bounded journal read could not see) is the owner's.
func scorecardSleeveResolver(events []orderbook.OrderJournalEvent, proposals []proposallog.Event) scorecard.SleeveResolver {
	byExecution := map[string][]orderbook.OrderJournalEvent{}
	for _, ev := range events {
		if ev.ExecID != "" {
			byExecution[ev.ExecID] = append(byExecution[ev.ExecID], ev)
		}
	}
	bucketByRef := map[string]string{}
	entryByRef := map[string]proposallog.Event{}
	for _, p := range proposals {
		if p.Type == "submitted" && p.OrderRef != "" && p.Bucket != "" {
			bucketByRef[p.OrderRef] = p.Bucket
			if p.Bucket == rpc.TradeProposalBucketStrategyRebalance {
				entryByRef[p.OrderRef] = p
			}
		}
	}
	return func(change edgecore.PositionChange) scorecard.Sleeve {
		for _, execID := range change.ExecutionIDs {
			for _, ev := range byExecution[execID] {
				// Another register entry's row fills in that entry's sleeve,
				// as the core's in the core's (strategy-register.md, section 5).
				if p, ok := entryByRef[ev.OrderRef]; ok && ev.OrderRef != "" && p.Sleeve != "" {
					return scorecard.Sleeve{Name: p.Sleeve, Origin: "proposal:" + rpc.TradeProposalBucketStrategyRebalance, StrategyRef: p.Strategy}
				}
				if sleeve, ok := scorecardMachineSleeve(ev, bucketByRef); ok {
					return sleeve
				}
			}
		}
		return scorecard.Sleeve{Name: scorecard.SleeveOwner}
	}
}

// scorecardMachineSleeve is the sleeve of a fill a machine produced: the
// core's own row (core_rebalance) is the core sleeve's, reported as the
// rule's fill under its rule id and never as the owner's decision
// (core-sleeve.md, review S1); every other rule origin is the rule sleeve.
func scorecardMachineSleeve(ev orderbook.OrderJournalEvent, bucketByRef map[string]string) (scorecard.Sleeve, bool) {
	if ev.OrderRef != "" && bucketByRef[ev.OrderRef] == rpc.TradeProposalBucketCoreRebalance {
		return scorecard.Sleeve{Name: rpc.ScorecardSleeveCore, Origin: "proposal:" + rpc.TradeProposalBucketCoreRebalance, StrategyRef: core.RuleID}, true
	}
	if origin := scorecardRuleOrigin(ev, bucketByRef); origin != "" {
		return scorecard.Sleeve{Name: rpc.ScorecardSleeveRule, Origin: origin}, true
	}
	return scorecard.Sleeve{}, false
}

func scorecardRuleOrigin(ev orderbook.OrderJournalEvent, bucketByRef map[string]string) string {
	if bucket := bucketByRef[ev.OrderRef]; ev.OrderRef != "" && scorecardRuleBucket(bucket) {
		return "proposal:" + bucket
	}
	switch ev.Origin {
	case rpc.OrderOriginDaemonPreAuthorised, rpc.OrderOriginDaemonProtectiveGuard:
		return "origin:" + ev.Origin
	}
	if ev.TransmitOrigin == corestore.OriginDaemon {
		return "origin:" + string(ev.TransmitOrigin)
	}
	return ""
}

// scorecardRuleBucket names the proposal buckets whose fills are a rule's,
// not a decision: protection, hygiene, budget and expiry exits, the mandate's
// forced reduction, strategy exits and the cash sweeps.
func scorecardRuleBucket(bucket string) bool {
	switch bucket {
	// "option_profit_trail" has no rpc constant yet; the owner named it as
	// a rule bucket, so a proposal that carries it is tagged when it exists.
	case rpc.TradeProposalBucketTrailingStop, rpc.TradeProposalBucketOptionLossExit, "option_profit_trail",
		rpc.TradeProposalBucketBudgetReduction, rpc.TradeProposalBucketMandateReduction, rpc.TradeProposalBucketOptionExpiryClose, rpc.TradeProposalBucketThetaHygiene,
		rpc.TradeProposalBucketRiskReduction, rpc.TradeProposalBucketStrategyExit, rpc.TradeProposalBucketOptionExitReview,
		rpc.TradeProposalBucketCashSweep, rpc.TradeProposalBucketCurrencyLeveling:
		return true
	default:
		return false
	}
}
