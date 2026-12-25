// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestMarketEventBorrowFeeFailurePersistsAcrossRestartAndSuccessSupersedes(t *testing.T) {
	authority := openMarketTestCoreStore(t)
	failedAt := time.Date(2026, 6, 8, 16, 0, 0, 0, time.UTC)
	var fetch func() (marketEventBorrowFeeEntry, error)
	sources := marketEventSources{BorrowFees: func(context.Context, string) (marketEventBorrowFeeEntry, error) { return fetch() }}
	cache := newMarketEventCache(marketEventOptions{Now: func() time.Time { return failedAt }, Sources: sources})
	if err := cache.UseCoreStore(authority); err != nil {
		t.Fatalf("UseCoreStore: %v", err)
	}

	var fetchCalls int
	fetch = func() (marketEventBorrowFeeEntry, error) {
		fetchCalls++
		return marketEventBorrowFeeEntry{}, newBorrowFeeFetchError(rpc.SourceFailureTimeout, rpc.SourceFailureStageFTPControlConnect, true)
	}

	_, health, err := cache.loadBorrowFees(context.Background())
	if err == nil || fetchCalls != 1 || health.LastFailure == nil {
		t.Fatalf("first failure calls=%d health=%+v err=%v", fetchCalls, health, err)
	}
	if health.LastFailure.Code != rpc.SourceFailureTimeout || health.LastFailure.Stage != rpc.SourceFailureStageFTPControlConnect || !health.LastFailure.Retryable {
		t.Fatalf("typed failure=%+v", health.LastFailure)
	}
	if strings.Contains(strings.Join(health.Notes, " "), "dial tcp") {
		t.Fatalf("raw transport text crossed health boundary: %+v", health.Notes)
	}

	if _, ok, err := authority.LatestObservation(context.Background(), marketEventBorrowFeesScope, marketEventBorrowFeesSource, marketEventBorrowFeesObservationKind); err != nil || ok {
		t.Fatalf("failure observation retained ok=%v err=%v", ok, err)
	}

	within := failedAt.Add(time.Minute)
	restarted := newMarketEventCache(marketEventOptions{Now: func() time.Time { return within }, Sources: sources})
	if err := restarted.UseCoreStore(authority); err != nil {
		t.Fatalf("restart UseCoreStore: %v", err)
	}
	_, health, err = restarted.loadBorrowFees(context.Background())
	if err == nil || fetchCalls != 1 || health.RefreshState != rpc.SourceRefreshFetchFailedBackoff || health.LastFailure == nil {
		t.Fatalf("restart backoff calls=%d health=%+v err=%v", fetchCalls, health, err)
	}

	recoveredAt := failedAt.Add(marketEventsBorrowFeeRetryAfter + time.Minute)
	restarted.now = func() time.Time { return recoveredAt }
	fetch = func() (marketEventBorrowFeeEntry, error) {
		fetchCalls++
		return marketEventBorrowFeeEntry{
			AsOf: recoveredAt, SourceURL: "ftp://ftp3.interactivebrokers.com/usa.txt",
			Symbols: map[string]marketEventBorrowFeeRecord{"CRWV": {Symbol: "CRWV", FeeRate: 65, Available: 1500}},
		}, nil
	}
	entry, health, err := restarted.loadBorrowFees(context.Background())
	if err != nil || fetchCalls != 2 || len(entry.Symbols) != 1 || health.LastFailure != nil || health.Status != rpc.SourceStatusOK {
		t.Fatalf("recovery calls=%d entry=%+v health=%+v err=%v", fetchCalls, entry, health, err)
	}

	observations, err := authority.ListObservations(context.Background(), corestore.ObservationQuery{
		ScopeKey: marketEventBorrowFeesScope, Source: marketEventBorrowFeesSource, Kind: marketEventBorrowFeesObservationKind,
	})
	if err != nil || len(observations) != 0 {
		t.Fatalf("fetch outcome observations=%d err=%v", len(observations), err)
	}
	doc, ok, err := authority.GetStateDocument(context.Background(), marketEventBorrowFeesScope, marketEventBorrowFeesStateKind)
	if err != nil || !ok {
		t.Fatalf("borrow-fee state ok=%v err=%v", ok, err)
	}
	var state marketEventBorrowFeesState
	if err := stateio.DecodeStrictJSON(doc.JSON, &state); err != nil {
		t.Fatalf("decode recovered state: %v", err)
	}
	if state.Version != marketEventBorrowFeesStateVersion || state.LastAttempt == nil || state.LastAttempt.Outcome != marketEventBorrowFeeOutcomeSuccess || state.LastAttempt.Failure != nil {
		t.Fatalf("success did not supersede failure: %+v", state)
	}

	afterRestart := newMarketEventCache(marketEventOptions{Now: func() time.Time { return recoveredAt.Add(time.Minute) }, Sources: sources})
	if err := afterRestart.UseCoreStore(authority); err != nil {
		t.Fatalf("post-recovery restart UseCoreStore: %v", err)
	}
	_, health, err = afterRestart.loadBorrowFees(context.Background())
	if err != nil || fetchCalls != 2 || health.LastFailure != nil || health.Status != rpc.SourceStatusOK {
		t.Fatalf("post-recovery restart calls=%d health=%+v err=%v", fetchCalls, health, err)
	}
}

// IBKR's file carries its own time and can lag. A file already old when it
// arrives is not asked for again by every reader: the next download waits as
// after a failure, across a restart too, and the fees stay as old as they are.
// A file that arrived fresh is asked for again as soon as it ages.
func TestBorrowFeeFileOldOnArrivalIsNotDownloadedByEveryReader(t *testing.T) {
	open := time.Date(2026, 6, 8, 16, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name  string
		lag   time.Duration // how old the file is when it arrives
		again time.Duration // when the next download is due after it
	}{
		{"old on arrival", marketEventsBorrowFeeFreshFor + 5*time.Minute, marketEventsBorrowFeeRetryAfter},
		{"stamped in the future", -time.Hour, marketEventsBorrowFeeRetryAfter},
		{"fresh on arrival", 10 * time.Minute, marketEventsBorrowFeeFreshFor - 10*time.Minute + time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			authority := openMarketTestCoreStore(t)
			now, downloads := open, 0
			sources := marketEventSources{BorrowFees: func(context.Context, string) (marketEventBorrowFeeEntry, error) {
				downloads++
				return marketEventBorrowFeeEntry{AsOf: now.Add(-tc.lag), SourceURL: "ftp://ftp3.interactivebrokers.com/usa.txt",
					Symbols: map[string]marketEventBorrowFeeRecord{"SYNA": {Symbol: "SYNA", FeeRate: 65, Available: 1500}}}, nil
			}}
			cache := newMarketEventCache(marketEventOptions{Now: func() time.Time { return now }, Sources: sources})
			if err := cache.UseCoreStore(authority); err != nil {
				t.Fatal(err)
			}
			_, first, err := cache.loadBorrowFees(t.Context())
			if err != nil || downloads != 1 {
				t.Fatalf("first read: %d downloads, %v", downloads, err)
			}
			for elapsed := 20 * time.Second; elapsed < tc.again; elapsed += 20 * time.Second {
				now = open.Add(elapsed)
				if elapsed == 2*time.Minute {
					cache = newMarketEventCache(marketEventOptions{Now: func() time.Time { return now }, Sources: sources})
					if err := cache.UseCoreStore(authority); err != nil {
						t.Fatal(err)
					}
				}
				entry, health, err := cache.loadBorrowFees(t.Context())
				if err != nil || downloads != 1 || len(entry.Symbols) != 1 {
					t.Fatalf("%s later: %d downloads, %d symbols, %v; want the first file still served", elapsed, downloads, len(entry.Symbols), err)
				}
				if health.Status != first.Status || borrowFeeFTPPolicyUsable(health) != borrowFeeFTPPolicyUsable(first) {
					t.Fatalf("%s later: %+v, want it judged as on arrival (%+v)", elapsed, health, first)
				}
			}
			now = open.Add(tc.again)
			if _, _, err := cache.loadBorrowFees(t.Context()); err != nil || downloads != 2 {
				t.Fatalf("after %s: %d downloads, %v; want the second", tc.again, downloads, err)
			}
		})
	}
}

// The borrow sources are off for this broker, not unknown.
func TestBorrowSourcesReadAsIBKROnlyUnderOpenD(t *testing.T) {
	c := newMarketEventCache(marketEventOptions{NoIBKRHosts: true})
	_, fee, err := c.loadBorrowFees(context.Background())
	if err != nil || fee.Status != rpc.SourceStatusNotApplicable {
		t.Errorf("borrow fee: %+v %v", fee, err)
	}
	inventory := c.borrowInventory(context.Background(), nil, nil, nil, nil, time.Now(), nil)
	if inventory.Status != rpc.SourceStatusNotApplicable {
		t.Errorf("borrow inventory: %+v", inventory)
	}
}
