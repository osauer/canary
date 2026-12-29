// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"slices"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/rpc"
)

// A producer that reports the same thing at every 30-second heartbeat is never
// silent. A ticker lands a little early or late; the shortest silence horizon
// is two heartbeats, so taking an early one for a repeat let the horizon pass
// before the next, and the evaluation of another source in between stored the
// producer as silent and then as back. A producer that does stop reads as silent
// as soon as its horizon has passed.
func TestAnUnchangedHeartbeatIsNeverSilence(t *testing.T) {
	rig := newPersistRig(t)
	c := NewComposer(rig.registry)
	var now time.Time
	c.SetNowForTest(func() time.Time { return now })
	scope := alertShadowTestBrokerScope(t)
	other := func(after time.Duration) rpc.AlertCandidateSnapshot {
		t.Helper()
		now = persistTestStart.Add(after)
		snapshot, err := c.ObserveProtection(t.Context(), ProtectionInput{AsOf: now, Scope: scope, Status: OrderIntegrityHealthUnavailable,
			Summary: rpc.ProtectionCoverageSummary{AsOf: now, Status: rpc.ProtectionCoverageStateUnknown}})
		if err != nil {
			t.Fatal(err)
		}
		return snapshot
	}
	health := func(after time.Duration) {
		t.Helper()
		now = persistTestStart.Add(after)
		if _, err := c.ObserveDataHealth(t.Context(), DataHealthInput{AsOf: now, Scope: scope, GatewayPhase: GatewayReady,
			Health: rpc.HealthResult{Connected: true, Subsystems: []rpc.SubsystemHealth{{Name: "storage", Status: "ready"},
				{Name: "quote", Status: "ready"}, {Name: "history", Status: "ready"}, {Name: "chain", Status: "ready"}}}}); err != nil {
			t.Fatal(err)
		}
	}
	// Data health is the fixture's only covered source, so the coverage is as
	// fresh as it is.
	heard := func(snapshot rpc.AlertCandidateSnapshot) bool {
		return slices.Contains(snapshot.Coverage.CoveredSources, rpc.AlertSourceDataHealth) && snapshot.Coverage.Freshness == rpc.AlertCoverageCurrent
	}
	health(0)
	if !heard(other(time.Millisecond)) {
		t.Fatal("the fixture's data health is not covered")
	}
	before := rig.writes()
	beat := time.Duration(0)
	for i, jitter := range []time.Duration{-2, 3, -1, 2, -2, 3} {
		beat = time.Duration(i+1)*30*time.Second + jitter*time.Millisecond
		if !heard(other(beat)) {
			t.Errorf("beat %d: a producer on time reads as silent", i+1)
		}
		health(beat + time.Millisecond)
	}
	if got := rig.writes(); got != before {
		t.Errorf("unchanged heartbeats stored the record %d times", got-before)
	}
	if heard(other(beat + alertShadowDataHealthSilenceHorizon + time.Second)) {
		t.Error("a producer that stopped still reads as current")
	}
	if rig.writes() == before {
		t.Error("a producer that stopped was not stored at once")
	}
}
