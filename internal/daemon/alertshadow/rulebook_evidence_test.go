// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A firing rule's alert carries the rule's row as its evidence, the observed
// figure included. So on an open market the evidence moves with the prices
// while the alert stands as it stood, which is why the registry stores a
// change of evidence alone on its idle pace (EpisodeIdlePersistInterval).
func TestRulebookEvidenceMovesWithTheObservedFigure(t *testing.T) {
	scope := BrokerScope{account: "redacted", mode: "paper"}
	at := time.Date(2026, 9, 7, 15, 0, 0, 0, time.UTC)
	result := rpc.RulesResult{AsOf: at, PolicyFingerprint: &rpc.Fingerprint{Key: persistTestFingerprint("policy")}}
	observe := func(observed float64) EpisodeObservation {
		t.Helper()
		row := risk.RuleRow{ID: risk.RuleNetExposure, Number: 15, Status: risk.RuleStatusAct, Observed: &observed}
		observation, err := rulebookObservation(scope, result, at, row, rpc.AlertSeverityAct)
		if err != nil {
			t.Fatal(err)
		}
		return observation
	}
	first, same, moved := observe(3.17), observe(3.17), observe(3.18)
	if first.EvidenceFingerprint != same.EvidenceFingerprint {
		t.Fatal("the same row gave two evidence fingerprints")
	}
	if first.EvidenceFingerprint == moved.EvidenceFingerprint {
		t.Fatal("a moved figure left the evidence fingerprint as it was")
	}
	if first.EpisodeKey != moved.EpisodeKey || first.Severity != moved.Severity || first.EscalationFingerprint != moved.EscalationFingerprint {
		t.Fatalf("a moved figure changed more than the evidence: %+v then %+v", first, moved)
	}
}
