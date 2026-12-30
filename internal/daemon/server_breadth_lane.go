// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	"github.com/osauer/canary/v5/internal/breadth/spx"
	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/ibkrpoll"
	"github.com/osauer/canary/v5/internal/discover"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// installBreadthEngine builds the SPX 50-DMA breadth engine and
// attaches it to s. Construction is best-effort: a failure to resolve
// the on-disk cache dir is logged but does not block daemon startup —
// the engine field stays nil and handleBreadthSPX answers with
// ErrIBKRUnavailable, the gateway-unavailable error.
//
// The fetcher closes over s.breadthGatewayConnector — the dedicated
// bulk-historical client — so breadth's ~500-name fan-out runs against
// its own IBKR clientID, separate from the primary connector that
// serves interactive RPCs and the gamma compute. Reading the live
// pointer on every call lets the engine survive a bulk-connector
// reconnect without re-instantiation, mirroring the primary-thunk
// pattern.
//
// Members seeding: resolveBreadthMembers, deferred via
// spx.Options.MembersFn to the engine's first actual members use —
// not read at construction. daemon.New runs before Server.Start
// acquires the single-instance flock, so every autospawn race loser
// builds a full Server; an eager read here made each loser re-read
// the members cache and append its own "loaded N members from cache"
// INFO line to the shared daemon log (~10 interleaved lines per spawn
// burst, same mechanism as the gamma persisted-cache
// fix). The winning daemon logs the source exactly once, on first
// breadth use, so a human triaging breadth values can still confirm
// which list is in play.
func (s *Server) installBreadthEngine() {
	fetcher := newBreadthFetcher(s.breadthGatewayConnector)
	s.breadthLane.breadth = spx.New(fetcher, spx.Options{
		Logger: s.logger, MembersFn: s.resolveBreadthMembers,
		HealthGate: s.breadthLaneHealth, ConnectionOutage: s.breadthConnectionOutage,
	})
}

// startBreadthScheduler launches the engine's scheduler, once per process.
// The stop waits for it: a pass under way then saves the names it completed.
func (s *Server) startBreadthScheduler() {
	if s.breadthLane.breadth == nil || s.serverCtx == nil {
		return
	}
	s.breadthLane.breadthStarted.Do(func() {
		s.breadthLane.breadth.MarkPendingBootstrap()
		s.background.start(s.serverCtx, s.breadthLane.breadth.Run)
	})
}

// breadthConnectionOutage takes the breadth engine's connection failures, the
// ones typed ErrIBKRUnavailable, to their owner: the bulk lane's connect path.
// Whatever saw the lane down (the health gate, the fetcher's connector read)
// asked for a redial (triggerBreadthConnect); a failed dial reports itself
// through breadthConnectWarnf, which joins the gateway's incident while the
// primary session is not ready and is otherwise the lane's own episode, and a
// dial that succeeds kicks the scheduler with nothing to report. The engine's
// lines for the same outage were duplicates: "bulk connector is not ready"
// and "historical session changed during read" both warned two minutes after
// a TWS restart.
func (s *Server) breadthConnectionOutage(err error) bool {
	if !errors.Is(err, ibkrlib.ErrIBKRUnavailable) {
		return false
	}
	s.debugf("breadth: %v", err)
	return true
}

// breadthLaneHealth is the engine's transport gate: nil when a fan-out is
// worth attempting, an error naming why not. It reads the bulk lane's OWN
// connector state — the lane has its own cid and its own farm notices — so a
// primary that looks healthy cannot green-light a sweep on a dead second
// lane. Called once per planned symbol during a sweep; everything here is an
// in-memory read.
func (s *Server) breadthLaneHealth() error {
	s.mu.Lock()
	c := s.breadthLane.breadthConnector
	s.mu.Unlock()
	if c == nil || !c.IsReady() {
		s.triggerBreadthConnect()
		return fmt.Errorf("%w: breadth bulk connector is not ready", ibkrlib.ErrIBKRUnavailable)
	}
	if farm, impaired := breadthLaneFarmImpaired(c); impaired {
		return breadthFarmGateError(farm)
	}
	return nil
}

func breadthFarmGateError(farm ibkrlib.DataFarmStatus) error {
	err := fmt.Errorf("data farm %s is %s; fan-out deferred", farm.Name, farm.Status)
	if strings.EqualFold(strings.TrimSpace(farm.Type), "historical") {
		return &spx.RecoveryGateError{Cause: err}
	}
	return err
}

// breadthLaneFarmImpaired reports an explicit broken/disconnected notice on
// the lane's historical or connectivity farm rows. Absence of any notice is
// NOT impairment — a gateway that never replayed its farm burst must not
// starve breadth — and "inactive" is routine off-hours idling.
func breadthLaneFarmImpaired(c *ibkrlib.Connector) (ibkrlib.DataFarmStatus, bool) {
	if c == nil {
		return ibkrlib.DataFarmStatus{}, false
	}
	for _, farm := range c.DataFarmStatuses() {
		farmType := strings.ToLower(strings.TrimSpace(farm.Type))
		if farmType != "historical" && farmType != "connectivity" {
			continue
		}
		if ibkrpoll.FarmNeedsAttention(farm.Status) {
			return farm, true
		}
	}
	return ibkrlib.DataFarmStatus{}, false
}

// resolveBreadthMembers is the deferred members source for the breadth
// engine (see installBreadthEngine for why it must not run at
// construction). Prefers the runtime-refreshed daemon.db membership
// projection over the embedded list, so a daemon installed from a months-old
// release that has since persisted a fresher list serves current membership
// immediately. Falls back to the embedded list when no valid projection is
// available. Logs the chosen source — the engine's sync.Once gate
// guarantees at most one line per process lifetime.
func (s *Server) resolveBreadthMembers() []string {
	if path, perr := spx.MembersDefaultPath(); perr == nil {
		if loaded, asOf, ok := spx.LoadExternal(path); ok {
			s.infof("breadth: loaded %d members from cache (as_of %s)", len(loaded), asOf.Format("2006-01-02"))
			return loaded
		}
	}
	embedded, asOf := spx.MemberList()
	s.infof("breadth: using embedded members list (%d names, as_of %s)", len(embedded), asOf.Format("2006-01-02"))
	return embedded
}

// installMembersRefresher stands up the runtime SPX-members refresher.
// The refresher fetches Wikipedia's constituent list daily at 02:30 ET plus on
// startup catch-up, commits current state and an observation to daemon.db, and
// pushes new lists into the breadth engine.
//
// Construction is best-effort:
//   - breadth engine missing → no refresher.
//   - members cache path unresolvable (HOME unset) → no refresher.
//
// The CANARY_SPX_MEMBERS_AUTO_REFRESH env var (symmetric override:
// "1" force-on, "0" force-off, unset defers) takes precedence over the
// TOML [spx] members_auto_refresh field. The status renderer surfaces
// which gate is active. Run() is launched separately in
// postConnectSetup so the refresher's goroutine lifetime tracks
// serverCtx.
func (s *Server) installMembersRefresher() {
	if s.breadthLane.breadth == nil || s.sim.simulator {
		return // a simulated daemon reads the embedded members list only
	}
	cachePath, err := spx.MembersDefaultPath()
	if err != nil {
		s.warnf("members refresh: resolve cache path: %v (refresher disabled)", err)
		return
	}

	// Resolve env+config to a single enabled/disabled decision plus
	// the reason. Env wins when present; otherwise TOML governs. The
	// reason flags drive the status row's `disabled (env)` /
	// `disabled (config)` suffix so a confused user knows which knob
	// to flip.
	envEnabled, envForced := config.SPXMembersAutoRefreshFromEnv()
	configEnabled := s.cfg.SPX.MembersAutoRefreshEnabled()

	var enabled, pinnedByEnv, pinnedByConfig bool
	switch {
	case envForced:
		enabled = envEnabled
		pinnedByEnv = !envEnabled
	default:
		enabled = configEnabled
		pinnedByConfig = !configEnabled
	}
	_ = enabled // refresher derives state from the Pinned* flags

	fetch := func(ctx context.Context) ([]string, time.Time, error) {
		symbols, sectors, asOf, err := spx.FetchAndParseWithSectors(ctx, spx.WikipediaURL)
		if err == nil && len(symbols) >= spx.MinMembers && len(symbols) <= spx.MaxMembers {
			// The sector map rides along with a membership page that passed
			// the same sanity band; the refresher keeps deciding about members.
			// An accepted map is kept in daemon.db so a restart resumes from it.
			if spx.SetSectors(sectors, asOf) {
				if err := spx.SaveSectors(cachePath, sectors, asOf); err != nil {
					s.warnf("members refresh: persist sector map: %v", err)
				}
			}
		}
		return symbols, asOf, err
	}
	s.breadthLane.membersRefresher = spx.NewRefresher(spx.RefresherOptions{
		Engine:         s.breadthLane.breadth,
		CachePath:      cachePath,
		Fetch:          fetch,
		Logger:         s.logger,
		PinnedByConfig: pinnedByConfig,
		PinnedByEnv:    pinnedByEnv,
	})
	s.breadthLane.membersCachePath = cachePath
}

// breadthGatewayConnector returns the bulk-historical IBKR connector
// dedicated to the breadth refresh, or nil if it hasn't completed
// its handshake yet. Snapshot under s.mu mirrors gatewayConnector's
// read pattern so handlers reading the pointer never see it mid-Stop.
//
// Like gatewayConnector, a nil/dead result kicks off a rebuild in the
// background and returns nil for THIS call: the caller is one leg of a
// fan-out that has 502 siblings and a 12-minute retry cadence behind
// it, so blocking here to wait out a handshake would buy nothing.
// triggerBreadthConnect throttles itself, so the remaining legs of the
// same tick cost a mutex each.
//
// This deliberately does not fall through to the primary connector.
// Breadth's whole reason for a second clientID is to keep a 503-name
// historical sweep off the lane that serves interactive RPCs; failing
// the tick is the correct outcome when the bulk lane is down.
func (s *Server) breadthGatewayConnector() *ibkrlib.Connector {
	if s.opendBroker.opend != nil {
		return nil
	}
	s.mu.Lock()
	c := s.breadthLane.breadthConnector
	s.mu.Unlock()
	if c == nil || !c.IsReady() {
		s.triggerBreadthConnect()
		return nil
	}
	return c
}

// claimBreadthConnect reserves the bulk lane's single dial slot,
// returning true iff the caller now owns it and must run
// breadthConnectFlow (which releases it). Mirrors the gate inside
// triggerReconnect, including the ordering: the cheap refusals come
// first so a zero-value Server — the shape used by unit tests and by
// autospawn race losers that never reach Start — returns before
// touching s.now.
func (s *Server) claimBreadthConnect() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.breadthLane.breadthConnectInFlight {
		return false
	}
	// IsReady, not a nil check: a connector whose socket died still
	// holds a non-nil pointer, and that state is exactly the one that
	// stranded breadth for 7 h.
	if s.breadthLane.breadthConnector != nil && s.breadthLane.breadthConnector.IsReady() {
		return false
	}
	if s.serverCtx == nil || s.serverCtx.Err() != nil {
		return false
	}
	now := s.now()
	if s.breadthLane.breadthConnectFailStreak > 0 &&
		now.Sub(s.breadthLane.lastBreadthConnectAttemptAt) < s.gateway.gatewayApp.quietPeriod(s.breadthLane.breadthConnectFailStreak) {
		return false
	}
	s.breadthLane.breadthConnectInFlight = true
	s.breadthLane.lastBreadthConnectAttemptAt = now
	return true
}

// breadthLaneDown reports whether the bulk lane is known dead, plus the
// failure streak and the last dial attempt so a status row can describe it
// without inventing a timestamp.
//
// The zero lastBreadthConnectAttemptAt is the gate that keeps daemon
// start-up out of the "down" state: before postConnectSetup has dialled the
// bulk lane once, a nil connector is the expected shape, not a fault. After
// that first attempt a non-ready connector is exactly the state that
// stranded breadth for 7 h, and saying so is the point.
func (s *Server) breadthLaneDown() (down bool, failStreak int, lastAttempt time.Time) {
	s.mu.Lock()
	c := s.breadthLane.breadthConnector
	failStreak = s.breadthLane.breadthConnectFailStreak
	lastAttempt = s.breadthLane.lastBreadthConnectAttemptAt
	s.mu.Unlock()
	if lastAttempt.IsZero() {
		return false, failStreak, lastAttempt
	}
	return c == nil || !c.IsReady(), failStreak, lastAttempt
}

// releaseBreadthConnect hands the dial slot back and folds the outcome
// into the backoff streak. Success resets it so the next genuine drop
// reconnects immediately; failure widens the quiet period
// (gatewayAppWatch.quietPeriod: 1s→15s, a minute while no IBKR app runs),
// the same gate the primary lane uses.
func (s *Server) releaseBreadthConnect(ok bool) {
	s.mu.Lock()
	s.breadthLane.breadthConnectInFlight = false
	if ok {
		s.breadthLane.breadthConnectFailStreak = 0
	} else {
		s.breadthLane.breadthConnectFailStreak++
	}
	s.mu.Unlock()
	if ok {
		s.breadthLane.breadthLog.Recover(s.gatewayLogClock())
	}
}

// breadthConnectWarnf reports a bulk-lane dial failure once per episode. A
// gateway that stays down re-triggers this lane on every breadth tick (30 s
// after a transport error, 12 min after a below-threshold pass), and the
// primary lane has already learned what an unthrottled per-attempt WARN does
// to this log: ~50k identical lines over one 13.5 h overnight outage.
//
// The bulk lane shares the primary lane's gateway: while the primary is not
// ready and that gateway's incident is open, a dial is pending or the
// primary session has ended, the failure joins the incident at debug instead
// of adding a second warning (TWS's restart ends both clients at once). A
// ready primary proves the gateway is up, so a failure beside it is the
// lane's own even while the primary's connect still holds the dial slot
// (postConnectSetup dials this lane inline; the pending dial used to claim
// that failure at debug). The lane's own episode follows the duty schedule
// like the primary's incident: the first failure warns on duty and logs INFO
// off duty, repeats stay at debug with a reminder every fifteen minutes, and
// a failure that began off duty warns once when duty begins. A seated lane
// ends the episode (releaseBreadthConnect).
func (s *Server) breadthConnectWarnf(format string, args ...any) {
	detail := fmt.Sprintf(format, args...)
	if !s.gatewaySessionReady() && s.logGatewayDependency(detail) {
		return
	}
	now := s.gatewayLogClock()
	required := s.gatewayLogRequired(now, now)
	emit, count, age := s.breadthLane.breadthLog.ObserveAttention(now, required)
	switch {
	case !emit:
		s.debugf("%s", detail)
	case required:
		s.warnf("%s (observations=%d, duration=%s)", detail, count, age.Round(time.Second))
	default:
		s.infof("%s (observations=%d, duration=%s)", detail, count, age.Round(time.Second))
	}
}

// triggerBreadthConnect starts a background rebuild of the bulk lane if
// the slot is free, dialling whatever endpoint the primary most recently
// resolved. Returns true iff a fresh attempt was started. Never blocks:
// it runs on the breadth fetch hot path.
//
// Reading s.endpoint rather than a remembered one matters for AUTO
// discovery — when the primary migrates from IB Gateway on 4001 to TWS
// on 7496, the bulk lane has to follow it or it dials a dead port
// forever.
func (s *Server) triggerBreadthConnect() bool {
	if s.opendBroker.opend != nil {
		// The breadth lane is an IBKR connector of its own; the engine stays built
		// for its store, and under another broker it never gets a connection.
		return false
	}
	if s.breadthLane.breadth == nil {
		return false
	}
	if !s.claimBreadthConnect() {
		return false
	}
	s.mu.Lock()
	ctx, ep := s.serverCtx, s.endpoint
	s.mu.Unlock()
	go s.breadthConnectFlow(ctx, ep)
	return true
}

// breadthConnectFlow dials the bulk-historical IBKR client and blocks
// until the handshake completes or breadthClientStartBudget elapses.
// The caller must already own the dial slot via claimBreadthConnect;
// this function releases it. postConnectSetup calls it inline (so
// breadth.Run() starts against a settled view of the lane) and
// triggerBreadthConnect calls it on a goroutine.
//
// Any previous connector is torn down first. On a mid-session gateway
// drop the old pointer is non-nil but dead, and leaving it in place
// would leak both the object and its clientID registration — the next
// dial would then collide with itself on cid=16.
//
// The handshake is intentionally synchronous: on the postConnectSetup
// path breadth.Run() launches shortly after on a sibling goroutine and
// would otherwise race a not-yet-ready bulk connector, dropping all 503
// fetches against nil on the first refresh. 12 s mirrors the primary's
// per-candidate budget — long enough for a healthy local gateway, short
// enough to surface a misconfigured second cid promptly.
//
// On failure (collision past MaxClientIDRetries, gateway unreachable,
// handshake timeout) the function logs and returns without setting
// s.breadthConnector. Breadth's refresh sees a nil bulk connector, the
// fetch path re-triggers behind the backoff, and the daemon as a whole
// continues running.
func (s *Server) breadthConnectFlow(ctx context.Context, primaryEp discover.Endpoint) {
	ok := false
	defer func() { s.releaseBreadthConnect(ok) }()

	s.stopBreadthConnector()

	bulkEp := primaryEp
	bulkEp.ClientID = s.cfg.Gateway.BreadthClientIDOrDefault()

	attempter, err := s.newConnector(bulkEp)
	if err != nil {
		s.breadthConnectWarnf("breadth bulk connector: %v", err)
		return
	}

	// Start runs under the budget and returns before the attempt is judged:
	// Stop does nothing while Start is still connecting. A flow that gave up
	// on a slow dial without waiting let the dial seat a session
	// on the lane's client id that nothing owned, and every later dial was
	// refused with 326 until the daemon restarted.
	startCtx, cancelStart := context.WithTimeout(ctx, breadthClientStartBudget)
	startErr := attempter.Start(startCtx)
	timedOut := errors.Is(startCtx.Err(), context.DeadlineExceeded)
	cancelStart()

	if ctx.Err() != nil {
		_ = attempter.Stop()
		return
	}
	if !attempter.IsReady() {
		switch {
		case startErr != nil:
			s.breadthConnectWarnf("breadth bulk connector start: %v", startErr)
		case timedOut:
			s.breadthConnectWarnf("breadth bulk connector: handshake timeout after %s (cid=%d); refresh will use 'no gateway' fallback until next tick", breadthClientStartBudget, bulkEp.ClientID)
		default:
			s.breadthConnectWarnf("breadth bulk connector: not ready after Start (cid=%d); skipping", bulkEp.ClientID)
		}
		_ = attempter.Stop()
		return
	}

	ok = true
	s.mu.Lock()
	s.breadthLane.breadthConnector = attempter
	s.mu.Unlock()
	s.logger.Infof("breadth bulk connector ready (cid=%d, separate 40-msg/sec budget from primary)", bulkEp.ClientID)

	// Wake the scheduler: a rebuilt lane is exactly when a transport-blocked
	// or unconverged refresh should try again, not after its current delay.
	if s.breadthLane.breadth != nil {
		s.breadthLane.breadth.Kick()
	}

	// Seed the bulk lane from the same persisted contract cache that
	// the primary lane was seeded from in postConnectSetup. ConIDs are
	// globally unique so both lanes get the same wire identity for
	// every symbol — no contract resolution churn on the bulk side
	// across daemon restarts. seedFromContractStore is a no-op if the
	// store wasn't successfully loaded.
	s.seedConnectorFromCache(attempter)
}

// stopBreadthConnector tears down the bulk-historical connector if one
// was successfully started. Safe to call when nil. Mirror of
// stopConnector's lifecycle discipline: nil under mu so handlers can't
// observe a half-stopped pointer.
func (s *Server) stopBreadthConnector() {
	s.mu.Lock()
	c := s.breadthLane.breadthConnector
	s.breadthLane.breadthConnector = nil
	s.mu.Unlock()
	if c == nil {
		return
	}
	if err := c.Stop(); err != nil {
		s.logger.Warnf("breadth bulk connector Stop: %v", err)
	}
}

// breadthClientStartBudget bounds the bulk-historical handshake. A var so a
// test can shorten it, as perCandidateConnectBudget.
var breadthClientStartBudget = 12 * time.Second

// contractCacheSaveInterval is how often the background loop reads
// both connectors' contractCache, merges the entries, and writes the
// result to ContractStore, which serves it to the next reconnect. When it
// reaches the disk is the save rule's to decide: a changed contract at once,
// option listings within a day or at an orderly stop. After a crash the next
// start asks IBKR again for the listings that waited.
const contractCacheSaveInterval = 60 * time.Second

// seedFromContractStore loads the persisted contract cache from daemon.db
// and seeds the supplied connector with each non-stale entry. Stale
// is defined relative to the current SPX members list: when the members
// hash changed since the last save, entries whose symbol isn't in the
// current list AND isn't one of the well-known seeds get pruned at load —
// they're delisted, renamed, or simply replaced by reconstitution.
// Identities the bulk lane has retired are retired on the connector first.
//
// Also caches the loaded map in s.contractCacheLoaded for
// breadthConnectFlow to seed the bulk lane without a second authority read.
// No-op when contractStore is nil; a missing SQLite document starts cold
// with an empty loaded map.
func (s *Server) seedFromContractStore(c *ibkrlib.Connector) {
	if s.marketCaches.contractStore == nil || c == nil {
		return
	}
	loaded, savedHash, err := s.marketCaches.contractStore.Load()
	if err != nil {
		s.logger.Warnf("contract cache: load: %v (will start cold)", err)
		return
	}
	if loaded == nil {
		s.logger.Infof("contract cache: no daemon.db state yet, starting cold")
		s.marketCaches.contractCacheLoaded = map[string]ibkrlib.ContractDetailsLite{}
		return
	}
	members, _ := spx.MemberList()
	currentHash := ibkrlib.MembersHash(members)
	if savedHash != "" && savedHash != currentHash {
		// SPX reconstituted since the last save. Prune entries whose
		// symbol isn't in the current list — keep the well-known
		// seeds (SPX, VIX, etc.) regardless since they aren't SPX
		// members but are still useful for regime / gamma paths.
		loaded = pruneNonMembers(loaded, members)
		s.logger.Infof("contract cache: SPX members hash changed (%s → %s); pruned to %d current-member entries", savedHash, currentHash, len(loaded))
	}
	s.marketCaches.contractCacheLoaded = loaded
	// A bulk lane that outlived the old primary may hold retirements the
	// store does not show yet (the save runs once a minute); take them
	// before seeding so the new primary does not seed a retired conID.
	s.mu.Lock()
	bulk := s.breadthLane.breadthConnector
	s.mu.Unlock()
	if bulk != nil && bulk != c {
		for sym, conID := range bulk.RetiredContracts() {
			c.RetireContract(sym, conID)
		}
	}
	seeded := 0
	for sym, detail := range loaded {
		if c.SeedContractDetails(sym, detail) {
			seeded++
		}
	}
	s.logger.Infof("contract cache: seeded %d entries from daemon.db", seeded)

	// Option contracts (added in store v2). Expired entries are GC'd
	// at the store layer; whatever remains is still valid for at least
	// today's NY session. Pre-seeds the connector's optionContractCache
	// so the next gamma prewarm finds most strikes already resolved
	// and avoids the 40s-per-fan-out round-trip cost on warm restarts.
	if opts, err := s.marketCaches.contractStore.LoadOptions(); err != nil {
		s.logger.Warnf("contract cache: load options: %v", err)
	} else if seededOpts := c.SeedOptionContracts(opts); seededOpts > 0 {
		s.logger.Infof("contract cache: seeded %d option entries from daemon.db", seededOpts)
	}
}

// seedConnectorFromCache seeds c from the already-loaded
// s.contractCacheLoaded map. Called by breadthConnectFlow when the
// bulk lane comes up; avoids a second authority read and guarantees both
// lanes see the same seed set. No-op if seedFromContractStore hasn't
// run yet (primary connector failed to come up) or if c is nil.
func (s *Server) seedConnectorFromCache(c *ibkrlib.Connector) {
	if c == nil || len(s.marketCaches.contractCacheLoaded) == 0 {
		return
	}
	// The loaded map is the store as it was at the primary's last connect;
	// an identity the primary has since replaced must not be seeded back.
	s.mu.Lock()
	primary := s.connector
	s.mu.Unlock()
	if primary != nil && primary != c {
		for sym, conID := range primary.RetiredContracts() {
			c.RetireContract(sym, conID)
		}
	}
	seeded := 0
	for sym, detail := range s.marketCaches.contractCacheLoaded {
		if c.SeedContractDetails(sym, detail) {
			seeded++
		}
	}
	s.logger.Infof("contract cache: seeded %d entries into bulk connector", seeded)
}

// contractCacheSaveLoop runs for the daemon's lifetime, periodically
// snapshotting both connectors' contractCache and saving the merged
// result to ContractStore. The merge prefers entries from whichever
// connector has them — they're identical when both lanes have
// resolved the same symbol (conIDs are globally unique), and the
// merge picks any one. Returns when ctx is cancelled (daemon shutting
// down); Stop() runs a final saveContractCache after this to capture
// the last minute's work.
func (s *Server) contractCacheSaveLoop(ctx context.Context) {
	t := time.NewTicker(contractCacheSaveInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.saveContractCache()
		}
	}
}

// saveContractCache snapshots both connectors' contractCaches, merges
// them, and writes the result. Errors are logged but not propagated —
// a transient I/O failure shouldn't take the daemon down; the next
// tick retries. Safe to call when ContractStore is nil or when
// neither connector is up (no-op).
func (s *Server) saveContractCache() {
	if s.marketCaches.contractStore == nil {
		return
	}
	// The bulk lane is listed first so the primary lane wins a conflict: the
	// primary is reseeded from this store on every reconnect, while the bulk
	// lane can outlive it holding the startup copy.
	lanes := []*ibkrlib.Connector{s.breadthGatewayConnector(), s.gatewayConnector()}
	retired := map[string]int{}
	for _, c := range lanes {
		if c != nil {
			maps.Copy(retired, c.RetiredContracts())
		}
	}
	snapshots := make([]map[string]ibkrlib.ContractDetailsLite, 0, len(lanes))
	for _, c := range lanes {
		if c == nil {
			continue
		}
		// Carry each lane's retired identities to the other, so a lane
		// that never re-read the symbol drops the stale copy too.
		for sym, conID := range retired {
			c.RetireContract(sym, conID)
		}
		snapshots = append(snapshots, c.SnapshotContracts())
	}
	merged := mergeContractSnapshots(retired, snapshots...)
	// Option contracts come from the primary connector only (gamma's
	// bulk prewarm runs against the primary's option cache). Empty when
	// no prewarm has fired this session — that's fine, SaveRetainingOptions
	// merges them into the stored hints, so an empty map erases nothing.
	options := map[string]ibkrlib.ContractDetailsLite{}
	if primary := s.gatewayConnector(); primary != nil {
		options = primary.SnapshotOptionContracts()
	}
	if len(merged) == 0 && len(options) == 0 {
		return
	}
	members, _ := spx.MemberList()
	hash := ibkrlib.MembersHash(members)
	if err := s.marketCaches.contractStore.SaveRetainingOptions(merged, options, hash); err != nil {
		s.logger.Warnf("contract cache: save: %v", err)
	}
}

// mergeContractSnapshots folds per-lane contract snapshots into the map the
// store persists. A later snapshot wins a conflict. An entry still carrying
// an identity IBKR retired for its symbol is dropped, whichever lane holds it:
// persisting it made every reconnect seed the retired conID, draw code 200 and
// log "Contract identity ... changed" again (2026-12, nineteen repeats).
func mergeContractSnapshots(retired map[string]int, snapshots ...map[string]ibkrlib.ContractDetailsLite) map[string]ibkrlib.ContractDetailsLite {
	merged := map[string]ibkrlib.ContractDetailsLite{}
	for _, snapshot := range snapshots {
		for sym, detail := range snapshot {
			if conID, ok := retired[sym]; ok && conID == detail.ConID {
				continue
			}
			merged[sym] = detail
		}
	}
	return merged
}

// pruneNonMembers returns a new map containing only entries whose
// symbol is in the current SPX members list OR is one of the
// well-known seeds (SPX, VIX, VIX3M, HYG, SPY, USD.JPY — the regime
// dashboard symbols with verified IBKR contracts). Caller uses this to strip delisted / renamed
// tickers from the persisted cache when SPX has reconstituted since
// the last save. The well-known seeds aren't SPX members but are
// still useful for the regime path, so they survive the prune.
func pruneNonMembers(loaded map[string]ibkrlib.ContractDetailsLite, members []string) map[string]ibkrlib.ContractDetailsLite {
	keep := make(map[string]struct{}, len(members)+8)
	for _, m := range members {
		keep[m] = struct{}{}
	}
	for _, sym := range []string{"SPX", "VIX", "VIX3M", "HYG", "SPY", "USD.JPY", "DXY", "NDX"} {
		keep[sym] = struct{}{}
	}
	out := make(map[string]ibkrlib.ContractDetailsLite, len(loaded))
	for sym, detail := range loaded {
		if _, ok := keep[sym]; ok {
			out[sym] = detail
		}
	}
	return out
}
