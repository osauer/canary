// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"time"

	"github.com/osauer/canary/v5/internal/daemon/earnings"
	"github.com/osauer/canary/v5/internal/daemon/fxrates"
	"github.com/osauer/canary/v5/internal/daemon/orderbook"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/xdgcache"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// installFXRateCache builds the cold rate cache. Server.New runs before the
// persistence lock; Start attaches daemon.db and loads its current rates.
func (s *Server) installFXRateCache() {
	s.marketCaches.fxRates = fxrates.NewLogged(time.Now, s.logger.Infof, s.logger.Warnf)
}

// installEarningsCache builds the cold earnings cache for the same pre-lock
// reason as installFXRateCache, and the release list, which keeps a file of
// its own.
func (s *Server) installEarningsCache() {
	cache := earnings.NewCacheMemory(s.logger.Warnf, s.logger.Debugf)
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
	dir, err := xdgcache.Root()
	if err != nil {
		s.logger.Warnf("earnings release list: resolve dir: %v (persistence disabled)", err)
		dir = ""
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

// installStreakStore builds the regime-streak store and the decision journal;
// Start attaches daemon.db to both.
func (s *Server) installStreakStore() {
	s.regime.streaks = regimecore.NewStreakStore()
	if path, err := regimeDecisionsDefaultPath(); err != nil {
		s.logger.Warnf("regime decisions: resolve state path: %v (journal disabled)", err)
	} else {
		s.regime.regimeDecisions = &regimeDecisionJournal{path: path}
	}
}

func (s *Server) installOrderJournalStore() {
	path, err := orderbook.DefaultOrderJournalPath()
	if err != nil {
		s.warnf("order journal: resolve state path: %v (order audit disabled)", err)
		return
	}
	s.orders.orderJournal = orderbook.NewOrderJournalStore(path)
}

func (s *Server) installPlatformSettingsStore() {
	path, err := defaultPlatformSettingsPath()
	if err != nil {
		s.warnf("platform settings: resolve state path: %v (runtime settings disabled)", err)
		return
	}
	// New runs before the instance/persistence locks are won. Resolve the
	// legacy path for the explicit cutover only; never read it here. The Start
	// winner imports it into an unpublished daemon.db, then flexstatements.Bind publishes
	// the authoritative value.
	s.policies.platformSettings = &platformSettingsStore{path: path, data: platformSettingsData{Version: platformSettingsDocVersion}}
}

func (s *Server) installRegimeSeriesCache() {
	s.regime.regimeSeries = regimecore.NewSeriesCache(s.warnf)
}

func (s *Server) installRegimeHistoryCache() {
	s.regime.regimeHistory = regimecore.NewHistoryCache(s.warnf)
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
