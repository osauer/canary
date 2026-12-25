// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/riskcapital"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// The snapshot grades each source by its own evidence. A latched drawdown
// raises its candidate with the consumed budget; coverage of confirmed cash
// movements is only as good as the reconciliation report behind it; and a
// faulted reminder store marks the coverage in error without hiding the latch.
func TestNudgeSnapshotGradesEachSourceByItsOwnEvidence(t *testing.T) {
	for _, tc := range []struct {
		name          string
		equity        float64 // 0 leaves the capital state without a reading
		at            time.Duration
		fault         bool
		capital, flow string
		latched       bool
	}{
		{name: "no equity reading", capital: rpc.NudgeInputStatusUnavailable, flow: rpc.NudgeInputStatusUnavailable},
		{name: "current equity", equity: 259000, at: time.Minute, capital: rpc.NudgeInputStatusOK, flow: rpc.NudgeInputStatusUnavailable},
		{name: "latched drawdown", equity: 240000, at: time.Minute, capital: rpc.NudgeInputStatusOK, flow: rpc.NudgeInputStatusUnavailable, latched: true},
		{name: "equity reading past its age", equity: 259000, at: 400 * time.Hour, capital: rpc.NudgeInputStatusStale, flow: rpc.NudgeInputStatusUnavailable},
		{name: "faulted store", equity: 240000, at: time.Minute, fault: true, capital: rpc.NudgeInputStatusOK, flow: rpc.NudgeInputStatusError, latched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newRiskPolicyTestServer(t, strings.Replace(validRiskPolicyV3TOML(), "policy_version = 3", "policy_version = 4", 1))
			now := time.Now().Add(time.Second)
			s.now = func() time.Time { return now }
			s.installNudgeStateStore()
			core := openFreshStateStore(t)
			if err := s.policies.nudges.BindCore(t.Context(), core); err != nil {
				t.Fatal(err)
			}
			store, policy := s.policies.riskCapital, s.policies.riskPolicies.active
			reconcileNow(t, store)
			if tc.equity > 0 {
				scope := s.currentBrokerStateScope()
				store.Observe(260000, now.Add(-tc.at-time.Minute), policy, scope, true)
				store.Observe(tc.equity, now.Add(-tc.at), policy, scope, true)
			}
			if err := s.policies.nudges.ObserveConfirmedFlows(riskcapital.NudgeConfirmedFlowSnapshot{ProcessReminders: true, ReportIdentity: "report"}); err != nil {
				t.Fatal(err)
			}
			if tc.fault {
				// The store can no longer write: its next record fails.
				if err := core.Close(); err != nil {
					t.Fatal(err)
				}
				if err := s.policies.nudges.ObserveConfirmedFlows(riskcapital.NudgeConfirmedFlowSnapshot{ProcessReminders: true, ReportIdentity: "next"}); err == nil {
					t.Fatal("a closed store accepted a record")
				}
			}

			var shadow alertshadow.NudgeInput
			got, err := s.composeNudgesSnapshotContextWithAuthority(t.Context(), &shadow)
			if err != nil {
				t.Fatal(err)
			}
			h := got.SourceHealth
			if h.Policy.Status != rpc.NudgeInputStatusOK || h.Cadence.Status != rpc.NudgeInputStatusOK {
				t.Fatalf("fixture: policy %+v cadence %+v", h.Policy, h.Cadence)
			}
			if h.Capital.Status != tc.capital || h.ConfirmedFlow.Status != tc.flow {
				t.Fatalf("capital %+v flow %+v, want %s and %s", h.Capital, h.ConfirmedFlow, tc.capital, tc.flow)
			}
			// No statement has been read, so the report cannot be graded.
			if h.Reconciliation.Status != rpc.NudgeInputStatusUnavailable || got.Reconciliation == nil {
				t.Fatalf("reconciliation %+v %+v", h.Reconciliation, got.Reconciliation)
			}
			latched := false
			for _, c := range got.Candidates {
				latched = latched || c.Kind == string(risk.NudgeKindDrawdownLatched)
			}
			if latched != tc.latched || latched != (got.Context != nil && got.Context.Drawdown != nil) {
				t.Fatalf("latched %v context %+v, want %v", latched, got.Context, tc.latched)
			}
			wantStore := rpc.NudgeInputStatusOK
			if tc.fault {
				wantStore = rpc.NudgeInputStatusError
			}
			if shadow.StoreHealth.Status != wantStore {
				t.Fatalf("store health %+v, want %s", shadow.StoreHealth, wantStore)
			}
		})
	}
}
