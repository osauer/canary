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
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/edgeview"
	"github.com/osauer/canary/v5/internal/daemon/flexstore"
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
		projected            flexstore.Evidence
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
	fetchFailures, options, err := refreshEdgeContractBars(ctx, cache, contracts, now, full, s.fetchEdgeBars, s.saveEdgeBarCache)
	if err != nil {
		return err
	}
	s.reportEdgeOptionReads(options)
	if err := refreshEdgeMarketContext(ctx, cache, now, full, s.fetchEdgeMarketBars, s.saveEdgeBarCache); err != nil {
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
func (s *Server) edgeSimulatorEvidence(ctx context.Context, configured bool, scope stateio.BrokerScope) *flexstore.Evidence {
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
// ETF reads failed and how the option reads went; an option that cannot be
// read degrades nothing.
func refreshEdgeContractBars(ctx context.Context, cache edgeBarCache, contracts []edgeContractSpec, now time.Time, full bool,
	fetch func(ctx context.Context, spec edgeContractSpec, lookback int) ([]edgecore.DailyBar, error), save func(ctx context.Context, cache edgeBarCache) error) (int, edgeOptionReads, error) {
	fetchFailures := 0
	var options edgeOptionReads
	for _, spec := range contracts {
		key := strconv.FormatInt(spec.ConID, 10)
		series := cache.Contracts[key]
		lookback, due := edgeBarRefreshPlan(now, full, series)
		if spec.Option {
			lookback, due = edgeOptionRefreshPlan(now, lookback, due, series)
		}
		if !due || !edgeFetchDueAfterFailure(now, spec, series) {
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
		bars, fetchErr := fetch(ctx, spec, lookback)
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
			if err := save(ctx, cache); err != nil {
				return fetchFailures, options, err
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
		if err := save(ctx, cache); err != nil {
			return fetchFailures, options, err
		}
	}
	return fetchFailures, options, nil
}

// summary is the rebuild's option requests in one line, empty when it made
// none, and the reason the read looks broken, empty when it does not.
func (r edgeOptionReads) summary() (line, broken string) {
	if r.asked == 0 {
		return "", ""
	}
	line = fmt.Sprintf("Canary Edge: asked IBKR for the closes of %d live option contracts, %d answered", r.asked, r.asked-r.failed)
	if r.failed > 0 {
		line += fmt.Sprintf("; first failure: %s", edgeFailReason(r.firstErr))
	}
	if r.skipped > 0 {
		line += fmt.Sprintf("; %d more were not asked because the first %d all failed", r.skipped, edgeOptionBrokenAfter)
	}
	if r.looksBroken() {
		broken = edgeFailReason(r.firstErr)
	}
	return line, broken
}

// reportEdgeOptionReads logs one summary line for the rebuild's option
// requests.
//
// The daemon logs at warn by default, so an INFO line is seen by nobody. A
// read that looks broken (the first asks all failed, none answered) warns,
// once per distinct reason; every failure's reason is also kept on its series.
// A rebuild in which contracts answered is routine and stays at info.
func (s *Server) reportEdgeOptionReads(options edgeOptionReads) {
	line, reason := options.summary()
	if line == "" {
		return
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
func refreshEdgeMarketContext(ctx context.Context, cache edgeBarCache, now time.Time, full bool,
	fetch func(ctx context.Context, symbol string, lookback int) ([]edgecore.DailyBar, error), save func(ctx context.Context, cache edgeBarCache) error) error {
	for _, benchmark := range edgecore.MarketBenchmarks() {
		series := cache.MarketContext[benchmark.Symbol]
		lookback, due := edgeBarRefreshPlan(now, full, series)
		if !due {
			continue
		}
		contextBars, fetchErr := fetch(ctx, benchmark.Symbol, lookback)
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
		if err := save(ctx, cache); err != nil {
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
	baseCurrency := flexstore.BaseCurrency(statements)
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

func (s *Server) loadEdgeProjectionEvidence(ctx context.Context, scope stateio.BrokerScope, scopeFingerprint string) (flexstore.Evidence, error) {
	return flexstore.LoadEvidence(ctx, s.coreStore, s.activeStatementProjectionScope(), scope, scopeFingerprint)
}

func (s *Server) edgeProjectionFingerprint(ctx context.Context, scope stateio.BrokerScope, scopeFingerprint string) (string, error) {
	evidence, err := s.loadEdgeProjectionEvidence(ctx, scope, scopeFingerprint)
	if err != nil {
		return "", err
	}
	return evidence.Fingerprint, nil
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
	doc, ok, err := s.coreStore.GetStateDocument(ctx, stateio.DaemonStateScope, edgeBarCacheStateKind)
	if err != nil || !ok {
		return newEdgeBarCache(), err
	}
	return decodeEdgeBarCache(doc.JSON)
}

func newEdgeBarCache() edgeBarCache {
	return edgeBarCache{Version: edgeBarCacheVersion, Contracts: map[string]edgeBarSeries{}, MarketContext: map[string]edgeBarSeries{}}
}

// decodeEdgeBarCache reads a stored cache of this or an earlier version.
func decodeEdgeBarCache(raw []byte) (edgeBarCache, error) {
	out := newEdgeBarCache()
	if err := json.Unmarshal(raw, &out); err != nil {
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

// encode is the cache as it is stored.
func (c edgeBarCache) encode() ([]byte, error) {
	c.Version = edgeBarCacheVersion
	return json.Marshal(c)
}

func (s *Server) saveEdgeBarCache(ctx context.Context, cache edgeBarCache) error {
	raw, err := cache.encode()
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
