// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

//go:build trading

package daemon

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
	ibkrlib "github.com/osauer/canary/v5/pkg/ibkr"
)

// The broker names a waiting order again and again, also in answer to the
// daemon's own read of the open orders. No rule reads an order, so the
// Rulebook's alerts stay covered through it. They once read as uncovered until
// the next evaluation, about once a minute, and every turn stored the whole
// alert record. A changed book and a lost session, which a verdict does rest
// on, still uncover them at the next heartbeat.
func TestSimulatedTWSOrderFramesLeaveTheRulebookAlertsCovered(t *testing.T) {
	d, _ := optionDesk(t, nil, true)
	order, err := d.sim.AddOutsideOrder(900001, "BUY", 10, 44)
	if err != nil {
		t.Fatal(err)
	}
	covered := func() bool {
		t.Helper()
		snap, rerr := dispatchJSON[rpc.AlertCandidateSnapshot](t, d.srv, rpc.MethodAlertCandidates, struct{}{})
		if rerr != nil {
			t.Fatalf("alerts: %+v", rerr)
		}
		return slices.Contains(snap.Coverage.CoveredSources, rpc.AlertSourceRulebook)
	}
	// A result judged just now: the refresh loop sleeps for its minute, so
	// what a heartbeat reports next is its own doing.
	judge := func() ibkrlib.BrokerEvidenceBinding {
		t.Helper()
		var at ibkrlib.BrokerEvidenceBinding
		d.waitFor("a Rulebook result on the current evidence", 60*time.Second, func() bool {
			d.srv.rules.expireResult()
			d.srv.rulesForPreview(t.Context())
			binding := d.srv.currentRulebookBinding()
			_, ok := d.srv.cachedRulebookResult(binding, 5*time.Second, d.srv.orderNow())
			at = binding.broker
			return ok && covered()
		})
		return at
	}
	// The Rulebook's part of the stored alert record.
	stored := func() string {
		t.Helper()
		doc, _, err := d.srv.coreStore.GetStateDocument(t.Context(), stateio.DaemonStateScope, alertshadow.EpisodeRegistryStateKind)
		if err != nil {
			t.Fatal(err)
		}
		var record struct {
			Scopes []struct {
				States []json.RawMessage `json:"source_states"`
			} `json:"scopes"`
		}
		if err := json.Unmarshal(doc.JSON, &record); err != nil {
			t.Fatal(err)
		}
		for _, scope := range record.Scopes {
			for _, state := range scope.States {
				if strings.Contains(string(state), `"source":"rulebook"`) {
					return string(state)
				}
			}
		}
		t.Fatal("the stored alert record names no Rulebook state")
		return ""
	}
	// Whether a result judged before the event still covers the alerts.
	coveredFromBefore := func(event time.Time) bool {
		t.Helper()
		d.srv.rules.rulesMu.Lock()
		at := d.srv.rules.lastRulesAt
		d.srv.rules.rulesMu.Unlock()
		return covered() && at.Before(event)
	}
	broker := func() ibkrlib.BrokerEvidenceBinding { return d.srv.currentRulebookBinding().broker }

	for _, tc := range []struct {
		name  string
		speak func()
	}{
		{"the broker repeats the order's status", func() { d.sim.Churn(1) }},
		{"the daemon reads the open orders", func() {
			if _, err := d.srv.gatewayConnectorForTest().SnapshotOpenOrders(t.Context()); err != nil {
				t.Fatal(err)
			}
		}},
	} {
		judged, before := judge(), stored()
		tc.speak()
		d.waitFor("the order frames", 10*time.Second, func() bool {
			return broker().OrderLifecycleGeneration != judged.OrderLifecycleGeneration
		})
		if broker().PortfolioProjectionGeneration != judged.PortfolioProjectionGeneration {
			t.Fatalf("%s: the book changed too", tc.name)
		}
		d.srv.observeRulebookAlertShadowHeartbeat(t.Context())
		if !covered() {
			t.Errorf("%s: the Rulebook's alerts read as uncovered", tc.name)
		}
		if after := stored(); after != before {
			t.Errorf("%s: the stored alert record was rewritten:\n%s\n%s", tc.name, before, after)
		}
	}

	judged, event := judge(), time.Now()
	if err := d.sim.Fill(order, 10, 44); err != nil {
		t.Fatal(err)
	}
	d.waitFor("the changed book", 10*time.Second, func() bool {
		return broker().PortfolioProjectionGeneration != judged.PortfolioProjectionGeneration
	})
	d.srv.observeRulebookAlertShadowHeartbeat(t.Context())
	if coveredFromBefore(event) {
		t.Error("a result on the book before a fill still covers the alerts")
	}

	judged, event = judge(), time.Now()
	d.sim.DropSessions()
	d.waitFor("the lost session", 10*time.Second, func() bool { return broker().Session != judged.Session })
	d.srv.observeRulebookAlertShadowHeartbeat(t.Context())
	if coveredFromBefore(event) {
		t.Error("a result on a lost session still covers the alerts")
	}
}
