// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestCashSweepRefuterTraceConcurrentPollsAndRestartProvenanceDeduplicate(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	core, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	e := &proposalEngine{store: proposallog.NewProposals(core, time.Now)}
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 100000)
	scope := stateio.BrokerScope{Account: "UTEST", Mode: "paper"}
	now := time.Now().UTC()
	template := rpc.TradeProposalCashSweepStatus{Mode: rpc.CashSweepModeShadow, PlanningSessionEpoch: 7, PlanningDaemonStartedAt: now.Add(-time.Hour), Currencies: []rpc.TradeProposalCashSweepCurrency{{Currency: "EUR", State: "hold", Cash: new(1000.)}}}
	var wg sync.WaitGroup
	failures := make(chan error, 8)
	for range 8 {
		wg.Go(func() {
			st := template
			// Separate proposal-store locks force the SQLite CAS contract to elect a writer.
			concurrent := &proposalEngine{store: proposallog.NewProposals(core, time.Now)}
			failures <- concurrent.persistCashSweepTrace(context.Background(), policy, rpc.TradeProposalSourceFingerprints{}, scope, now, &st)
		})
	}
	wg.Wait()
	close(failures)
	for err := range failures {
		if err != nil {
			t.Fatal(err)
		}
	}
	events, err := core.LoadEvents(t.Context(), corestore.EventQuery{Type: cashSweepTraceEventType})
	if err != nil || len(events) != 1 {
		t.Fatalf("same concurrent decision appended %d events: %v", len(events), err)
	}
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
	core, err = corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer core.Close()
	e.store = proposallog.NewProposals(core, time.Now)
	restarted := template
	restarted.PlanningSessionEpoch = 99
	restarted.PlanningDaemonStartedAt = now
	if err := e.persistCashSweepTrace(t.Context(), policy, rpc.TradeProposalSourceFingerprints{}, scope, now.Add(time.Second), &restarted); err != nil {
		t.Fatal(err)
	}
	if len(restarted.DecisionTrace) != 1 || restarted.DecisionTrace[0].PlanningSessionEpoch != 7 || !restarted.DecisionTrace[0].PlanningDaemonStartedAt.Equal(template.PlanningDaemonStartedAt) {
		t.Fatalf("provenance-only restart rewrote or duplicated original decision: %+v", restarted.DecisionTrace)
	}
}
