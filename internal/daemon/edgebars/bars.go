// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package edgebars

import (
	"encoding/json"
	"fmt"
	"maps"
	"sort"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/flexstatements"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/flexstmt"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

const cacheVersion = 3

// Cache is the stored closes of one account and mode: its contracts, the
// market benchmarks and the option closes set aside for other scopes.
type Cache struct {
	Version              int               `json:"version"`
	ScopeFingerprint     string            `json:"scope_fingerprint"`
	LastFullRevalidation time.Time         `json:"last_full_revalidation,omitzero"`
	Contracts            map[string]Series `json:"contracts"`
	MarketContext        map[string]Series `json:"market_context"`
	// Parked holds, by scope fingerprint, the option series of scopes other
	// than the current one. The broker deletes an option's closes at
	// expiry, so a switch of account or mode sets them aside where it
	// drops everything else (ForScope).
	Parked map[string]map[string]Series `json:"parked,omitempty"`
}

// Series is one contract's or benchmark's closes and how its reads went.
type Series struct {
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
	// waits optionRetryAfter. FailReason is that failure's error text.
	// FailedRead is the optionReadVersion that failure was made with: a
	// refusal of an older request shape says nothing about this one and
	// does not hold the contract back.
	FailedAt   time.Time `json:"failed_at,omitzero"`
	FailReason string    `json:"fail_reason,omitempty"`
	FailedRead int       `json:"failed_read,omitempty"`
	// Read is the optionReadVersion an option's bars were last read
	// with; a series read with an older one is read in full once more.
	Read int `json:"read,omitempty"`
}

// AnalyzeWindows runs the Edge analysis over both published windows on the
// cached bars.
func AnalyzeWindows(statements []flexstmt.Statement, cache Cache, protectionRecords map[string]edgecore.ProtectionRecord) (map[string]edgecore.Result, error) {
	bars := make(map[int64][]edgecore.DailyBar, len(cache.Contracts))
	for _, series := range cache.Contracts {
		bars[series.ConID] = append([]edgecore.DailyBar(nil), series.Bars...)
	}
	contextBars := make(map[string][]edgecore.DailyBar, len(cache.MarketContext))
	for symbol, series := range cache.MarketContext {
		contextBars[symbol] = append([]edgecore.DailyBar(nil), series.Bars...)
	}
	baseCurrency := flexstatements.BaseCurrency(statements)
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

// ForScope returns the bar cache for scope. A cache of another
// scope starts afresh, as it always did, with one exception: option series
// are set aside under their own scope and brought back when that scope
// returns. Stock and benchmark bars can be fetched again; an expired
// option's cannot. A parked series is never handed to another scope's
// analysis.
func ForScope(cache Cache, scope string) Cache {
	if cache.ScopeFingerprint == scope {
		return cache
	}
	out := Cache{Version: cacheVersion, ScopeFingerprint: scope, Contracts: map[string]Series{}, MarketContext: map[string]Series{}, Parked: map[string]map[string]Series{}}
	for parkedScope, series := range cache.Parked {
		if parkedScope == scope {
			maps.Copy(out.Contracts, series)
			continue
		}
		out.Parked[parkedScope] = series
	}
	if cache.ScopeFingerprint != "" {
		leaving := map[string]Series{}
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

// FromHistory takes one close per session date from a broker history read.
func FromHistory(raw []ibkrlib.HistoricalBar, conid int64) ([]edgecore.DailyBar, error) {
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

func mergeBars(old, fresh []edgecore.DailyBar) []edgecore.DailyBar {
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

// New is an empty cache.
func New() Cache {
	return Cache{Version: cacheVersion, Contracts: map[string]Series{}, MarketContext: map[string]Series{}}
}

// Decode reads a stored cache of this or an earlier version.
func Decode(raw []byte) (Cache, error) {
	out := New()
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("decode Edge bar cache: %w", err)
	}
	if out.Version != 1 && out.Version != cacheVersion {
		if out.Version != 2 {
			return out, fmt.Errorf("unsupported Edge bar cache version")
		}
	}
	// Version 1 tracked only a global full refresh. Existing contract series
	// therefore remain deliberately unproved until each one earns its own
	// marker. Versions 1 and 2 predate the optional market-context cache, which
	// starts empty and is regenerated without weakening the decision result.
	out.Version = cacheVersion
	if out.Contracts == nil {
		out.Contracts = map[string]Series{}
	}
	if out.MarketContext == nil {
		out.MarketContext = map[string]Series{}
	}
	return out, nil
}

// Encode is the cache as it is stored.
func (c Cache) Encode() ([]byte, error) {
	c.Version = cacheVersion
	return json.Marshal(c)
}
