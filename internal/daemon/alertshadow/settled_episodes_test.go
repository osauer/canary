// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func settledTestKey(name string) string {
	key, err := rpc.BuildAlertEpisodeKey(rpc.AlertSourceStress, rpc.AlertKindPortfolioRisk, name)
	if err != nil {
		panic(err)
	}
	return key
}

// observe applies one evaluation with an observation of each named alert.
func (r *persistRig) observe(at time.Time, active bool, names ...string) rpc.AlertCandidateSnapshot {
	r.t.Helper()
	return r.apply(persistEvaluation(at, active, func(e *EpisodeEvaluation) {
		one := e.Observations[0]
		e.Observations = nil
		for _, name := range names {
			one.EpisodeKey = settledTestKey(name)
			e.Observations = append(e.Observations, one)
		}
	}))
}

// states is the registry in memory: each alert's state and occurrence.
func (r *persistRig) states() map[string]string {
	r.t.Helper()
	scope, ok, err := r.registry.scopeState(persistTestAuthority())
	if err != nil || !ok {
		r.t.Fatalf("no scope: %t %v", ok, err)
	}
	out := map[string]string{}
	for _, record := range scope.Episodes {
		out[record.EpisodeKey] = string(record.State) + " " + record.OccurrenceKey
	}
	return out
}

// Alerts that recovered long ago are most of the register. They are not
// written again when another alert changes, and a start after a crash knows
// them all: one that comes back is reopened with an occurrence of its own.
func TestSettledAlertsAreNotStoredWithEachChange(t *testing.T) {
	r := newPersistRig(t)
	var old []string
	for i := range 40 {
		old = append(old, fmt.Sprint("old-", i))
	}
	r.observe(persistTestStart, true, old...)
	r.observe(persistTestStart.Add(time.Minute), false, old...)
	r.observe(persistTestStart.Add(2*time.Minute), true, "standing")
	stored := func(kind string) (string, int64) {
		t.Helper()
		doc, _, err := r.store.GetStateDocument(t.Context(), stateio.DaemonStateScope, kind)
		if err != nil {
			t.Fatal(err)
		}
		return string(doc.JSON), doc.Revision
	}

	later := persistTestStart.AddDate(0, 0, 10)
	r.observe(later, true, "standing", "new-1")
	registry, _ := stored(EpisodeRegistryStateKind)
	for _, name := range old {
		if strings.Contains(registry, settledTestKey(name)) {
			t.Fatalf("an alert nobody has observed for ten days is stored with each change, %d bytes", len(registry))
		}
	}
	_, settled := stored(SettledEpisodesStateKind)
	r.observe(later.Add(time.Minute), true, "standing", "new-2")
	if _, got := stored(SettledEpisodesStateKind); got != settled {
		t.Fatalf("a new alert wrote the settled ones again: revision %d after %d", got, settled)
	}
	known := r.states()
	if len(known) != len(old)+3 {
		t.Fatalf("the register has %d alerts, want %d", len(known), len(old)+3)
	}
	r.restart()
	if got := r.states(); !maps.Equal(got, known) {
		t.Fatalf("after a crash the register has %d alerts, want the same %d", len(got), len(known))
	}

	// One comes back: it is reopened, in both documents at once.
	r.observe(later.Add(2*time.Minute), true, "standing", "old-7")
	reopened := r.states()[settledTestKey("old-7")]
	if !strings.HasPrefix(reopened, string(rpc.AlertEpisodeOpen)) || strings.HasSuffix(reopened, strings.Fields(known[settledTestKey("old-7")])[1]) {
		t.Fatalf("a settled alert that came back reads %q, was %q", reopened, known[settledTestKey("old-7")])
	}
	r.restart()
	if got := r.states(); len(got) != len(known) || got[settledTestKey("old-7")] != reopened {
		t.Fatalf("after a crash the alert that came back reads %q of %d, want %q of %d", got[settledTestKey("old-7")], len(got), reopened, len(known))
	}
	if early := persistEvaluation(later.Add(3*time.Minute), true, func(e *EpisodeEvaluation) {
		e.Observations[0].EpisodeKey, e.Observations[0].ObservedAt = settledTestKey("old-8"), persistTestStart
		e.Observations[0].EvidenceAsOf = persistTestStart
	}); true {
		if _, err := r.registry.Apply(t.Context(), early); err == nil {
			t.Fatal("an observation older than a settled alert's last one was taken")
		}
	}
}

// A build that does not know the settled alerts runs on the same store. What
// it says of an alert counts, and the others are found again.
func TestSettledAlertsOutliveAnOlderBuild(t *testing.T) {
	r := newPersistRig(t)
	r.observe(persistTestStart, true, "a", "b")
	r.observe(persistTestStart.Add(time.Minute), false, "a", "b")
	later := persistTestStart.AddDate(0, 0, 10)
	r.observe(later, true, "new")
	before := r.states()

	// The older build opens "a" as one it has never seen.
	older, err := decodeAlertEpisodeRegistryDocument(r.stored(EpisodeRegistryStateKind).JSON)
	if err != nil {
		t.Fatal(err)
	}
	next, _, err := applyAlertEpisodeEvaluation(older, persistEvaluation(later.Add(time.Minute), true, func(e *EpisodeEvaluation) {
		e.Observations[0].EpisodeKey = settledTestKey("a")
	}), alertEpisodeRegistryInactiveLimit)
	if err != nil {
		t.Fatal(err)
	}
	r.writeAsOlder(next)
	r.restart()
	got := r.states()
	if keys := slices.Sorted(maps.Keys(got)); !slices.Equal(keys, slices.Sorted(maps.Keys(before))) {
		t.Fatalf("after the older build the register has %v, want %v", keys, slices.Sorted(maps.Keys(before)))
	}
	if !strings.HasPrefix(got[settledTestKey("a")], string(rpc.AlertEpisodeOpen)) || got[settledTestKey("b")] != before[settledTestKey("b")] {
		t.Fatalf("a reads %q and b %q; want a open, as the older build left it, and b as before", got[settledTestKey("a")], got[settledTestKey("b")])
	}
	r.observe(later.Add(2*time.Minute), true, "a")
	r.restart()
	if after := r.states(); !maps.Equal(after, got) {
		t.Fatalf("a save and a start changed the register from %v to %v", got, after)
	}
}

func (r *persistRig) stored(kind string) corestore.StateDocument {
	r.t.Helper()
	doc, ok, err := r.store.GetStateDocument(r.t.Context(), stateio.DaemonStateScope, kind)
	if err != nil || !ok {
		r.t.Fatalf("stored %s: %t %v", kind, ok, err)
	}
	return doc
}

// writeAsOlder stores document as the registry and nothing else.
func (r *persistRig) writeAsOlder(document alertEpisodeRegistryDocument) {
	r.t.Helper()
	raw, err := json.Marshal(document)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.store.SaveStateDocument(r.t.Context(), time.Time{}, corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope,
		Kind: EpisodeRegistryStateKind, ExpectedRevision: r.stored(EpisodeRegistryStateKind).Revision, JSON: raw}); err != nil {
		r.t.Fatal(err)
	}
}
