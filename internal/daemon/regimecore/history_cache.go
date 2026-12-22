// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package regimecore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/corestore"
	"github.com/osauer/canary/v4/internal/daemon/stateio"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

const (
	regimeHistoryCacheFreshFor       = 12 * time.Hour
	regimeHistoryCacheMaxFallbackAge = 14 * 24 * time.Hour
	HistoryStateKind                 = "regime_hmds.current.v1"
	regimeHistoryObservationKind     = "regime_hmds.snapshot.v1"
	regimeHistorySource              = "ibkr.tws.hmds"
)

// HistoryCache keeps daily HMDS baselines from flapping on routine
// regime reads. Live HMDS remains the source of truth when available; a recent
// cached copy is used when the gateway is slow, thin, or temporarily refuses
// history.
type HistoryCache struct {
	mu             sync.Mutex
	dir            string // sealed legacy cache; never used after UseCoreStore
	authority      *corestore.Store
	mem            map[string]regimeHistoryCacheEntry
	freshFor       time.Duration
	maxFallbackAge time.Duration
	logWarnf       func(format string, args ...any)
	// opend keeps a moomoo OpenD daemon's bars apart from IBKR's. One root
	// can run either broker; without its own namespace a series one broker
	// saved answered for the other, under the other's label (an IBKR USD/JPY
	// series read as current on OpenD).
	opend bool
}

type regimeHistoryCacheEntry struct {
	Key       string                  `json:"key"`
	Symbol    string                  `json:"symbol"`
	Days      int                     `json:"days"`
	FetchedAt time.Time               `json:"fetched_at"`
	Bars      []ibkrlib.HistoricalBar `json:"bars"`
}

// HistoryCache exported constructors & methods.
func NewHistoryCache(dir string, logWarnf func(format string, args ...any)) *HistoryCache {
	return &HistoryCache{
		dir:            dir,
		mem:            map[string]regimeHistoryCacheEntry{},
		freshFor:       regimeHistoryCacheFreshFor,
		maxFallbackAge: regimeHistoryCacheMaxFallbackAge,
		logWarnf:       logWarnf,
	}
}

// UseCoreStore makes daemon.db the only authority; the cache directory is no
// longer read.
func (c *HistoryCache) UseCoreStore(store *corestore.Store) error {
	if c == nil {
		return fmt.Errorf("regime history cache: nil store")
	}
	if store == nil {
		return fmt.Errorf("regime history cache: nil corestore")
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.authority = store
	c.mem = map[string]regimeHistoryCacheEntry{}
	return nil
}

// HistoryCacheDefaultDir is the legacy cache directory.
func HistoryCacheDefaultDir() (string, error) {
	if v := os.Getenv("XDG_CACHE_HOME"); v != "" {
		return filepath.Join(v, "ibkr", "regime-history"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home: %w", err)
	}
	return filepath.Join(home, ".cache", "ibkr", "regime-history"), nil
}

// Fetch returns fresh cached bars or calls fetcher. A failed or thin answer
// falls back to a recent cached copy.
func (c *HistoryCache) Fetch(ctx context.Context, sym string, days int, fetcher func(context.Context, string, int) ([]ibkrlib.HistoricalBar, error)) ([]ibkrlib.HistoricalBar, error) {
	if c == nil {
		return fetcher(ctx, sym, days)
	}
	now := time.Now()
	if bars, ok := c.CachedUsable(sym, days, now, true); ok {
		return bars, nil
	}
	bars, err := fetcher(ctx, sym, days)
	if err == nil && len(bars) >= HistoryMinBars(days) {
		c.Put(sym, days, bars, now)
		return bars, nil
	}
	if cached, ok := c.CachedUsable(sym, days, now, false); ok {
		c.WarnFallback(sym, days, bars, err)
		return cached, nil
	}
	return bars, err
}

// WarnFallback reports the live fetch that fetch() is about to hide behind
// stale bars. Without it the caller sees (bars, nil) and can only complain
// about the content of a series whose age it cannot see — once a
// timed-out HMDS call surfaced as the closed-date pin reporting missing
// official closes, which points at the wrong code.
func (c *HistoryCache) WarnFallback(sym string, days int, live []ibkrlib.HistoricalBar, err error) {
	// A stalled Gateway is announced once by the connector, not per series.
	if c.logWarnf == nil || errors.Is(err, ibkrlib.ErrHistoricalServiceStalled) {
		return
	}
	entry, ok := c.Get(sym, days)
	if !ok {
		return
	}
	reason := fmt.Sprintf("live fetch failed: %v", err)
	if err == nil {
		reason = fmt.Sprintf("live fetch returned %d bars, want at least %d", len(live), HistoryMinBars(days))
	}
	c.logWarnf("regime history cache: %s %dd: %s; serving bars fetched %s, newest %s",
		sym, days, reason, entry.FetchedAt.Format(time.RFC3339), newestHistoryBarLabel(entry.Bars))
}

// newestHistoryBarLabel is the session date of the last labelable bar, so a
// stale-fallback warning names the last session the served series covers.
func newestHistoryBarLabel(bars []ibkrlib.HistoricalBar) string {
	for _, bar := range slices.Backward(bars) {
		if label := HistoryBarSessionDate(bar); label != "" {
			return label
		}
	}
	return "unknown"
}

// CachedUsable returns the cached bars when they are recent enough: fetched
// recently if requireFreshFetch, otherwise with a last bar young enough to
// fall back on.
func (c *HistoryCache) CachedUsable(sym string, days int, now time.Time, requireFreshFetch bool) ([]ibkrlib.HistoricalBar, bool) {
	entry, ok := c.Get(sym, days)
	if !ok || len(entry.Bars) == 0 {
		return nil, false
	}
	if requireFreshFetch && now.Sub(entry.FetchedAt) > c.freshFor {
		return nil, false
	}
	if !requireFreshFetch && latestHistoricalBarAge(entry.Bars, now) > c.maxFallbackAge {
		return nil, false
	}
	return cloneHistoricalBars(entry.Bars), true
}

// Get returns a copy of the cached entry, whatever its age.
func (c *HistoryCache) Get(sym string, days int) (regimeHistoryCacheEntry, bool) {
	key := c.key(sym, days)
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.mem[key]; ok {
		return cloneRegimeHistoryEntry(entry), true
	}
	entry, err := c.loadLocked(sym, days)
	if err != nil {
		return regimeHistoryCacheEntry{}, false
	}
	c.mem[key] = entry
	return cloneRegimeHistoryEntry(entry), true
}

// Put stores bars fetched at fetchedAt; an empty set is ignored.
func (c *HistoryCache) Put(sym string, days int, bars []ibkrlib.HistoricalBar, fetchedAt time.Time) {
	if len(bars) == 0 {
		return
	}
	entry := regimeHistoryCacheEntry{
		Key:       c.key(sym, days),
		Symbol:    sym,
		Days:      days,
		FetchedAt: fetchedAt,
		Bars:      cloneHistoricalBars(bars),
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.mem[entry.Key] = cloneRegimeHistoryEntry(entry)
	_ = c.saveLocked(entry)
}

func (c *HistoryCache) loadLocked(sym string, days int) (regimeHistoryCacheEntry, error) {
	key := c.key(sym, days)
	var data []byte
	if c.authority != nil {
		var ok bool
		var err error
		data, ok, err = stateio.LoadMarketState(c.authority, c.scope(sym, days), HistoryStateKind)
		if err != nil {
			return regimeHistoryCacheEntry{}, fmt.Errorf("read regime HMDS authority for %s: %w", key, err)
		}
		if !ok {
			return regimeHistoryCacheEntry{}, os.ErrNotExist
		}
	} else {
		var err error
		data, err = os.ReadFile(c.path(sym, days))
		if err != nil {
			return regimeHistoryCacheEntry{}, err
		}
	}
	var entry regimeHistoryCacheEntry
	if err := json.Unmarshal(data, &entry); err != nil {
		return regimeHistoryCacheEntry{}, err
	}
	if entry.Key != key || entry.Symbol != sym || entry.Days != days || len(entry.Bars) == 0 {
		return regimeHistoryCacheEntry{}, fmt.Errorf("regime history cache: bad entry for %s", key)
	}
	return entry, nil
}

func (c *HistoryCache) saveLocked(entry regimeHistoryCacheEntry) error {
	source, method := c.source()
	if c.authority != nil {
		payload, err := json.Marshal(entry)
		if err != nil {
			return err
		}
		metadata, err := json.Marshal(struct {
			Version   int       `json:"version"`
			Symbol    string    `json:"symbol"`
			Days      int       `json:"days"`
			FetchedAt time.Time `json:"fetched_at"`
			BarCount  int       `json:"bar_count"`
			Method    string    `json:"method"`
		}{
			Version: 1, Symbol: entry.Symbol, Days: entry.Days,
			FetchedAt: entry.FetchedAt, BarCount: len(entry.Bars), Method: method,
		})
		if err != nil {
			return err
		}
		scope := c.scope(entry.Symbol, entry.Days)
		return stateio.SaveMarketState(c.authority, scope, HistoryStateKind, corestore.ObservationInput{
			ScopeKey: scope, Source: source, Kind: regimeHistoryObservationKind,
			ObservedAt: entry.FetchedAt, ContentType: "application/json",
			Payload: payload, MetadataJSON: metadata, DecisionEligible: true,
		})
	}
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	path := c.path(entry.Symbol, entry.Days)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o644); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func regimeHistoryAuthorityScope(sym string, days int) string {
	return "market/regime/hmds/" + regimeHistoryCacheKey(sym, days)
}

// key is the entry's name: IBKR's as it always was, OpenD's under its own
// prefix.
func (c *HistoryCache) key(sym string, days int) string {
	if c.opend {
		return "opend-" + regimeHistoryCacheKey(sym, days)
	}
	return regimeHistoryCacheKey(sym, days)
}

func (c *HistoryCache) scope(sym string, days int) string {
	if c.opend {
		return "market/regime/opend/" + regimeHistoryCacheKey(sym, days)
	}
	return regimeHistoryAuthorityScope(sym, days)
}

func (c *HistoryCache) source() (source, method string) {
	if c.opend {
		return "futu.opend", "moomoo OpenD daily bars"
	}
	return regimeHistorySource, "IBKR HMDS daily bars"
}

func (c *HistoryCache) path(sym string, days int) string {
	return filepath.Join(c.dir, sanitizeRegimeSeriesID(c.key(sym, days))+".json")
}

func regimeHistoryCacheKey(sym string, days int) string {
	return fmt.Sprintf("%s-%dd", normSym(sym), days)
}

// HistoryMinBars is the fewest bars a request for days must return to count as
// an answer.
func HistoryMinBars(days int) int {
	switch {
	case days >= 365:
		return 50
	case days >= 90: // legacy HYG SMA window
		return 50
	case days >= 14: // legacy USD.JPY weekly window
		return 8
	default:
		return 1
	}
}

func latestHistoricalBarAge(bars []ibkrlib.HistoricalBar, now time.Time) time.Duration {
	for _, bar := range slices.Backward(bars) {
		at := HistoryBarAsOf(bar, now)
		if !at.IsZero() {
			return now.Sub(at)
		}
	}
	return time.Duration(1<<63 - 1)
}

func cloneRegimeHistoryEntry(entry regimeHistoryCacheEntry) regimeHistoryCacheEntry {
	entry.Bars = cloneHistoricalBars(entry.Bars)
	return entry
}

func cloneHistoricalBars(bars []ibkrlib.HistoricalBar) []ibkrlib.HistoricalBar {
	if len(bars) == 0 {
		return nil
	}
	return slices.Clone(bars)
}

// SetOpenD keeps this cache's bars under OpenD's own keys and source label,
// apart from IBKR's.
func (c *HistoryCache) SetOpenD(v bool) {
	c.mu.Lock()
	c.opend = v
	c.mu.Unlock()
}
