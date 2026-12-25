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
	"maps"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/briefview"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/financing"
	"github.com/osauer/canary/v5/internal/flexstmt"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/rpc/api"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const (
	edgePublicationStateKind = "edge_publication"
	edgeBarCacheStateKind    = "edge_bar_cache"
	edgePublicationVersion   = 13
	edgeBarCacheVersion      = 3
	edgeDailyLookbackDays    = 35
	edgeFullLookbackDays     = 400
	edgeFullRevalidateAfter  = 30 * 24 * time.Hour
	edgeDailyRefreshAfter    = 18 * time.Hour
	// edgeOptionRetryAfter paces a second ask for an option's closes after a
	// failed one. Engineering pacing, not policy: a rebuild runs on every
	// statement fetch and broker reconnect.
	edgeOptionRetryAfter     = time.Hour
	edgeStatementLoadTimeout = 30 * time.Second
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

type edgeBarCache struct {
	Version              int                      `json:"version"`
	ScopeFingerprint     string                   `json:"scope_fingerprint"`
	LastFullRevalidation time.Time                `json:"last_full_revalidation,omitzero"`
	Contracts            map[string]edgeBarSeries `json:"contracts"`
	MarketContext        map[string]edgeBarSeries `json:"market_context"`
	// Parked holds, by scope fingerprint, the option series of scopes other
	// than the current one. The broker deletes an option's closes at
	// expiry, so a switch of account or mode sets them aside where it
	// drops everything else (edgeBarCacheForScope).
	Parked map[string]map[string]edgeBarSeries `json:"parked,omitempty"`
}

type edgeBarSeries struct {
	ConID             int64               `json:"conid"`
	Symbol            string              `json:"symbol"`
	Currency          string              `json:"currency"`
	FetchedAt         time.Time           `json:"fetched_at"`
	FullRevalidatedAt time.Time           `json:"full_revalidated_at,omitzero"`
	Bars              []edgecore.DailyBar `json:"bars"`
	// Option marks an option contract's series: closes that cannot be
	// fetched again once the contract has expired.
	Option bool `json:"option,omitempty"`
	// FailedAt is the last failed ask for an option's closes; the next one
	// waits edgeOptionRetryAfter. FailReason is that failure's error text.
	// FailedRead is the edgeOptionReadVersion that failure was made with: a
	// refusal of an older request shape says nothing about this one and
	// does not hold the contract back.
	FailedAt   time.Time `json:"failed_at,omitzero"`
	FailReason string    `json:"fail_reason,omitempty"`
	FailedRead int       `json:"failed_read,omitempty"`
	// Read is the edgeOptionReadVersion an option's bars were last read
	// with; a series read with an older one is read in full once more.
	Read int `json:"read,omitempty"`
}

type edgeContractSpec struct {
	ConID    int64
	Symbol   string
	Currency string
	// Option marks a live option contract. Its closes are worth keeping
	// because the broker drops them at expiry. They are read by contract
	// id alone, and a failed read never degrades the publication: the
	// statement marks still score the contract.
	Option bool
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
			afterClose := time.NewTimer(time.Until(edgeNextOptionCloseRead(s.edgeNow())))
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
		projected            edgeProjectionEvidence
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
	cache = edgeBarCacheForScope(cache, scopeFingerprint)
	contracts := edgeContracts(statements, s.edgeNow().AddDate(0, 0, -edgeFullLookbackDays), s.edgeNow())
	now := s.edgeNow()
	full := cache.LastFullRevalidation.IsZero() || now.Sub(cache.LastFullRevalidation) >= edgeFullRevalidateAfter
	fetchFailures, err := s.refreshEdgeContractBars(ctx, cache, contracts, now, full)
	if err != nil {
		return err
	}
	if err := s.refreshEdgeMarketContext(ctx, cache, now, full); err != nil {
		return err
	}
	if full && fetchFailures == 0 {
		cache.LastFullRevalidation = now
		if err := s.saveEdgeBarCache(ctx, cache); err != nil {
			return err
		}
	}

	localEvents, localProposals, localFingerprint := s.edgeProtectionEvidence(ctx, scope)
	protectionRecords := matchEdgeProtectionRecords(scope, statements, localEvents, localProposals)
	windows, err := analyzeEdgeWindows(statements, cache, protectionRecords)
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

// edgeSimulatorEvidence is the statement evidence the simulator generated
// locally, nil when a Flex query is configured or there is none.
func (s *Server) edgeSimulatorEvidence(ctx context.Context, configured bool, scope stateio.BrokerScope) *edgeProjectionEvidence {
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

// edgeOptionReads counts one rebuild's option history requests. unreachable
// stops the asking without a stamp; firstErr is the first failure's.
type edgeOptionReads struct {
	asked, failed, skipped int
	unreachable            bool
	firstErr               error
}

// looksBroken reports that the first asks all failed and none answered.
func (r edgeOptionReads) looksBroken() bool {
	return edgeOptionReadLooksBroken(r.failed, r.asked-r.failed)
}

// refreshEdgeContractBars reads the daily bars every due contract still needs
// into the cache, saving after each contract. It returns how many stock and
// ETF reads failed; an option that cannot be read degrades nothing.
func (s *Server) refreshEdgeContractBars(ctx context.Context, cache edgeBarCache, contracts []edgeContractSpec, now time.Time, full bool) (int, error) {
	fetchFailures := 0
	var options edgeOptionReads
	for _, spec := range contracts {
		key := strconv.FormatInt(spec.ConID, 10)
		series := cache.Contracts[key]
		lookback, fetch := edgeBarRefreshPlan(now, full, series)
		if spec.Option {
			lookback, fetch = edgeOptionRefreshPlan(now, lookback, fetch, series)
		}
		if !fetch || !edgeFetchDueAfterFailure(now, spec, series) {
			continue
		}
		if spec.Option {
			if options.unreachable {
				// No gateway: nothing can be asked, and nothing is
				// stamped. The reconnect's rebuild asks.
				continue
			}
			if options.looksBroken() {
				// The read itself is failing: do not send the rest of
				// the list after it. They are not stamped, so the next
				// rebuild starts with them.
				options.skipped++
				continue
			}
			options.asked++
		}
		bars, fetchErr := s.fetchEdgeBars(ctx, spec, lookback)
		if fetchErr != nil {
			if !spec.Option {
				fetchFailures++
				continue
			}
			// An option that cannot be read keeps what it has and is
			// asked again after edgeOptionRetryAfter. A contract with no
			// trade in the window is such a failure too.
			if errors.Is(fetchErr, ibkrlib.ErrIBKRUnavailable) {
				// Nothing was asked, so nothing failed: a daemon start
				// rebuilds before its gateway is up, and counting that
				// warned "0 answered" at every restart. The reconnect's rebuild asks at once.
				options.asked--
				options.unreachable = true
				continue
			}
			options.failed++
			if options.firstErr == nil {
				options.firstErr = fetchErr
			}
			series.ConID, series.Symbol, series.Currency, series.Option, series.FailedAt = spec.ConID, spec.Symbol, spec.Currency, true, now
			series.FailReason, series.FailedRead = edgeFailReason(fetchErr), edgeOptionReadVersion
			cache.Contracts[key] = series
			if err := s.saveEdgeBarCache(ctx, cache); err != nil {
				return fetchFailures, err
			}
			continue
		}
		read := 0
		if spec.Option {
			read = edgeOptionReadVersion
		}
		series = edgeBarSeries{
			ConID: spec.ConID, Symbol: spec.Symbol, Currency: spec.Currency, Option: spec.Option, Read: read,
			FetchedAt: now, FullRevalidatedAt: series.FullRevalidatedAt,
			Bars: mergeEdgeBars(series.Bars, bars),
		}
		if lookback == edgeFullLookbackDays {
			series.FullRevalidatedAt = now
		}
		cache.Contracts[key] = series
		if err := s.saveEdgeBarCache(ctx, cache); err != nil {
			return fetchFailures, err
		}
	}
	s.reportEdgeOptionReads(options)
	return fetchFailures, nil
}

// reportEdgeOptionReads logs one summary line for the rebuild's option
// requests.
//
// The daemon logs at warn by default, so an INFO line is seen by nobody. A
// read that looks broken (the first asks all failed, none answered) warns,
// once per distinct reason; every failure's reason is also kept on its series.
// A rebuild in which contracts answered is routine and stays at info.
func (s *Server) reportEdgeOptionReads(options edgeOptionReads) {
	if options.asked == 0 {
		return
	}
	line := fmt.Sprintf("Canary Edge: asked IBKR for the closes of %d live option contracts, %d answered", options.asked, options.asked-options.failed)
	if options.failed > 0 {
		line += fmt.Sprintf("; first failure: %s", edgeFailReason(options.firstErr))
	}
	if options.skipped > 0 {
		line += fmt.Sprintf("; %d more were not asked because the first %d all failed", options.skipped, edgeOptionBrokenAfter)
	}
	reason := ""
	if options.looksBroken() {
		reason = edgeFailReason(options.firstErr)
	}
	if previous := s.edge.edgeOptionReadWarned.Swap(&reason); reason != "" && (previous == nil || *previous != reason) {
		s.warnf("%s", line)
	} else {
		s.infof("%s", line)
	}
}

// refreshEdgeMarketContext reads the benchmark series into the cache.
//
// Benchmarks are explanatory context for every decision, and the three
// ETF proxies are also the US session calendar an option's horizons are
// counted on. A failed refresh keeps the last usable series and never
// degrades the publication: stock and ETF scores do not need it, a
// missing context series stays explicit by omission from the typed
// context arrays, and an option horizon past the last benchmark close
// has no figure until a later refresh brings the days.
func (s *Server) refreshEdgeMarketContext(ctx context.Context, cache edgeBarCache, now time.Time, full bool) error {
	for _, benchmark := range edgecore.MarketBenchmarks() {
		series := cache.MarketContext[benchmark.Symbol]
		lookback, fetch := edgeBarRefreshPlan(now, full, series)
		if !fetch {
			continue
		}
		contextBars, fetchErr := s.fetchEdgeMarketBars(ctx, benchmark.Symbol, lookback)
		if fetchErr != nil {
			continue
		}
		series = edgeBarSeries{
			Symbol: benchmark.Symbol, Currency: "USD", FetchedAt: now,
			FullRevalidatedAt: series.FullRevalidatedAt,
			Bars:              mergeEdgeBars(series.Bars, contextBars),
		}
		if lookback == edgeFullLookbackDays {
			series.FullRevalidatedAt = now
		}
		cache.MarketContext[benchmark.Symbol] = series
		if err := s.saveEdgeBarCache(ctx, cache); err != nil {
			return err
		}
	}
	return nil
}

// analyzeEdgeWindows runs the Edge analysis over both published windows on the
// cached bars.
func analyzeEdgeWindows(statements []flexstmt.Statement, cache edgeBarCache, protectionRecords map[string]edgecore.ProtectionRecord) (map[string]edgecore.Result, error) {
	bars := make(map[int64][]edgecore.DailyBar, len(cache.Contracts))
	for _, series := range cache.Contracts {
		bars[series.ConID] = append([]edgecore.DailyBar(nil), series.Bars...)
	}
	contextBars := make(map[string][]edgecore.DailyBar, len(cache.MarketContext))
	for symbol, series := range cache.MarketContext {
		contextBars[symbol] = append([]edgecore.DailyBar(nil), series.Bars...)
	}
	baseCurrency := inferEdgeBaseCurrency(statements)
	windows := make(map[string]edgecore.Result, 2)
	for _, window := range []struct {
		key  string
		days int
	}{{"90d", 90}, {"365d", 365}} {
		result, analyzeErr := edgecore.Analyze(edgecore.Input{WindowDays: window.days, BaseCurrency: baseCurrency, Statements: statements, Bars: bars, ContextBars: contextBars, ProtectionRecords: protectionRecords})
		if analyzeErr != nil {
			return nil, analyzeErr
		}
		windows[window.key] = result
	}
	return windows, nil
}

// edgeBarRefreshPlan keeps full-history authority at contract granularity.
// A recent global cache refresh cannot prove a contract that appeared only
// after a corrected or expanded statement query received the 400-day seed.
func edgeBarRefreshPlan(now time.Time, globalFullDue bool, series edgeBarSeries) (lookback int, fetch bool) {
	seriesFullDue := series.FullRevalidatedAt.IsZero() || now.Sub(series.FullRevalidatedAt) >= edgeFullRevalidateAfter
	if !globalFullDue && !seriesFullDue && !series.FetchedAt.IsZero() && now.Sub(series.FetchedAt) < edgeDailyRefreshAfter {
		return 0, false
	}
	if globalFullDue || seriesFullDue {
		return edgeFullLookbackDays, true
	}
	return edgeDailyLookbackDays, true
}

// edgeOptionCloseReadAt is when a US session's last hourly bar is taken to be
// readable, in New York time: twenty minutes after the 16:00 close.
// Engineering allowance.
const edgeOptionCloseReadHour, edgeOptionCloseReadMinute = 16, 20

// edgeLastOptionCloseRead is the latest such instant at or before now, and
// edgeNextOptionCloseRead the first after it. Weekends and holidays are not
// skipped: a read on such an evening costs one request per live contract and
// returns what is already stored.
func edgeLastOptionCloseRead(now time.Time) time.Time {
	local := now.In(marketcal.NewYork())
	at := time.Date(local.Year(), local.Month(), local.Day(), edgeOptionCloseReadHour, edgeOptionCloseReadMinute, 0, 0, local.Location())
	if at.After(local) {
		at = at.AddDate(0, 0, -1)
	}
	return at
}

func edgeNextOptionCloseRead(now time.Time) time.Time {
	return edgeLastOptionCloseRead(now).AddDate(0, 0, 1)
}

// edgeOptionCloseDue reports an option series last read before the latest US
// close: that session's close is not in it yet. The 18-hour refresh alone
// let a contract's last sessions pass unread before it expired.
func edgeOptionCloseDue(now time.Time, series edgeBarSeries) bool {
	return !series.FetchedAt.IsZero() && series.FetchedAt.Before(edgeLastOptionCloseRead(now))
}

// edgeFetchDueAfterFailure holds back an option whose last ask failed less
// than edgeOptionRetryAfter ago. A stock is never held back: its failure
// reads as backfilling and is retried by the rebuild that follows.
func edgeFetchDueAfterFailure(now time.Time, spec edgeContractSpec, series edgeBarSeries) bool {
	return !spec.Option || series.FailedAt.IsZero() || series.FailedRead != edgeOptionReadVersion || now.Sub(series.FailedAt) >= edgeOptionRetryAfter
}

// edgeOptionReadVersion names the shape of the option read. 1 asked for
// daily bars, which IBKR does not serve for an option; 2 asked for hourly
// TRADES bars, which went unanswered on thin contracts; 3 asked for hourly
// MIDPOINT bars and kept each day's last, 30 sessions back; 4 reads a full
// look back in steps, about six months.
const edgeOptionReadVersion = 4

// edgeOptionRefreshSessions is a routine option refresh: one request.
const edgeOptionRefreshSessions = 30

// edgeOptionRefreshPlan adjusts the stock refresh plan for an option series.
// One read with an older request shape is repeated in full, so a contract
// still alive gets the sessions the older read could not reach. A series
// last read before the latest US close is read again. A routine refresh
// asks for one request's worth.
func edgeOptionRefreshPlan(now time.Time, lookback int, fetch bool, series edgeBarSeries) (int, bool) {
	if !series.FetchedAt.IsZero() && series.Read != edgeOptionReadVersion {
		return edgeFullLookbackDays, true
	}
	if !fetch && edgeOptionCloseDue(now, series) {
		fetch = true
	}
	if fetch && lookback != edgeFullLookbackDays {
		lookback = edgeOptionRefreshSessions
	}
	return lookback, fetch
}

// edgeOptionBrokenAfter is how many option reads may fail in one rebuild,
// with none answered, before the rest of the list is left unasked. On its
// first live rebuild all 38 reads failed and the broker session
// was redialled three minutes in; whatever a failing read costs the session,
// three an hour bounds it. Engineering bound.
const edgeOptionBrokenAfter = 3

func edgeOptionReadLooksBroken(failed, answered int) bool {
	return answered == 0 && failed >= edgeOptionBrokenAfter
}

// edgeFailReason is a failed read's error as one bounded line.
func edgeFailReason(err error) string {
	reason := strings.Join(strings.Fields(err.Error()), " ")
	if len(reason) > 240 {
		reason = reason[:240]
	}
	return reason
}

// edgeBarCacheForScope returns the bar cache for scope. A cache of another
// scope starts afresh, as it always did, with one exception: option series
// are set aside under their own scope and brought back when that scope
// returns. Stock and benchmark bars can be fetched again; an expired
// option's cannot. A parked series is never handed to another scope's
// analysis.
func edgeBarCacheForScope(cache edgeBarCache, scope string) edgeBarCache {
	if cache.ScopeFingerprint == scope {
		return cache
	}
	out := edgeBarCache{Version: edgeBarCacheVersion, ScopeFingerprint: scope, Contracts: map[string]edgeBarSeries{}, MarketContext: map[string]edgeBarSeries{}, Parked: map[string]map[string]edgeBarSeries{}}
	for parkedScope, series := range cache.Parked {
		if parkedScope == scope {
			maps.Copy(out.Contracts, series)
			continue
		}
		out.Parked[parkedScope] = series
	}
	if cache.ScopeFingerprint != "" {
		leaving := map[string]edgeBarSeries{}
		for key, series := range cache.Contracts {
			if series.Option {
				leaving[key] = series
			}
		}
		if len(leaving) > 0 {
			out.Parked[cache.ScopeFingerprint] = leaving
		}
	}
	if len(out.Parked) == 0 {
		out.Parked = nil
	}
	return out
}

func (s *Server) fetchEdgeBars(ctx context.Context, spec edgeContractSpec, lookback int) ([]edgecore.DailyBar, error) {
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
	return edgeDailyBarsFromHistory(raw, spec.ConID)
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
	return edgeDailyBarsFromHistory(raw, 0)
}

func edgeDailyBarsFromHistory(raw []ibkrlib.HistoricalBar, conid int64) ([]edgecore.DailyBar, error) {
	out := make([]edgecore.DailyBar, 0, len(raw))
	for _, bar := range raw {
		label := regimecore.HistoryBarSessionDate(bar)
		day, parseErr := time.Parse("2006-01-02", label)
		if parseErr != nil || bar.Close <= 0 {
			continue
		}
		out = append(out, edgecore.DailyBar{ConID: conid, Day: day, Close: bar.Close})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("no usable daily bars")
	}
	return out, nil
}

func edgeContracts(statements []flexstmt.Statement, from, now time.Time) []edgeContractSpec {
	byConID := map[int64]edgeContractSpec{}
	expiry := map[int64]string{}
	for _, statement := range statements {
		for _, instrument := range statement.Instruments {
			if instrument.ConID != 0 && instrument.Expiry != "" {
				expiry[instrument.ConID] = instrument.Expiry
			}
		}
	}
	// An option is listed through its expiry day in New York: its last
	// bar forms at that day's close, which UTC's date leaves three hours
	// later.
	today := now.In(marketcal.NewYork()).Format("2006-01-02")
	for _, statement := range statements {
		for _, trade := range statement.Trades {
			if trade.ConID == 0 || trade.ExecutedAt.Before(from) {
				continue
			}
			switch {
			case trade.AssetClass == "STK" || trade.AssetClass == "ETF":
				byConID[trade.ConID] = edgeContractSpec{ConID: trade.ConID, Symbol: trade.Symbol, Currency: trade.Currency}
			case trade.AssetClass == "OPT" && edgeExpiryDay(expiry[trade.ConID]) >= today:
				// Only a contract still alive has history at the broker.
				byConID[trade.ConID] = edgeContractSpec{ConID: trade.ConID, Symbol: trade.Symbol, Currency: trade.Currency, Option: true}
			}
		}
	}
	ids := make([]int64, 0, len(byConID))
	for conid := range byConID {
		ids = append(ids, conid)
	}
	slices.Sort(ids)
	out := make([]edgeContractSpec, 0, len(ids))
	for _, conid := range ids {
		out = append(out, byConID[conid])
	}
	return out
}

// edgeExpiryDay normalises a statement expiry (2026-03-20 or 20260320) to
// 2006-01-02, or "" when it is absent or unreadable.
func edgeExpiryDay(value string) string {
	value = strings.ReplaceAll(strings.TrimSpace(value), "-", "")
	if len(value) != 8 {
		return ""
	}
	return value[:4] + "-" + value[4:6] + "-" + value[6:]
}

func mergeEdgeBars(old, fresh []edgecore.DailyBar) []edgecore.DailyBar {
	byDay := map[string]edgecore.DailyBar{}
	for _, rows := range [][]edgecore.DailyBar{old, fresh} {
		for _, row := range rows {
			if row.Close > 0 && !row.Day.IsZero() {
				byDay[row.Day.UTC().Format("2006-01-02")] = row
			}
		}
	}
	keys := make([]string, 0, len(byDay))
	for key := range byDay {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) > 500 {
		keys = keys[len(keys)-500:]
	}
	out := make([]edgecore.DailyBar, 0, len(keys))
	for _, key := range keys {
		out = append(out, byDay[key])
	}
	return out
}

func missingEdgeManifestSections(statements []flexstmt.Statement) []string {
	return flexstmt.MissingQueryRequirements(statements)
}

func inferEdgeBaseCurrency(statements []flexstmt.Statement) string {
	counts := map[string]int{}
	for _, statement := range statements {
		for _, rate := range statement.FXRates {
			if rate.ToCurrency != "" {
				counts[rate.ToCurrency]++
			}
		}
	}
	best := ""
	for currency, count := range counts {
		if count > counts[best] || count == counts[best] && currency < best {
			best = currency
		}
	}
	if best != "" {
		return best
	}
	// A single currency carrying broker-stated fxRateToBase=1 is usable
	// evidence for an otherwise all-base-currency account. Multiple candidates
	// are ambiguous and deliberately remain unlabeled/unscored.
	candidates := map[string]bool{}
	for _, statement := range statements {
		for _, trade := range statement.Trades {
			if trade.FXRateToBase != nil && *trade.FXRateToBase == 1 && trade.Currency != "" {
				candidates[strings.ToUpper(trade.Currency)] = true
			}
		}
		for _, position := range statement.Positions {
			if position.FXRateToBase != nil && *position.FXRateToBase == 1 && position.Currency != "" {
				candidates[strings.ToUpper(position.Currency)] = true
			}
		}
	}
	if len(candidates) == 1 {
		for currency := range candidates {
			return currency
		}
	}
	return ""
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

// edgeProjectionEvidence is one account's accepted statements and the
// fingerprint of the rows they were rebuilt from.
type edgeProjectionEvidence struct {
	Statements  []flexstmt.Statement
	Fingerprint string
}

func (s *Server) loadEdgeProjectionEvidence(ctx context.Context, scope stateio.BrokerScope, scopeFingerprint string) (edgeProjectionEvidence, error) {
	return loadStatementEvidence(ctx, s.coreStore, s.activeStatementProjectionScope(), scope, scopeFingerprint)
}

// loadStatementEvidence rebuilds one account's statements from the store's
// view of them (projectionScope, see statementProjectionScopeForSelection).
func loadStatementEvidence(ctx context.Context, core *corestore.Store, projectionScope string, scope stateio.BrokerScope, scopeFingerprint string) (edgeProjectionEvidence, error) {
	var out edgeProjectionEvidence
	snapshot, err := core.LoadStatementProjectionSnapshot(ctx, projectionScope, statementProjectionMaxRows*25, statementProjectionMaxRows)
	if err != nil {
		return out, err
	}
	if len(snapshot.Records) == statementProjectionMaxRows*25 {
		return out, fmt.Errorf("edge statement projection exceeds supported size")
	}
	if len(snapshot.EquityDays) == statementProjectionMaxRows {
		return out, fmt.Errorf("edge statement equity projection exceeds supported size")
	}
	statements, err := edgeStatementsFromProjection(snapshot, scope)
	if err != nil {
		return out, err
	}
	out.Statements = statements
	out.Fingerprint = edgeProjectionFingerprintSnapshot(snapshot, scope, scopeFingerprint)
	return out, nil
}

func (s *Server) edgeProjectionFingerprint(ctx context.Context, scope stateio.BrokerScope, scopeFingerprint string) (string, error) {
	evidence, err := s.loadEdgeProjectionEvidence(ctx, scope, scopeFingerprint)
	if err != nil {
		return "", err
	}
	return evidence.Fingerprint, nil
}

func edgeProjectionFingerprintSnapshot(snapshot corestore.StatementProjectionSnapshot, scope stateio.BrokerScope, scopeFingerprint string) string {
	h := sha256.New()
	h.Write([]byte("canary.edge.projection.v1"))
	h.Write([]byte{0})
	h.Write([]byte(scopeFingerprint))
	for _, record := range snapshot.Records {
		if !strings.EqualFold(strings.TrimSpace(record.AccountKey), strings.TrimSpace(scope.Account)) {
			continue
		}
		h.Write([]byte{0})
		h.Write([]byte(record.Kind))
		h.Write([]byte{0})
		h.Write([]byte(record.RecordKey))
		h.Write([]byte{0})
		h.Write([]byte(record.GeneratedAt.UTC().Format(time.RFC3339Nano)))
		digest := sha256.Sum256(record.RawJSON)
		h.Write(digest[:])
	}
	for _, row := range snapshot.EquityDays {
		if !strings.EqualFold(strings.TrimSpace(row.AccountKey), strings.TrimSpace(scope.Account)) {
			continue
		}
		h.Write([]byte{0})
		h.Write([]byte("equity"))
		h.Write([]byte{0})
		h.Write([]byte(row.Day))
		h.Write([]byte{0})
		h.Write([]byte(row.EquityBaseText))
		h.Write([]byte{0})
		h.Write([]byte(row.GeneratedAt.UTC().Format(time.RFC3339Nano)))
	}
	return "evidence_" + hex.EncodeToString(h.Sum(nil)[:16])
}

func edgeStatementsFromProjection(snapshot corestore.StatementProjectionSnapshot, scope stateio.BrokerScope) ([]flexstmt.Statement, error) {
	account := strings.TrimSpace(scope.Account)
	statement := flexstmt.Statement{AccountID: account}
	positionSnapshots := []flexstmt.Statement{}
	have := false
	for _, record := range snapshot.Records {
		if !strings.EqualFold(strings.TrimSpace(record.AccountKey), account) {
			continue
		}
		have = true
		if record.GeneratedAt.After(statement.WhenGenerated) {
			statement.WhenGenerated = record.GeneratedAt.UTC()
		}
		switch record.Kind {
		case corestore.StatementRecordMetadata:
			var item statementMetadataProjectionPayload
			if err := json.Unmarshal(record.RawJSON, &item); err != nil || item.Version != statementProjectionVersion || item.FromDate.IsZero() || item.ToDate.IsZero() || item.FromDate.After(item.ToDate) || item.QueryFingerprint != "" && !validFlexQueryFingerprint(item.QueryFingerprint) {
				return nil, fmt.Errorf("decode Edge statement metadata projection")
			}
			if statement.FromDate.IsZero() || item.FromDate.Before(statement.FromDate) {
				statement.FromDate = item.FromDate.UTC()
			}
			if item.ToDate.After(statement.ToDate) {
				statement.ToDate = item.ToDate.UTC()
			}
			if item.ManifestVersion != "" {
				statement.ManifestVersion = item.ManifestVersion
			}
			for _, coverage := range item.Coverage {
				if coverage.Key != "open_positions" {
					statement.Coverage = append(statement.Coverage, coverage)
				}
			}
			if statementSectionPresent(item.Coverage, "open_positions") {
				positions := append([]flexstmt.OpenPosition{}, item.PositionSnapshot...)
				for i := range positions {
					positions[i].AccountID = account
				}
				positionCoverage := make([]flexstmt.SectionCoverage, 0, 1)
				for _, coverage := range item.Coverage {
					if coverage.Key == "open_positions" {
						positionCoverage = append(positionCoverage, coverage)
					}
				}
				positionSnapshots = append(positionSnapshots, flexstmt.Statement{
					AccountID: account, FromDate: item.FromDate.UTC(), ToDate: item.ToDate.UTC(),
					WhenGenerated: record.GeneratedAt.UTC(), ManifestVersion: item.ManifestVersion,
					Coverage: positionCoverage, Positions: positions,
				})
			}
		case corestore.StatementRecordTrade:
			var item flexstmt.Trade
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge trade projection: %w", err)
			}
			item.AccountID = account
			statement.Trades = append(statement.Trades, &item)
		case corestore.StatementRecordInstrument:
			var item flexstmt.Instrument
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge instrument projection: %w", err)
			}
			statement.Instruments = append(statement.Instruments, item)
		case corestore.StatementRecordPosition:
			var item flexstmt.OpenPosition
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge position projection: %w", err)
			}
			// Exact per-statement position snapshots live in metadata. Individual
			// rows remain projected and versioned for audit, but cannot represent
			// the broker-significant empty-snapshot case on their own.
		case corestore.StatementRecordOptionEvent:
			var item flexstmt.OptionEvent
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge option-event projection: %w", err)
			}
			item.AccountID = account
			statement.OptionEvents = append(statement.OptionEvents, item)
		case corestore.StatementRecordCorporateAction:
			var item flexstmt.CorporateAction
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge corporate-action projection: %w", err)
			}
			item.AccountID = account
			statement.CorporateActions = append(statement.CorporateActions, item)
		case corestore.StatementRecordTransfer:
			var item flexstmt.Transfer
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge transfer projection: %w", err)
			}
			item.AccountID = account
			statement.Transfers = append(statement.Transfers, item)
		case corestore.StatementRecordCash:
			var item flexstmt.CashLine
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge cash projection: %w", err)
			}
			statement.Cash = append(statement.Cash, item)
		case corestore.StatementRecordFXRate:
			var item flexstmt.FXRate
			if err := json.Unmarshal(record.RawJSON, &item); err != nil {
				return nil, fmt.Errorf("decode Edge FX projection: %w", err)
			}
			statement.FXRates = append(statement.FXRates, &item)
		default:
			return nil, fmt.Errorf("unsupported Edge statement projection kind %q", record.Kind)
		}
	}
	for _, row := range snapshot.EquityDays {
		if !strings.EqualFold(strings.TrimSpace(row.AccountKey), account) {
			continue
		}
		have = true
		day, err := time.Parse(time.DateOnly, row.Day)
		if err != nil {
			return nil, fmt.Errorf("decode Edge equity projection date: %w", err)
		}
		total, err := strconv.ParseFloat(row.EquityBaseText, 64)
		if err != nil {
			return nil, fmt.Errorf("decode Edge equity projection amount: %w", err)
		}
		statement.Equity = append(statement.Equity, flexstmt.EquityRow{ReportDate: day.UTC(), TotalBase: total})
		if row.GeneratedAt.After(statement.WhenGenerated) {
			statement.WhenGenerated = row.GeneratedAt.UTC()
		}
	}
	if !have {
		return nil, nil
	}
	return append([]flexstmt.Statement{statement}, positionSnapshots...), nil
}

func (s *Server) loadEdgePublication(ctx context.Context) (edgePublication, bool, error) {
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, edgePublicationStateKind)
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

func (s *Server) loadEdgeBarCache(ctx context.Context) (edgeBarCache, error) {
	out := edgeBarCache{Version: edgeBarCacheVersion, Contracts: map[string]edgeBarSeries{}, MarketContext: map[string]edgeBarSeries{}}
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, edgeBarCacheStateKind)
	if err != nil || !ok {
		return out, err
	}
	if err := json.Unmarshal(doc.JSON, &out); err != nil {
		return out, fmt.Errorf("decode Edge bar cache: %w", err)
	}
	if out.Version != 1 && out.Version != edgeBarCacheVersion {
		if out.Version != 2 {
			return out, fmt.Errorf("unsupported Edge bar cache version")
		}
	}
	// Version 1 tracked only a global full refresh. Existing contract series
	// therefore remain deliberately unproved until each one earns its own
	// marker. Versions 1 and 2 predate the optional market-context cache, which
	// starts empty and is regenerated without weakening the decision result.
	out.Version = edgeBarCacheVersion
	if out.Contracts == nil {
		out.Contracts = map[string]edgeBarSeries{}
	}
	if out.MarketContext == nil {
		out.MarketContext = map[string]edgeBarSeries{}
	}
	return out, nil
}

func (s *Server) saveEdgeBarCache(ctx context.Context, cache edgeBarCache) error {
	cache.Version = edgeBarCacheVersion
	raw, err := json.Marshal(cache)
	if err != nil {
		return err
	}
	return s.replaceEdgeStateDocument(ctx, edgeBarCacheStateKind, raw)
}

func (s *Server) replaceEdgeStateDocument(ctx context.Context, kind string, raw []byte) error {
	for range 4 {
		doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, kind)
		if err != nil {
			return err
		}
		expected := int64(0)
		if ok {
			expected = doc.Revision
		}
		_, err = s.coreStore.CompareAndSwapStateDocument(ctx, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: kind, ExpectedRevision: expected, JSON: raw})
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
		return edgeStateOnlyResult(rpc.EdgeStateActionRequired, "flex_configuration_required", window, horizon, params.AutomaticHorizon), nil, nil
	}
	if s.coreStore == nil {
		return nil, nil, fmt.Errorf("edge authority is unavailable")
	}
	scope := s.currentBrokerStateScope()
	if !brokerScopeConcrete(scope) {
		return edgeStateOnlyResult(rpc.EdgeStateUnavailable, "account_scope_unavailable", window, horizon, params.AutomaticHorizon), nil, nil
	}
	scopeFingerprint := edgeScopeFingerprint(scope)
	publication, ok, err := s.loadEdgePublication(ctx)
	if err != nil {
		return nil, nil, err
	}
	if !ok {
		state, reason := rpc.EdgeStateBackfilling, "snapshot_pending"
		return edgeStateOnlyResult(state, reason, window, horizon, params.AutomaticHorizon), nil, nil
	}
	if publication.ScopeFingerprint != scopeFingerprint {
		return edgeStateOnlyResult(rpc.EdgeStateUnavailable, "account_scope_changed", window, horizon, params.AutomaticHorizon), nil, nil
	}
	currentEvidence, fingerprintErr := s.edgeProjectionFingerprint(ctx, scope, scopeFingerprint)
	if fingerprintErr != nil {
		publication.State, publication.Reason = rpc.EdgeStateDegraded, "authority_unavailable"
	} else if publication.EvidenceFingerprint != "" && currentEvidence != publication.EvidenceFingerprint {
		publication.State, publication.Reason = rpc.EdgeStateDegraded, "evidence_changed"
	}
	coreResult, haveWindow := publication.Windows[window]
	if haveWindow && params.AutomaticHorizon {
		horizon = selectAutomaticEdgeHorizon(coreResult)
	}
	result := edgeStateOnlyResult(publication.State, publication.Reason, window, horizon, params.AutomaticHorizon)
	if result.Setup != nil {
		result.Setup.MissingRequirements = append([]string(nil), publication.MissingRequirements...)
	}
	result.LastFullRevalidation = publication.LastFullRevalidation
	if haveWindow {
		populateRPCEdgeResult(result, coreResult, horizon, limit, params.OptionOffset, params.OptionLimit, params.AutomaticHorizon)
		result.State, result.Reason = publication.State, publication.Reason
	}
	if params.ChangeID != "" {
		if !haveWindow {
			return nil, nil, errBadRequest("edge change is unavailable before a snapshot is published")
		}
		found := false
		for _, change := range coreResult.Changes {
			if change.ID == params.ChangeID {
				result.Change = rpcEdgeChange(change)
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
		if detail := rpcEdgeOptionDetail(coreResult.Options, params.OptionID); detail != nil {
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
		withholdEdgeProtectionContext(result)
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
		return edgeStateOnlyResult(rpc.EdgeStateUnavailable, "account_scope_changed", window, horizon, params.AutomaticHorizon), nil, nil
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

func edgeStateOnlyResult(state, reason, window string, horizon int, automatic bool) *rpc.EdgeResult {
	mode := "explicit"
	if automatic {
		mode = "automatic"
	}
	result := &rpc.EdgeResult{
		SchemaVersion: edgecore.SchemaVersion, State: state, Reason: reason, Window: window,
		HorizonSessions: horizon, AutomaticHorizon: automatic,
		HorizonSelection: rpc.EdgeHorizonSelection{Mode: mode, Reason: "snapshot_unavailable", MinimumSample: edgecore.MinimumPatternSample, MinimumCoveragePct: edgecore.MinimumAutomaticCoveragePct},
		MarketContext:    []rpc.EdgeMarketContextRollup{}, MarketContextMissing: []string{},
		ActionRollups: []rpc.EdgeActionRollup{}, Findings: []rpc.EdgeFinding{},
		Verdicts: rpc.EdgeVerdicts{Counts: []rpc.EdgeVerdictCount{}, Recent: []rpc.EdgeTradeVerdict{}}, ForwardTests: []rpc.EdgeForwardTest{},
		Options: rpc.EdgeOptionReview{Realized: rpc.EdgeOptionRealizedReview{Episodes: []rpc.EdgeOptionEpisodeSummary{}}, Open: rpc.EdgeOptionOpenReview{Positions: []rpc.EdgeOptionOpenPositionSummary{}},
			Decisions: rpc.EdgeOptionDecisions{Reasons: map[string]int{}, Actions: []rpc.EdgeOptionDecisionRoll{}}},
		Coverage: rpc.EdgeCoverage{ScoredByHorizon: map[int]int{}, ReasonCounts: map[string]int{}}, NotExecution: true,
	}
	if state == rpc.EdgeStateActionRequired || state == rpc.EdgeStateInsufficient && reason == "trade_history_unproved" {
		result.Setup = edgeSetup(reason)
	}
	return result
}

func edgeSetup(reason string) *rpc.EdgeSetup {
	steps := flexstmt.SetupSteps()
	if reason == "trade_history_unproved" {
		steps = []string{
			"Open the saved Activity Flex Query in IBKR Client Portal.",
			"Under Trades choose Executions, choose Select All fields, and save the query.",
			"Canary detects the corrected report and rebuilds the 365-day database automatically; use canary reporting status to follow it. Edge needs no parameters or debug export.",
		}
	}
	setup := &rpc.EdgeSetup{ManifestVersion: flexstmt.ManifestVersion, Steps: steps}
	for _, section := range flexstmt.CanonicalQueryManifest() {
		setup.Sections = append(setup.Sections, rpc.EdgeSectionRequirement{Key: section.Key, Label: section.Label, LevelOfDetail: section.LevelOfDetail, Fields: append([]string(nil), section.RequiredFields...)})
	}
	return setup
}

func populateRPCEdgeResult(out *rpc.EdgeResult, in edgecore.Result, horizon, limit, optionOffset, optionLimit int, automatic bool) {
	out.AsOf, out.Account, out.Fingerprint = in.AsOf, rpcEdgeAccount(in.Account), in.Fingerprint
	out.HorizonSessions, out.AutomaticHorizon = horizon, automatic
	out.HorizonSelection = edgeHorizonSelection(in, horizon, automatic)
	out.Coverage = rpc.EdgeCoverage{TradeChanges: in.Coverage.TradeChanges, EligibleChanges: in.Coverage.EligibleChanges, ScoredByHorizon: cloneIntMap(in.Coverage.ScoredByHorizon), ReasonCounts: cloneStringIntMap(in.Coverage.ReasonCounts), PresentSections: append([]string(nil), in.Coverage.PresentSections...), MissingSections: append([]string(nil), in.Coverage.MissingSections...)}
	out.Method = rpc.EdgeMethod{Metric: in.Method.Metric, Counterfactual: in.Method.Counterfactual, HorizonDefinition: in.Method.HorizonDefinition, HeadlineSelection: in.Method.HeadlineSelection, FindingRanking: in.Method.FindingRanking, MaterialityGate: in.Method.MaterialityGate, AutomaticHorizon: in.Method.AutomaticHorizon, MarketContext: in.Method.MarketContext, AccountDefinition: in.Method.AccountDefinition, Exclusions: in.Method.Exclusions, OptionsMethod: in.Method.OptionsMethod, NoCausalClaim: in.Method.NoCausalClaim, NoPredictiveClaim: in.Method.NoPredictiveClaim, NotInvestmentAdvice: in.Method.NotInvestmentAdvice}
	for _, rollup := range in.Rollups {
		row := rpc.EdgeActionRollup{Action: rollup.Action}
		for _, item := range rollup.Horizons {
			row.Horizons = append(row.Horizons, rpc.EdgeHorizonRollup{Sessions: item.Sessions, SampleCount: item.SampleCount, TotalBase: cloneAmount(item.TotalBase), MedianBase: cloneAmount(item.MedianBase), MarketContext: rpcEdgeMarketContextRollups(item.MarketContext)})
		}
		out.ActionRollups = append(out.ActionRollups, row)
	}
	for _, finding := range in.Findings {
		if finding.HorizonSessions != horizon || len(out.Findings) >= limit {
			continue
		}
		out.Findings = append(out.Findings, rpc.EdgeFinding{ChangeID: finding.ChangeID, Symbol: finding.Symbol, Action: finding.Action, Direction: finding.Direction, ExecutedAt: finding.ExecutedAt, HorizonSessions: finding.HorizonSessions, DecisionNotionalBase: finding.DecisionNotionalBase, DecisionImpactBase: finding.DecisionImpactBase, DecisionImpactPct: finding.DecisionImpactPct, MarketContext: rpcEdgeMarketContext(finding.MarketContext)})
	}
	out.Patterns = make([]rpc.EdgeDecisionPattern, 0, len(in.Patterns))
	for _, pattern := range in.Patterns {
		out.Patterns = append(out.Patterns, rpcEdgeDecisionPattern(pattern))
	}
	out.Options = rpcEdgeOptionReview(in.Options, optionOffset, optionLimit)
	out.Verdicts = rpcEdgeVerdicts(in)
	out.Headline = edgeHeadline(out)
}

func selectAutomaticEdgeHorizon(in edgecore.Result) int {
	bestHorizon, bestScored, bestLargest := 20, -1, -1
	for _, horizon := range []int{20, 5, 1} {
		selection := edgeHorizonSelection(in, horizon, true)
		if selection.Adequate {
			return horizon
		}
		if selection.ScoredChanges > bestScored || selection.ScoredChanges == bestScored && selection.LargestActionSample > bestLargest {
			bestHorizon, bestScored, bestLargest = horizon, selection.ScoredChanges, selection.LargestActionSample
		}
	}
	return bestHorizon
}

func edgeHorizonSelection(in edgecore.Result, horizon int, automatic bool) rpc.EdgeHorizonSelection {
	mode, reason := "explicit", "explicit_override"
	if automatic {
		mode, reason = "automatic", "best_available"
	}
	eligible, scored := in.Coverage.EligibleChanges, in.Coverage.ScoredByHorizon[horizon]
	coveragePct := 0.0
	if eligible > 0 {
		coveragePct = float64(scored) / float64(eligible) * 100
	}
	largest := 0
	for _, rollup := range in.Rollups {
		for _, item := range rollup.Horizons {
			if item.Sessions == horizon && item.SampleCount > largest {
				largest = item.SampleCount
			}
		}
	}
	adequate := scored >= edgecore.MinimumPatternSample && largest >= edgecore.MinimumPatternSample && coveragePct >= edgecore.MinimumAutomaticCoveragePct
	if automatic && adequate {
		reason = "longest_adequately_covered"
	}
	return rpc.EdgeHorizonSelection{Mode: mode, Reason: reason, EligibleChanges: eligible, ScoredChanges: scored, CoveragePct: coveragePct, LargestActionSample: largest, MinimumSample: edgecore.MinimumPatternSample, MinimumCoveragePct: edgecore.MinimumAutomaticCoveragePct, Adequate: adequate}
}

func edgeHeadline(result *rpc.EdgeResult) string {
	result.ReviewAction, result.ReviewDirection, result.ReviewNote = "", "", ""
	result.MarketContext = []rpc.EdgeMarketContextRollup{}
	result.MarketContextMissing = []string{}
	result.Headline = edgeUnselectedHeadline(result)
	populateEdgeLearningSummary(result)
	return result.Headline
}

func edgeUnselectedHeadline(result *rpc.EdgeResult) string {
	if slices.Contains(result.Coverage.MissingSections, "trades") {
		return "The completed one-year broker report returned no Trades section, so Canary cannot reconstruct past decisions. If this account traded during the period, verify Trades at execution detail in the saved Activity Flex Query; otherwise there is no trade history to score."
	}
	if result.Coverage.TradeChanges == 0 {
		return fmt.Sprintf("No position changes were observed in returned IBKR evidence for this %s window; account P/L remains separate when proven.", result.Window)
	}
	selection := result.HorizonSelection
	if result.Account == nil || result.Account.StartingEquityBase <= 0 {
		return fmt.Sprintf("No repeated %d-session pattern can clear the account-relative materiality gate because starting equity is unavailable; %d of %d eligible changes were scored.", result.HorizonSessions, selection.ScoredChanges, selection.EligibleChanges)
	}
	scored := fmt.Sprintf("%d of %d eligible changes were scored", selection.ScoredChanges, selection.EligibleChanges)
	if !selection.Adequate {
		// Name every evidence gate that failed. A reader must be able to tell
		// a coverage shortfall from a thin action sample without the JSON.
		parts := []string{scored}
		if selection.ScoredChanges < edgecore.MinimumPatternSample {
			parts = append(parts, fmt.Sprintf("at least %d scored changes are required", edgecore.MinimumPatternSample))
		}
		if selection.LargestActionSample < edgecore.MinimumPatternSample {
			parts = append(parts, fmt.Sprintf("the largest action sample is %d; at least %d is required within one action and direction", selection.LargestActionSample, edgecore.MinimumPatternSample))
		}
		if selection.CoveragePct < edgecore.MinimumAutomaticCoveragePct {
			parts = append(parts, fmt.Sprintf("coverage is %.1f%%; at least %.0f%% is required", selection.CoveragePct, edgecore.MinimumAutomaticCoveragePct))
		}
		return fmt.Sprintf("No repeated %d-session pattern clears the evidence gates: %s.", result.HorizonSessions, strings.Join(parts, "; "))
	}
	// Patterns split each action by direction, so the largest group can be
	// smaller than the pooled action sample the selection reports. A result
	// without typed patterns falls back to that pooled sample.
	largest, split := 0, false
	for _, p := range result.Patterns {
		for _, h := range p.Horizons {
			if h.Sessions == result.HorizonSessions {
				largest, split = max(largest, h.SampleCount), true
			}
		}
	}
	if !split {
		largest = selection.LargestActionSample
	}
	if largest < edgecore.MinimumPatternSample {
		return fmt.Sprintf("No repeated %d-session pattern clears the evidence gates: %s, but the largest action and direction group has %d %s; at least %d is required.", result.HorizonSessions, scored, largest, briefview.PluralNoun(largest, "observation"), edgecore.MinimumPatternSample)
	}
	return fmt.Sprintf("No repeated %d-session pattern clears the account-materiality gates: %s and the largest action and direction group has %d observations, but no group reaches %.2f%% of starting equity in total impact and %.2f%% in median impact.", result.HorizonSessions, scored, largest, edgecore.MinimumPatternTotalImpactEquityPct, edgecore.MinimumFindingImpactEquityPct)
}

func edgeActionPlural(action string) string {
	switch action {
	case edgecore.ActionOpen:
		return "opens"
	case edgecore.ActionAdd:
		return "adds"
	case edgecore.ActionTrim:
		return "trims"
	case edgecore.ActionExit:
		return "exits"
	default:
		return "changes"
	}
}

func rpcEdgeAccount(in *edgecore.AccountResult) *rpc.EdgeAccountResult {
	if in == nil {
		return nil
	}
	return &rpc.EdgeAccountResult{BaseCurrency: in.BaseCurrency, RequestedFrom: in.RequestedFrom, ActualFrom: in.ActualFrom, ActualTo: in.ActualTo, StartingEquityBase: in.StartingEquityBase, EndingEquityBase: in.EndingEquityBase, ExternalFlowsBase: in.ExternalFlowsBase, ProfitLossBase: in.ProfitLossBase, Definition: in.Definition}
}

// rpcEdgeOptionReview projects one page of each option list. Counts and
// known totals always describe every row; offset and limit pick rows from
// one canonical order, so pages of any size walk each list without a gap or
// a repeat.
func rpcEdgeOptionReview(in edgecore.OptionReview, offset, limit int) rpc.EdgeOptionReview {
	out := rpc.EdgeOptionReview{
		Cycles:    rpcEdgeOptionCycles(in.Cycles, offset, limit),
		Decisions: rpcEdgeOptionDecisions(in.Decisions),
		Coverage: rpc.EdgeOptionCoverage{
			ExecutionEpisodes: in.Coverage.ExecutionEpisodes, OpeningEpisodes: in.Coverage.OpeningEpisodes,
			OpeningOnlyZeroEpisodes: in.Coverage.OpeningOnlyZeroEpisodes, ClosingEpisodes: in.Coverage.ClosingEpisodes,
			MixedEpisodes: in.Coverage.MixedEpisodes, UnknownEpisodes: in.Coverage.UnknownEpisodes, EventEpisodes: in.Coverage.EventEpisodes,
		},
		Realized: rpc.EdgeOptionRealizedReview{
			KnownPNLBase: cloneAmount(in.Realized.KnownPNLBase), PositiveCount: in.Realized.PositiveCount, NegativeCount: in.Realized.NegativeCount,
			FlatCount: in.Realized.FlatCount, CompleteCount: in.Realized.CompleteCount, PartialCount: in.Realized.PartialCount,
			UnavailableCount: in.Realized.UnavailableCount, TotalCount: len(in.Realized.Episodes), Episodes: []rpc.EdgeOptionEpisodeSummary{},
		},
		Open: rpc.EdgeOptionOpenReview{
			SnapshotDate: in.Open.SnapshotDate, KnownPNLBase: cloneAmount(in.Open.KnownPNLBase), PositiveCount: in.Open.PositiveCount,
			NegativeCount: in.Open.NegativeCount, FlatCount: in.Open.FlatCount, CompleteCount: in.Open.CompleteCount,
			UnavailableCount: in.Open.UnavailableCount, TotalCount: len(in.Open.Positions), Positions: []rpc.EdgeOptionOpenPositionSummary{},
		},
	}
	episodes, next := edgeOptionPage(orderEdgeOptionEpisodes(in.Realized.Episodes), offset, limit)
	for _, episode := range episodes {
		out.Realized.Episodes = append(out.Realized.Episodes, rpcEdgeOptionEpisodeSummary(episode))
	}
	out.Realized.Offset, out.Realized.NextOffset = offset, next
	out.Realized.Truncated = out.Realized.TotalCount > len(out.Realized.Episodes)
	positions, next := edgeOptionPage(orderEdgeOptionOpenPositions(in.Open.Positions), offset, limit)
	for _, position := range positions {
		out.Open.Positions = append(out.Open.Positions, rpcEdgeOptionOpenSummary(position))
	}
	out.Open.Offset, out.Open.NextOffset = offset, next
	out.Open.Truncated = out.Open.TotalCount > len(out.Open.Positions)
	return out
}

// edgeOptionPage returns rows [offset, offset+limit) of an ordered list and
// the offset of the next page, nil when no row remains.
func edgeOptionPage[T any](ordered []T, offset, limit int) ([]T, *int) {
	start := min(max(offset, 0), len(ordered))
	end := min(len(ordered), start+limit)
	if end < len(ordered) {
		return ordered[start:end], &end
	}
	return ordered[start:end], nil
}

// orderEdgeOptionEpisodes is the canonical realized order: episodes with a
// numeric P/L ranked as the default page shows them, then the rest, which
// are counted but never magnitude-ranked, in their dated order.
func orderEdgeOptionEpisodes(in []edgecore.OptionEpisode) []edgecore.OptionEpisode {
	out := rankEdgeOptionEpisodes(in, rpc.MaxEdgeOptionResults)
	for _, episode := range in {
		if episode.RealizedPNLBase == nil {
			out = append(out, episode)
		}
	}
	return out
}

func orderEdgeOptionOpenPositions(in []edgecore.OptionOpenPosition) []edgecore.OptionOpenPosition {
	out := rankEdgeOptionOpenPositions(in, rpc.MaxEdgeOptionResults)
	for _, position := range in {
		if position.OpenPNLBase == nil {
			out = append(out, position)
		}
	}
	return out
}

func rankEdgeOptionEpisodes(in []edgecore.OptionEpisode, seat int) []edgecore.OptionEpisode {
	candidates := make([]edgecore.OptionEpisode, 0, len(in))
	for _, episode := range in {
		if episode.RealizedPNLBase != nil {
			candidates = append(candidates, episode)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		left, right := math.Abs(*candidates[i].RealizedPNLBase), math.Abs(*candidates[j].RealizedPNLBase)
		if math.Abs(left-right) > 1e-12 {
			return left > right
		}
		return candidates[i].ID < candidates[j].ID
	})
	return seatEdgeOptionSigns(candidates, seat, func(row edgecore.OptionEpisode) float64 { return *row.RealizedPNLBase })
}

func rankEdgeOptionOpenPositions(in []edgecore.OptionOpenPosition, seat int) []edgecore.OptionOpenPosition {
	candidates := make([]edgecore.OptionOpenPosition, 0, len(in))
	for _, position := range in {
		if position.OpenPNLBase != nil {
			candidates = append(candidates, position)
		}
	}
	sort.Slice(candidates, func(i, j int) bool {
		left, right := math.Abs(*candidates[i].OpenPNLBase), math.Abs(*candidates[j].OpenPNLBase)
		if math.Abs(left-right) > 1e-12 {
			return left > right
		}
		return candidates[i].ID < candidates[j].ID
	})
	return seatEdgeOptionSigns(candidates, seat, func(row edgecore.OptionOpenPosition) float64 { return *row.OpenPNLBase })
}

// seatEdgeOptionSigns returns every row of a magnitude-sorted list, with a
// gain and a loss inside the first seat rows when both exist: the first row
// of a missing sign moves into the last seat and the rows it passes shift
// down one place, so the order stays a permutation and paging stays whole.
func seatEdgeOptionSigns[T any](sorted []T, seat int, value func(T) float64) []T {
	out := append([]T{}, sorted...)
	if seat <= 0 || len(out) <= seat {
		return out
	}
	hasPositive, hasNegative := false, false
	for _, row := range out[:seat] {
		hasPositive = hasPositive || value(row) > 0
		hasNegative = hasNegative || value(row) < 0
	}
	if hasPositive && hasNegative {
		return out
	}
	for j := seat; j < len(out); j++ {
		if row := out[j]; !hasPositive && value(row) > 0 || !hasNegative && value(row) < 0 {
			copy(out[seat:j+1], out[seat-1:j])
			out[seat-1] = row
			break
		}
	}
	sort.SliceStable(out[:seat], func(i, j int) bool { return math.Abs(value(out[i])) > math.Abs(value(out[j])) })
	return out
}

func rpcEdgeOptionEpisodeSummary(in edgecore.OptionEpisode) rpc.EdgeOptionEpisodeSummary {
	out := rpc.EdgeOptionEpisodeSummary{
		ID: in.ID, Grouping: in.Grouping, Lifecycle: in.Lifecycle, EventType: in.EventType, Underlying: in.Underlying,
		ActivityFrom: in.ActivityFrom, ActivityTo: in.ActivityTo, RealizedPNLBase: cloneAmount(in.RealizedPNLBase), PNLStatus: in.PNLStatus,
		MissingEvidence: append([]string(nil), in.MissingEvidence...), Legs: []rpc.EdgeOptionLegIdentity{},
	}
	for _, leg := range in.Legs {
		out.Legs = append(out.Legs, rpc.EdgeOptionLegIdentity{Symbol: leg.Symbol, Underlying: leg.Underlying, Expiry: leg.Expiry, Strike: cloneAmount(leg.Strike), PutCall: leg.PutCall})
	}
	return out
}

func rpcEdgeOptionOpenSummary(in edgecore.OptionOpenPosition) rpc.EdgeOptionOpenPositionSummary {
	return rpc.EdgeOptionOpenPositionSummary{
		ID: in.ID, Symbol: in.Symbol, Underlying: in.Underlying, SnapshotDate: in.SnapshotDate, Expiry: in.Expiry,
		Strike: cloneAmount(in.Strike), PutCall: in.PutCall, OpenPNLBase: cloneAmount(in.OpenPNLBase), PNLStatus: in.PNLStatus,
		MissingEvidence: append([]string(nil), in.MissingEvidence...),
	}
}

func rpcEdgeOptionDetail(in edgecore.OptionReview, id string) *rpc.EdgeOptionDetail {
	for _, episode := range in.Realized.Episodes {
		if episode.ID != id {
			continue
		}
		detail := rpcEdgeOptionEpisodeDetail(episode)
		return &rpc.EdgeOptionDetail{ID: id, Kind: "realized_episode", Episode: &detail}
	}
	for _, position := range in.Open.Positions {
		if position.ID != id {
			continue
		}
		detail := rpcEdgeOptionOpenDetail(position)
		return &rpc.EdgeOptionDetail{ID: id, Kind: "open_position", OpenPosition: &detail}
	}
	return nil
}

func rpcEdgeOptionEpisodeDetail(in edgecore.OptionEpisode) rpc.EdgeOptionEpisodeDetail {
	out := rpc.EdgeOptionEpisodeDetail{
		ID: in.ID, Grouping: in.Grouping, Lifecycle: in.Lifecycle, EventType: in.EventType, Underlying: in.Underlying,
		ActivityFrom: in.ActivityFrom, ActivityTo: in.ActivityTo, RealizedPNLBase: cloneAmount(in.RealizedPNLBase), PNLStatus: in.PNLStatus,
		MissingEvidence: append([]string(nil), in.MissingEvidence...), Legs: []rpc.EdgeOptionEpisodeLeg{},
	}
	for _, leg := range in.Legs {
		out.Legs = append(out.Legs, rpc.EdgeOptionEpisodeLeg{
			ID: leg.ID, Symbol: leg.Symbol, Underlying: leg.Underlying, Expiry: leg.Expiry, Strike: cloneAmount(leg.Strike), PutCall: leg.PutCall,
			Multiplier: cloneAmount(leg.Multiplier), Side: leg.Side, OpenClose: leg.OpenClose, Quantity: cloneAmount(leg.Quantity), ExecutionPrice: cloneAmount(leg.ExecutionPrice),
			Currency: leg.Currency, RealizedPNLBase: cloneAmount(leg.RealizedPNLBase), DirectCostsBase: cloneAmount(leg.DirectCostsBase), MissingEvidence: append([]string(nil), leg.MissingEvidence...),
		})
	}
	return out
}

func rpcEdgeOptionOpenDetail(in edgecore.OptionOpenPosition) rpc.EdgeOptionOpenPositionDetail {
	return rpc.EdgeOptionOpenPositionDetail{
		EdgeOptionOpenPositionSummary: rpcEdgeOptionOpenSummary(in), Multiplier: cloneAmount(in.Multiplier), Side: in.Side,
		Quantity: cloneAmount(in.Quantity), MarkPrice: cloneAmount(in.MarkPrice), CostBasisMoney: cloneAmount(in.CostBasisMoney), Currency: in.Currency,
	}
}

func rpcEdgeChange(in edgecore.Change) *rpc.EdgeChangeDetail {
	out := &rpc.EdgeChangeDetail{ProtectionContext: rpcEdgeProtectionContext(in.ProtectionContext), ID: in.ID, Symbol: in.Symbol, AssetClass: in.AssetClass, Currency: in.Currency, Action: in.Action, Direction: in.Direction, ExecutedAt: in.ExecutedAt, DeltaQuantity: in.DeltaQuantity, PositionBefore: in.PositionBefore, PositionAfter: in.PositionAfter, ExecutionVWAP: cloneAmount(in.ExecutionVWAP), Multiplier: cloneAmount(in.Multiplier), ExecutionNotionalBase: cloneAmount(in.ExecutionNotionalBase), DirectCostsBase: cloneAmount(in.DirectCostsBase)}
	for _, score := range in.Scores {
		row := rpc.EdgeHorizonScore{Sessions: score.Sessions, HorizonClose: cloneAmount(score.HorizonClose), CloseSource: score.CloseSource, HorizonFX: cloneAmount(score.HorizonFX), DecisionNotionalBase: cloneAmount(score.DecisionNotionalBase), DecisionImpactBase: cloneAmount(score.DecisionImpactBase), DecisionImpactPct: cloneAmount(score.DecisionImpactPct), MarketContext: rpcEdgeMarketContext(score.MarketContext), Reason: score.Reason}
		if score.HorizonDay != nil {
			day := *score.HorizonDay
			row.HorizonDay = &day
		}
		out.Scores = append(out.Scores, row)
	}
	out.Verdict = rpcEdgeVerdict(in.Verdict)
	out.Position = rpcEdgeChangePosition(in.Position)
	return out
}

// rpcEdgeChangePosition serves what an option decision's position says
// about it. The price the kept contracts fetched later stays out: the price
// after a sale is collected for sell-or-hold rules, read in aggregate
// (options.decisions), and is not said row by row.
func rpcEdgeChangePosition(in *edgecore.PositionOutcome) *rpc.EdgeChangePosition {
	if in == nil {
		return nil
	}
	return &rpc.EdgeChangePosition{State: in.State, Reason: in.Reason, PositionID: in.PositionID, ClosedBy: in.ClosedBy, PositionGrade: in.PositionGrade,
		PositionPNLBase: cloneAmount(in.PositionPNLBase), ReferenceKind: in.ReferenceKind, ResultPct: cloneAmount(in.ResultPct)}
}

func rpcEdgeVerdict(in edgecore.Verdict) rpc.EdgeVerdict {
	if in.Label == "" {
		// A publication written before verdicts existed.
		return rpc.EdgeVerdict{Label: edgecore.VerdictNone}
	}
	return rpc.EdgeVerdict{Label: in.Label, Basis: in.Basis, Sessions: in.Sessions, ImpactBase: cloneAmount(in.ImpactBase), Reason: in.Reason}
}

// rpcEdgeVerdicts lists the newest decisions first; in.Changes is in
// execution order.
func rpcEdgeVerdicts(in edgecore.Result) rpc.EdgeVerdicts {
	out := rpc.EdgeVerdicts{Counts: []rpc.EdgeVerdictCount{}, Recent: []rpc.EdgeTradeVerdict{}}
	for _, row := range in.Verdicts {
		out.Counts = append(out.Counts, rpc.EdgeVerdictCount{AssetClass: row.AssetClass, Helped: row.Helped, Hurt: row.Hurt, NoDifference: row.NoDifference, None: row.None})
	}
	for _, change := range slices.Backward(in.Changes) {
		if len(out.Recent) == rpc.MaxEdgeRecentVerdicts {
			break
		}
		out.Recent = append(out.Recent, rpc.EdgeTradeVerdict{ChangeID: change.ID, Symbol: change.Symbol, AssetClass: change.AssetClass, Action: change.Action, Direction: change.Direction, ExecutedAt: change.ExecutedAt, Verdict: rpcEdgeVerdict(change.Verdict), Position: rpcEdgeChangePosition(change.Position)})
	}
	return out
}

func rpcEdgeMarketContext(in []edgecore.MarketContext) []rpc.EdgeMarketContext {
	out := make([]rpc.EdgeMarketContext, 0, len(in))
	for _, row := range in {
		out = append(out, rpc.EdgeMarketContext{Key: row.Key, Label: row.Label, Kind: row.Kind, StartDay: row.StartDay, EndDay: row.EndDay, StartClose: row.StartClose, EndClose: row.EndClose, ChangePct: row.ChangePct, ChangePoints: cloneAmount(row.ChangePoints)})
	}
	return out
}

func rpcEdgeMarketContextRollups(in []edgecore.MarketContextRollup) []rpc.EdgeMarketContextRollup {
	out := make([]rpc.EdgeMarketContextRollup, 0, len(in))
	for _, row := range in {
		out = append(out, rpc.EdgeMarketContextRollup{Key: row.Key, Label: row.Label, Kind: row.Kind, SampleCount: row.SampleCount, MedianChangePct: cloneAmount(row.MedianChangePct), MedianChangePoints: cloneAmount(row.MedianChangePoints)})
	}
	return out
}

func cloneAmount(value *float64) *float64 {
	if value == nil {
		return nil
	}
	copy := *value
	return &copy
}

func cloneIntMap(in map[int]int) map[int]int {
	out := make(map[int]int, len(in))
	maps.Copy(out, in)
	return out
}

func cloneStringIntMap(in map[string]int) map[string]int {
	out := make(map[string]int, len(in))
	maps.Copy(out, in)
	return out
}
