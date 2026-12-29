// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/alertshadow"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

// An open alert whose evidence moves with the figures, as a firing rule's does
// at every price change, is served with the new evidence at once and stored on
// the idle pace. A changed severity is stored at once.
func TestAlertRegistryStoresMovingEvidenceOfAnOpenAlertOnTheIdlePace(t *testing.T) {
	ctx := t.Context()
	store, err := corestore.Open(ctx, corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	reg, err := alertshadow.NewEpisodeRegistry(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	apply := func(after time.Duration, evidence string, severity rpc.AlertSeverity) (rpc.AlertCandidateSnapshot, int64) {
		t.Helper()
		at := t0.Add(after)
		observation := alertRegistryObservation(t, "moving-evidence", at, true)
		observation.EvidenceFingerprint, observation.Severity = alertRegistryFingerprint(evidence), severity
		snapshot, err := reg.Apply(ctx, alertRegistryEvaluation(at, alertRegistryCompleteCoverage(at), observation))
		if err != nil {
			t.Fatalf("apply at %v: %v", after, err)
		}
		doc, _, err := store.GetStateDocument(ctx, stateio.DaemonStateScope, alertshadow.EpisodeRegistryStateKind)
		if err != nil {
			t.Fatal(err)
		}
		return snapshot, doc.Revision
	}
	_, opened := apply(0, "figures-1", rpc.AlertSeverityWatch)
	for i, evidence := range []string{"figures-2", "figures-3", "figures-4"} {
		snapshot, revision := apply(time.Duration(i+1)*time.Minute, evidence, rpc.AlertSeverityWatch)
		if revision != opened {
			t.Fatalf("evidence %s alone was stored: revision %d after %d", evidence, revision, opened)
		}
		if len(snapshot.Candidates) != 1 || snapshot.Candidates[0].EvidenceFingerprint != alertRegistryFingerprint(evidence) {
			t.Fatalf("served evidence after %s: %+v", evidence, snapshot.Candidates)
		}
	}
	if _, revision := apply(4*time.Minute, "figures-5", rpc.AlertSeverityAct); revision != opened+1 {
		t.Fatalf("a changed severity: revision %d, want %d", revision, opened+1)
	}
	if _, revision := apply(5*time.Minute, "figures-6", rpc.AlertSeverityAct); revision != opened+1 {
		t.Fatalf("evidence alone after the severity change: revision %d, want %d", revision, opened+1)
	}
	if _, revision := apply(4*time.Minute+alertshadow.EpisodeIdlePersistInterval, "figures-7", rpc.AlertSeverityAct); revision != opened+2 {
		t.Fatalf("after the idle interval: revision %d, want %d", revision, opened+2)
	}
}

// An orderly stop stores what the idle pace held back: a registry opened on
// the same store afterwards serves the evidence last served, and a second
// call writes nothing.
func TestAlertRegistryOrderlyStopStoresTheHeldEvidence(t *testing.T) {
	ctx := t.Context()
	store, err := corestore.Open(ctx, corestore.Options{Path: filepath.Join(privateTestDir(t), "daemon.db")})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = store.Close() }()
	reg, err := alertshadow.NewEpisodeRegistry(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	var served rpc.AlertCandidateSnapshot
	for i, evidence := range []string{"figures-1", "figures-2"} {
		at := t0.Add(time.Duration(i) * time.Minute)
		observation := alertRegistryObservation(t, "held-evidence", at, true)
		observation.EvidenceFingerprint = alertRegistryFingerprint(evidence)
		if served, err = reg.Apply(ctx, alertRegistryEvaluation(at, alertRegistryCompleteCoverage(at), observation)); err != nil {
			t.Fatal(err)
		}
	}
	revision := func() int64 {
		doc, _, err := store.GetStateDocument(ctx, stateio.DaemonStateScope, alertshadow.EpisodeRegistryStateKind)
		if err != nil {
			t.Fatal(err)
		}
		return doc.Revision
	}
	before := revision()
	if err := store.SaveHeldDocuments(ctx); err != nil {
		t.Fatal(err)
	}
	if got := revision(); got != before+1 {
		t.Fatalf("the stop stored revision %d, want %d", got, before+1)
	}
	if err := store.SaveHeldDocuments(ctx); err != nil || revision() != before+1 {
		t.Fatalf("a second stop wrote again: revision %d, %v", revision(), err)
	}
	reopened, err := alertshadow.NewEpisodeRegistry(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	restored, ok, err := reopened.Snapshot(served.AuthorityScope, served.AsOf)
	if err != nil || !ok {
		t.Fatal(err)
	}
	if len(restored.Candidates) != 1 || len(served.Candidates) != 1 || restored.Candidates[0] != served.Candidates[0] {
		t.Fatalf("restored %+v, served %+v", restored.Candidates, served.Candidates)
	}
}

// The daemon's own stop stores the held evidence: a registry opened on the
// store afterwards serves the alert as it was last served.
func TestAnOrderlyStopSavesTheAlertRegister(t *testing.T) {
	path := filepath.Join(privateTestDir(t), "daemon.db")
	store, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := alertshadow.NewEpisodeRegistry(t.Context(), store)
	if err != nil {
		t.Fatal(err)
	}
	s := &Server{coreStore: store, now: func() time.Time { return cashPolicyTestNow }}
	s.alerts.alertEpisodes = reg
	t0 := time.Date(2026, 12, 9, 15, 0, 0, 0, time.UTC)
	var served rpc.AlertCandidateSnapshot
	for i, evidence := range []string{"figures-1", "figures-2", "figures-3"} {
		at := t0.Add(time.Duration(i) * time.Minute)
		observation := alertRegistryObservation(t, "stop", at, true)
		observation.EvidenceFingerprint = alertRegistryFingerprint(evidence)
		if served, err = reg.Apply(t.Context(), alertRegistryEvaluation(at, alertRegistryCompleteCoverage(at), observation)); err != nil {
			t.Fatal(err)
		}
	}
	s.Stop()

	reopened, err := corestore.Open(t.Context(), corestore.Options{Path: path})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reopened.Close() }()
	next, err := alertshadow.NewEpisodeRegistry(t.Context(), reopened)
	if err != nil {
		t.Fatal(err)
	}
	restored, ok, err := next.Snapshot(served.AuthorityScope, served.AsOf)
	if err != nil || !ok || len(restored.Candidates) != 1 || restored.Candidates[0] != served.Candidates[0] {
		t.Fatalf("after an orderly stop: %+v, served %+v (ok %t, %v)", restored.Candidates, served.Candidates, ok, err)
	}
}
