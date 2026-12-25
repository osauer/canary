// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

func TestHistoryReconciliationFailureAllowsTailAndLaterFullRecovery(t *testing.T) {
	h, p, key, first, original := historyFixture(t)
	seed := func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
		return &original, nil
	}
	if _, err := h.readRetainedHistory(t.Context(), key, p, first, seed); err != nil {
		t.Fatal(err)
	}
	clock := first.AddDate(0, 0, 10)
	h.Clock = func() time.Time { return clock }
	h.Cache.interest = map[string]marketHistoryInterest{key: {Params: p, Until: clock.Add(24 * time.Hour)}}
	fullCalls, tailCalls := 0, 0
	fullWorks := false
	fetch := func(_ context.Context, _ rpc.MarketHistoryParams, tail int, at time.Time) (*rpc.MarketHistoryResult, error) {
		if tail <= 0 {
			fullCalls++
			if !fullWorks {
				return nil, errors.New("synthetic full-range timeout")
			}
		} else {
			tailCalls++
		}
		r := original
		r.AsOf = at
		r.Points = slices.Clone(original.Points)
		if tail > 0 {
			r.RequestedStart = at.AddDate(0, 0, -tail)
			r.Points = slices.DeleteFunc(r.Points, func(p rpc.MarketHistoryPoint) bool { return p.At.Before(r.RequestedStart) })
		}
		r.Points = append(r.Points, rpc.MarketHistoryPoint{At: time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, time.UTC), Value: 102})
		r.Start, r.End = r.Points[0].At, r.Points[len(r.Points)-1].At
		return &r, nil
	}
	request := func(ctx context.Context, p rpc.MarketHistoryParams) (*rpc.MarketHistoryResult, error) {
		return h.readRetainedHistory(ctx, key, p, clock, fetch)
	}
	h.refreshMarketHistoryInterest(t.Context(), key, request)
	clock = clock.Add(2 * time.Minute)
	h.refreshMarketHistoryInterest(t.Context(), key, request)
	saved, _, err := h.loadMarketHistory(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	if fullCalls != 1 || tailCalls != 1 || !saved.Result.End.After(original.End) || !saved.FullReadAt.Equal(first) {
		t.Fatalf("tail must advance without clearing full-read debt: full=%d tail=%d end=%s full_at=%s", fullCalls, tailCalls, saved.Result.End, saved.FullReadAt)
	}
	if item := h.Cache.interest[key]; item.Failures != 0 {
		t.Fatalf("successful tail remained backed off: %+v", item)
	}
	got, err := request(t.Context(), p)
	if err != nil || !got.Cache.ReconciliationDue || got.Cache.Detail == "" || got.Cache.RefreshFailed || fullCalls != 1 || tailCalls != 1 {
		t.Fatalf("current tail must disclose pending reconciliation without refetch: %+v %v", got, err)
	}
	fullWorks = true
	clock = clock.Add(14 * time.Minute)
	h.refreshMarketHistoryInterest(t.Context(), key, request)
	saved, _, err = h.loadMarketHistory(t.Context(), key)
	if err != nil || fullCalls != 2 || !saved.FullReadAt.Equal(clock) {
		t.Fatalf("full retry did not recover: full=%d saved=%+v err=%v", fullCalls, saved, err)
	}
	if got, err := request(t.Context(), p); err != nil || got.Cache.ReconciliationDue {
		t.Fatalf("reconciled range remains pending: %+v %v", got, err)
	}
}

func TestHistoryReconciliationBackoffNeverSplicesChangedOverlap(t *testing.T) {
	h, p, key, first, original := historyFixture(t)
	overlap := rpc.MarketHistoryPoint{At: original.End.AddDate(0, 0, -3), Value: 100}
	original.Points = slices.Insert(original.Points, 1, overlap)
	if _, err := h.readRetainedHistory(t.Context(), key, p, first, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
		return &original, nil
	}); err != nil {
		t.Fatal(err)
	}
	clock := first.AddDate(0, 0, 10)
	full, tails := 0, 0
	fetch := func(_ context.Context, _ rpc.MarketHistoryParams, tail int, at time.Time) (*rpc.MarketHistoryResult, error) {
		if tail <= 0 {
			full++
			return nil, errors.New("synthetic full-range timeout")
		}
		tails++
		r := original
		r.AsOf, r.RequestedStart = at, overlap.At
		r.Points = []rpc.MarketHistoryPoint{{At: overlap.At, Value: 50}, {At: original.End, Value: 51}, {At: at.Add(-time.Hour), Value: 52}}
		r.Start, r.End = r.Points[0].At, r.Points[2].At
		return &r, nil
	}
	if _, err := h.readRetainedHistory(t.Context(), key, p, clock, fetch); err != nil {
		t.Fatal(err)
	}
	got, err := h.readRetainedHistory(t.Context(), key, p, clock.Add(2*time.Minute), fetch)
	if err != nil || !got.Cache.RefreshFailed || !got.End.Equal(original.End) || full != 1 || tails != 1 {
		t.Fatalf("changed overlap bypassed full-read gate: result=%+v full=%d tails=%d err=%v", got, full, tails, err)
	}
	saved, _, err := h.loadMarketHistory(t.Context(), key)
	if err != nil || !slices.EqualFunc(saved.Result.Points, original.Points, func(a, b rpc.MarketHistoryPoint) bool { return a.At.Equal(b.At) && a.Value == b.Value }) {
		t.Fatal("correction failure changed last-good history", err)
	}
}

func TestHistoryReconciliationReservationBoundsConcurrentReaders(t *testing.T) {
	h := testCharts(nil, "")
	var admitted atomic.Int32
	var wg sync.WaitGroup
	now := time.Now()
	for range 32 {
		wg.Go(func() {
			if h.reserveHistoryReconciliation("one-series", now) {
				admitted.Add(1)
			}
		})
	}
	wg.Wait()
	if admitted.Load() != 1 {
		t.Fatalf("concurrent full reads admitted: %d", admitted.Load())
	}
	if !h.reserveHistoryReconciliation("one-series", now.Add(15*time.Minute)) {
		t.Fatal("reservation never permits recovery")
	}
}

// A full reconciliation read cut by the reader's own context is abandoned,
// not failed: daemon shutdown (or a caller who left) cancelled it. Only the
// tail read checked the context, so the reconciliation read logged "IBKR
// refresh failed: context canceled" at WARN on the way out. A reconciliation
// that fails on its own still warns.
func TestHistoryReconciliationCancelledByReaderDoesNotWarn(t *testing.T) {
	for _, tc := range []struct {
		name     string
		cancel   bool
		wantWarn int
	}{{"reader cancelled", true, 0}, {"broker failed", false, 1}} {
		t.Run(tc.name, func(t *testing.T) {
			h, p, key, now, r := historyFixture(t)
			var buf bytes.Buffer
			logCharts(h, &buf, "info")
			r.Points = append(r.Points[:1], rpc.MarketHistoryPoint{At: now.AddDate(0, 0, -5).Truncate(24 * time.Hour), Value: 105}, r.Points[1])
			if _, err := h.readRetainedHistory(t.Context(), key, p, now, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
				return &r, nil
			}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			later := now.AddDate(0, 0, 3)
			calls := 0
			_, err := h.readRetainedHistory(ctx, key, p, later, func(ctx context.Context, _ rpc.MarketHistoryParams, days int, _ time.Time) (*rpc.MarketHistoryResult, error) {
				calls++
				if days > 0 { // the tail: an older bar changed, so a full read follows
					changed := r
					changed.Points = slices.Clone(r.Points)
					changed.AsOf = later
					changed.Points[1].Value = 52.5
					return &changed, nil
				}
				if tc.cancel {
					cancel()
					return nil, fmt.Errorf("historical data for SYNTH: %w", ctx.Err())
				}
				return nil, errors.New("synthetic full-range failure")
			})
			if calls != 2 {
				t.Fatalf("reconciliation read not reached: calls=%d err=%v", calls, err)
			}
			if n := strings.Count(buf.String(), "level=WARN"); n != tc.wantWarn {
				t.Fatalf("WARN lines = %d, want %d:\n%s", n, tc.wantWarn, buf.String())
			}
			if tc.cancel && !errors.Is(err, context.Canceled) {
				t.Fatalf("abandoned read returned %v, want context.Canceled", err)
			}
		})
	}
}

// Reads of one series that finish together each add what they read: the
// record is read again, merged and written under one lock.
func TestMarketHistoryReadsFinishingTogetherLoseNoSession(t *testing.T) {
	h, p, key, now, r := historyFixture(t)
	if _, err := h.readRetainedHistory(t.Context(), key, p, now, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
		return &r, nil
	}); err != nil {
		t.Fatal(err)
	}
	const readers = 24
	later := now.AddDate(0, 0, 3)
	var ready, wg sync.WaitGroup
	ready.Add(readers)
	for i := range readers {
		wg.Go(func() {
			_, err := h.readRetainedHistory(t.Context(), key, p, later, func(context.Context, rpc.MarketHistoryParams, int, time.Time) (*rpc.MarketHistoryResult, error) {
				fresh := r
				fresh.AsOf = later
				fresh.Points = []rpc.MarketHistoryPoint{{At: r.Start.Add(time.Duration(i+1) * time.Minute), Value: 200}, r.Points[1]}
				fresh.RequestedStart, fresh.Start = r.End.AddDate(0, 0, -1), fresh.Points[0].At
				ready.Done()
				ready.Wait() // every read holds its answer before any is kept
				return &fresh, nil
			})
			if err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	saved, _, err := h.loadMarketHistory(t.Context(), key)
	if err != nil || len(saved.Result.Points) != len(r.Points)+readers {
		t.Fatalf("%d sessions kept of %d: %v", len(saved.Result.Points), len(r.Points)+readers, err)
	}
}

// Readers, the refresh worker and the lending worker use one cache at once.
func TestMarketHistoryCacheServesItsReadersTogether(t *testing.T) {
	h := testCharts(nil, "")
	contract := func(i int) rpc.ContractParams {
		return rpc.ContractParams{Symbol: fmt.Sprintf("SYN%d", i%5), SecType: "STK", Exchange: "NYSE", Currency: "USD"}
	}
	var wg sync.WaitGroup
	for i := range 40 {
		p := rpc.MarketHistoryParams{Contract: contract(i), Range: "1M"}
		wg.Go(func() { h.rememberMarketHistory(p) })
		wg.Go(func() { h.marketHistoryWaiting(time.Now()) })
		wg.Go(func() { h.refreshMarketHistoryDue(t.Context()) })
		wg.Go(func() { _, _ = h.marketHistoryRequest(t.Context(), p) })
		wg.Go(func() {
			h.rememberMarketHistoryDefinitionMiss(p.Contract, time.Now(), ibkrlib.ErrContractNoDefinition)
			h.clearMarketHistoryDefinitionMiss(p.Contract)
		})
		wg.Go(func() { h.reserveHistoryReconciliation(p.Contract.Symbol, time.Now()) })
	}
	wg.Wait()
	if len(h.Cache.interest) != 5 {
		t.Fatalf("%d of 5 series followed", len(h.Cache.interest))
	}
}
