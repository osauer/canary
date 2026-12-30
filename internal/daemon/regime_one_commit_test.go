// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// commits is how many commits the store has made.
func (r *outageFloorRig) commits() int64 {
	r.t.Helper()
	head, err := r.coreStore.AuthorityHead(r.t.Context())
	if err != nil {
		r.t.Fatal(err)
	}
	return head.HeadGeneration
}

func (r *outageFloorRig) decisions() int {
	r.t.Helper()
	events, err := stateio.LoadAllEvents(r.t.Context(), r.coreStore, regimecore.DecisionEventType)
	if err != nil {
		r.t.Fatal(err)
	}
	return len(events)
}

// The snapshot, the four documents derived from it and the decision it
// records reach the disk together.
func TestRegimePublicationIsOneCommit(t *testing.T) {
	r := newOutageFloorRig(t)
	for _, step := range []struct {
		stage     string
		decisions int
	}{
		{rpc.LifecycleQuiet, 1},
		{rpc.LifecycleQuiet, 1}, // unchanged within the hour: no decision
		{rpc.LifecycleEarlyWarning, 2},
	} {
		before := r.commits()
		r.publish(outageFloorSnapshot(step.stage))
		if got := r.commits() - before; got != 1 {
			t.Errorf("publication %d took %d commits, want 1", len(r.published), got)
		}
		if got := r.decisions(); got != step.decisions {
			t.Errorf("publication %d left %d decisions, want %d", len(r.published), got, step.decisions)
		}
	}
	before := r.commits()
	r.restart()
	if got := r.commits() - before; got != 0 {
		t.Errorf("a start on a complete publication took %d commits, want none", got)
	}
}

// interruptedProjections are the real projections of a snapshot, cut off where
// the test says.
type interruptedProjections struct {
	*regimeProjections
	project func(*corestore.StateCommit)
	install error
}

func (p interruptedProjections) Project(publication regimecore.SnapshotPublication) (corestore.StateCommit, error) {
	commit, err := p.regimeProjections.Project(publication)
	if err == nil && p.project != nil {
		p.project(&commit)
	}
	return commit, err
}

func (p interruptedProjections) Install(ctx context.Context, publication regimecore.SnapshotPublication) error {
	if p.install != nil {
		return p.install
	}
	return p.regimeProjections.Install(ctx, publication)
}

// interrupt runs one refresh whose commit or install is cut off.
func (r *outageFloorRig) interrupt(snapshot *rpc.RegimeSnapshotResult, project func(*corestore.StateCommit), install error) {
	r.t.Helper()
	cache := r.regime.regimeSnapshots
	cache.InvalidateForDependencyPublication()
	if !cache.StartRefreshAhead(func(context.Context) (*rpc.RegimeSnapshotResult, bool, regimecore.SnapshotPrepareFunc, error) {
		return snapshot, true, func(ctx context.Context) (regimecore.SnapshotProjections, error) {
			projections, err := r.prepareRegimeProjections(ctx, snapshot, nil)
			return interruptedProjections{projections, project, install}, err
		}, nil
	}, time.Second) {
		r.t.Fatal("the refresh did not start")
	}
	cache.Wait()
}

// documents is everything a publication writes, as it is stored.
func (r *outageFloorRig) documents() map[string]corestore.StateDocument {
	r.t.Helper()
	out := map[string]corestore.StateDocument{}
	for kind, scope := range map[string]string{
		regimecore.SnapshotStateKind:             stateio.DaemonStateScope,
		"regime_streaks.current.v1":              "market/regime/streaks",
		stateKindRulesRegimeStage:                stateio.DaemonStateScope,
		"regime_snapshot.decision_projection.v1": stateio.DaemonStateScope,
		"regime_snapshot.projections.v1":         stateio.DaemonStateScope,
	} {
		doc, ok, err := r.coreStore.GetStateDocument(r.t.Context(), scope, kind)
		if err != nil || !ok {
			r.t.Fatalf("%s: stored=%v err=%v", kind, ok, err)
		}
		out[kind] = doc
	}
	return out
}

// A crash before the commit leaves the publication before it whole: none of
// the new one is stored, a start has nothing to repair, and the daemon that
// went on instead serves what it had and publishes again.
func TestRegimeCrashBeforeTheCommitLeavesThePublicationBefore(t *testing.T) {
	r := newOutageFloorRig(t)
	r.publish(outageFloorSnapshot(rpc.LifecycleQuiet))
	documents, decisions, commits := r.documents(), r.decisions(), r.commits()

	// The last document cannot be written, after all others were.
	r.interrupt(outageFloorSnapshot(rpc.LifecycleConfirmedStress), func(commit *corestore.StateCommit) {
		commit.Documents[len(commit.Documents)-1].ExpectedRevision = 0
	}, nil)
	if got := r.documents(); !reflect.DeepEqual(got, documents) || r.decisions() != decisions || r.commits() != commits {
		t.Fatalf("a commit that failed left something behind:\n%+v\nwant\n%+v", got, documents)
	}
	view, err := r.regime.regimeSnapshots.Current()
	if err != nil || view.Revision != 1 || view.Health.FailureCode != rpc.RegimeAuthorityFailurePublishFailed || !view.Health.LastSuccessAt.Equal(r.published[0].PublishedAt) {
		t.Fatalf("the cache holds revision %d with %+v (%v), want the first publication at its own time and the failure", view.Revision, view.Health, err)
	}
	if pending, _ := r.regime.regimeSnapshots.ProjectionFailure(); pending {
		t.Fatal("nothing was committed, so nothing is owed")
	}
	r.latch("after the failed commit", risk.RegimeBucketCalm, rpc.LifecycleQuiet, 1)

	r.restart()
	if r.commits() != commits {
		t.Fatal("a start repaired a publication that was whole")
	}
	r.publish(outageFloorSnapshot(rpc.LifecycleConfirmedStress))
	r.latch("the next publication", risk.RegimeBucketConfirmed, rpc.LifecycleConfirmedStress, 2)
}

// A crash after the commit has lost nothing: a start serves the publication
// with the stage and the decision it carried, and writes nothing. The daemon
// that lives on holds the snapshot back until a repair has read them.
func TestRegimeCrashAfterTheCommitLosesNothing(t *testing.T) {
	r := newOutageFloorRig(t)
	r.publish(outageFloorSnapshot(rpc.LifecycleQuiet))
	r.interrupt(outageFloorSnapshot(rpc.LifecycleConfirmedStress), nil, errors.New("stopped before the install"))
	publication, _, err := r.regime.regimeSnapshots.Publication()
	if err != nil || publication.Revision != 2 {
		t.Fatalf("publication %+v err=%v, want the committed second one", publication, err)
	}
	r.published = append(r.published, publication)
	r.latch("the rules before the install", risk.RegimeBucketCalm, rpc.LifecycleQuiet, 1)

	commits := r.commits()
	if err := r.repairRegimeSnapshotProjections(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.latch("the repair in the same process", risk.RegimeBucketConfirmed, rpc.LifecycleConfirmedStress, 2)
	r.restart()
	r.latch("a start after the crash", risk.RegimeBucketConfirmed, rpc.LifecycleConfirmedStress, 2)
	if r.commits() != commits || r.decisions() != 2 {
		t.Fatalf("%d commits after a complete one, %d decisions; want none and 2", r.commits()-commits, r.decisions())
	}
	r.publish(outageFloorSnapshot(rpc.LifecycleQuiet))
}

// A build that committed the projections one after the other can have stopped
// after any of them. A start adds what is missing in one commit.
func TestStartCompletesAPublicationAnEarlierBuildLeftHalfWay(t *testing.T) {
	const steps = 6 // the snapshot, streaks, stage, decision marker, decision, receipt
	for stored := 1; stored <= steps; stored++ {
		r := newOutageFloorRig(t)
		r.publish(outageFloorSnapshot(rpc.LifecycleQuiet))
		snapshot := outageFloorSnapshot(rpc.LifecycleConfirmedStress)
		raw, _, err := regimecore.EncodeSnapshotDocument(snapshot)
		if err != nil {
			t.Fatal(err)
		}
		doc, err := r.coreStore.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{
			ScopeKey: stateio.DaemonStateScope, Kind: regimecore.SnapshotStateKind, ExpectedRevision: 1, JSON: raw,
		})
		if err != nil {
			t.Fatal(err)
		}
		publication := regimecore.SnapshotPublication{Revision: doc.Revision, PublishedAt: doc.UpdatedAt.UTC(), Fingerprint: snapshot.Fingerprint}
		r.published = append(r.published, publication)
		projections, err := r.prepareRegimeProjections(t.Context(), snapshot, nil)
		if err != nil {
			t.Fatal(err)
		}
		all, err := projections.Project(publication)
		if err != nil || len(all.Documents) != 4 || len(all.Events) != 1 {
			t.Fatalf("a publication derives %d documents and %d events: %v", len(all.Documents), len(all.Events), err)
		}
		one := func(i int) corestore.StateCommit { return corestore.StateCommit{Documents: all.Documents[i : i+1]} }
		for _, step := range []corestore.StateCommit{one(0), one(1), one(2), {Events: all.Events}, one(3)}[:stored-1] {
			if _, err := r.coreStore.SaveStateDocuments(t.Context(), step, nil); err != nil {
				t.Fatal(err)
			}
		}

		commits, want := r.commits(), int64(1)
		if stored == steps {
			want = 0
		}
		r.restart()
		r.latch("the start", risk.RegimeBucketConfirmed, rpc.LifecycleConfirmedStress, 2)
		if got := r.commits() - commits; got != want || r.decisions() != 2 {
			t.Errorf("after %d of %d steps the start took %d commits, want %d; %d decisions, want 2", stored, steps, got, want, r.decisions())
		}
		r.publish(outageFloorSnapshot(rpc.LifecycleQuiet))
	}
}

// A commit that is stored but could not be vouched for blocks the store. The
// rules keep the stage before it until the store is proven, and then read the
// new one without another write.
func TestRegimePublicationWithoutAVouchedCommitWaitsForTheStore(t *testing.T) {
	var fail atomic.Bool
	core, err := corestore.Open(t.Context(), corestore.Options{
		Path: filepath.Join(privateTestDir(t), "daemon.db"),
		CommitObserver: func(corestore.AuthorityHead) error {
			if fail.Load() {
				return errors.New("synthetic watermark failure")
			}
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = core.Close() })
	if err := initializeFreshDaemonState(t.Context(), core); err != nil {
		t.Fatal(err)
	}
	r := &outageFloorRig{t: t, Server: &Server{coreStore: core}}
	r.restart()
	r.publish(outageFloorSnapshot(rpc.LifecycleQuiet))

	fail.Store(true)
	r.interrupt(outageFloorSnapshot(rpc.LifecycleConfirmedStress), nil, nil)
	publication, _, err := r.regime.regimeSnapshots.Publication()
	pending, _ := r.regime.regimeSnapshots.ProjectionFailure()
	if err != nil || publication.Revision != 2 || !pending {
		t.Fatalf("publication %+v, pending %v, err=%v; want the stored second one held back", publication, pending, err)
	}
	r.published = append(r.published, publication)
	if err := r.repairRegimeSnapshotProjections(t.Context()); !errors.Is(err, corestore.ErrBlocked) {
		t.Fatalf("a repair on a blocked store: %v", err)
	}
	r.latch("while the store is blocked", risk.RegimeBucketCalm, rpc.LifecycleQuiet, 1)

	fail.Store(false)
	if ok, err := core.RecoverTransientHeadWatermark(t.Context()); err != nil || !ok {
		t.Fatalf("recover the store: %v %v", ok, err)
	}
	commits := r.commits()
	if err := r.repairRegimeSnapshotProjections(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.latch("after the store was proven", risk.RegimeBucketConfirmed, rpc.LifecycleConfirmedStress, 2)
	if r.commits() != commits {
		t.Fatal("the repair wrote what was stored")
	}
	r.publish(outageFloorSnapshot(rpc.LifecycleQuiet))
}
