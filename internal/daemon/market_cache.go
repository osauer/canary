// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// marketDataCache is what the daemon remembers of chart history between reads:
// the series somebody follows, the contracts the broker refused and the reads
// running now. The series themselves are in the store. The zero value is ready.
type marketDataCache struct {
	mu       sync.Mutex
	storeMu  sync.Mutex
	interest map[string]marketHistoryInterest
	// reconcileRetry bounds full-range attempts independently of tail updates.
	reconcileRetry map[string]time.Time
	// definitionMisses holds the broker's "no security definition" verdict
	// by normalised history contract, so every remembered range of that
	// contract pauses together; see rememberMarketHistoryDefinitionMiss.
	definitionMisses map[rpc.ContractParams]marketHistoryDefinitionMiss
	history          map[string]*marketHistoryEntry
	slots            chan struct{}
}

// chartRoute turns the contract a request names into the one the broker is
// asked for and the one the reply echoes.
type chartRoute = func(rpc.ContractParams) (ibkrlib.Contract, rpc.ContractParams, bool, error)

// chartReader reads chart history for the daemon: from the record, from the
// broker, and in the background for the series somebody follows.
type chartReader struct {
	Cache *marketDataCache
	// Store keeps the series; nil serves what is read and keeps nothing.
	Store *corestore.Store
	// Clock is the daemon's clock; nil reads the machine's.
	Clock func() time.Time
	Route chartRoute
	// Fetch reads a series from the broker: tailDays of it when positive, that
	// many days back when negative, and all the request spans when zero.
	Fetch func(ctx context.Context, p rpc.MarketHistoryParams, tailDays int, now time.Time) (*rpc.MarketHistoryResult, error)
	// ContractIDs says that the broker identifies a contract by number.
	ContractIDs bool
	// HoldSession captures the broker session and returns what reports whether
	// it is still current.
	HoldSession func() func() bool
	// JoinsOutage reports that another owner has announced the outage a failed
	// read belongs to; BarFarmDown that the broker's bar farm is broken. Both
	// are asked while the cache's store lock is held.
	JoinsOutage func(detail string) bool
	BarFarmDown func() bool
	// Warnf, Infof and Debugf are all nil when nothing is logged.
	Warnf, Infof, Debugf func(string, ...any)
}

func (h chartReader) now() time.Time {
	if h.Clock != nil {
		return h.Clock()
	}
	return time.Now()
}

type marketHistoryEntry struct {
	done    chan struct{}
	expires time.Time
	usedAt  time.Time
	result  *rpc.MarketHistoryResult
	err     error
}

// serveMarketHistory answers a reader: the series as recorded, or, when none
// is, the broker's. It follows the series from here on.
func (h chartReader) serveMarketHistory(ctx context.Context, p rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
	h.rememberMarketHistory(p)
	key, normalized, err := h.marketHistoryIdentity(p)
	if err != nil {
		return nil, err
	}
	// A known series renders immediately, including during a broker outage.
	// The joined daemon worker refreshes interest independently of browser life.
	now := h.now()
	if saved, storedAt, err := h.loadMarketHistory(ctx, key); err != nil {
		return nil, err
	} else if saved != nil {
		return selectStoredHistory(saved, storedAt, normalized, now, "cache", "", false), nil
	}
	return h.marketHistoryRequest(ctx, p)
}

func (h chartReader) marketHistoryRequest(ctx context.Context, p rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, _, err := marketHistoryWindow(p.Range, time.Now()); err != nil {
		return nil, err
	}
	key, p, err := h.marketHistoryIdentity(p)
	if err != nil {
		return nil, err
	}
	requestBytes, _ := json.Marshal(p)
	requestKey := string(requestBytes)
	cache := h.Cache
	cache.mu.Lock()
	if cache.history == nil {
		cache.history = map[string]*marketHistoryEntry{}
		cache.slots = make(chan struct{}, 2)
	}
	for k, e := range cache.history {
		select {
		case <-e.done:
			if time.Now().After(e.expires) {
				delete(cache.history, k)
			}
		default:
		}
	}
	if e := cache.history[requestKey]; e != nil {
		e.usedAt = time.Now()
		cache.mu.Unlock()
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-e.done:
			return e.result, e.err
		}
	}
	if len(cache.history) >= 64 {
		// Completed results are a disposable cache, not occupied work slots.
		// A rotating research universe can fill this cache within its TTL even
		// when both fetch slots are idle. Evict only completed work; in-flight
		// owners and their joined callers must retain the same entry.
		var oldest string
		for k, candidate := range cache.history {
			select {
			case <-candidate.done:
				if oldest == "" || candidate.usedAt.Before(cache.history[oldest].usedAt) || candidate.usedAt.Equal(cache.history[oldest].usedAt) && k < oldest {
					oldest = k
				}
			default:
			}
		}
		if oldest == "" {
			cache.mu.Unlock()
			return nil, errors.New("history capacity reached; retry later")
		}
		delete(cache.history, oldest)
	}
	e := &marketHistoryEntry{done: make(chan struct{}), usedAt: time.Now()}
	cache.history[requestKey] = e
	slots := cache.slots
	cache.mu.Unlock()
	select {
	case slots <- struct{}{}:
		e.result, e.err = h.readRetainedHistory(ctx, key, p, time.Now(), h.Fetch)
		<-slots
	case <-ctx.Done():
		e.err = ctx.Err()
	}
	cache.mu.Lock()
	e.expires = time.Now().Add(time.Minute)
	if e.err != nil || e.result != nil && e.result.Cache != nil && e.result.Cache.RefreshFailed {
		e.expires = time.Now().Add(15 * time.Second)
	}
	close(e.done)
	cache.mu.Unlock()
	return e.result, e.err
}
