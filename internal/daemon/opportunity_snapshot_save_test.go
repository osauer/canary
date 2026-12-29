// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// opportunitiesReadAt is one refresh of an unchanged list: every clock the
// refresh sets stands at at, the order journal has recorded a waiting order's
// unchanged answer again, a preview has shown an unchanged permission again,
// and nothing else differs from the refresh before.
func opportunitiesReadAt(at time.Time) rpc.OpportunitySnapshot {
	policy := rpc.OpportunityPolicyStatus{Status: rpc.OpportunityPolicyStatusActive, PolicyID: "p", PolicyVersion: 3, LoadedAt: at, LastCheckedAt: at}
	trading := func() rpc.TradingStatus {
		return rpc.TradingStatus{Mode: "live", CanPreview: true, OpenOrders: 1, LastOrderEvent: "status-updated synthetic at " + at.Format(time.RFC3339),
			OrderLimits:       &risk.OrderLimitsInForce{Complete: true, NLVBase: new(100_000.0), NLVAsOf: at, CapBase: 5_000},
			BrokerPermissions: []rpc.BrokerPermission{{Class: rpc.BrokerPermissionOptions, State: rpc.BrokerPermissionEnabled, CheckedAt: at, Source: brokerPermissionSourcePreview}}}
	}
	return rpc.OpportunitySnapshot{
		Kind: rpc.OpportunitySnapshotKind, SchemaVersion: rpc.OpportunitySnapshotSchemaVersion, AsOf: at, Revision: "list-1",
		AccountID: testLiveObserveScope.Account, AccountMode: testLiveObserveScope.Mode, PolicyID: "p", PolicyVersion: 3,
		PolicyStatus: policy, Trading: trading(),
		Status:        rpc.OpportunityStatus{AsOf: at, Enabled: true, Policy: policy, Trading: trading()},
		Opportunities: []rpc.Opportunity{{Key: "k1", Revision: "list-1", State: rpc.OpportunityStateGenerated, Symbol: "SYNA", Quantity: 1, ExpectedGain: 40, CreatedAt: at}},
		Counts:        rpc.OpportunityCounts{Total: 1, Actionable: 1},
	}
}

// opportunityDesk is a server on the store at path with the opportunity engine
// attached to it as at a start.
func opportunityDesk(t *testing.T, path string) (*Server, *opportunityEngine) {
	t.Helper()
	store, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, ok, err := store.GetStateDocument(t.Context(), stateio.DaemonStateScope, "opportunities_current"); err != nil {
		t.Fatal(err)
	} else if !ok {
		if err := proposallog.InitializeEmpty(t.Context(), store, cashPolicyTestNow); err != nil {
			t.Fatal(err)
		}
	}
	s := &Server{coreStore: store, now: func() time.Time { return cashPolicyTestNow }}
	e := &opportunityEngine{server: s, store: proposallog.NewOpportunities(time.Now), now: s.now}
	s.engines.opportunities = e
	if err := e.bindCore(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	return s, e
}

// The opportunities are refreshed every two minutes, day and night. A refresh
// that moved only clocks is served and not stored; a change of any other kind
// is stored at once, so a restart after a crash goes on from it.
func TestOpportunitiesAreStoredForAChangeAndNotForAnotherReading(t *testing.T) {
	s, e := opportunityDesk(t, filepath.Join(privateTestDir(t), "daemon.db"))
	stored := func() (int64, rpc.OpportunitySnapshot) {
		t.Helper()
		doc, ok, err := s.coreStore.GetStateDocument(t.Context(), stateio.DaemonStateScope, "opportunities_current")
		if err != nil || !ok {
			t.Fatalf("stored opportunities: ok=%v err=%v", ok, err)
		}
		var snap rpc.OpportunitySnapshot
		if err := json.Unmarshal(doc.JSON, &snap); err != nil {
			t.Fatal(err)
		}
		return doc.Revision, snap
	}
	install := func(snap rpc.OpportunitySnapshot) {
		t.Helper()
		if err := e.installSnapshot(snap, false); err != nil {
			t.Fatal(err)
		}
	}
	at := cashPolicyTestNow
	install(opportunitiesReadAt(at))
	first, _ := stored()
	for range 20 {
		at = at.Add(2 * time.Minute)
		install(opportunitiesReadAt(at))
	}
	if got, _ := stored(); got != first {
		t.Fatalf("twenty refreshes that moved only clocks took the stored opportunities from revision %d to %d", first, got)
	}
	if served := e.Snapshot(false); !served.AsOf.Equal(at) {
		t.Fatalf("served as of %s, want the last refresh at %s", served.AsOf, at)
	}

	want := first
	for name, change := range map[string]func(*rpc.OpportunitySnapshot){
		"a row's gain":      func(s *rpc.OpportunitySnapshot) { s.Opportunities[0].ExpectedGain = 41 },
		"a row's blocker":   func(s *rpc.OpportunitySnapshot) { s.Opportunities[0].Blockers = []rpc.TradingBlocker{{Code: "stale"}} },
		"no row left":       func(s *rpc.OpportunitySnapshot) { s.Opportunities = []rpc.Opportunity{} },
		"the account value": func(s *rpc.OpportunitySnapshot) { s.Trading.OrderLimits.NLVBase = new(99_000.0) },
		"the order cap":     func(s *rpc.OpportunitySnapshot) { s.Status.Trading.OrderLimits.CapBase = 4_000 },
		"an open order":     func(s *rpc.OpportunitySnapshot) { s.Trading.OpenOrders = 2 },
		"a permission": func(s *rpc.OpportunitySnapshot) {
			s.Trading.BrokerPermissions[0].State = rpc.BrokerPermissionNotEnabled
		},
		"the freeze": func(s *rpc.OpportunitySnapshot) { s.Trading.Freeze = true },
		"the policy": func(s *rpc.OpportunitySnapshot) { s.PolicyStatus.PolicyVersion = 4 },
		"a policy that broke": func(s *rpc.OpportunitySnapshot) {
			s.Status.Policy.Status = rpc.OpportunityPolicyStatusError
		},
		"the list's blockers": func(s *rpc.OpportunitySnapshot) { s.Blockers = []rpc.TradingBlocker{{Code: "policy"}} },
	} {
		// Each change is followed by the unchanged list again, a change too.
		at = at.Add(2 * time.Minute)
		changed := opportunitiesReadAt(at)
		change(&changed)
		install(changed)
		want++
		if got, snap := stored(); got != want || !snap.AsOf.Equal(at) {
			t.Fatalf("%s changed: stored revision %d as of %s, want %d as of %s", name, got, snap.AsOf, want, at)
		}
		at = at.Add(2 * time.Minute)
		install(opportunitiesReadAt(at))
		want++
	}
	if got, _ := stored(); got != want {
		t.Fatalf("stored revision %d after the changes, want %d", got, want)
	}
}

// A daemon that stops in order loses nothing the save pace held back: the next
// start serves the opportunities exactly as they were last served.
func TestAnOrderlyStopSavesTheLastServedOpportunities(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	s, e := opportunityDesk(t, path)
	for i := range 4 {
		if err := e.installSnapshot(opportunitiesReadAt(cashPolicyTestNow.Add(time.Duration(i)*2*time.Minute)), false); err != nil {
			t.Fatal(err)
		}
	}
	served := e.Snapshot(false)
	doc, _, err := s.coreStore.GetStateDocument(t.Context(), stateio.DaemonStateScope, "opportunities_current")
	if err != nil {
		t.Fatal(err)
	}
	var before rpc.OpportunitySnapshot
	if err := json.Unmarshal(doc.JSON, &before); err != nil || before.AsOf.Equal(served.AsOf) {
		t.Fatalf("the test needs a held save: stored as of %s, served as of %s, err %v", before.AsOf, served.AsOf, err)
	}
	s.Stop()

	_, next := opportunityDesk(t, path)
	restored := next.Snapshot(false)
	if !restored.LoadedFromState {
		t.Fatal("the restored opportunities do not say they were loaded")
	}
	restored.LoadedFromState = false
	want, _ := json.Marshal(served)
	got, _ := json.Marshal(restored)
	if string(got) != string(want) {
		t.Fatalf("after an orderly stop the opportunities differ from the last served\nserved   %s\nrestored %s", want, got)
	}
}
