// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisioncloses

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

const edgeClosesVersion = 3

// EdgeCloses is the stored closes of one account and mode: its contracts, the
// market benchmarks and the option closes set aside for other scopes.
type EdgeCloses struct {
	Version              int                   `json:"version"`
	ScopeFingerprint     string                `json:"scope_fingerprint"`
	LastFullRevalidation time.Time             `json:"last_full_revalidation,omitzero"`
	Contracts            map[string]edgeSeries `json:"contracts"`
	MarketContext        map[string]edgeSeries `json:"market_context"`
	// Parked holds, by scope fingerprint, the option series of scopes other
	// than the current one. The broker deletes an option's closes at
	// expiry, so a switch of account or mode sets them aside where it
	// drops everything else (EdgeClosesForScope).
	Parked map[string]map[string]edgeSeries `json:"parked,omitempty"`
}

// edgeSeries is one contract's or benchmark's closes and how its reads went.
type edgeSeries struct {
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

// AnalyzeEdgeWindows runs the Edge analysis over both published windows on the
// cached bars.
func AnalyzeEdgeWindows(statements []flexstmt.Statement, cache EdgeCloses, protectionRecords map[string]edgecore.ProtectionRecord) (map[string]edgecore.Result, error) {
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

// EdgeClosesForScope returns the bar cache for scope. A cache of another
// scope starts afresh, as it always did, with one exception: option series
// are set aside under their own scope and brought back when that scope
// returns. Stock and benchmark bars can be fetched again; an expired
// option's cannot. A parked series is never handed to another scope's
// analysis.
func EdgeClosesForScope(cache EdgeCloses, scope string) EdgeCloses {
	if cache.ScopeFingerprint == scope {
		return cache
	}
	out := EdgeCloses{Version: edgeClosesVersion, ScopeFingerprint: scope, Contracts: map[string]edgeSeries{}, MarketContext: map[string]edgeSeries{}, Parked: map[string]map[string]edgeSeries{}}
	for parkedScope, series := range cache.Parked {
		if parkedScope == scope {
			maps.Copy(out.Contracts, series)
			continue
		}
		out.Parked[parkedScope] = series
	}
	if cache.ScopeFingerprint != "" {
		leaving := map[string]edgeSeries{}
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

// ClosesFromHistory takes one close per session date from a broker history read.
func ClosesFromHistory(raw []ibkrlib.HistoricalBar, conid int64) ([]edgecore.DailyBar, error) {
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

// NewEdgeCloses is an empty cache.
func NewEdgeCloses() EdgeCloses {
	return EdgeCloses{Version: edgeClosesVersion, Contracts: map[string]edgeSeries{}, MarketContext: map[string]edgeSeries{}}
}

// DecodeEdgeCloses reads a stored cache of this or an earlier version.
func DecodeEdgeCloses(raw []byte) (EdgeCloses, error) {
	out := NewEdgeCloses()
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("decode Edge bar cache: %w", err)
	}
	if out.Version != 1 && out.Version != edgeClosesVersion {
		if out.Version != 2 {
			return out, fmt.Errorf("unsupported Edge bar cache version")
		}
	}
	// Version 1 tracked only a global full refresh. Existing contract series
	// therefore remain deliberately unproved until each one earns its own
	// marker. Versions 1 and 2 predate the optional market-context cache, which
	// starts empty and is regenerated without weakening the decision result.
	out.Version = edgeClosesVersion
	if out.Contracts == nil {
		out.Contracts = map[string]edgeSeries{}
	}
	if out.MarketContext == nil {
		out.MarketContext = map[string]edgeSeries{}
	}
	return out, nil
}

// Encode is the cache as it is stored.
func (c EdgeCloses) Encode() ([]byte, error) {
	c.Version = edgeClosesVersion
	return json.Marshal(c)
}
