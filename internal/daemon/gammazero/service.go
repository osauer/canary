// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package gammazero

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// Deps is what the service needs from the daemon that runs it. Every
// function is required and is called when it is needed; New itself calls only
// Warnf.
type Deps struct {
	// Now is the daemon's clock.
	Now func() time.Time
	// Connector returns the live gateway connector for a scheduled compute
	// started by caller, or nil after it has logged why there is none.
	Connector func(caller string) *ibkrlib.Connector
	// HoldUnderlying keeps the underlying's market-data line open until
	// release is called.
	HoldUnderlying func(ctx context.Context, symbol string) (release func(), err error)
	// PrevClose returns the symbol's retained previous regular-session close,
	// zero when none is held.
	PrevClose func(symbol string, now time.Time) float64
	// OutageOwns reports whether an open gateway outage accounts for a
	// failure, and then logs detail under that outage.
	OutageOwns func(detail string) bool
	// Published is called after a successful result becomes the served one for
	// its scope.
	Published func(scope string)

	// Infof, Warnf and Debugf write the daemon's log. Some lines are written
	// while the cache lock is held, so none of them may call back into the
	// service.
	Infof, Warnf, Debugf func(format string, args ...any)
}

// Service serves the dealer zero-gamma result and runs the compute behind
// it. The embedded cache decides when a compute is due and holds the results;
// the service runs the fan-out against the gateway.
type Service struct {
	*gammaZeroCache
	deps Deps
	// ctx is the lifetime every compute runs under. It exists from New on, so
	// a compute asked for before Start has one too, and ends with the context
	// given to Start.
	ctx    context.Context
	cancel context.CancelFunc
	// openInterest persists per-contract option open interest observed by the
	// collector. Missing OI refreshes never write through this store; only
	// live tick-101 observations update it, so pre-market/RTH recalcs can
	// carry a known OI state without zero-substituting unknowns.
	openInterest *gammastore.OpenInterestStore
	// grids persists the last successful classed expiry/strike grid per
	// underlying so the compute can ride out sec-def farm outages on a recent
	// prior grid instead of losing the SPX canonical signal for the session
	// (IBKR code 2157).
	grids     *gammastore.ExpiryGridStore
	startOnce sync.Once
}

// New returns a service that persists under dir until UseCoreStore
// attaches daemon.db. With an empty dir it keeps results in memory only,
// carries neither open interest nor expiry grids between computes and has no
// stores to attach: UseCoreStore then fails, and a daemon does not start on it.
//
// When a store is attached, the cache's first use loads any persisted result
// from today's NY session as the current one, so the first caller after a
// restart skips the compute; failing that, the latest compatible prior result
// is served as last-good context. See docs/docs/internals/gamma-cache.md for
// the cost/benefit rationale (cold combined runs can cross the 5-min
// threshold).
func New(dir string, deps Deps) *Service {
	s := &Service{deps: deps}
	s.ctx, s.cancel = context.WithCancel(context.Background())
	log := &gammaStreakLog{deps: deps}
	if dir == "" {
		s.gammaZeroCache = newGammaZeroCacheWithStore(nil, time.Now(), log)
	} else {
		s.gammaZeroCache = newGammaZeroCacheWithStore(gammastore.NewZeroStore(dir), time.Now(), log)
		if diagPath, err := gammaSkewDiagDefaultPath(); err == nil {
			s.skewDiag = &gammaSkewDiagJournal{path: diagPath}
		} else {
			deps.Warnf("gamma skew diag: resolve path: %v (journaling disabled)", err)
		}
		s.openInterest = gammastore.NewOpenInterestStore(dir)
		s.grids = gammastore.NewExpiryGridStore(dir)
	}
	s.setPublicationCallback(deps.Published)
	return s
}

// UseCoreStore makes daemon.db the only authority for results, open interest
// and expiry grids. The daemon calls it before the first read.
func (s *Service) UseCoreStore(store *corestore.Store) error {
	if err := s.useCoreStore(store); err != nil {
		return fmt.Errorf("attach gamma authority: %w", err)
	}
	if err := s.openInterest.UseCoreStore(store); err != nil {
		return fmt.Errorf("attach gamma OI authority: %w", err)
	}
	if err := s.grids.UseCoreStore(store); err != nil {
		return fmt.Errorf("attach gamma expiry-grid authority: %w", err)
	}
	return nil
}

// Start ties the service to ctx, kicks the first compute, so the first regime
// snapshot or gamma.zero_spx read doesn't block on the cold compute, and
// launches the refresh loop. When ctx ends, so do the loop and every compute,
// one asked for before Start included. Only the first call acts: the daemon
// calls it after every handshake, and a reconnect must not kick a fresh
// compute on top of the cached one, doubling gateway slot pressure for no
// benefit (the soft-TTL refresh in kickOrJoin already keeps the cache from
// going stale).
//
// No sequencing against breadth: with breadth running on a dedicated
// bulk-historical client (separate clientID, separate rate-limit
// budget), the two fan-outs no longer share the primary's 40-msg/sec
// or 60-historical/10-min budgets. Gamma can prewarm concurrently
// with breadth's cold-start refresh and still finish in its normal
// ~20 s wall-clock.
func (s *Service) Start(ctx context.Context) {
	s.startOnce.Do(func() {
		context.AfterFunc(ctx, s.cancel)
		s.kick("startup")
		s.mu.Lock()
		defer s.mu.Unlock()
		s.goLocked(s.refreshLoop)
	})
}

// Wait ends the refresh loop and every compute and returns once their
// goroutines have. The daemon calls it before it closes the store they write
// to. Nothing starts after it; calling it again is harmless.
func (s *Service) Wait() {
	s.cancel()
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	s.wg.Wait()
}

const gammaRefreshPollInterval = time.Minute

// refreshLoop wakes at a short cadence but delegates actual compute decisions
// to the cache's session-aware soft TTL, so it does not duplicate in-flight
// forced/user computations.
func (s *Service) refreshLoop() {
	ticker := time.NewTicker(gammaRefreshPollInterval)
	defer ticker.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-ticker.C:
		}
		if !marketcal.USOptionsOpen(time.Now()) {
			continue
		}
		s.kick("scheduler")
	}
}

// kick starts the combined compute if the cache says one is due. It mirrors
// Read's compute closure (connector + normalized default params + production
// leg fetcher) so a scheduled result and a user-triggered one are
// interchangeable from the cache's perspective. Without a connector it does
// nothing; the next kick or user-triggered read computes instead.
func (s *Service) kick(caller string) {
	c := s.deps.Connector(caller)
	if c == nil {
		return
	}
	params := normalizeGammaParams(rpc.GammaZeroParams{})
	// The canonical combined cache makes the first user-driven gamma.zero_spx
	// read (default scope) hit ready instead of kicking another multi-minute
	// fan-out. computeGammaCombined holds SPY then SPX serially via
	// runUnderlyingPhase, and degrades to SPY-only with a structured warning
	// when SPX is unreachable (or to SPX-only when SPY is) — the same path
	// Read uses for scope="spy+spx". Holds are refcounted, so a concurrent
	// regime snapshot on either symbol is safe.
	compute := func(bgCtx context.Context, prog *atomic.Int32) (*rpc.GammaZeroComputed, error) {
		return s.computeGammaCombined(bgCtx, c, params, prog)
	}
	if _, fresh := s.kickOrJoin(s.ctx, rpc.GammaZeroScopeCombined, time.Now(), computeETA, compute); fresh {
		s.deps.Infof("gamma %s: kicked compute (scope=combined)", caller)
	}
}
