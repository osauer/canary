// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package fillquotes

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
	rt, err := Open[*int](t.Context(), core)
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
	loop(func() { rt.ByExecID("synthetic-1") })
	loop(func() { rt.Near(900001, at, time.Minute, nil) })
	loop(func() { rt.List(scope.Account, scope.Mode) })
	loop(func() { rt.FillsBetween(scope, at.Add(-time.Minute), at.Add(time.Second), session) })
	loop(func() { rt.BackfillDue(scope, 15, 1); rt.PollFor(rpc.TradingStatus{}) })
	loop(func() {
		rt.Enqueue(Fill{Account: scope.Account, Record: rpc.FillQuoteRecord{ExecID: fmt.Sprintf("queued-%d", time.Now().UnixNano())}})
	})
	loop(func() { rt.Pop() })
	for i := range 4 {
		record := rpc.FillQuoteRecord{ExecID: fmt.Sprintf("synthetic-%d", i), Source: rpc.FillQuoteSourceCanary, Contract: rpc.ContractParams{ConID: 900001}, ExecTime: at.Add(time.Duration(i) * time.Second), ObservedAt: at}
		writers.Go(func() {
			if err := rt.Append(scope.Account, record); err != nil {
				t.Errorf("retain %s: %v", record.ExecID, err)
			}
			rt.RecordPoll(Poll[*int]{Scope: scope, At: at.Add(time.Minute), Complete: true, AllClients: true, Authority: session, CoverageFrom: at.Add(-time.Hour)})
			rt.MarkBackfilled(scope, 15, uint64(i))
			rt.RetryCaptured()
		})
	}
	writers.Wait()
	close(done)
	readers.Wait()
	for i := range 4 {
		if _, ok := rt.ByExecID(fmt.Sprintf("synthetic-%d", i)); !ok {
			t.Errorf("fill %d was not retained", i)
		}
	}
	if nearest, ok := rt.Near(900001, at.Add(2*time.Second), time.Second, nil); !ok || nearest.ExecID != "synthetic-2" {
		t.Errorf("nearest fill = %+v, %v", nearest, ok)
	}
}

func TestCostsPollEvidenceCannotCrossAccountOrClient(t *testing.T) {
	rt := &Store[*session]{}
	a := stateio.BrokerScope{Account: "DU1234567", Mode: "paper"}
	b := stateio.BrokerScope{Account: "DU7654321", Mode: "paper"}
	rt.RecordPoll(Poll[*session]{Scope: a, ClientID: 15, OtherClientsSeen: true})
	rt.RecordPoll(Poll[*session]{Scope: a, ClientID: 15, Complete: true})
	if !rt.PollStatus().OtherClientsSeen {
		t.Fatal("forgot same-account evidence")
	}
	rt.RecordPoll(Poll[*session]{Scope: b, ClientID: 15, Complete: true})
	if rt.PollStatus().OtherClientsSeen {
		t.Fatal("inherited another account's visibility")
	}
	rt.RecordPoll(Poll[*session]{Scope: b, ClientID: 15, OtherClientsSeen: true})
	rt.RecordPoll(Poll[*session]{Scope: b, ClientID: 16, Complete: true})
	if rt.PollStatus().OtherClientsSeen {
		t.Fatal("inherited another API client's visibility")
	}
}

// The flow check counts executions only when the read is whole through the
// reading: a complete, error-free poll of the same account started after
// it, with nothing it found still waiting for its capture.
func TestFillsBetweenIsWholeOnlyAfterACompletePollAndCapture(t *testing.T) {
	scope := stateio.BrokerScope{Account: "U1234567", Mode: rpc.AccountModeLive}
	at := time.Date(2026, 11, 2, 15, 44, 50, 0, time.UTC)
	rt := &Store[*session]{records: map[string]storedFill{
		"in":    {Account: "U1234567", Record: rpc.FillQuoteRecord{ExecID: "in", ExecTime: at.Add(-7 * time.Minute)}},
		"early": {Account: "U1234567", Record: rpc.FillQuoteRecord{ExecID: "early", ExecTime: at.Add(-2 * time.Hour)}},
		"other": {Account: "U7654321", Record: rpc.FillQuoteRecord{ExecID: "other", ExecTime: at.Add(-7 * time.Minute)}},
	}, claimed: map[string]bool{}}
	from := at.Add(-80 * time.Minute)
	authority := &session{}
	poll := Poll[*session]{Scope: scope, At: at.Add(-time.Second), Complete: true, CoverageFrom: from.Add(-time.Minute), AllClients: true, Authority: authority}
	rt.RecordPoll(poll)
	if _, ok := rt.FillsBetween(scope, from, at, authority); ok {
		t.Fatal("a poll before the reading read as whole")
	}
	poll.At, poll.Complete = at.Add(time.Minute), false
	rt.RecordPoll(poll)
	if _, ok := rt.FillsBetween(scope, from, at, authority); ok {
		t.Fatal("an incomplete poll read as whole")
	}
	poll.Complete, poll.Err = true, "timeout"
	rt.RecordPoll(poll)
	if _, ok := rt.FillsBetween(scope, from, at, authority); ok {
		t.Fatal("a poll with a broker error read as whole")
	}
	poll.Err = ""
	rt.RecordPoll(poll)
	rt.queue = []Fill{{Account: "U1234567"}}
	if _, ok := rt.FillsBetween(scope, from, at, authority); ok {
		t.Fatal("an execution waiting for its capture read as whole")
	}
	rt.queue = nil
	rt.pending = map[string]storedFill{"waiting": {Account: scope.Account}}
	if _, ok := rt.FillsBetween(scope, from, at, authority); ok {
		t.Fatal("an execution awaiting durable storage read as whole")
	}
	rt.pending = nil
	got, ok := rt.FillsBetween(scope, from, at, authority)
	if !ok || len(got) != 1 || got[0].ExecID != "in" {
		t.Fatalf("fills = %+v, %v; want only the account's execution in the window", got, ok)
	}
	if _, ok := rt.FillsBetween(stateio.BrokerScope{Account: "U7654321", Mode: rpc.AccountModeLive}, from, at, authority); ok {
		t.Fatal("another account's poll read as whole")
	}
	if _, ok := rt.FillsBetween(scope, from, at, &session{}); ok {
		t.Fatal("a replacement broker authority inherited the old poll's proof")
	}
}
