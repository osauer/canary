// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/regime"
	"github.com/osauer/canary/v5/internal/rpc"
)

// A snapshot the previous binary retained carries the previous lifecycle
// fingerprint version. It still loads at startup, because the load checks the
// regime fingerprint over the stored fields, and the alert producer refuses it
// as evidence until the first publication under this binary replaces it.
func TestRetainedSnapshotFromThePreviousLifecycleVersion(t *testing.T) {
	at := time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC)
	retained := func(version string) rpc.RegimeSnapshotResult {
		snapshot := regimeSnapshotCacheFixture(at, "retained")
		snapshot.Lifecycle = rpc.LifecycleState{Stage: rpc.LifecycleEarlyWarning, Scope: "market", Severity: "watch", Readiness: "ready", Unconfirmed: []string{"credit"}}
		snapshot.Lifecycle.Fingerprint = regime.BuildLifecycleFingerprint(snapshot.Lifecycle)
		snapshot.Lifecycle.Fingerprint.Version = version
		snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
		return *snapshot
	}
	old := retained("lifecycle-fp-v2")
	raw, err := json.Marshal(old)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := regimecore.DecodeSnapshotDocument(raw); err != nil {
		t.Fatalf("a snapshot stamped lifecycle-fp-v2 no longer loads: %v", err)
	}
	if valid, _, _, reason, _, _ := alertshadow.RegimeEvidence(old, at.Add(time.Minute)); valid || reason != alertshadow.ReasonEvidenceFingerprintInvalid {
		t.Fatalf("lifecycle-fp-v2 snapshot as alert evidence: valid=%v reason=%q, want refused as %q", valid, reason, alertshadow.ReasonEvidenceFingerprintInvalid)
	}
	current := retained(regime.BuildLifecycleFingerprint(rpc.LifecycleState{}).Version)
	if _, _, _, reason, _, _ := alertshadow.RegimeEvidence(current, at.Add(time.Minute)); reason == alertshadow.ReasonEvidenceFingerprintInvalid {
		t.Fatal("a snapshot stamped with the current lifecycle version is refused for its fingerprint")
	}
}
