// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/broker"
	"github.com/osauer/canary/v4/internal/rpc"
	ibkrlib "github.com/osauer/canary/v4/pkg/ibkr"
)

// A followed series failing on an unavailable broker joins the open gateway
// or backend-link incident instead of warning every cycle; once the incident
// closes, the same failure warns again on its own.
func TestMarketHistoryRefreshJoinsBrokerOutage(t *testing.T) {
	log := &bytes.Buffer{}
	s := &Server{logger: NewLogger(log, "warn")}
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1M"}
	s.rememberMarketHistory(p)
	key, _, err := marketHistoryIdentity(p)
	if err != nil {
		t.Fatal(err)
	}
	unavailable := func(context.Context, rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
		return nil, fmt.Errorf("%w: TWS resets the handshake", ibkrlib.ErrIBKRUnavailable)
	}
	refresh := func() {
		item := s.marketCaches.marketData.interest[key]
		item.RetryAt = time.Time{}
		s.marketCaches.marketData.interest[key] = item
		s.refreshMarketHistoryInterest(t.Context(), key, unavailable)
	}
	s.logGatewayUnavailable("synthetic outage")
	for range 3 {
		refresh()
	}
	if strings.Contains(log.String(), "market history refresh") {
		t.Fatalf("series warned behind the open gateway incident: %q", log.String())
	}
	s.logGatewayRecovered()
	log.Reset()
	down := true
	s.testSeams.backendLink = func() ibkrlib.BackendLinkReport { return ibkrlib.BackendLinkReport{Down: down} }
	refresh()
	if strings.Contains(log.String(), "market history refresh") {
		t.Fatalf("series warned behind the backend-link outage: %q", log.String())
	}
	down = false
	refresh()
	if !strings.Contains(log.String(), "market history refresh SPY 1M: IBKR connection unavailable") {
		t.Fatalf("standalone broker failure must still warn: %q", log.String())
	}
}

func TestMarketHistoryRefreshWaitsOnTheBackgroundLane(t *testing.T) {
	log := &bytes.Buffer{}
	s := &Server{logger: NewLogger(log, "info")}
	p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "5Y"}
	s.rememberMarketHistory(p)
	key, _, err := marketHistoryIdentity(p)
	if err != nil {
		t.Fatal(err)
	}
	var seen []time.Duration
	request := func(ctx context.Context, got rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
		if got.Range != "5Y" || ibkrlib.RequestPriorityFrom(ctx) != ibkrlib.PriorityBackground {
			t.Fatalf("refresh must ask for the remembered range on the background lane: %s %v", got.Range, ibkrlib.RequestPriorityFrom(ctx))
		}
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Fatal("refresh without a deadline")
		}
		seen = append(seen, time.Until(deadline))
		switch len(seen) {
		case 1:
			return nil, errors.New("historical rate limit: context deadline exceeded")
		case 2:
			return &rpc.MarketHistoryResult{Cache: &rpc.MarketHistoryCache{Selected: "cache", RefreshFailed: true}}, nil
		}
		return &rpc.MarketHistoryResult{Cache: &rpc.MarketHistoryCache{Selected: "ibkr"}}, nil
	}
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if len(seen) != 1 || seen[0] < 3*time.Minute || seen[0] > marketHistoryRefreshWindow {
		t.Fatalf("a refresh must outlast the pacing queue, not a thirty-second read: %v", seen)
	}
	if item := s.marketCaches.marketData.interest[key]; item.Failures != 1 || item.RetryAt.Before(time.Now().Add(50*time.Second)) {
		t.Fatalf("first failure must back off a minute: %+v", item)
	}
	if !strings.Contains(log.String(), "market history refresh SPY 5Y: historical rate limit") {
		t.Fatalf("a failed refresh must say why: %q", log.String())
	}
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if len(seen) != 1 {
		t.Fatal("a key in backoff must not be read again")
	}
	item := s.marketCaches.marketData.interest[key]
	item.RetryAt = time.Time{}
	s.marketCaches.marketData.interest[key] = item
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if item := s.marketCaches.marketData.interest[key]; len(seen) != 2 || item.Failures != 2 {
		t.Fatalf("a refused refresh counts as a failure: %+v reads=%d", item, len(seen))
	}
	item = s.marketCaches.marketData.interest[key]
	item.RetryAt = time.Time{}
	s.marketCaches.marketData.interest[key] = item
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if item := s.marketCaches.marketData.interest[key]; len(seen) != 3 || item.Failures != 0 || !item.RetryAt.IsZero() {
		t.Fatalf("a successful refresh clears the streak: %+v", item)
	}
	if !strings.Contains(log.String(), "market history refresh SPY 5Y: recovered") {
		t.Fatalf("recovery must be logged: %q", log.String())
	}
	s.refreshMarketHistoryInterest(t.Context(), "unknown", request)
	if len(seen) != 3 {
		t.Fatal("a forgotten key is not read")
	}
}

// The broker's "no security definition" verdict does not change within a
// broker session. The worker remembers it per contract, so both remembered
// ranges stop asking, the verdict is said once rather than per attempt per
// range, recorded history keeps being served, and a later successful read
// clears the memory.
func TestMarketHistoryRefreshRemembersTheBrokersDefinitionVerdict(t *testing.T) {
	s, p, key, now, r := historyFixture(t)
	log := &bytes.Buffer{}
	s.logger = NewLogger(log, "info")
	if _, err := s.readRetainedHistory(t.Context(), key, p, now, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
		return &r, nil
	}); err != nil {
		t.Fatal(err)
	}
	clock := now.AddDate(0, 0, 8) // the weekly full read is due
	s.now = func() time.Time { return clock }
	intraday := p
	intraday.Range = "1D"
	s.rememberMarketHistory(p)
	s.rememberMarketHistory(intraday)
	intradayKey, _, err := marketHistoryIdentity(intraday)
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := s.marketCaches.marketData.interest[key]; !ok || len(s.marketCaches.marketData.interest) != 2 {
		t.Fatalf("both ranges must be remembered under their own keys: %d", len(s.marketCaches.marketData.interest))
	}
	reads := 0
	answer := fmt.Errorf("contract details unresolved for SYNTH: %w", ibkrlib.ErrContractNoDefinition)
	request := func(ctx context.Context, got rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
		k, got, err := marketHistoryIdentity(got)
		if err != nil {
			t.Fatal(err)
		}
		return s.readRetainedHistory(ctx, k, got, clock, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
			reads++
			if answer != nil {
				return nil, answer
			}
			fresh := r
			fresh.AsOf = clock
			fresh.RequestedStart = clock.AddDate(0, -1, -1)
			return &fresh, nil
		})
	}
	verdicts := func() int { return strings.Count(log.String(), "no security definition for contract") }
	retryNow := func(key string) {
		item := s.marketCaches.marketData.interest[key]
		item.RetryAt = time.Time{}
		s.marketCaches.marketData.interest[key] = item
	}

	// Recorded bars exist for the daily series, so the store swallows the
	// verdict into a served fallback and relays it to the worker's memory.
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if reads != 1 || verdicts() != 1 || strings.Contains(log.String(), "IBKR refresh failed") {
		t.Fatalf("the verdict must be said once, not as a per-attempt fallback: reads=%d %q", reads, log.String())
	}
	if !strings.Contains(log.String(), "market history refresh SYNTH: contract details unresolved for SYNTH: no security definition for contract; paused for the rest of this broker session and until at least "+clock.Add(30*time.Minute).Format(time.TimeOnly)) {
		t.Fatalf("the verdict must name its symbol and floor: %q", log.String())
	}
	if miss, ok := s.marketCaches.marketData.definitionMisses[p.Contract]; !ok || !miss.At.Equal(clock) {
		t.Fatalf("the verdict is remembered by contract: %+v %t", miss, ok)
	}
	// The intraday range of the same contract is not asked at all, and the
	// daily one is held by the verdict rather than by its own backoff.
	s.refreshMarketHistoryInterest(t.Context(), intradayKey, request)
	retryNow(key)
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if reads != 1 || verdicts() != 1 {
		t.Fatalf("a contract under a verdict must not be read again within the floor: reads=%d verdicts=%d", reads, verdicts())
	}
	// Past the floor the verdict holds while the broker session lasts.
	clock = clock.Add(31 * time.Minute)
	s.testSeams.marketHistorySessionCurrentForTest = func(broker.SessionBinding) bool { return true }
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if reads != 1 {
		t.Fatalf("the verdict lapsed while its broker session was still current: reads=%d", reads)
	}
	// A new session earns one probe. Nothing is recorded for the intraday
	// series, so its verdict returns as an error and the worker remembers it
	// itself; the daily series is then skipped again.
	s.testSeams.marketHistorySessionCurrentForTest = func(broker.SessionBinding) bool { return false }
	s.refreshMarketHistoryInterest(t.Context(), intradayKey, request)
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if reads != 2 || verdicts() != 2 || strings.Contains(log.String(), "next attempt after") {
		t.Fatalf("a new session is asked once and told once: reads=%d verdicts=%d %q", reads, verdicts(), log.String())
	}
	// Bars clear the verdict, and the worker says the series recovered.
	clock = clock.Add(31 * time.Minute)
	answer = nil
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if _, refused := s.marketCaches.marketData.definitionMisses[p.Contract]; reads != 3 || refused || s.marketCaches.marketData.interest[key].Failures != 0 {
		t.Fatalf("a successful read must clear the verdict: reads=%d refused=%t %+v", reads, refused, s.marketCaches.marketData.interest[key])
	}
	if !strings.Contains(log.String(), "market history refresh SYNTH 1M: recovered") {
		t.Fatalf("recovery must be logged: %q", log.String())
	}
	s.refreshMarketHistoryInterest(t.Context(), intradayKey, request)
	if reads != 4 {
		t.Fatalf("with the verdict cleared the intraday series is read again: reads=%d", reads)
	}
}

// An unentitled index on IBKR's delayed feed trails the market by fifteen
// minutes, so for that long after the US open the broker has no bar inside
// the new session's one-day window. Each such read was refused as "no
// observations within requested range": the record kept its premarket fetch
// clock and was served refresh due, and the worker backed the series off one,
// two, four and eight minutes, past the moment its first bar arrived. The
// broker answered, so the read is not a failure: the series serves the
// previous session, labelled the previous window, fetched now, and is read
// again on its normal cadence until the session's first delayed bar lands.
func TestMarketHistoryRefreshCarriesADelayedIndexThroughTheOpen(t *testing.T) {
	s, _, _, _, _ := historyFixture(t)
	log := &bytes.Buffer{}
	s.logger = NewLogger(log, "warn")
	key, p, err := marketHistoryIdentity(rpc.MarketHistoryParams{Contract: rpc.ContractParams{ConID: 777001, Symbol: "SYNDX", SecType: "IND", Exchange: "NASDAQ", Currency: "USD"}, Range: "1D"})
	if err != nil {
		t.Fatal(err)
	}
	ny, err := time.LoadLocation("America/New_York")
	if err != nil {
		t.Fatal(err)
	}
	open := time.Date(2026, 9, 15, 9, 30, 0, 0, ny) // Tuesday
	monday := open.AddDate(0, 0, -1)
	mondayLast := monday.Add(77 * 5 * time.Minute)
	var bars []broker.Bar
	for _, session := range []time.Time{monday, open} {
		for i := range 78 {
			bars = append(bars, broker.Bar{Time: session.Add(time.Duration(i) * 5 * time.Minute), Open: 100, High: 101, Low: 99, Close: 100.5})
		}
	}
	const lag = 15 * time.Minute
	clock := open.Add(-3*time.Hour - 31*time.Minute) // 05:59 New York
	s.now = func() time.Time { return clock }
	reads := 0
	broker := func(_ context.Context, c broker.Instrument, _ int, _ string, _ time.Duration) (broker.BarSeries, error) {
		reads++
		series := broker.BarSeries{Instrument: c, WhatToShow: "TRADES"}
		for _, b := range bars {
			if !b.Time.After(clock.Add(-lag)) {
				series.Bars = append(series.Bars, b)
			}
		}
		return series, nil
	}
	request := func(ctx context.Context, got rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
		k, got, err := marketHistoryIdentity(got)
		if err != nil {
			t.Fatal(err)
		}
		return s.readRetainedHistory(ctx, k, got, clock, func(ctx context.Context, p rpc.MarketHistoryParams, tail int, now time.Time) (*rpc.MarketHistoryResult, error) {
			return fetchMarketHistory(ctx, p, tail, now, broker)
		})
	}
	served := func() *rpc.MarketHistoryResult {
		t.Helper()
		raw, _ := json.Marshal(p)
		got, err := s.handleMarketHistory(t.Context(), &rpc.Request{Params: raw})
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	s.rememberMarketHistory(p)
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if got := served(); reads != 1 || got.Cache.Coverage != "observed" || !got.End.Equal(mondayLast) || got.Cache.RefreshDue {
		t.Fatalf("the premarket read must record Monday's session: reads=%d %+v", reads, got.Cache)
	}
	for _, after := range []time.Duration{19 * time.Second, 5*time.Minute + 19*time.Second, 10*time.Minute + 19*time.Second, 15*time.Minute + 19*time.Second, 20*time.Minute + 19*time.Second} {
		clock = open.Add(after)
		before := reads
		s.refreshMarketHistoryInterest(t.Context(), key, request)
		if item := s.marketCaches.marketData.interest[key]; reads != before+1 || item.Failures != 0 || !item.RetryAt.IsZero() {
			t.Fatalf("%s after the open: an answered read must keep the normal cadence: reads=%d failures=%d retry_at=%s", after, reads-before, item.Failures, item.RetryAt)
		}
		got := served()
		c := got.Cache
		if c.RefreshDue || c.RefreshFailed || !c.FetchedAt.Equal(clock) {
			t.Fatalf("%s after the open: the series must be current as of this read: %+v", after, c)
		}
		newest := clock.Add(-lag).Truncate(5 * time.Minute)
		if newest.Before(open) {
			if !c.PreviousWindow || c.Coverage != "previous_window" || !got.End.Equal(mondayLast) {
				t.Fatalf("%s after the open: before its first delayed bar the session must serve Monday as the previous window: end=%s %+v", after, got.End, c)
			}
			continue
		}
		if c.PreviousWindow || c.Coverage != "observed" || !got.Start.Equal(open) || !got.End.Equal(newest) {
			t.Fatalf("%s after the open: the session's delayed bars must be served once they land: %s..%s %+v", after, got.Start, got.End, c)
		}
	}
	if strings.Contains(log.String(), "refresh failed") || strings.Contains(log.String(), "next attempt after") {
		t.Fatalf("answered reads were logged as failures: %q", log.String())
	}
}

func TestMarketHistoryFallbackNamesItsCause(t *testing.T) {
	s, p, key, now, r := historyFixture(t)
	log := &bytes.Buffer{}
	s.logger = NewLogger(log, "warn")
	if _, err := s.readRetainedHistory(t.Context(), key, p, now, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
		return &r, nil
	}); err != nil {
		t.Fatal(err)
	}
	later := now.AddDate(0, 0, 8)
	got, err := s.readRetainedHistory(t.Context(), key, p, later, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
		return nil, errors.New("historical rate limit: context deadline exceeded")
	})
	if err != nil || !got.Cache.RefreshFailed {
		t.Fatalf("recorded history must still be served: %+v %v", got, err)
	}
	if !strings.Contains(log.String(), "IBKR refresh failed: historical rate limit: context deadline exceeded; serving recorded history through "+r.End.UTC().Format("2006-01-02")) {
		t.Fatalf("the fallback must name its cause and coverage: %q", log.String())
	}
}

// At its sixty-four-series limit the worker refused a new series in silence,
// so a chart first asked for past the limit kept its first read and never
// refreshed. The series asked for least recently now makes room, and the log
// names it and its key.
func TestMarketHistoryInterestEvictsTheLeastRecentSeriesAtItsLimit(t *testing.T) {
	log := &bytes.Buffer{}
	s := &Server{logger: NewLogger(log, "warn")}
	series := func(i int) (rpc.MarketHistoryParams, string) {
		t.Helper()
		p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: fmt.Sprintf("SYN%02d", i), SecType: "STK", Exchange: "NYSE", Currency: "USD"}, Range: "1D"}
		key, _, err := marketHistoryIdentity(p)
		if err != nil {
			t.Fatal(err)
		}
		return p, key
	}
	now := time.Now()
	for i := range marketHistoryInterestLimit {
		p, key := series(i)
		s.rememberMarketHistory(p)
		item := s.marketCaches.marketData.interest[key]
		item.Until = now.Add(12*time.Hour + time.Duration(i)*time.Minute)
		if i == 7 {
			item.Until = now.Add(time.Hour) // asked for least recently
		}
		s.marketCaches.marketData.interest[key] = item
	}
	again, _ := series(0)
	s.rememberMarketHistory(again)
	if len(s.marketCaches.marketData.interest) != marketHistoryInterestLimit || log.Len() != 0 {
		t.Fatalf("asking again for a followed series must evict nothing: %d %q", len(s.marketCaches.marketData.interest), log.String())
	}
	_, least := series(7)
	p, key := series(64)
	s.rememberMarketHistory(p)
	if _, kept := s.marketCaches.marketData.interest[least]; kept || len(s.marketCaches.marketData.interest) != marketHistoryInterestLimit {
		t.Fatalf("the series asked for least recently must make room: kept=%t len=%d", kept, len(s.marketCaches.marketData.interest))
	}
	if _, followed := s.marketCaches.marketData.interest[key]; !followed {
		t.Fatal("the new series must be followed")
	}
	for _, want := range []string{"market history interest at its 64-series limit: stopped refreshing SYN07 1D (key " + least + ", last asked ", ") to follow SYN64 1D (key " + key + ")"} {
		if !strings.Contains(log.String(), want) {
			t.Fatalf("the eviction must name the series and key: want %q in %q", want, log.String())
		}
	}
}

// A series can expire or be evicted while the worker reads it. Writing the
// read's outcome back restored it as an entry no request made, with no
// expiry, which the worker then skipped and which held a place under the
// limit. A series dropped during its read now stays dropped.
func TestMarketHistoryRefreshWritesNothingForASeriesDroppedMidRead(t *testing.T) {
	for _, fail := range []bool{false, true} {
		log := &bytes.Buffer{}
		s := &Server{logger: NewLogger(log, "warn")}
		p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1D"}
		s.rememberMarketHistory(p)
		key, _, err := marketHistoryIdentity(p)
		if err != nil {
			t.Fatal(err)
		}
		s.refreshMarketHistoryInterest(t.Context(), key, func(context.Context, rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
			s.marketCaches.marketData.mu.Lock()
			delete(s.marketCaches.marketData.interest, key)
			s.marketCaches.marketData.mu.Unlock()
			if fail {
				return nil, errors.New("historical rate limit: context deadline exceeded")
			}
			return &rpc.MarketHistoryResult{Cache: &rpc.MarketHistoryCache{Selected: "ibkr"}}, nil
		})
		if len(s.marketCaches.marketData.interest) != 0 {
			t.Fatalf("fail=%t: a series dropped during its read came back: %+v", fail, s.marketCaches.marketData.interest)
		}
		if fail && !strings.Contains(log.String(), "market history refresh SPY 1D: historical rate limit: context deadline exceeded; no longer followed") {
			t.Fatalf("a failed read of a dropped series must not promise another attempt: %q", log.String())
		}
	}
}

// A held stock with reviewed terminal evidence is refused by the connector
// itself (ErrSymbolInactive) without a broker request. The worker must treat
// that like the broker's definition verdict: pause the contract quietly,
// keep serving recorded history, and not warn on every retry.
func TestMarketHistoryRefreshPausesQuietlyOnAnInactiveContract(t *testing.T) {
	s, p, key, now, r := historyFixture(t)
	log := &bytes.Buffer{}
	s.logger = NewLogger(log, "info")
	if _, err := s.readRetainedHistory(t.Context(), key, p, now, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
		return &r, nil
	}); err != nil {
		t.Fatal(err)
	}
	clock := now.AddDate(0, 0, 8)
	s.now = func() time.Time { return clock }
	intraday := p
	intraday.Range = "1D"
	s.rememberMarketHistory(p)
	s.rememberMarketHistory(intraday)
	intradayKey, _, err := marketHistoryIdentity(intraday)
	if err != nil {
		t.Fatal(err)
	}
	reads := 0
	var served *rpc.MarketHistoryResult
	request := func(ctx context.Context, got rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
		k, got, err := marketHistoryIdentity(got)
		if err != nil {
			t.Fatal(err)
		}
		res, err := s.readRetainedHistory(ctx, k, got, clock, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
			reads++
			return nil, fmt.Errorf("chart bars: %w", ibkrlib.ErrSymbolInactive)
		})
		if k == key {
			served = res
		}
		return res, err
	}
	pauses := func() int { return strings.Count(log.String(), "paused for the rest of this broker session") }

	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if reads != 1 || pauses() != 1 {
		t.Fatalf("an inactive contract must be paused once: reads=%d %q", reads, log.String())
	}
	if served == nil || served.Cache == nil || !served.Cache.RefreshFailed || served.Cache.Selected != "cache" {
		t.Fatalf("recorded history must still be served: %+v", served)
	}
	if _, ok := s.marketCaches.marketData.definitionMisses[p.Contract]; !ok {
		t.Fatal("the inactive refusal must be remembered by contract")
	}
	// Neither range of the paused contract is read again within the floor.
	s.refreshMarketHistoryInterest(t.Context(), intradayKey, request)
	item := s.marketCaches.marketData.interest[key]
	item.RetryAt = time.Time{}
	s.marketCaches.marketData.interest[key] = item
	s.refreshMarketHistoryInterest(t.Context(), key, request)
	if reads != 1 || pauses() != 1 {
		t.Fatalf("a paused contract was read again: reads=%d pauses=%d", reads, pauses())
	}
	for _, noisy := range []string{"IBKR refresh failed", "next attempt after"} {
		if strings.Contains(log.String(), noisy) {
			t.Fatalf("an inactive refusal must not warn per retry (%q): %q", noisy, log.String())
		}
	}
}

// Daemon shutdown cancels the worker's own context mid-read. That read was
// abandoned, not failed: no WARN promising a next attempt that never comes
// (one at every restart) and no backoff recorded. A read that ends on its
// own deadline, or a coalesced interactive read cancelled by its caller
// while the worker lives on, still fails and warns as before.
func TestMarketHistoryRefreshShutdownIsNoOutcome(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stopping bool
		err      error
		warn     string
	}{
		{"worker stopped mid-read", true, context.Canceled, ""},
		{"read hit its deadline", false, context.DeadlineExceeded, "market history refresh SPY 1D: context deadline exceeded; next attempt after "},
		{"coalesced reader left", false, context.Canceled, "market history refresh SPY 1D: context canceled; next attempt after "},
	} {
		t.Run(tc.name, func(t *testing.T) {
			log := &bytes.Buffer{}
			s := &Server{logger: NewLogger(log, "info")}
			p := rpc.MarketHistoryParams{Contract: rpc.ContractParams{Symbol: "SPY", SecType: "STK", Exchange: "SMART", Currency: "USD"}, Range: "1D"}
			s.rememberMarketHistory(p)
			key, _, err := marketHistoryIdentity(p)
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			s.refreshMarketHistoryInterest(ctx, key, func(context.Context, rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
				if tc.stopping {
					stop()
				}
				return nil, tc.err
			})
			item := s.marketCaches.marketData.interest[key]
			if tc.warn == "" {
				if log.Len() != 0 {
					t.Fatalf("shutdown must not log a refresh outcome: %q", log.String())
				}
				if item.Failures != 0 || !item.RetryAt.IsZero() {
					t.Fatalf("shutdown recorded a failure: failures=%d retryAt=%s", item.Failures, item.RetryAt)
				}
				return
			}
			if !strings.Contains(log.String(), "level=WARN") || !strings.Contains(log.String(), tc.warn) {
				t.Fatalf("want WARN containing %q, got %q", tc.warn, log.String())
			}
			if item.Failures != 1 || item.RetryAt.IsZero() {
				t.Fatalf("failure not recorded: failures=%d retryAt=%s", item.Failures, item.RetryAt)
			}
		})
	}
}
