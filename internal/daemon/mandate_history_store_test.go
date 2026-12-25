// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/broker"
	"github.com/osauer/canary/v5/internal/marketcal"
	"github.com/osauer/canary/v5/internal/rpc"
)

// steadySession is a broker session that never changes.
type steadySession struct{}

func (steadySession) Capture() (broker.SessionBinding, bool) { return broker.SessionBinding{}, true }
func (steadySession) Current(broker.SessionBinding) bool     { return true }

// The session budget is read, checked and written under one lock, so however
// many callers ask at once, one attempt is due. The race detector reads every
// other entry beside it.
func TestMandateHistoryStoreGrantsOneAttemptAtOnce(t *testing.T) {
	now := time.Date(2026, 10, 16, 22, 0, 0, 0, time.UTC)
	core := openMarketTestCoreStore(t)
	access := closeAccess{core: core, warnf: func(string, ...any) {}, infof: func(string, ...any) {}}
	need := bindMandateHistoryNeed(mandateHistoryNeed{Key: "u:SYNX", Contract: rpc.ContractParams{Symbol: "SYNX", SecType: "STK", Currency: "USD"}, Market: marketcal.MarketUSEquity})
	other := bindMandateHistoryNeed(mandateHistoryNeed{Key: "u:SYNY", Contract: rpc.ContractParams{ConID: 7, Symbol: "SYNY", SecType: "STK", Currency: "USD"}})
	last, _, _ := mandateLastSessionsIn(now, marketcal.MarketUSEquity)
	var st mandateHistoryStore
	var due atomic.Int32
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if completed, ok := st.begin(context.Background(), access, steadySession{}, need, now); ok {
				if completed != last {
					t.Errorf("the attempt is for %s, want %s", completed, last)
				}
				due.Add(1)
			}
		})
		wg.Go(func() {
			st.request(now, other)
			_ = st.requests(now)
			_ = st.save(context.Background(), access, &mandateHistorySeries{Version: mandateHistoryDocVer, Key: other.Key, Contract: other.Contract, Dates: []string{last}, Closes: []float64{100}, FetchedAt: now})
			_ = st.forNeed(context.Background(), access, other)
			_ = st.agreed(other)
			st.fail(context.Background(), access, other, now, errors.New("synthetic unavailable"))
			_, _ = st.failure(access, other.Key)
			st.served(context.Background(), access, other)
		})
	}
	wg.Wait()
	if due.Load() != 1 {
		t.Fatalf("%d attempts due at once, want 1", due.Load())
	}
	st.finish(context.Background(), access, need, last)
	if _, ok := st.begin(context.Background(), access, steadySession{}, need, now.Add(mandateHistoryRetryAfter-time.Second)); ok {
		t.Fatal("a failed attempt was retried before its time")
	}
	if _, ok := st.begin(context.Background(), access, steadySession{}, need, now.Add(mandateHistoryRetryAfter)); !ok {
		t.Fatal("a failed attempt was not retried")
	}
}
