// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The scorecard looks a fill up while the capture loop retains another, the
// order callback queues a third and the poll records its answer. The race
// detector is what fails here when one of them leaves the lock out.
func TestFillQuoteReadersAndWritersShareOneLock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	core, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(dir, "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	rt, err := bindFillQuoteRuntime[*int](t.Context(), core)
	if err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 9, 5, 12, 0, 5, 0, time.UTC)
	scope := stateio.BrokerScope{Account: "DU1234567", Mode: rpc.AccountModePaper}
	session := new(int)
	done := make(chan struct{})
	var readers, writers sync.WaitGroup
	loop := func(work func()) {
		readers.Go(func() {
			for {
				select {
				case <-done:
					return
				default:
					work()
				}
			}
		})
	}
	loop(func() { rt.byExecID("synthetic-1") })
	loop(func() { rt.near(900001, at, time.Minute, nil) })
	loop(func() { rt.list(scope.Account, scope.Mode) })
	loop(func() { rt.fillsBetween(scope, at.Add(-time.Minute), at.Add(time.Second), session) })
	loop(func() { rt.backfillDue(scope, 15, 1); rt.pollFor(rpc.TradingStatus{}) })
	loop(func() {
		rt.enqueue(fillQuoteFill{account: scope.Account, record: rpc.FillQuoteRecord{ExecID: fmt.Sprintf("queued-%d", time.Now().UnixNano())}})
	})
	loop(func() { rt.pop() })
	for i := range 4 {
		record := rpc.FillQuoteRecord{ExecID: fmt.Sprintf("synthetic-%d", i), Source: rpc.FillQuoteSourceCanary, Contract: rpc.ContractParams{ConID: 900001}, ExecTime: at.Add(time.Duration(i) * time.Second), ObservedAt: at}
		writers.Go(func() {
			if err := rt.append(scope.Account, record); err != nil {
				t.Errorf("retain %s: %v", record.ExecID, err)
			}
			rt.recordPoll(fillQuotePoll[*int]{scope: scope, at: at.Add(time.Minute), complete: true, allClients: true, authority: session, coverageFrom: at.Add(-time.Hour)})
			rt.markBackfilled(scope, 15, uint64(i))
			rt.retryCaptured()
		})
	}
	writers.Wait()
	close(done)
	readers.Wait()
	for i := range 4 {
		if _, ok := rt.byExecID(fmt.Sprintf("synthetic-%d", i)); !ok {
			t.Errorf("fill %d was not retained", i)
		}
	}
	if nearest, ok := rt.near(900001, at.Add(2*time.Second), time.Second, nil); !ok || nearest.ExecID != "synthetic-2" {
		t.Errorf("nearest fill = %+v, %v", nearest, ok)
	}
}
