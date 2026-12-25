// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package decisioncloses

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	edgecore "github.com/osauer/canary/v5/internal/edge"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// A failed read keeps the closes of the last successful one and leaves its
// session stamp alone; a gateway that is away ends the pass with no mark
// against any name. The result lists every failure with its retry time.
func TestScorecardFetchPassKeepsBarsOnFailureAndStopsWhenTheGatewayIsAway(t *testing.T) {
	now := time.Date(2026, 10, 18, 1, 24, 0, 0, time.UTC)
	yesterday := now.AddDate(0, 0, -1)
	day := func(d int) time.Time { return time.Date(2026, 10, d, 0, 0, 0, 0, time.UTC) }
	var stored []byte
	reads := ScorecardReads{
		Symbol: func(context.Context, string, int) ([]edgecore.DailyBar, error) {
			return nil, errors.New("historical data timeout for SPY after 45s")
		},
		Contract: func(_ context.Context, contract Contract, _ int) ([]edgecore.DailyBar, error) {
			if contract.ConID == 1 {
				return []edgecore.DailyBar{{ConID: 1, Day: day(16), Close: 101}, {ConID: 1, Day: day(17), Close: 102}}, nil
			}
			return nil, fmt.Errorf("gateway unavailable: %w", ibkrlib.ErrIBKRUnavailable)
		},
		Save: func(_ context.Context, cache ScorecardCloses) (err error) {
			stored, err = cache.Encode()
			return err
		},
		Warnf: t.Logf,
	}
	kept := []edgecore.DailyBar{{Day: yesterday.AddDate(0, 0, -1), Close: 500}, {Day: yesterday, Close: 501}}
	cache := ScorecardCloses{Version: scorecardClosesVersion, ScopeFingerprint: "scope_test", Names: map[string]scorecardSeries{}, Market: scorecardSeries{Symbol: "SPY", Currency: "USD", FetchedAt: yesterday, Lookback: 400, Bars: kept}}
	needs := []historyNeed{
		{market: true, symbol: "SPY", currency: "USD", lookback: 400},
		{conid: 1, symbol: "SYNA", currency: "USD", lookback: 400},
		{conid: 2, symbol: "SYNB", currency: "USD", lookback: 400},
		{conid: 3, symbol: "SYNC", currency: "USD", lookback: 400},
	}
	pending, err := fetchNeeds(t.Context(), &cache, needs, now, reads)
	if err != nil || pending != 2 {
		t.Fatalf("pending = %d, %v; want 2 (the pass ends when the gateway is away)", pending, err)
	}
	market := cache.Market
	if len(market.Bars) != 2 || !market.FetchedAt.Equal(yesterday) || market.Failure == "" || !market.FailedAt.Equal(now) || market.Failures != 1 || !market.RetryAt.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("failed market series = %+v; want yesterday's bars and stamp kept, failure recorded, retry in one pass", market)
	}
	name := cache.Names["1"]
	if len(name.Bars) != 2 || !name.FetchedAt.Equal(now) || name.Failure != "" || name.Lookback != 400 {
		t.Fatalf("fetched series = %+v", name)
	}
	if _, ok := cache.Names["2"]; ok {
		t.Fatal("a name the gateway could not serve was marked")
	}
	reloaded, err := DecodeScorecardCloses(stored)
	if err != nil || len(reloaded.Market.Bars) != 2 || reloaded.Market.Failure != market.Failure || len(reloaded.Names) != 1 {
		t.Fatalf("saved cache = %+v, %v", reloaded, err)
	}
	history, state := ScorecardHistory(cache, pending)
	if len(history.Market) != 2 || len(history.Underlying[1]) != 2 || state.Names != 1 || state.Missing != 0 || state.Pending != 2 || !state.LastFetchedAt.Equal(now) {
		t.Fatalf("history = %d market bars, %d names; state = %+v", len(history.Market), len(history.Underlying), state)
	}
	if len(state.Failures) != 1 || state.Failures[0].Symbol != "SPY" || state.Failures[0].ConID != 0 || state.Failures[0].Bars != 2 || state.Failures[0].Failure != market.Failure || !state.Failures[0].RetryAt.Equal(now.Add(2*time.Hour)) {
		t.Fatalf("failures = %+v", state.Failures)
	}
	// A second failure doubles the wait and keeps the bars; a success
	// clears the failure and stamps the session.
	again, err := fetchSeries(t.Context(), cache.Market, needs[0], now.Add(2*time.Hour), reads)
	if err == nil || len(again.Bars) != 2 || again.Failures != 2 || !again.RetryAt.Equal(now.Add(6*time.Hour)) {
		t.Fatalf("second failure = %+v, %v", again, err)
	}
	reads.Symbol = func(context.Context, string, int) ([]edgecore.DailyBar, error) {
		return []edgecore.DailyBar{{Day: day(17), Close: 503}}, nil
	}
	fixed, err := fetchSeries(t.Context(), again, needs[0], now.Add(6*time.Hour), reads)
	if err != nil || len(fixed.Bars) != 1 || fixed.Failure != "" || fixed.Failures != 0 || !fixed.RetryAt.IsZero() || !fixed.FetchedAt.Equal(now.Add(6*time.Hour)) {
		t.Fatalf("recovered series = %+v, %v", fixed, err)
	}
}
