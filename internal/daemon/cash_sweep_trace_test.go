// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/cashplan"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/proposallog"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func TestCashSweepTraceDurableDedupeAndReturnTransition(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	core, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	engine := &proposalEngine{store: proposallog.NewProposals(core, time.Now)}
	policy := cashSweepTestPolicy(rpc.CashSweepModeShadow, 100000)
	policy.Cash.Sweep.CurrencyPriority = rpc.CashSweepPriorityUSDFirst
	scope := stateio.BrokerScope{Account: "UTEST", Mode: "paper"}
	now := time.Now().UTC()
	status := cashplan.PlanFor(policy, cashSweepTestInput(map[string]float64{"EUR": 10000, "USD": 20000}), now).Status
	appendTrace := func() {
		t.Helper()
		if err := engine.persistCashSweepTrace(t.Context(), policy, rpc.TradeProposalSourceFingerprints{Account: &rpc.Fingerprint{Key: "synthetic-current"}}, scope, now, &status); err != nil {
			t.Fatal(err)
		}
	}
	appendTrace()
	if status.TraceState != "recorded" || len(status.DecisionTrace) != 1 {
		t.Fatal(status)
	}
	now = now.Add(time.Second)
	appendTrace()
	if len(status.DecisionTrace) != 1 {
		t.Fatal("unchanged poll was logged")
	}
	if err := core.Close(); err != nil {
		t.Fatal(err)
	}
	core, err = corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	engine.store = proposallog.NewProposals(core, time.Now)
	appendTrace()
	if len(status.DecisionTrace) != 1 {
		t.Fatal("restart duplicated unchanged decision")
	}
	policy.PolicyVersion++ // preserve owner edits even with identical cash/state
	appendTrace()
	if len(status.DecisionTrace) != 2 {
		t.Fatal("owner policy change disappeared")
	}
	status.CurrencyPriority = rpc.CashSweepPriorityEURFirst
	appendTrace()
	status.CurrencyPriority = rpc.CashSweepPriorityUSDFirst
	appendTrace()
	if len(status.DecisionTrace) != 4 {
		t.Fatal("return to prior state was deduped")
	}
	events, err := core.LoadEvents(t.Context(), corestore.EventQuery{Type: cashSweepTraceEventType})
	if err != nil || len(events) != 4 {
		t.Fatal(len(events), err)
	}
	var trace rpc.CashSweepDecisionTrace
	if err := json.Unmarshal(events[3].PayloadJSON, &trace); err != nil || trace.PolicyVersion != policy.PolicyVersion || len(trace.Currencies) != 2 {
		t.Fatal(trace, err)
	}
	// Responses must never let a consumer mutate the retained audit value.
	*status.DecisionTrace[0].Currencies[0].Cash = -999
	appendTrace()
	if *status.DecisionTrace[0].Currencies[0].Cash < 0 {
		t.Fatal("caller mutated persisted trace")
	}
}

func TestCashSweepTraceRetainsAllEventsBeyondRecentWindowAndSeparatesScopes(t *testing.T) {
	core, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	e := &proposalEngine{store: proposallog.NewProposals(core, time.Now)}
	p := cashSweepTestPolicy(rpc.CashSweepModeShadow, 100000)
	st := rpc.TradeProposalCashSweepStatus{Mode: rpc.CashSweepModeShadow, Currencies: []rpc.TradeProposalCashSweepCurrency{{Currency: "USD", State: "hold", Cash: new(1000.)}}}
	for i := range 25 {
		st.Currencies[0].Cash = new(float64(i))
		if err := e.persistCashSweepTrace(t.Context(), p, rpc.TradeProposalSourceFingerprints{}, stateio.BrokerScope{Account: "UTEST", Mode: "paper"}, time.Now().UTC(), &st); err != nil {
			t.Fatal(err)
		}
	}
	if len(st.DecisionTrace) != 20 {
		t.Fatal(len(st.DecisionTrace))
	}
	if err := e.persistCashSweepTrace(t.Context(), p, rpc.TradeProposalSourceFingerprints{}, stateio.BrokerScope{Account: "UTEST", Mode: "live"}, time.Now().UTC(), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.DecisionTrace) != 1 {
		t.Fatal("paper trace leaked into live")
	}
	events, err := core.LoadEvents(t.Context(), corestore.EventQuery{Type: cashSweepTraceEventType})
	if err != nil || len(events) != 26 {
		t.Fatal("old audit events removed", len(events), err)
	}
}

func TestCashSweepTraceUnavailableDoesNotPretendRecorded(t *testing.T) {
	e := &proposalEngine{store: proposallog.NewProposals(nil, time.Now)}
	st := rpc.TradeProposalCashSweepStatus{}
	if err := e.persistCashSweepTrace(t.Context(), cashSweepTestPolicy("shadow", 100000), rpc.TradeProposalSourceFingerprints{}, stateio.BrokerScope{}, time.Now(), &st); err == nil || st.TraceState == "recorded" {
		t.Fatal("missing DB accepted")
	}
}

func TestCashSweepTraceOriginalClocksAndScenarioProvenance(t *testing.T) {
	core, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	e := &proposalEngine{store: proposallog.NewProposals(core, time.Now)}
	p := cashSweepTestPolicy(rpc.CashSweepModeShadow, 100000)
	now := time.Now().UTC()
	st := rpc.TradeProposalCashSweepStatus{Mode: "shadow", AccountReceiptAt: now.Add(-time.Second), PositionsReceiptAt: now.Add(-2 * time.Second),
		FundingAsOf: now.Add(-3 * time.Second), FundingValidUntil: now.Add(time.Minute), ScenarioFingerprint: "synthetic-scenario-v1", PlanningSessionEpoch: 7,
		Currencies: []rpc.TradeProposalCashSweepCurrency{{Currency: "EUR", State: "hold", WebCashOriginalAsOf: now.Add(-10 * time.Second), SettledSourceKind: "native_web_ledger"}}}
	scope := stateio.BrokerScope{Account: "UTEST", Mode: "paper"}
	if err := e.persistCashSweepTrace(t.Context(), p, rpc.TradeProposalSourceFingerprints{}, scope, now, &st); err != nil {
		t.Fatal(err)
	}
	trace := st.DecisionTrace[0]
	if trace.AccountReceiptAt != st.AccountReceiptAt || trace.FundingAsOf != st.FundingAsOf || trace.Currencies[0].WebCashOriginalAsOf != st.Currencies[0].WebCashOriginalAsOf || trace.PlanningSessionEpoch != 7 {
		t.Fatal("source clocks lost or replaced with planning time", trace)
	}
	st.AccountReceiptAt, st.FundingAsOf, st.Currencies[0].WebCashOriginalAsOf = now, now, now
	if err := e.persistCashSweepTrace(t.Context(), p, rpc.TradeProposalSourceFingerprints{}, scope, now.Add(time.Second), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.DecisionTrace) != 1 || st.DecisionTrace[0].Currencies[0].WebCashOriginalAsOf != trace.Currencies[0].WebCashOriginalAsOf {
		t.Fatal("unchanged poll refreshed original recorded evidence")
	}
	st.ScenarioFingerprint = "synthetic-scenario-v2"
	if err := e.persistCashSweepTrace(t.Context(), p, rpc.TradeProposalSourceFingerprints{}, scope, now.Add(2*time.Second), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.DecisionTrace) != 2 || st.DecisionTrace[0].ScenarioFingerprint != st.ScenarioFingerprint {
		t.Fatal("changed scenario provenance was deduped")
	}
}

// The stored proposals do not carry the recorded decisions a second time. A
// start shows the ones the last saved proposals were served with, whichever
// build stored them, and says so when it cannot read them.
func TestCashSweepTraceIsStoredOnceAndShownAfterARestart(t *testing.T) {
	core, err := corestore.Open(t.Context(), corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	now := time.Now().UTC()
	if err := proposallog.InitializeEmpty(t.Context(), core, now); err != nil {
		t.Fatal(err)
	}
	start := func() *proposalEngine {
		t.Helper()
		e := &proposalEngine{store: proposallog.NewProposals(nil, time.Now)}
		if err := e.bindCore(t.Context(), core); err != nil {
			t.Fatal(err)
		}
		return e
	}
	e, scope := start(), stateio.BrokerScope{Account: "UTEST", Mode: "paper"}
	st := rpc.TradeProposalCashSweepStatus{Mode: rpc.CashSweepModeShadow, Currencies: []rpc.TradeProposalCashSweepCurrency{{Currency: "USD", State: "hold"}}}
	decide := func(at time.Time, cash float64) {
		t.Helper()
		st.Currencies[0].Cash = new(cash)
		if err := e.persistCashSweepTrace(t.Context(), cashSweepTestPolicy(rpc.CashSweepModeShadow, 100000), rpc.TradeProposalSourceFingerprints{}, scope, at, &st); err != nil {
			t.Fatal(err)
		}
	}
	decide(now, 1000)
	decide(now.Add(time.Minute), 2000)
	served := st
	snap := rpc.TradeProposalSnapshot{Kind: rpc.TradeProposalSnapshotKind, SchemaVersion: rpc.TradeProposalSnapshotSchemaVersion,
		AsOf: now.Add(time.Minute), Revision: "list-1", AccountID: scope.Account, AccountMode: scope.Mode, CashSweep: &served}
	if err := e.store.SaveCurrentWithEvents(t.Context(), snap, nil); err != nil {
		t.Fatal(err)
	}
	if len(served.DecisionTrace) != 2 {
		t.Fatalf("the save left the served proposals %d decisions, want 2", len(served.DecisionTrace))
	}
	doc, _, err := core.GetStateDocument(t.Context(), stateio.DaemonStateScope, "trade_proposals_current")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(doc.JSON), "decision_trace") {
		t.Fatal("the stored proposals carry the decisions their own document has")
	}
	decide(now.Add(2*time.Minute), 3000) // served with no saved proposals
	shown := func(what string) {
		t.Helper()
		got := start().snapshot.CashSweep
		if got == nil || got.TraceState != "recorded" || len(got.DecisionTrace) != 2 || *got.DecisionTrace[0].Currencies[0].Cash != 2000 {
			t.Fatalf("%s: a restart shows %+v, want the two decisions the proposals were served with", what, got)
		}
	}
	shown("this build's proposals")

	// The build before stored them with the proposals.
	raw, err := json.Marshal(snap)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := core.SaveStateDocument(t.Context(), now, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: "trade_proposals_current", ExpectedRevision: doc.Revision, JSON: raw}); err != nil {
		t.Fatal(err)
	}
	shown("the build before's proposals")

	snap.AccountID = "UOTHER" // no decisions are recorded for it
	other := start()
	if err := other.store.SaveCurrentWithEvents(t.Context(), snap, nil); err != nil {
		t.Fatal(err)
	}
	if got := start().snapshot.CashSweep; got == nil || got.TraceState != "unavailable" || len(got.DecisionTrace) != 0 {
		t.Fatalf("decisions that cannot be read are shown as %+v, want unavailable", got)
	}
}
