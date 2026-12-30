// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/proposalrow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A refresh that moves only clocks and re-measured figures is served but not
// saved again within the idle interval; a restart then shows the proposals as they
// were last saved. A changed row is saved at once.
func TestProposalRefreshWithUnchangedRowsIsNotSavedAgain(t *testing.T) {
	s := phase1MandateEpisodeServer(t)
	s.testSeams.mandateBreachForTest = nil
	e := &proposalEngine{server: s, store: proposallog.NewProposals(s.coreStore, time.Now), scope: func() stateio.BrokerScope { return testLiveObserveScope }}
	s.engines.tradeProposals = e
	snapshot := func(at time.Time, row string, loss float64) rpc.TradeProposalSnapshot {
		return rpc.TradeProposalSnapshot{
			Kind: rpc.TradeProposalSnapshotKind, SchemaVersion: rpc.TradeProposalSnapshotSchemaVersion,
			AsOf: at, Revision: "list-" + row, AccountID: testLiveObserveScope.Account, AccountMode: testLiveObserveScope.Mode,
			MarketEvents:     &rpc.MarketEventsResult{AsOf: at, SourceHealth: []rpc.SourceHealth{{Source: "halts", Status: "current", AsOf: at, AgeSeconds: int64(at.Second())}}},
			MandateReduction: &rpc.TradeProposalMandateStatus{State: rpc.MandateReductionWithin, VerdictAt: at, LossBase: loss},
			Proposals:        []rpc.TradeProposal{{Key: "k1", Revision: row, State: "open", Symbol: "SYNA", SecType: "STK", Action: "SELL", Quantity: 1, Bucket: "protection"}},
		}
	}
	revision := func() int64 {
		t.Helper()
		doc, ok, err := s.coreStore.GetStateDocument(t.Context(), stateio.DaemonStateScope, "trade_proposals_current")
		if err != nil || !ok {
			t.Fatalf("stored proposals: ok=%v err=%v", ok, err)
		}
		return doc.Revision
	}
	at := cashPolicyTestNow
	if err := e.installSnapshot(snapshot(at, "row-1", 1200), false); err != nil {
		t.Fatal(err)
	}
	saved := revision()
	for i := 1; i <= 5; i++ {
		if err := e.installSnapshot(snapshot(at.Add(time.Duration(i)*30*time.Second), "row-1", 1200-float64(i)), false); err != nil {
			t.Fatal(err)
		}
	}
	if got := revision(); got != saved {
		t.Fatalf("five refreshes with the same rows took the stored proposals from revision %d to %d", saved, got)
	}
	// The served snapshot is the newest all the same.
	e.mu.Lock()
	served := e.snapshot
	e.mu.Unlock()
	if !served.AsOf.Equal(at.Add(150 * time.Second)) {
		t.Fatalf("served snapshot is as of %s, want the last refresh", served.AsOf)
	}
	// A restart on this store shows the rows last saved.
	restored, err := proposallog.NewProposals(s.coreStore, time.Now).LoadCurrent()
	if err != nil {
		t.Fatal(err)
	}
	if len(restored.Proposals) != 1 || restored.Proposals[0].Revision != "row-1" || !restored.AsOf.Equal(at) {
		t.Fatalf("restored %+v as of %s, want row-1 as first saved", restored.Proposals, restored.AsOf)
	}
	if err := e.installSnapshot(snapshot(at.Add(4*time.Minute), "row-2", 900), false); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != saved+1 {
		t.Fatalf("a changed row was not saved: stored revision %d, want %d", got, saved+1)
	}
	// The re-measured figures are not lost for good: once the interval has
	// passed since the last save the next refresh stores them.
	last := at.Add(4 * time.Minute)
	if err := e.installSnapshot(snapshot(last.Add(59*time.Minute), "row-2", 899), false); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != saved+1 {
		t.Fatalf("59 minutes after a save the same rows were saved again (revision %d)", got)
	}
	if err := e.installSnapshot(snapshot(last.Add(proposallog.ProposalsIdlePersistInterval), "row-2", 898), false); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != saved+2 {
		t.Fatalf("an interval after a save the figures were not stored: revision %d, want %d", got, saved+2)
	}
}

// A profit trail sells from its high-water mark, and a restart continues from
// the mark in the stored row. A mark that rose between two paced saves is
// therefore stored at once: restored lower, the trail would sell later.
func TestARestartKeepsTheProfitTrailsHighWaterMark(t *testing.T) {
	s := phase1MandateEpisodeServer(t)
	s.testSeams.mandateBreachForTest = nil
	scope := func() stateio.BrokerScope { return testLiveObserveScope }
	e := &proposalEngine{server: s, store: proposallog.NewProposals(s.coreStore, time.Now), scope: scope}
	s.engines.tradeProposals = e
	at := cashPolicyTestNow
	install := func(at time.Time, leg, unit float64) {
		t.Helper()
		if err := e.installSnapshot(rpc.TradeProposalSnapshot{
			Kind: rpc.TradeProposalSnapshotKind, SchemaVersion: rpc.TradeProposalSnapshotSchemaVersion,
			AsOf: at, Revision: "list-1", AccountID: testLiveObserveScope.Account, AccountMode: testLiveObserveScope.Mode,
			Proposals: []rpc.TradeProposal{
				{Key: "leg", Revision: "leg-1", PositionQuantity: 2, OptionExit: &rpc.TradeProposalOptionExit{HighWaterPerShare: new(leg), CostBasisPremium: new(1.5)}},
				{Key: "unit", Revision: "unit-1", Unit: &rpc.TradeProposalUnit{HighWaterPerShare: new(unit), CostPerShare: 1.1, Units: 4}},
			},
		}, false); err != nil {
			t.Fatal(err)
		}
	}
	install(at, 3, 2)
	// Thirty seconds on both marks rose; no row's revision moved.
	install(at.Add(30*time.Second), 3.4, 2.6)

	restarted := &proposalEngine{server: s, store: proposallog.NewProposals(s.coreStore, time.Now), scope: scope}
	if err := restarted.bindCore(t.Context(), s.coreStore); err != nil {
		t.Fatal(err)
	}
	if got := restarted.legHighWater("leg"); got.PerShare != 3.4 || got.CostPremium != 1.5 || got.Quantity != 2 {
		t.Fatalf("after a restart the leg's trail continues from %+v, want the risen mark 3.4", got)
	}
	if got := restarted.unitHighWater("unit"); got.PerShare != 2.6 || got.CostPremium != 1.1 || got.Quantity != 4 {
		t.Fatalf("after a restart the unit's trail continues from %+v, want the risen mark 2.6", got)
	}
}

// A daemon that stops in order loses nothing the paced saves held back: the
// next start restores the snapshot exactly as it was last served, figures no
// digest covers included.
func TestAnOrderlyStopSavesTheLastServedProposals(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	open := func() *Server {
		t.Helper()
		store, err := corestore.Open(t.Context(), corestore.Options{Path: path})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })
		s := &Server{coreStore: store, now: func() time.Time { return cashPolicyTestNow }}
		s.engines.tradeProposals = &proposalEngine{server: s, store: proposallog.NewProposals(store, time.Now), scope: func() stateio.BrokerScope { return testLiveObserveScope }}
		return s
	}
	s := open()
	e := s.engines.tradeProposals
	at := cashPolicyTestNow
	for i := range 4 {
		moved := at.Add(time.Duration(i) * 30 * time.Second)
		if err := e.installSnapshot(rpc.TradeProposalSnapshot{
			Kind: rpc.TradeProposalSnapshotKind, SchemaVersion: rpc.TradeProposalSnapshotSchemaVersion,
			AsOf: moved, Revision: "list-1", AccountID: testLiveObserveScope.Account, AccountMode: testLiveObserveScope.Mode,
			Proposals: []rpc.TradeProposal{{Key: "k1", Revision: "row-1", Reason: fmt.Sprintf("cut %d of the loss measure", 600-i), Score: float64(i),
				Mandate: &rpc.TradeProposalMandate{Rank: 1, Units: 2, VerdictAt: moved, LossBase: 1200 - float64(i)}}},
		}, false); err != nil {
			t.Fatal(err)
		}
	}
	e.mu.Lock()
	served := proposalrow.CloneSnapshot(e.snapshot)
	e.mu.Unlock()
	if stored, err := e.store.LoadCurrent(); err != nil || stored.AsOf.Equal(served.AsOf) {
		t.Fatalf("the test needs a put-off save: stored as of %s, served as of %s, err %v", stored.AsOf, served.AsOf, err)
	}
	s.Stop()

	next := open()
	if err := next.engines.tradeProposals.bindCore(t.Context(), next.coreStore); err != nil {
		t.Fatal(err)
	}
	restored := next.engines.tradeProposals.snapshot
	if !restored.LoadedFromState {
		t.Fatal("the restored snapshot does not say it was loaded")
	}
	restored.LoadedFromState = false
	want, _ := json.Marshal(served)
	got, _ := json.Marshal(restored)
	if string(got) != string(want) {
		t.Fatalf("after an orderly stop the proposals differ from the last served\nserved   %s\nrestored %s", want, got)
	}
}
