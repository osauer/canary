// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fxrates

import (
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
)

// FreshWindow: a cached rate younger than this is served without
// spending a gateway snapshot quote. The app host polls positions every
// ~5s; while the streaming $LEDGER rate stays bogus (observed: persistent
// unit USD rate on a EUR-base live account) every poll would otherwise pay
// up to 2×1.2s of FX quote budget per suspicious currency.
const FreshWindow = 15 * time.Minute

// TTL bounds how stale a last-known-good rate may be served when
// live resolution fails. 72h spans a weekend: FX snapshot quotes can be
// unavailable off-hours, and a 24h bound would resurrect the every-poll
// base-field flap each Saturday. G10 FX drift over a closed weekend is
// immaterial next to the alternative — dropping every *_base field and
// flipping the positions fingerprint (which churns proposal revisions
// mid-confirm) whenever one quote times out.
const TTL = 72 * time.Hour

// persistMinInterval throttles best-effort durable flushes when a rate changed.
const persistMinInterval = time.Minute

// persistUnchangedInterval throttles timestamp-only flushes when every rate
// is identical (e.g. overnight and weekends), keeping persisted timestamps well
// inside TTL without committing every minute.
const persistUnchangedInterval = 30 * time.Minute

type cachedRate struct {
	rate float64
	at   time.Time
}

// Cache keeps last-known-good BASE-per-CCY exchange rates across
// requests. Rates only — ledger rows carry account-scoped balances
// (CashBalance, NetLiquidationByCurrency) and must never be cached here.
type Cache struct {
	mu    sync.Mutex
	now   func() time.Time
	rates map[string]cachedRate // +checklocks:mu
	// degraded holds pairs currently served from cache after a failed
	// live resolution, so the transition WARN/INFO logs once per episode
	// instead of every poll; MarkDegraded reports each transition.
	degraded map[string]bool // +checklocks:mu
	// store persists last-known-good rates across daemon restarts; nil
	// (New) keeps the cache memory-only.
	store *store // +checklocks:mu
	// lastPersist throttles store flushes to persistMinInterval (or
	// persistUnchangedInterval when no rate value changed).
	lastPersist time.Time // +checklocks:mu
	dirty       bool      // +checklocks:mu
	// persistFailing dedupes save-error WARNs to once per episode
	// (MarkDegraded's transition pattern).
	persistFailing bool // +checklocks:mu
	// fromFuture counts the stored rates UseCoreStore dropped because they
	// are dated after now.
	fromFuture   int // +checklocks:mu
	infof, warnf func(format string, args ...any)
}

// New returns a memory-only cache that ages its rates on now.
func New(now func() time.Time) *Cache {
	return &Cache{now: now, rates: map[string]cachedRate{}, degraded: map[string]bool{}}
}

// NewLogged is New with the lines a failing store and its recovery write.
func NewLogged(now func() time.Time, infof, warnf func(format string, args ...any)) *Cache {
	c := New(now)
	c.infof, c.warnf = infof, warnf
	return c
}

// UseCoreStore attaches daemon.db and takes the rates it holds; none is a cold
// start.
func (f *Cache) UseCoreStore(store *corestore.Store) error {
	if f == nil {
		return errors.New("fx rate cache: nil cache")
	}
	if store == nil {
		return errors.New("fx rate cache: nil corestore")
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	attached, loaded, fromFuture, err := attachStore(store, f.now())
	if err != nil {
		return err
	}
	f.store = attached
	f.rates, f.fromFuture = loaded, fromFuture
	f.degraded = map[string]bool{}
	f.lastPersist = time.Time{}
	f.persistFailing = false
	return nil
}

// FromFuture is the number of stored rates dropped when the store was attached,
// because they are dated after the clock.
func (f *Cache) FromFuture() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fromFuture
}

// PairKey names a pair as base/currency.
func PairKey(baseCcy, ccy string) string {
	return strings.ToUpper(strings.TrimSpace(baseCcy)) + "/" + strings.ToUpper(strings.TrimSpace(ccy))
}

// Get returns the pair's rate and its age, ok only within maxAge.
func (f *Cache) Get(baseCcy, ccy string, maxAge time.Duration) (rate float64, age time.Duration, ok bool) {
	if f == nil {
		return 0, 0, false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	entry, found := f.rates[PairKey(baseCcy, ccy)]
	if !found || entry.rate <= 0 {
		return 0, 0, false
	}
	age = f.now().Sub(entry.at)
	if age < 0 || age > maxAge { // negative once the clock has gone back
		return 0, 0, false
	}
	return entry.rate, age, true
}

// Put stores a rate observed now; a rate that is not positive is ignored.
func (f *Cache) Put(baseCcy, ccy string, rate float64) {
	if f == nil || rate <= 0 {
		return
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := PairKey(baseCcy, ccy)
	if prev, ok := f.rates[key]; !ok || prev.rate != rate {
		f.dirty = true
	}
	f.rates[key] = cachedRate{rate: rate, at: f.now()}
	f.persistLocked()
}

// persistLocked flushes the rate map to the store, best-effort and
// throttled to persistMinInterval when rates changed (or
// persistUnchangedInterval when only timestamps moved). Save errors WARN
// once per episode, not once per flush.
//
// +checklocks:mu
func (f *Cache) persistLocked() {
	if f.store == nil {
		return
	}
	now := f.now()
	interval := persistUnchangedInterval
	if f.dirty {
		interval = persistMinInterval
	}
	if since := now.Sub(f.lastPersist); !f.lastPersist.IsZero() && since >= 0 && since < interval {
		return
	}
	f.lastPersist = now
	err := f.store.save(f.rates)
	if err == nil {
		f.dirty = false
	}
	switch {
	case err != nil && !f.persistFailing:
		f.persistFailing = true
		if f.warnf != nil {
			f.warnf("fx rate cache: persist: %v (rates survive in memory only)", err)
		}
	case err == nil && f.persistFailing:
		f.persistFailing = false
		if f.infof != nil {
			f.infof("fx rate cache: persist recovered")
		}
	}
}

// Harvest stores valid streaming-ledger rates so the cache is warm before
// the first repair failure. The ==1.0 exclusion mirrors the repair's
// suspicion filter: live gateways stream fake unit rates for non-base
// currencies, and caching one would defeat the repair.
func (f *Cache) Harvest(ledger map[string]broker.CurrencyLedger, baseCcy string) {
	if f == nil {
		return
	}
	base := strings.ToUpper(strings.TrimSpace(baseCcy))
	if base == "" {
		return
	}
	for ccy, row := range ledger {
		ccy = strings.ToUpper(strings.TrimSpace(ccy))
		if ccy == "" || ccy == base || row.ExchangeRate <= 0 || row.ExchangeRate == 1.0 {
			continue
		}
		f.Put(base, ccy, row.ExchangeRate)
	}
}

// MarkDegraded flips the per-pair serve-mode and reports whether it
// changed, so callers log transitions once instead of once per poll.
func (f *Cache) MarkDegraded(baseCcy, ccy string, degraded bool) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	key := PairKey(baseCcy, ccy)
	if f.degraded[key] == degraded {
		return false
	}
	if degraded {
		f.degraded[key] = true
	} else {
		delete(f.degraded, key)
	}
	return true
}
