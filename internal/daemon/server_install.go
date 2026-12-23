// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"time"

	"github.com/osauer/canary/v4/internal/daemon/earnings"
	"github.com/osauer/canary/v4/internal/daemon/gammastore"
	"github.com/osauer/canary/v4/internal/daemon/regimecore"
	"github.com/osauer/canary/v4/internal/xdgcache"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// installFXRateCache installs the legacy codec path without reading it.
// Server.New runs before the persistence lock; only the unpublished cutover
// importer may read legacy JSON. Start later attaches daemon.db and loads its
// current FX projection.
func (s *Server) installFXRateCache() {
	dir, err := xdgcache.Root()
	if err != nil {
		s.logger.Warnf("fx rate cache: resolve dir: %v (persistence disabled)", err)
		return
	}
	s.marketCaches.fxRates = newFXRateCacheWithStoreCold(newFXRateStore(dir), time.Now, s.logger)
}

// installEarningsCache installs the legacy codec path cold for the same
// pre-lock reason as installFXRateCache. Start replaces it with daemon.db.
func (s *Server) installEarningsCache() {
	dir, err := xdgcache.Root()
	if err != nil {
		s.logger.Warnf("earnings cache: resolve dir: %v (persistence disabled)", err)
		dir = ""
	}
	cache := earnings.NewCacheCold(dir, s.logger.Warnf, s.logger.Debugf)
	// The WSH feed comes through the IBKR connector; under OpenD each held name
	// would warn of a gateway outage on every read.
	if s.opendBroker.opend == nil {
		if err := cache.SetSecondaryProvider(earnings.WSHProvider, s.fetchWSHEarningsProvider); err != nil {
			s.logger.Warnf("earnings cache: install IBKR WSH provider: %v", err)
		}
		cache.SetSecondaryEntitlementProbe(s.probeWSHEntitlement)
	}
	if err := cache.SetIdentityFetcher(s.fetchEarningsIdentity); err != nil {
		s.logger.Warnf("earnings cache: install broker identity reader: %v", err)
	}
	releases := earnings.NewReleaseList(dir, s.logger.Warnf)
	if s.storage.disableMacroSources {
		// A simulated or offline daemon asks no public earnings site; the
		// loopback discard port refuses at once.
		cache.SetFetchURL(simulatorOfflineURL + "/%s")
		releases.SetURL(simulatorOfflineURL)
	}
	s.earningsState.earnings, s.earningsState.releases = cache, releases
}

func (s *Server) installEarningsTerminalStore() {
	path := ""
	if s.cfg != nil {
		path = s.cfg.Rulebook.TerminalEvidenceFile
	}
	s.earningsState.earningsTerminal = earnings.NewTerminalStore(path)
}

// installGammaZeroCache replaces the bootstrap in-memory gamma cache
// with a store-backed one. Best-effort: a missing XDG_CACHE_HOME /
// HOME pair leaves the in-memory cache in place — every restart pays
// the full multi-minute compute, but the daemon itself starts fine.
//
// When the store is attached, the cache's first use loads any persisted
// result from today's NY session as the current one, so the first caller after
// restart skips the compute; failing that, the latest compatible prior
// result is served as last-good context. See
// docs/docs/internals/gamma-cache.md for the cost/benefit
// rationale (cold combined runs can cross the 5-min threshold).
func (s *Server) installGammaZeroCache() {
	dir, err := gammastore.ZeroStoreDefaultDir()
	if err != nil {
		s.logger.Warnf("gamma cache: resolve dir: %v (persistence disabled)", err)
		return
	}
	s.gamma.zeroGamma = newGammaZeroCacheWithStore(gammastore.NewZeroStore(dir), time.Now(), gammaServerLog{s})
	if diagPath, diagErr := gammaSkewDiagDefaultPath(); diagErr == nil {
		s.gamma.zeroGamma.skewDiag = &gammaSkewDiagJournal{path: diagPath}
	} else {
		s.logger.Warnf("gamma skew diag: resolve path: %v (journaling disabled)", diagErr)
	}
	s.gamma.gammaOI = gammastore.NewOpenInterestStore(dir)
	s.gamma.gammaGrids = gammastore.NewExpiryGridStore(dir)
}

// installStreakStore constructs the regime-streak persistence layer.
// Best-effort: a missing XDG_CACHE_HOME / HOME pair leaves streaks
// nil and the daemon runs without persistence (every restart resets
// the counters). The regime-snapshot path nil-guards before calling
// Tick so the rest of the row population continues unaffected.
func (s *Server) installStreakStore() {
	dir, err := xdgcache.Root()
	if err != nil {
		s.logger.Warnf("regime streaks: resolve cache dir: %v (counters disabled)", err)
		return
	}
	s.regime.streaks = regimecore.NewStreakStore(dir)
	if path, err := regimeDecisionsDefaultPath(); err != nil {
		s.logger.Warnf("regime decisions: resolve state path: %v (journal disabled)", err)
	} else {
		s.regime.regimeDecisions = &regimeDecisionJournal{path: path}
	}
}

func (s *Server) installOrderJournalStore() {
	path, err := defaultOrderJournalPath()
	if err != nil {
		s.warnf("order journal: resolve state path: %v (order audit disabled)", err)
		return
	}
	s.orders.orderJournal = newOrderJournalStore(path)
}

func (s *Server) installPlatformSettingsStore() {
	path, err := defaultPlatformSettingsPath()
	if err != nil {
		s.warnf("platform settings: resolve state path: %v (runtime settings disabled)", err)
		return
	}
	// New runs before the instance/persistence locks are won. Resolve the
	// legacy path for the explicit cutover only; never read it here. The Start
	// winner imports it into an unpublished daemon.db, then bindCore publishes
	// the authoritative value.
	s.policies.platformSettings = &platformSettingsStore{path: path, data: platformSettingsData{Version: platformSettingsDocVersion}}
}

func (s *Server) installRegimeSeriesCache() {
	dir, err := regimecore.SeriesCacheDefaultDir()
	if err != nil {
		s.logger.Warnf("regime series cache: resolve dir: %v (persistence disabled)", err)
		return
	}
	s.regime.regimeSeries = regimecore.NewSeriesCache(dir, s.warnf)
}

func (s *Server) installRegimeHistoryCache() {
	dir, err := regimecore.HistoryCacheDefaultDir()
	if err != nil {
		s.logger.Warnf("regime history cache: resolve dir: %v (persistence disabled)", err)
		return
	}
	s.regime.regimeHistory = regimecore.NewHistoryCache(dir, s.warnf)
	s.regime.regimeHistory.SetOpenD(s.opendBroker.opend != nil)
}

// infof / warnf are nil-safe wrappers around s.logger. The tests that
// construct a zero-value Server directly (breadth_connector_test.go)
// reach installBreadthEngine / installMembersRefresher with logger=nil;
// these wrappers let those tests keep working without seeding a logger
// the test doesn't need.
func (s *Server) infof(format string, args ...any) {
	if s.logger != nil {
		s.logger.Infof(format, args...)
	}
}

func (s *Server) warnf(format string, args ...any) {
	if s.logger != nil {
		s.logger.Warnf(format, args...)
	}
}

func (s *Server) debugf(format string, args ...any) {
	if s.logger != nil {
		s.logger.Debugf(format, args...)
	}
}

// installContractStore constructs the legacy contract-cache codec used to
// locate cutover input. Runtime attachment switches it to daemon.db before any
// load; if legacy path resolution fails, attachCoreMarketAuthority installs a
// cold codec directly against SQLite.
func (s *Server) installContractStore() {
	dir, err := ibkrlib.DefaultContractStoreDir()
	if err != nil {
		s.logger.Warnf("contract cache: resolve dir: %v (persistence disabled)", err)
		return
	}
	s.marketCaches.contractStore = ibkrlib.NewContractStore(dir)
}

// installSubs wires the per-symbol subscription manager onto s. Called by
// New (production path) and by test helpers that construct *Server directly
// without going through New. The connector closure re-fetches via
// gatewayConnector on each call so a daemon-side reconnect is observed
// without re-registering the manager.
func (s *Server) installSubs() {
	s.marketCaches.subs = newSubManager(func() marketQuotes {
		a := s.brokerReads()
		if a == nil {
			return nil
		}
		return a
	})
}
