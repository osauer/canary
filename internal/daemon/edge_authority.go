// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/decisioncloses"
	"github.com/osauer/canary/v5/internal/daemon/edgeview"
	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/financing"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const (
	edgePublicationStateKind = "edge_publication"
	edgeBarCacheStateKind    = "edge_bar_cache"
	edgePublicationVersion   = 13
	edgeStatementLoadTimeout = 30 * time.Second
)

// What Edge and the scorecard keep, the bars of the level replay included.
var (
	_ = corestore.StoredAs[edgePublication](edgePublicationStateKind)
	_ = corestore.StoredAs[decisioncloses.EdgeCloses](edgeBarCacheStateKind)
	_ = corestore.StoredAs[edgeFlexAcquisition](edgeFlexAcquisitionStateKind)
	_ = corestore.StoredAs[levelBarsDoc](stateKindLevelBars) // of edge_levels.go, which is at the length the root allows a file that needs no Server
	_ = corestore.StoredAs[decisioncloses.ScorecardCloses](scorecardBarsStateKind)
	_ = corestore.StoredAs[scorecardPublication](scorecardPublicationStateKind)
)

type edgePublication struct {
	LocalContextFingerprint string                     `json:"local_context_fingerprint,omitempty"`
	LocalContextAsOf        time.Time                  `json:"local_context_as_of,omitzero"`
	Version                 int                        `json:"version"`
	ScopeFingerprint        string                     `json:"scope_fingerprint"`
	State                   string                     `json:"state"`
	Reason                  string                     `json:"reason,omitempty"`
	MissingRequirements     []string                   `json:"missing_requirements,omitempty"`
	EvidenceFingerprint     string                     `json:"evidence_fingerprint,omitempty"`
	Windows                 map[string]edgecore.Result `json:"windows,omitempty"`
	LastFullRevalidation    time.Time                  `json:"last_full_revalidation,omitzero"`
	UpdatedAt               time.Time                  `json:"updated_at"`
}

// The document is read and digest-verified on every health poll. Only its
// successful decoding is reused; the analytical windows are never retained
// here or reconstructed merely to report their publication state.
type edgePublicationHealthCache struct {
	mu     sync.Mutex
	digest [sha256.Size]byte
	valid  bool
	state  string
}

func (s *Server) startEdgeWorker(ctx context.Context) {
	if s == nil || ctx == nil {
		return
	}
	s.mu.Lock()
	if s.edge.edgeWake != nil {
		s.mu.Unlock()
		return
	}
	s.edge.edgeWake = make(chan struct{}, 1)
	wake := s.edge.edgeWake
	s.edge.edgeWorkerWG.Add(1)
	s.mu.Unlock()
	go func() {
		defer s.edge.edgeWorkerWG.Done()
		ticker := time.NewTicker(24 * time.Hour)
		defer ticker.Stop()
		for {
			s.edge.edgeBusy.Store(true)
			if err := s.rebuildEdgePublication(ctx); err != nil && ctx.Err() == nil {
				s.warnf("Canary Edge rebuild failed: %v", err)
				s.publishEdgeUnavailable(context.WithoutCancel(ctx), "authority_unavailable")
			}
			s.edge.edgeBusy.Store(false)
			// The scorecard reads the same statements; it scores after Edge
			// has seen the new evidence.
			s.kickScorecardRebuild()
			// A live option's close is read after each US close: the
			// broker deletes the series at expiry, so the expiry-day
			// close has one evening to be read in.
			afterClose := time.NewTimer(time.Until(decisioncloses.NextOptionCloseRead(s.edgeNow())))
			select {
			case <-ctx.Done():
				afterClose.Stop()
				return
			case <-ticker.C:
			case <-wake:
			case <-afterClose.C:
			}
			afterClose.Stop()
		}
	}()
}

func (s *Server) kickEdgeRebuild() {
	if s == nil {
		return
	}
	s.mu.Lock()
	wake := s.edge.edgeWake
	s.mu.Unlock()
	if wake == nil {
		return
	}
	select {
	case wake <- struct{}{}:
	default:
	}
}

func (s *Server) flexQueryConfigured() bool {
	return s != nil && s.cfg != nil && s.cfg.Flex.Enabled && strings.TrimSpace(s.cfg.Flex.QueryID) != ""
}

func (s *Server) simulatorLocalStatementsLoaded(ctx context.Context) bool {
	if s == nil || !s.sim.simulator || s.coreStore == nil {
		return false
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return false
	}
	loadCtx, cancel := context.WithTimeout(ctx, edgeStatementLoadTimeout)
	defer cancel()
	projected, err := s.loadEdgeProjectionEvidence(loadCtx, scope, edgeScopeFingerprint(scope))
	return err == nil && len(projected.Statements) > 0
}

// rebuildEdgePublication reads the accepted statements, refreshes the price
// history they need and publishes the two Edge windows. Every step that cannot
// go on publishes its state and reason instead, so a reader never sees figures
// that are not reconciled to the statements in force.
func (s *Server) rebuildEdgePublication(ctx context.Context) error {
	if s == nil || s.coreStore == nil {
		return fmt.Errorf("edge SQLite authority is unavailable")
	}
	configured := s.flexQueryConfigured()
	scope := s.currentBrokerStateScope()
	simulatorProjected := s.edgeSimulatorEvidence(ctx, configured, scope)
	if !configured && simulatorProjected == nil {
		return s.saveEdgePublication(ctx, edgePublication{Version: edgePublicationVersion, State: rpc.EdgeStateActionRequired, Reason: "flex_configuration_required", UpdatedAt: s.edgeNow()})
	}
	if !brokerScopeConcrete(scope) {
		return s.saveEdgePublication(ctx, edgePublication{Version: edgePublicationVersion, State: rpc.EdgeStateUnavailable, Reason: "account_scope_unavailable", UpdatedAt: s.edgeNow()})
	}
	scopeFingerprint := edgeScopeFingerprint(scope)
	// The rules are registered before anything is read for this rebuild, so
	// their instants precede every figure it produces. A failure here stops
	// nothing: the next rebuild registers, and a later instant only makes
	// the sample smaller.
	if err := s.registerEdgeForwardTests(ctx, scopeFingerprint); err != nil {
		s.warnf("Canary Edge: forward-test registration failed: %v", err)
	}
	var (
		lastFullRevalidation time.Time
		projected            flexstatements.Evidence
	)
	if simulatorProjected != nil {
		lastFullRevalidation = s.edgeNow()
		projected = *simulatorProjected
	} else {
		acquisition, err := s.advanceEdgeFlexAcquisition(ctx, scopeFingerprint)
		if err != nil {
			return err
		}
		if acquisition.Pending {
			return s.saveEdgePendingAcquisition(ctx, scopeFingerprint, acquisition)
		}
		lastFullRevalidation = acquisition.LastFullRevalidation
		loadCtx, cancel := context.WithTimeout(ctx, edgeStatementLoadTimeout)
		loaded, err := s.loadEdgeProjectionEvidence(loadCtx, scope, scopeFingerprint)
		cancel()
		if err != nil {
			return err
		}
		projected = loaded
	}
	statements, evidenceFingerprint := projected.Statements, projected.Fingerprint
	if len(statements) == 0 {
		return s.saveEdgePublication(ctx, edgePublication{Version: edgePublicationVersion, ScopeFingerprint: scopeFingerprint, State: rpc.EdgeStateBackfilling, Reason: "statement_account_pending", EvidenceFingerprint: evidenceFingerprint, LastFullRevalidation: lastFullRevalidation, UpdatedAt: s.edgeNow()})
	}
	if missing := missingEdgeManifestSections(statements); len(missing) > 0 {
		return s.saveEdgePublication(ctx, edgePublication{Version: edgePublicationVersion, ScopeFingerprint: scopeFingerprint, State: rpc.EdgeStateActionRequired, Reason: "flex_query_incomplete", MissingRequirements: append([]string(nil), missing...), EvidenceFingerprint: evidenceFingerprint, LastFullRevalidation: lastFullRevalidation, UpdatedAt: s.edgeNow()})
	}

	if err := s.degradeChangedEdgePublication(ctx, scopeFingerprint, evidenceFingerprint); err != nil {
		return err
	}

	cache, err := s.loadEdgeBarCache(ctx)
	if err != nil {
		return err
	}
	cache = decisioncloses.EdgeClosesForScope(cache, scopeFingerprint)
	contracts := decisioncloses.TradedContracts(statements, s.edgeNow().AddDate(0, 0, -decisioncloses.FullLookbackDays), s.edgeNow())
	now := s.edgeNow()
	full := cache.LastFullRevalidation.IsZero() || now.Sub(cache.LastFullRevalidation) >= decisioncloses.FullRevalidateAfter
	fetchFailures, err := s.refreshEdgeCloses(ctx, &cache, contracts, now, full)
	if err != nil {
		return err
	}

	localEvents, localProposals, localFingerprint := s.edgeProtectionEvidence(ctx, scope)
	protectionRecords := proposallog.LinkProtection(scope, statements, localEvents, localProposals)
	windows, err := decisioncloses.AnalyzeEdgeWindows(statements, cache, protectionRecords)
	if err != nil {
		return err
	}
	state, reason := edgePublicationStatus(windows, fetchFailures)
	if !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		return nil
	}
	lastFull := oldestEdgeRevalidation(lastFullRevalidation, cache.LastFullRevalidation)
	return s.saveEdgePublication(ctx, edgePublication{Version: edgePublicationVersion, ScopeFingerprint: scopeFingerprint, State: state, Reason: reason, EvidenceFingerprint: evidenceFingerprint, Windows: windows, LocalContextFingerprint: localFingerprint, LocalContextAsOf: now, LastFullRevalidation: lastFull, UpdatedAt: s.edgeNow()})
}

// refreshEdgeCloses reads the closes that are due into the cache and saves it,
// what a stop or an error left of it included. It returns how many stock and
// ETF reads failed.
func (s *Server) refreshEdgeCloses(ctx context.Context, cache *decisioncloses.EdgeCloses, contracts []decisioncloses.Contract, now time.Time, full bool) (failures int, err error) {
	saves := decisioncloses.NewEdgeSaves(s.edgeNow, s.saveEdgeBarCache)
	defer func() { err = errors.Join(err, saves.Finish(ctx, *cache)) }()
	failures, options, err := decisioncloses.RefreshContracts(ctx, *cache, contracts, now, full, s.fetchEdgeBars, saves.Changed)
	if err != nil {
		return failures, err
	}
	s.reportEdgeOptionReads(options)
	if err := decisioncloses.RefreshMarketContext(ctx, *cache, now, full, s.fetchEdgeMarketBars, saves.Changed); err != nil {
		return failures, err
	}
	if full && failures == 0 {
		cache.LastFullRevalidation = now
		return failures, saves.Changed(ctx, *cache)
	}
	return failures, nil
}

// edgeSimulatorEvidence is the statement evidence the simulator generated
// locally, nil when a Flex query is configured or there is none.
func (s *Server) edgeSimulatorEvidence(ctx context.Context, configured bool, scope stateio.BrokerScope) *flexstatements.Evidence {
	if configured || !s.sim.simulator || !brokerScopeConcrete(scope) {
		return nil
	}
	loadCtx, cancel := context.WithTimeout(ctx, edgeStatementLoadTimeout)
	projected, err := s.loadEdgeProjectionEvidence(loadCtx, scope, edgeScopeFingerprint(scope))
	cancel()
	if err != nil || len(projected.Statements) == 0 {
		return nil
	}
	return &projected
}

// saveEdgePendingAcquisition publishes that the statements are still being
// acquired, over the last publication of the same scope when there is one.
func (s *Server) saveEdgePendingAcquisition(ctx context.Context, scopeFingerprint string, acquisition edgeFlexAcquisitionProgress) error {
	publication := edgePublication{Version: edgePublicationVersion, ScopeFingerprint: scopeFingerprint}
	if previous, ok, readErr := s.loadEdgePublication(ctx); readErr == nil && ok && previous.ScopeFingerprint == scopeFingerprint {
		publication = previous
	}
	publication.State = acquisition.State
	publication.Reason = acquisition.Reason
	publication.LastFullRevalidation = acquisition.LastFullRevalidation
	publication.UpdatedAt = s.edgeNow()
	return s.saveEdgePublication(ctx, publication)
}

// degradeChangedEdgePublication marks the prior result degraded before any
// HMDS work starts. A caller can keep reading the last complete snapshot, but
// cannot mistake it for one reconciled to the new statement fingerprint.
func (s *Server) degradeChangedEdgePublication(ctx context.Context, scopeFingerprint, evidenceFingerprint string) error {
	if previous, ok, readErr := s.loadEdgePublication(ctx); readErr == nil && ok && previous.ScopeFingerprint == scopeFingerprint && previous.EvidenceFingerprint != evidenceFingerprint && len(previous.Windows) > 0 {
		previous.State = rpc.EdgeStateDegraded
		previous.Reason = "evidence_changed"
		previous.UpdatedAt = s.edgeNow()
		if err := s.saveEdgePublication(ctx, previous); err != nil {
			return err
		}
	}
	return nil
}

// reportEdgeOptionReads logs one summary line for the rebuild's option
// requests.
//
// The daemon logs at warn by default, so an INFO line is seen by nobody. A
// read that looks broken (the first asks all failed, none answered) warns,
// once per distinct reason; every failure's reason is also kept on its series.
// A rebuild in which contracts answered is routine and stays at info.
func (s *Server) reportEdgeOptionReads(options decisioncloses.OptionReads) {
	line, reason := options.Summary()
	if line == "" {
		return
	}
	if previous := s.edge.edgeOptionReadWarned.Swap(&reason); reason != "" && (previous == nil || *previous != reason) {
		s.warnf("%s", line)
	} else {
		s.infof("%s", line)
	}
}

func (s *Server) fetchEdgeBars(ctx context.Context, spec decisioncloses.Contract, lookback int) ([]edgecore.DailyBar, error) {
	contract := ibkrlib.Contract{ConID: int(spec.ConID), Symbol: spec.Symbol, SecType: "STK", Exchange: "SMART", Currency: spec.Currency}
	if spec.Option {
		// The contract id is the option's whole identity. The symbol stays
		// empty: the statement's is a display name, and the stock read is
		// keyed by symbol, so with the underlying's it would settle on the
		// stock's cached contract and return the stock's closes.
		contract = ibkrlib.Contract{ConID: int(spec.ConID), SecType: "OPT", Exchange: "SMART", Currency: spec.Currency}
	}
	var (
		raw []ibkrlib.HistoricalBar
		err error
	)
	if s.testSeams.edgeFetchBarsFn != nil {
		raw, err = s.testSeams.edgeFetchBarsFn(ctx, contract, lookback)
	} else {
		connector := s.gatewayConnector()
		if connector == nil {
			return nil, fmt.Errorf("gateway unavailable: %w", ibkrlib.ErrIBKRUnavailable)
		}
		if spec.Option {
			raw, err = connector.FetchOptionSessionCloses(ctx, contract, lookback, 0)
		} else {
			raw, err = connector.FetchHistoricalDailyTradeBarsWithContract(ctx, contract, lookback, 0)
		}
	}
	if err != nil {
		return nil, err
	}
	return decisioncloses.ClosesFromHistory(raw, spec.ConID)
}

func (s *Server) fetchEdgeMarketBars(ctx context.Context, symbol string, lookback int) ([]edgecore.DailyBar, error) {
	var (
		raw []ibkrlib.HistoricalBar
		err error
	)
	if s.testSeams.edgeFetchMarketBarsFn != nil {
		raw, err = s.testSeams.edgeFetchMarketBarsFn(ctx, symbol, lookback)
	} else {
		connector := s.gatewayConnector()
		if connector == nil {
			return nil, fmt.Errorf("gateway unavailable: %w", ibkrlib.ErrIBKRUnavailable)
		}
		raw, err = connector.FetchHistoricalDailyBars(ctx, symbol, lookback, 0)
	}
	if err != nil {
		return nil, err
	}
	return decisioncloses.ClosesFromHistory(raw, 0)
}

func missingEdgeManifestSections(statements []flexstmt.Statement) []string {
	return flexstmt.MissingQueryRequirements(statements)
}

func edgeHasReason(windows map[string]edgecore.Result, reason string) bool {
	for _, result := range windows {
		if result.Coverage.ReasonCounts[reason] > 0 {
			return true
		}
	}
	return false
}

func edgePublicationStatus(windows map[string]edgecore.Result, fetchFailures int) (string, string) {
	fullWindow := windows["365d"]
	if !slices.Contains(fullWindow.Coverage.PresentSections, "trades") {
		return rpc.EdgeStateInsufficient, "trade_history_unproved"
	}
	if fullWindow.Coverage.TradeChanges == 0 {
		return rpc.EdgeStateCurrent, "no_trade_changes"
	}
	if edgeHasReason(windows, edgecore.ReasonMarketDataUnavailable) {
		if fetchFailures > 0 {
			return rpc.EdgeStateDegraded, "market_data_unavailable"
		}
		return rpc.EdgeStateBackfilling, "market_data_backfill_pending"
	}
	if fetchFailures > 0 {
		return rpc.EdgeStateDegraded, "market_data_partial"
	}
	return rpc.EdgeStateCurrent, ""
}

func edgeScopeFingerprint(scope stateio.BrokerScope) string {
	h := sha256.New()
	h.Write([]byte("canary.edge.scope.v1"))
	h.Write([]byte{0})
	h.Write([]byte(strings.ToUpper(strings.TrimSpace(scope.KeyAccount()))))
	h.Write([]byte{0})
	h.Write([]byte(strings.ToLower(strings.TrimSpace(scope.Mode))))
	return "scope_" + hex.EncodeToString(h.Sum(nil)[:16])
}

func oldestEdgeRevalidation(left, right time.Time) time.Time {
	if left.IsZero() || right.IsZero() {
		return time.Time{}
	}
	if left.Before(right) {
		return left
	}
	return right
}

func (s *Server) edgeNow() time.Time {
	if s != nil && s.now != nil {
		return s.now().UTC()
	}
	return time.Now().UTC()
}

func (s *Server) loadEdgeProjectionEvidence(ctx context.Context, scope stateio.BrokerScope, scopeFingerprint string) (flexstatements.Evidence, error) {
	return flexstatements.LoadEvidence(ctx, s.coreStore, s.activeStatementProjectionScope(), scope, scopeFingerprint)
}

func (s *Server) edgeProjectionFingerprint(ctx context.Context, scope stateio.BrokerScope, scopeFingerprint string) (string, error) {
	key := s.activeStatementProjectionScope() + "\x00" + scope.Account + "\x00" + scopeFingerprint
	return s.edge.evidencePrint.Get(s.coreStore, key, func() (string, error) {
		evidence, err := s.loadEdgeProjectionEvidence(ctx, scope, scopeFingerprint)
		return evidence.Fingerprint, err
	})
}

func (s *Server) loadEdgePublication(ctx context.Context) (edgePublication, bool, error) {
	doc, ok, err := s.coreStore.NewestStateDocument(ctx, stateio.DaemonStateScope, edgePublicationStateKind)
	if err != nil || !ok {
		return edgePublication{}, ok, err
	}
	return decodeEdgePublication(doc.JSON)
}

func decodeEdgePublication(raw []byte) (edgePublication, bool, error) {
	var out edgePublication
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, false, fmt.Errorf("decode Edge publication: %w", err)
	}
	if out.Version < edgePublicationVersion {
		// Publications are regenerable. Treat an older analytical contract as
		// absent so startup rebuilds it instead of serving mixed semantics.
		return edgePublication{}, false, nil
	}
	if out.Version > edgePublicationVersion {
		return out, false, fmt.Errorf("unsupported future Edge publication version")
	}
	return out, true, nil
}

func (s *Server) edgePublicationHealthState(ctx context.Context) (string, bool, error) {
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, edgePublicationStateKind)
	if err != nil || !ok {
		return "", ok, err
	}
	digest := sha256.Sum256(doc.JSON)
	c := &s.edge.edgeHealth
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.valid && c.digest == digest {
		return c.state, true, nil
	}
	publication, ok, err := decodeEdgePublication(doc.JSON)
	if err != nil || !ok {
		return "", ok, err
	}
	c.digest, c.state, c.valid = digest, publication.State, true
	return c.state, true, nil
}

func (s *Server) saveEdgePublication(ctx context.Context, publication edgePublication) error {
	publication.Version = edgePublicationVersion
	if publication.UpdatedAt.IsZero() {
		publication.UpdatedAt = s.edgeNow()
	}
	raw, err := json.Marshal(publication)
	if err != nil {
		return err
	}
	return s.replaceEdgeStateDocument(ctx, edgePublicationStateKind, raw)
}

func (s *Server) publishEdgeUnavailable(ctx context.Context, reason string) {
	publication, ok, _ := s.loadEdgePublication(ctx)
	if !ok {
		publication = edgePublication{Version: edgePublicationVersion}
	}
	publication.State, publication.Reason, publication.UpdatedAt = rpc.EdgeStateUnavailable, reason, s.edgeNow()
	_ = s.saveEdgePublication(ctx, publication)
}

func (s *Server) edgeSubsystemHealth() rpc.SubsystemHealth {
	sub := rpc.SubsystemHealth{Name: "edge"}
	if s == nil || s.coreStore == nil {
		sub.Status, sub.Message = "unavailable", "snapshot authority unavailable"
		return sub
	}
	if !s.flexQueryConfigured() && !s.simulatorLocalStatementsLoaded(context.Background()) {
		sub.Status, sub.Message = "action_required", "Flex setup required"
		return sub
	}
	state, ok, err := s.edgePublicationHealthState(context.Background())
	if err != nil {
		sub.Status, sub.Message = "unavailable", "snapshot authority unreadable"
		return sub
	}
	if !ok {
		sub.Status, sub.Message = "computing", "initial broker-evidence backfill pending"
		return sub
	}
	if s.edge.edgeBusy.Load() {
		sub.Status, sub.Message = "computing", "snapshot refresh in progress"
		return sub
	}
	switch state {
	case rpc.EdgeStateCurrent:
		sub.Status = "ready"
		if len(s.flex.retainedFlex.SetAside()) > 0 {
			sub.Status, sub.Message = "degraded", "a saved IBKR report cannot be read and is left out"
		}
	case rpc.EdgeStateBackfilling:
		sub.Status, sub.Message = "computing", "broker-evidence backfill in progress"
	case rpc.EdgeStateDegraded:
		sub.Status, sub.Message = "degraded", "last snapshot has incomplete or newer evidence"
	case rpc.EdgeStateInsufficient:
		sub.Status, sub.Message = "degraded", "completed Flex backfill returned no Trades section"
	case rpc.EdgeStateActionRequired:
		sub.Status, sub.Message = "action_required", "Flex query or credentials require attention"
	default:
		sub.Status, sub.Message = "unavailable", "no usable Edge snapshot"
	}
	return sub
}

func (s *Server) loadEdgeBarCache(ctx context.Context) (decisioncloses.EdgeCloses, error) {
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, edgeBarCacheStateKind)
	if err != nil || !ok {
		return decisioncloses.NewEdgeCloses(), err
	}
	return decisioncloses.DecodeEdgeCloses(doc.JSON)
}

func (s *Server) saveEdgeBarCache(ctx context.Context, cache decisioncloses.EdgeCloses) error {
	raw, err := cache.Encode()
	if err != nil {
		return err
	}
	return s.replaceEdgeStateDocument(ctx, edgeBarCacheStateKind, raw)
}

// replaceEdgeStateDocument saves raw as the document of kind, whatever is
// stored. It asks the store for the stored revision only, never for the
// document, which can be megabytes.
func (s *Server) replaceEdgeStateDocument(ctx context.Context, kind string, raw []byte) error {
	for range 4 {
		expected, _, _, err := s.coreStore.StateDocumentDigest(ctx, stateio.DaemonStateScope, kind)
		if err != nil {
			return err
		}
		_, err = s.coreStore.SaveStateDocument(ctx, s.edgeNow(), corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: kind, ExpectedRevision: expected, JSON: raw})
		if err == nil {
			return nil
		}
		if _, conflict := err.(*corestore.RevisionConflictError); !conflict {
			return err
		}
	}
	return fmt.Errorf("edge state update conflicted repeatedly")
}

func (s *Server) handleEdgeSnapshot(ctx context.Context, req *rpc.Request) (*rpc.EdgeResult, error) {
	// First, while the request's time is unspent (edgeForwardTestsForRequest).
	tests, unavailable := s.edgeForwardTestsForRequest(ctx)
	result, forward, err := s.edgeSnapshotResult(ctx, req)
	if err != nil || result == nil {
		return result, err
	}
	if forward != nil && unavailable == "" {
		s.countEdgeForwardTests(ctx, tests, *forward)
	} else {
		markEdgeForwardTestsNotCounted(tests)
	}
	result.ForwardTests, result.ForwardTestsUnavailable = tests, unavailable
	if result.Change != nil {
		result.Change.ForwardTests = edgeForwardSampleIDs(tests, result.Change.ExecutedAt)
	}
	if err := rpc.ValidateEdgeResult(*result); err != nil {
		return nil, fmt.Errorf("invalid Edge publication: %w", err)
	}
	return result, nil
}

// edgeSnapshotResult builds the reply without its forward tests, and hands
// back the evidence they are counted from.
func (s *Server) edgeSnapshotResult(ctx context.Context, req *rpc.Request) (*rpc.EdgeResult, *edgeForwardEvidence, error) {
	var params rpc.EdgeSnapshotParams
	if err := decodeFor(api.EdgeSnapshot, req.Params, &params); err != nil {
		return nil, nil, err
	}
	params, err := rpc.NormalizeEdgeSnapshotParams(params)
	if err != nil {
		return nil, nil, errBadRequest(err.Error())
	}
	window, horizon, limit := params.Window, params.HorizonSessions, params.Limit
	if !s.flexQueryConfigured() && !s.simulatorLocalStatementsLoaded(ctx) {
		return edgeview.StateOnly(rpc.EdgeStateActionRequired, "flex_configuration_required", window, horizon, params.AutomaticHorizon), nil, nil
	}
	if s.coreStore == nil {
		return nil, nil, fmt.Errorf("edge authority is unavailable")
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return edgeview.StateOnly(rpc.EdgeStateUnavailable, "account_scope_unavailable", window, horizon, params.AutomaticHorizon), nil, nil
	}
	scopeFingerprint := edgeScopeFingerprint(scope)
	publication, ok, err := s.loadEdgePublication(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		state, reason := rpc.EdgeStateBackfilling, "snapshot_pending"
		return edgeview.StateOnly(state, reason, window, horizon, params.AutomaticHorizon), nil, nil
	}
	if publication.ScopeFingerprint != scopeFingerprint {
		return edgeview.StateOnly(rpc.EdgeStateUnavailable, "account_scope_changed", window, horizon, params.AutomaticHorizon), nil, nil
	}
	currentEvidence, fingerprintErr := s.edgeProjectionFingerprint(ctx, scope, scopeFingerprint)
	if fingerprintErr != nil {
		publication.State, publication.Reason = rpc.EdgeStateDegraded, "authority_unavailable"
	} else if publication.EvidenceFingerprint != "" && currentEvidence != publication.EvidenceFingerprint {
		publication.State, publication.Reason = rpc.EdgeStateDegraded, "evidence_changed"
	} else if publication.State == rpc.EdgeStateCurrent && len(s.flex.retainedFlex.SetAside()) > 0 {
		publication.State, publication.Reason = rpc.EdgeStateDegraded, "statement_unreadable"
	}
	coreResult, haveWindow := publication.Windows[window]
	if haveWindow && params.AutomaticHorizon {
		horizon = edgeview.SelectHorizon(coreResult)
	}
	result := edgeview.StateOnly(publication.State, publication.Reason, window, horizon, params.AutomaticHorizon)
	if result.Setup != nil {
		result.Setup.MissingRequirements = append([]string(nil), publication.MissingRequirements...)
	}
	result.LastFullRevalidation = publication.LastFullRevalidation
	if haveWindow {
		edgeview.Populate(result, coreResult, horizon, limit, params.OptionOffset, params.OptionLimit, params.AutomaticHorizon)
		result.State, result.Reason = publication.State, publication.Reason
	}
	if params.ChangeID != "" {
		if !haveWindow {
			return nil, nil, errBadRequest("edge change is unavailable before a snapshot is published")
		}
		found := false
		for _, change := range coreResult.Changes {
			if change.ID == params.ChangeID {
				result.Change = edgeview.Change(change)
				result.Change.PriorSession, result.Change.DecisionSession = s.edgeChangeSessionStamps(ctx, change.ExecutedAt)
				found = true
				break
			}
		}
		if !found {
			return nil, nil, errBadRequest("edge change id was not found in this window")
		}
	}
	if params.OptionID != "" {
		if !haveWindow {
			return nil, nil, errBadRequest("edge option is unavailable before a snapshot is published")
		}
		if detail := edgeview.OptionDetail(coreResult.Options, params.OptionID); detail != nil {
			result.Option = detail
		} else {
			return nil, nil, errBadRequest("edge option id was not found in this window")
		}
	}
	_, _, localFingerprint := s.edgeProtectionEvidence(ctx, scope)
	result.ProtectionAsOf = publication.LocalContextAsOf
	result.ProtectionState = "current"
	if publication.LocalContextFingerprint == "" || localFingerprint == "" {
		result.ProtectionState = "unavailable"
	} else if publication.LocalContextFingerprint != localFingerprint {
		result.ProtectionState = "changed"
	}
	if result.ProtectionState != "current" {
		edgeview.WithholdProtection(result)
	}
	if fingerprintErr == nil && currentEvidence == publication.EvidenceFingerprint && result.Account != nil && result.Account.ActualTo.After(result.Account.ActualFrom) {
		projectionScope := s.activeStatementProjectionScope()
		if statements, readErr := s.loadFinancingStatements(ctx, scope); readErr == nil {
			attribution := financing.Calculate(statements, financingEvidenceScope(scope, projectionScope), result.Account.ActualFrom, result.Account.ActualTo, result.Account.BaseCurrency)
			rechecked, checkErr := s.edgeProjectionFingerprint(ctx, scope, scopeFingerprint)
			if checkErr == nil && rechecked == currentEvidence && projectionScope == s.activeStatementProjectionScope() && rpc.ValidateFinancingSummary(attribution.Summary) == nil {
				result.Account.Financing = &attribution.Summary
			}
		}
	}
	if !sameBrokerScope(scope, s.currentBrokerStateScope()) {
		return edgeview.StateOnly(rpc.EdgeStateUnavailable, "account_scope_changed", window, horizon, params.AutomaticHorizon), nil, nil
	}
	// The forward tests count from the full review window whatever window
	// the reader asked for, with protection evidence only where the reply
	// serves it.
	var forward *edgeForwardEvidence
	if full, ok := publication.Windows[edgeForwardWindow]; ok {
		forward = &edgeForwardEvidence{result: full, protectionKnown: result.ProtectionState == "current"}
	}
	if err := rpc.ValidateEdgeResult(*result); err != nil {
		return nil, nil, fmt.Errorf("invalid Edge publication: %w", err)
	}
	return result, forward, nil
}

// edgeProtectionEvidence is what Canary recorded of its own protective sales
// inside the Edge lookback, and the fingerprint a stored review is held to.
func (s *Server) edgeProtectionEvidence(ctx context.Context, scope stateio.BrokerScope) ([]orderbook.OrderJournalEvent, []proposallog.Event, string) {
	if s == nil || s.coreStore == nil {
		return nil, nil, ""
	}
	fromMS := s.edgeNow().AddDate(0, 0, -decisioncloses.FullLookbackDays).Truncate(24 * time.Hour).UnixMilli()
	return s.edge.edgeProtection.Evidence(ctx, s.coreStore, fromMS, scope)
}
