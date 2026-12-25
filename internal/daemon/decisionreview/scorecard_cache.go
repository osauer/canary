// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisionreview

import (
	"encoding/json"
	"fmt"
	"sort"
	"time"

	edgecore "github.com/osauer/canary/v5/internal/edge"
	"github.com/osauer/canary/v5/internal/rpc"
	"github.com/osauer/canary/v5/internal/scorecard"
)

const (
	scorecardClosesVersion = 1
	// maxScorecardBars bounds each cached series.
	maxScorecardBars = 800
)

// ScorecardCloses is the stored closes of one account: the market fund, the sector
// funds and the names of the ledger.
type ScorecardCloses struct {
	Version          int                        `json:"version"`
	ScopeFingerprint string                     `json:"scope_fingerprint"`
	Names            map[string]scorecardSeries `json:"names"`
	Market           scorecardSeries            `json:"market"`
	// Sectors holds one series per sector fund the ledger needs, by fund
	// symbol, read on the same lane and cadence as the market proxy.
	Sectors map[string]scorecardSeries `json:"sectors,omitempty"`
}

// scorecardSeries is one name's closes and how its reads went.
type scorecardSeries struct {
	ConID    int64  `json:"conid"`
	Symbol   string `json:"symbol"`
	Currency string `json:"currency"`
	// FetchedAt is the last successful read. A failure never moves it, so
	// one failed read does not cost the name its session.
	FetchedAt time.Time `json:"fetched_at,omitzero"`
	// Lookback is the calendar-day span the last fetch asked for; a name
	// whose history is shorter than that is not asked again for it.
	Lookback int `json:"lookback,omitempty"`
	// Failure is the last failed read since the last successful one: the
	// broker's answer, when it came, how many reads in a row failed and
	// when the name is asked again. The bars of the last success stay.
	Failure  string              `json:"failure,omitempty"`
	FailedAt time.Time           `json:"failed_at,omitzero"`
	Failures int                 `json:"failures,omitempty"`
	RetryAt  time.Time           `json:"retry_at,omitzero"`
	Bars     []edgecore.DailyBar `json:"bars"`
}

// ScorecardHistory assembles the evidence behind the scores and the
// state the result reports: the names with and without bars, the reads
// still pending and every name whose last read failed, the market proxy
// first, then by symbol.
func ScorecardHistory(cache ScorecardCloses, pending int) (scorecard.History, rpc.ScorecardHistory) {
	history := scorecard.History{Underlying: make(map[int64][]edgecore.DailyBar, len(cache.Names)), Market: append([]edgecore.DailyBar(nil), cache.Market.Bars...), MarketSymbol: "SPY"}
	state := rpc.ScorecardHistory{Names: len(cache.Names), Pending: pending, LastFetchedAt: lastFetch(cache)}
	if cache.Market.Failure != "" {
		state.Failures = append(state.Failures, historyFailure(cache.Market))
	}
	if len(cache.Sectors) > 0 {
		history.Sector = make(map[string][]edgecore.DailyBar, len(cache.Sectors))
		funds := make([]string, 0, len(cache.Sectors))
		for fund := range cache.Sectors {
			funds = append(funds, fund)
		}
		sort.Strings(funds)
		for _, fund := range funds {
			series := cache.Sectors[fund]
			if series.Failure != "" {
				state.Failures = append(state.Failures, historyFailure(series))
			}
			if len(series.Bars) > 0 {
				history.Sector[fund] = append([]edgecore.DailyBar(nil), series.Bars...)
			}
		}
	}
	var failed []rpc.ScorecardHistoryFailure
	for _, series := range cache.Names {
		if series.Failure != "" {
			failed = append(failed, historyFailure(series))
		}
		if len(series.Bars) == 0 {
			state.Missing++
			continue
		}
		history.Underlying[series.ConID] = append([]edgecore.DailyBar(nil), series.Bars...)
	}
	sort.Slice(failed, func(i, j int) bool {
		if failed[i].Symbol != failed[j].Symbol {
			return failed[i].Symbol < failed[j].Symbol
		}
		return failed[i].ConID < failed[j].ConID
	})
	state.Failures = append(state.Failures, failed...)
	return history, state
}

// historyFailure is the served form of a failed series. A failure
// the shipped cache stamped as fetched carries the stamp as its time and
// waits one pass from it.
func historyFailure(series scorecardSeries) rpc.ScorecardHistoryFailure {
	failedAt, retryAt := series.FailedAt, series.RetryAt
	if failedAt.IsZero() {
		failedAt = series.FetchedAt
	}
	if retryAt.IsZero() {
		retryAt = series.FetchedAt.Add(retryBase)
	}
	return rpc.ScorecardHistoryFailure{Symbol: series.Symbol, ConID: series.ConID, Bars: len(series.Bars), Failure: series.Failure, FailedAt: failedAt, RetryAt: retryAt}
}

// normalizeBars keeps one positive close per day, oldest first,
// bounded to the newest maxScorecardBars sessions.
func normalizeBars(bars []edgecore.DailyBar, conid int64) []edgecore.DailyBar {
	byDay := map[string]edgecore.DailyBar{}
	for _, bar := range bars {
		if bar.Close > 0 && !bar.Day.IsZero() {
			byDay[bar.Day.UTC().Format(time.DateOnly)] = edgecore.DailyBar{ConID: conid, Day: bar.Day, Close: bar.Close}
		}
	}
	keys := make([]string, 0, len(byDay))
	for key := range byDay {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	if len(keys) > maxScorecardBars {
		keys = keys[len(keys)-maxScorecardBars:]
	}
	out := make([]edgecore.DailyBar, 0, len(keys))
	for _, key := range keys {
		out = append(out, byDay[key])
	}
	return out
}

func lastFetch(cache ScorecardCloses) time.Time {
	last := cache.Market.FetchedAt
	for _, series := range cache.Sectors {
		if series.FetchedAt.After(last) {
			last = series.FetchedAt
		}
	}
	for _, series := range cache.Names {
		if series.FetchedAt.After(last) {
			last = series.FetchedAt
		}
	}
	return last
}

// NewScorecardCloses is an empty cache.
func NewScorecardCloses() ScorecardCloses {
	return ScorecardCloses{Version: scorecardClosesVersion, Names: map[string]scorecardSeries{}}
}

// DecodeScorecardCloses reads a stored cache. One of another version starts
// afresh.
func DecodeScorecardCloses(raw []byte) (ScorecardCloses, error) {
	out := NewScorecardCloses()
	if err := json.Unmarshal(raw, &out); err != nil {
		return out, fmt.Errorf("decode scorecard history cache: %w", err)
	}
	if out.Version != scorecardClosesVersion {
		return NewScorecardCloses(), nil
	}
	if out.Names == nil {
		out.Names = map[string]scorecardSeries{}
	}
	return out, nil
}

// Encode is the cache as it is stored.
func (c ScorecardCloses) Encode() ([]byte, error) {
	c.Version = scorecardClosesVersion
	return json.Marshal(c)
}
