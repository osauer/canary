// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

const regimePublicationTestEvery = 5 * time.Minute

// regimePublicationRig commits a run of regime publications the way the
// refresh loop does, one revision after the other.
type regimePublicationRig struct {
	*Server
	t        *testing.T
	revision int64
	at       time.Time
}

func newRegimePublicationRig(t *testing.T) *regimePublicationRig {
	t.Helper()
	return &regimePublicationRig{
		t: t, at: time.Date(2026, 3, 16, 14, 0, 0, 0, time.UTC),
		Server: &Server{coreStore: openRegimeSnapshotTestStore(t), logger: NewLogger(&bytes.Buffer{}, "error")},
	}
}

func (r *regimePublicationRig) snapshot(stage string) *rpc.RegimeSnapshotResult {
	snapshot := regimeSnapshotCacheFixture(r.at, "publication")
	snapshot.Lifecycle.Stage = stage
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	return snapshot
}

// publish commits the next revision after the given pause.
func (r *regimePublicationRig) publish(stage string, pause time.Duration) error {
	r.t.Helper()
	r.revision++
	r.at = r.at.Add(pause)
	snapshot := r.snapshot(stage)
	return r.settleRegimeProjections(r.t.Context(), snapshot, regimecore.SnapshotPublication{
		Revision: r.revision, PublishedAt: r.at, Fingerprint: snapshot.Fingerprint,
	})
}

func (r *regimePublicationRig) mustPublish(stage string, pause time.Duration) {
	r.t.Helper()
	if err := r.publish(stage, pause); err != nil {
		r.t.Fatalf("publish revision %d: %v", r.revision, err)
	}
}

// forge appends a decision event for a revision, stamped at a moment.
func (r *regimePublicationRig) forge(key string, revision int64, at time.Time) {
	r.t.Helper()
	snapshot := r.snapshot(rpc.LifecycleQuiet)
	line := regimecore.BuildDecisionLine(at, snapshot, regimecore.SnapshotPublication{Revision: revision, PublishedAt: at, Fingerprint: snapshot.Fingerprint})
	payload, err := json.Marshal(line)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.coreStore.AppendEvents(r.t.Context(), []corestore.EventInput{{
		ScopeKey: stateio.DaemonStateScope, EventKey: key, Type: regimecore.DecisionEventType,
		Action: stateio.CoreEventActionRecord, Origin: stateio.CoreEventOriginDaemon, OccurredAt: at, PayloadJSON: payload,
	}}); err != nil {
		r.t.Fatal(err)
	}
}

func regimeDecisionTestKey(revision int64) string {
	return fmt.Sprintf("%s:snapshot:%020d", regimecore.DecisionEventType, revision)
}

// A publication records a change and the hourly heartbeat, and skips the rest.
func TestRegimePublicationRecordsChangesAndHeartbeats(t *testing.T) {
	r := newRegimePublicationRig(t)
	stages := []string{rpc.LifecycleQuiet, rpc.LifecycleEarlyWarning}
	for i := range 6 * 12 {
		r.mustPublish(stages[i/18%2], regimePublicationTestEvery)
	}
	journal, err := stateio.LoadAllEvents(t.Context(), r.coreStore, regimecore.DecisionEventType)
	if err != nil {
		t.Fatal(err)
	}
	var recorded []int64
	for _, event := range journal {
		var line regimecore.DecisionLine
		if err := json.Unmarshal(event.PayloadJSON, &line); err != nil {
			t.Fatal(err)
		}
		recorded = append(recorded, line.SnapshotRevision)
	}
	// Changes at 1, 19, 37 and 55, each followed by one heartbeat an hour on.
	if want := []int64{1, 13, 19, 31, 37, 49, 55, 67}; !slices.Equal(recorded, want) {
		t.Fatalf("recorded revisions %v, want %v", recorded, want)
	}

	// A start checks the whole journal and agrees with the last disposition.
	snapshot := r.snapshot(rpc.LifecycleEarlyWarning)
	stored, err := regimecore.ReadProjections(t.Context(), r.coreStore)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := stored.Plan(regimecore.SnapshotPublication{Revision: r.revision, PublishedAt: r.at, Fingerprint: snapshot.Fingerprint})
	if err != nil {
		t.Fatal(err)
	}
	var missing corestore.StateCommit
	if got, err := stored.ProjectDecision(snapshot, plan, true, &missing); err != nil || got != regimecore.DecisionEventSkippedUnchanged || len(missing.Documents)+len(missing.Events) != 0 {
		t.Fatalf("the start check reads disposition %q and would write %+v: %v", got, missing, err)
	}
}

// A pause longer than the heartbeat window, as after a night without a
// gateway, still finds the prior publication's decision.
func TestRegimePublicationAfterALongPauseFindsItsPredecessor(t *testing.T) {
	r := newRegimePublicationRig(t)
	r.mustPublish(rpc.LifecycleQuiet, 0)
	r.mustPublish(rpc.LifecycleQuiet, regimePublicationTestEvery) // skipped: its anchor is revision 1
	r.mustPublish(rpc.LifecycleQuiet, 60*time.Hour)
	r.mustPublish(rpc.LifecycleEarlyWarning, 60*time.Hour)
}

func TestRegimePublicationRefusals(t *testing.T) {
	for _, tt := range []struct {
		name  string
		start int // publications before the forged event
		forge func(r *regimePublicationRig)
		want  string
	}{
		{"revision ahead of the snapshot", 3, func(r *regimePublicationRig) {
			r.forge(regimeDecisionTestKey(9), 9, r.at.Add(time.Minute))
		}, "ahead of snapshot revision 4"},
		{"decision of this revision at another time", 3, func(r *regimePublicationRig) {
			r.forge(regimeDecisionTestKey(4), 4, r.at.Add(time.Minute))
		}, "publication time mismatch"},
		{"decision of this revision stamped long ago", 3, func(r *regimePublicationRig) {
			r.forge(regimeDecisionTestKey(4), 4, r.at.Add(-48*time.Hour))
		}, "publication time mismatch"},
		{"decision for a revision that recorded none", 3, func(r *regimePublicationRig) {
			r.forge(regimeDecisionTestKey(3), 3, r.at.Add(-48*time.Hour))
		}, "receipted skipped regime decision event exists"},
		{"two decisions for the prior revision", 1, func(r *regimePublicationRig) {
			r.forge("loose", 1, r.at)
		}, "multiple regime decision events"},
		{"old decisions without a snapshot", 0, func(r *regimePublicationRig) {
			r.forge(regimeDecisionTestKey(5), 5, r.at.Add(-48*time.Hour))
		}, "ahead of snapshot revision 1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newRegimePublicationRig(t)
			for range tt.start {
				r.mustPublish(rpc.LifecycleQuiet, regimePublicationTestEvery)
			}
			tt.forge(r)
			if err := r.publish(rpc.LifecycleQuiet, regimePublicationTestEvery); err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Fatalf("publication err=%v, want %q", err, tt.want)
			}
		})
	}
}
