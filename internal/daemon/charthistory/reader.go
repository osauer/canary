// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package charthistory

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

// Cache is what the daemon remembers of chart history between reads:
// the series somebody follows, the contracts the broker refused and the reads
// running now, and what they learned that was not worth a save. The series
// themselves are in the store. The zero value is ready.
type Cache struct {
	mu       sync.Mutex
	storeMu  sync.Mutex
	interest map[string]following
	// reconcileRetry bounds full-range attempts independently of tail updates.
	reconcileRetry map[string]time.Time
	// refusals holds the broker's "no security definition" verdict
	// by normalised history contract, so every remembered range of that
	// contract pauses together; see rememberRefusal.
	refusals map[rpc.ContractParams]Refusal
	// unsaved holds what reads learned that was not stored; see keep.
	unsaved map[string]unsaved
	history map[string]*reading
	slots   chan struct{}
}

// Route turns the contract a request names into the one the broker is
// asked for and the one the reply echoes.
type Route = func(rpc.ContractParams) (ibkrlib.Contract, rpc.ContractParams, bool, error)

// Reader reads chart history for the daemon: from the record, from the
// broker, and in the background for the series somebody follows.
type Reader struct {
	Cache *Cache
	// Store keeps the series; nil serves what is read and keeps nothing.
	Store *corestore.Store
	// Clock is the daemon's clock.
	Clock func() time.Time
	Route Route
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

type reading struct {
	done    chan struct{}
	expires time.Time
	usedAt  time.Time
	result  *rpc.MarketHistoryResult
	err     error
}

// Serve answers a reader: the series as recorded, or, when none
// is, the broker's. It follows the series from here on.
func (h Reader) Serve(ctx context.Context, p rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
	h.Follow(p)
	key, normalized, err := h.Identity(p)
	if err != nil {
		return nil, err
	}
	// A known series renders immediately, including during a broker outage.
	// The joined daemon worker refreshes interest independently of browser life.
	now := h.Clock()
	if saved, storedAt, err := h.load(ctx, key); err != nil {
		return nil, err
	} else if saved != nil {
		return selectRange(saved, storedAt, normalized, now, "cache", "", false), nil
	}
	return h.Request(ctx, p)
}

// Request brings the series up to date and answers with it. Requests for the
// same series share one read, at most two reads run at once, and an answer is
// kept for a minute.
func (h Reader) Request(ctx context.Context, p rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if _, _, err := Window(p.Range, h.Clock()); err != nil {
		return nil, err
	}
	key, p, err := h.Identity(p)
	if err != nil {
		return nil, err
	}
	requestBytes, _ := json.Marshal(p)
	requestKey := string(requestBytes)
	cache := h.Cache
	cache.mu.Lock()
	if cache.history == nil {
		cache.history = map[string]*reading{}
		cache.slots = make(chan struct{}, 2)
	}
	for k, e := range cache.history {
		select {
		case <-e.done:
			if h.Clock().After(e.expires) {
				delete(cache.history, k)
			}
		default:
		}
	}
	if e := cache.history[requestKey]; e != nil {
		e.usedAt = h.Clock()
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
	e := &reading{done: make(chan struct{}), usedAt: h.Clock()}
	cache.history[requestKey] = e
	slots := cache.slots
	cache.mu.Unlock()
	select {
	case slots <- struct{}{}:
		e.result, e.err = h.read(ctx, key, p, h.Clock(), h.Fetch)
		<-slots
	case <-ctx.Done():
		e.err = ctx.Err()
	}
	cache.mu.Lock()
	e.expires = h.Clock().Add(time.Minute)
	if e.err != nil || e.result != nil && e.result.Cache != nil && e.result.Cache.RefreshFailed {
		e.expires = h.Clock().Add(15 * time.Second)
	}
	close(e.done)
	cache.mu.Unlock()
	return e.result, e.err
}
