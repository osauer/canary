// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package alertshadow

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

var persistTestStart = time.Date(2026, 8, 10, 12, 0, 0, 0, time.UTC)

// persistRig drives one registry on a real store and counts its writes by the
// document's revision.
type persistRig struct {
	t        *testing.T
	path     string
	store    *corestore.Store
	registry *EpisodeRegistry
}

func newPersistRig(t *testing.T) *persistRig {
	t.Helper()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	r := &persistRig{t: t, path: filepath.Join(dir, "daemon.db")}
	r.restart()
	t.Cleanup(func() { _ = r.store.Close() })
	return r
}

// restart opens the registry from the store alone, as a daemon start after a
// crash does: whatever was only in memory is gone.
func (r *persistRig) restart() {
	r.t.Helper()
	if r.store != nil {
		if err := r.store.Close(); err != nil {
			r.t.Fatal(err)
		}
	}
	store, err := corestore.Open(r.t.Context(), corestore.Options{Path: r.path})
	if err != nil {
		r.t.Fatal(err)
	}
	r.store = store
	if r.registry, err = NewEpisodeRegistry(r.t.Context(), store); err != nil {
		r.t.Fatal(err)
	}
}

func (r *persistRig) writes() int64 {
	r.t.Helper()
	doc, ok, err := r.store.GetStateDocument(r.t.Context(), stateio.DaemonStateScope, EpisodeRegistryStateKind)
	if err != nil {
		r.t.Fatal(err)
	}
	if !ok {
		return 0
	}
	return doc.Revision
}

func persistTestAuthority() string {
	authority, err := rpc.BuildAlertAuthorityScope("DU-PERSIST", rpc.AccountModePaper)
	if err != nil {
		panic(err)
	}
	return authority
}

func persistTestFingerprint(seed string) string {
	fingerprint, err := alertShadowFingerprint(seed)
	if err != nil {
		panic(err)
	}
	return fingerprint
}

// persistEvaluation is one complete stress evaluation at a moment. edit
// changes it before it is applied.
func persistEvaluation(at time.Time, active bool, edit func(*EpisodeEvaluation)) EpisodeEvaluation {
	episode, err := rpc.BuildAlertEpisodeKey(rpc.AlertSourceStress, rpc.AlertKindPortfolioRisk, "persist")
	if err != nil {
		panic(err)
	}
	evaluation := EpisodeEvaluation{
		AuthorityScope: persistTestAuthority(), AsOf: at,
		Coverage: rpc.AlertCoverage{
			State: rpc.AlertCoverageComplete, Freshness: rpc.AlertCoverageCurrent, AsOf: at,
			ExpectedSources: []rpc.AlertSource{rpc.AlertSourceStress}, CoveredSources: []rpc.AlertSource{rpc.AlertSourceStress},
		},
		OpportunitySources: []rpc.AlertSource{rpc.AlertSourceStress},
		SourceStates: []alertEpisodeRegistrySourceState{{
			Source: rpc.AlertSourceStress, Status: alertShadowStatusCurrent, Reason: alertShadowReasonCurrent,
			InputAsOf: at, ObservedAt: at, EvidenceAsOf: at, EvidenceHealth: rpc.AlertEvidenceCurrent,
			Covered: true, FreshUntil: at.Add(alertShadowStressSilenceHorizon),
		}},
		CursorKind: alertShadowCursorStress,
		Cursor:     alertShadowInputCursor{AsOf: at, Fingerprint: persistTestFingerprint(at.String())},
		Observations: []EpisodeObservation{{
			EpisodeKey: episode, Source: rpc.AlertSourceStress, Kind: rpc.AlertKindPortfolioRisk,
			PresentationCode: rpc.AlertPresentationPortfolioStress, Active: active, Severity: rpc.AlertSeverityWatch,
			EvidenceFingerprint: persistTestFingerprint("evidence"), EvidenceHealth: rpc.AlertEvidenceCurrent,
			Destination: rpc.AlertDestinationAlerts, EvidenceAsOf: at, ObservedAt: at,
			PolicyFingerprint: persistTestFingerprint("policy"), ProducerDecisionReason: "classified_active",
		}},
	}
	if edit != nil {
		edit(&evaluation)
	}
	return evaluation
}

func (r *persistRig) apply(evaluation EpisodeEvaluation) rpc.AlertCandidateSnapshot {
	r.t.Helper()
	snapshot, err := r.registry.Apply(r.t.Context(), evaluation)
	if err != nil {
		r.t.Fatalf("apply at %s: %v", evaluation.AsOf.Format(time.TimeOnly), err)
	}
	return snapshot
}

// only returns the snapshot's single candidate.
func (r *persistRig) only(snapshot rpc.AlertCandidateSnapshot) rpc.AlertCandidate {
	r.t.Helper()
	if len(snapshot.Candidates) != 1 {
		r.t.Fatalf("candidates = %+v, want one", snapshot.Candidates)
	}
	return snapshot.Candidates[0]
}

// An evaluation in which only time moved is not a change: it reaches SQLite
// with the next interval write, whether the condition is active, absent or
// held on degraded evidence. Neither is new evidence for an alert that stands
// as it stood: a producer hashes the figures behind it, and they move with
// every price.
func TestRegistryWritesOnceWhileOnlyTimeAdvances(t *testing.T) {
	held := func(evaluation *EpisodeEvaluation) {
		evaluation.Coverage.State, evaluation.Coverage.CoveredSources = rpc.AlertCoverageUnavailable, []rpc.AlertSource{}
		evaluation.Coverage.Freshness = rpc.AlertCoverageUnknown
		state := &evaluation.SourceStates[0]
		state.Status, state.Reason, state.Covered = StatusPartial, alertShadowReasonInputHealthNotOK, false
		state.EvidenceHealth = rpc.AlertEvidencePartial
		evaluation.Observations[0].EvidenceHealth = rpc.AlertEvidencePartial
	}
	omitted := func(evaluation *EpisodeEvaluation) { evaluation.Observations = []EpisodeObservation{} }
	for _, tt := range []struct {
		name  string
		open  bool // an episode is open before the count starts
		later bool // what the repeated evaluations observe
		edit  func(*EpisodeEvaluation)
	}{
		{"active", true, true, nil},
		{"active on moving evidence", true, true, func(evaluation *EpisodeEvaluation) {
			evaluation.Observations[0].EvidenceFingerprint = persistTestFingerprint("figures at " + evaluation.AsOf.String())
		}},
		{"no condition", false, false, nil},
		{"held on degraded evidence", true, false, held},
		{"omitted", true, false, omitted},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newPersistRig(t)
			at := persistTestStart
			if tt.open {
				r.apply(persistEvaluation(at, true, nil))
			}
			at = at.Add(time.Second)
			r.apply(persistEvaluation(at, tt.later, tt.edit))
			before := r.writes()
			for range 100 {
				at = at.Add(2 * time.Second)
				r.apply(persistEvaluation(at, tt.later, tt.edit))
			}
			if got := r.writes() - before; got != 0 {
				t.Fatalf("100 evaluations inside the interval wrote %d times, want none", got)
			}
			// An evaluation every half minute through most of an hour, as the
			// daemon makes them, is still nothing to store.
			for range 100 {
				at = at.Add(30 * time.Second)
				r.apply(persistEvaluation(at, tt.later, tt.edit))
			}
			if got := r.writes() - before; got != 0 {
				t.Fatalf("50 minutes in which only time moved wrote %d times, want none", got)
			}
			// The interval still flushes the clocks and counters.
			r.apply(persistEvaluation(at.Add(EpisodeIdlePersistInterval), tt.later, tt.edit))
			if got := r.writes() - before; got != 1 {
				t.Fatalf("the interval wrote %d times, want once", got)
			}
			r.restart()
			durable, ok, err := r.registry.scopeState(persistTestAuthority())
			if err != nil || !ok {
				t.Fatalf("durable scope: ok=%v err=%v", ok, err)
			}
			if !durable.AsOf.Equal(at.Add(EpisodeIdlePersistInterval)) || durable.Metrics.Evaluations < 202 {
				t.Fatalf("the interval write kept as_of %s and %d evaluations", durable.AsOf, durable.Metrics.Evaluations)
			}
		})
	}
}

// Each change a restart must not lose is durable before Apply returns.
func TestRegistryWritesEachMaterialChangeAtOnce(t *testing.T) {
	observation := func(change func(*EpisodeObservation)) func(*EpisodeEvaluation) {
		return func(evaluation *EpisodeEvaluation) { change(&evaluation.Observations[0]) }
	}
	for _, tt := range []struct {
		name   string
		active bool
		edit   func(*EpisodeEvaluation)
	}{
		{"recovered", false, nil},
		{"escalated", true, observation(func(o *EpisodeObservation) { o.EscalationFingerprint = persistTestFingerprint("escalation") })},
		{"severity", true, observation(func(o *EpisodeObservation) { o.Severity = rpc.AlertSeverityAct })},
		{"evidence health", true, observation(func(o *EpisodeObservation) { o.EvidenceHealth = rpc.AlertEvidenceStale })},
		{"destination", true, observation(func(o *EpisodeObservation) { o.Destination = rpc.AlertDestinationMonitor })},
		{"policy fingerprint", true, observation(func(o *EpisodeObservation) { o.PolicyFingerprint = persistTestFingerprint("other policy") })},
		{"producer reason", true, observation(func(o *EpisodeObservation) { o.ProducerDecisionReason = "classified_other" })},
		{"registry reason", true, func(evaluation *EpisodeEvaluation) { evaluation.Observations = []EpisodeObservation{} }},
		{"source status", true, func(evaluation *EpisodeEvaluation) {
			evaluation.SourceStates[0].Status = StatusPartial
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := newPersistRig(t)
			r.apply(persistEvaluation(persistTestStart, true, nil))
			r.apply(persistEvaluation(persistTestStart.Add(time.Second), true, nil))
			before := r.writes()
			r.apply(persistEvaluation(persistTestStart.Add(2*time.Second), tt.active, tt.edit))
			if got := r.writes() - before; got != 1 {
				t.Fatalf("the change wrote %d times, want once", got)
			}
			want, _, err := r.registry.scopeState(persistTestAuthority())
			if err != nil {
				t.Fatal(err)
			}
			r.restart()
			got, _, err := r.registry.scopeState(persistTestAuthority())
			if err != nil {
				t.Fatal(err)
			}
			if got.Episodes[0] != want.Episodes[0] {
				t.Fatalf("after a crash the episode is %+v, want %+v", got.Episodes[0], want.Episodes[0])
			}
		})
	}
}

// A crash between interval writes loses clocks and counters, never a
// transition: the episode keeps its occurrence, and the lifecycle continues
// where it stood.
func TestRegistryKeepsEveryTransitionAcrossCrashes(t *testing.T) {
	r := newPersistRig(t)
	at := persistTestStart
	step := func(active bool, edit func(*EpisodeEvaluation)) rpc.AlertCandidate {
		t.Helper()
		at = at.Add(time.Second)
		candidate := r.only(r.apply(persistEvaluation(at, active, edit)))
		// Unwritten refreshes follow every transition, then the crash.
		for range 3 {
			at = at.Add(time.Second)
			r.apply(persistEvaluation(at, active, edit))
		}
		r.restart()
		return candidate
	}
	escalate := func(evaluation *EpisodeEvaluation) {
		evaluation.Observations[0].EscalationFingerprint = persistTestFingerprint("escalation")
	}
	opened := step(true, nil)
	refreshed := step(true, nil)
	if refreshed.OccurrenceKey != opened.OccurrenceKey || refreshed.StateChangedAt != opened.StateChangedAt {
		t.Fatalf("a restart re-announced an open episode: %+v then %+v", opened, refreshed)
	}
	escalated := step(true, escalate)
	if escalated.State != rpc.AlertEpisodeEscalated || escalated.OccurrenceKey == opened.OccurrenceKey {
		t.Fatalf("escalation = %+v", escalated)
	}
	if again := step(true, escalate); again.OccurrenceKey != escalated.OccurrenceKey {
		t.Fatalf("a restart repeated the escalation: %+v", again)
	}
	if recovered := step(false, nil); recovered.State != rpc.AlertEpisodeRecovered || recovered.OccurrenceKey != escalated.OccurrenceKey {
		t.Fatalf("recovery = %+v", recovered)
	}
	reopened := step(true, nil)
	if reopened.State != rpc.AlertEpisodeOpen || reopened.OccurrenceKey == escalated.OccurrenceKey {
		t.Fatalf("reopening = %+v", reopened)
	}
	if last := step(true, nil); last.OccurrenceKey != reopened.OccurrenceKey {
		t.Fatalf("a restart reopened the episode again: %+v", last)
	}
}

// After a crash the durable clocks are up to one interval behind the last
// observation. Every transition wrote its own clock, so an observation from
// before the last transition is still refused, and one from the unwritten
// span can only refresh what is there: neither reopens, escalates nor mints
// an occurrence.
func TestRegistryReplayAfterACrashChangesNothing(t *testing.T) {
	first := persistTestFingerprint("first escalation")
	second := persistTestFingerprint("second escalation")
	escalation := func(fingerprint string) func(*EpisodeEvaluation) {
		return func(evaluation *EpisodeEvaluation) { evaluation.Observations[0].EscalationFingerprint = fingerprint }
	}
	type event struct {
		active bool
		edit   func(*EpisodeEvaluation)
	}
	for _, tt := range []struct {
		name    string
		history []event
	}{
		{"active before a recovery", []event{{true, nil}, {true, nil}, {false, nil}, {false, nil}, {false, nil}}},
		{"recovery before a reopening", []event{{true, nil}, {false, nil}, {true, nil}, {true, nil}, {true, nil}}},
		{"earlier escalation", []event{{true, escalation(first)}, {true, escalation(first)}, {true, escalation(second)}, {true, escalation(second)}, {true, nil}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for replayed := range tt.history {
				r := newPersistRig(t)
				at := func(i int) time.Time { return persistTestStart.Add(time.Duration(i) * time.Minute / 2) }
				for i, e := range tt.history {
					r.apply(persistEvaluation(at(i), e.active, e.edit))
				}
				before, _, err := r.registry.scopeState(persistTestAuthority())
				if err != nil {
					t.Fatal(err)
				}
				r.restart()
				// The evaluation runs now; the observation in it is the old one.
				now := at(len(tt.history))
				e := tt.history[replayed]
				old := persistEvaluation(at(replayed), e.active, e.edit).Observations[0]
				evaluation := persistEvaluation(now, e.active, e.edit)
				evaluation.Observations[0] = old
				snapshot, err := r.registry.Apply(t.Context(), evaluation)
				if err != nil && !strings.Contains(err.Error(), "out of order") {
					t.Fatalf("replaying observation %d: %v", replayed, err)
				}
				if err == nil && len(snapshot.Candidates) == 1 && snapshot.Candidates[0].OccurrenceKey != before.Episodes[0].OccurrenceKey {
					t.Fatalf("replaying observation %d announced a new occurrence", replayed)
				}
				after, _, err := r.registry.scopeState(persistTestAuthority())
				if err != nil {
					t.Fatal(err)
				}
				got, want := after.Episodes[0], before.Episodes[0]
				if got.State != want.State || got.OccurrenceKey != want.OccurrenceKey || !got.StateChangedAt.Equal(want.StateChangedAt) ||
					got.LastEscalationFingerprint != want.LastEscalationFingerprint {
					t.Fatalf("replaying observation %d changed the episode to %+v, want %+v", replayed, got, want)
				}
			}
		})
	}
}

// The producer stamps each observation with its own clock, so a replayed
// input is judged by the input cursor, which after a crash is as old as the
// last write. An input already applied inside the unwritten span is applied
// again and must announce nothing.
func TestProducerReplayAfterACrashAnnouncesNothing(t *testing.T) {
	r := newPersistRig(t)
	scope, err := NewBrokerScope(stateio.BrokerScope{Account: "DU-PERSIST", Mode: rpc.AccountModePaper})
	if err != nil {
		t.Fatal(err)
	}
	clock := persistTestStart
	composer := func() *Composer {
		c := NewComposer(r.registry)
		c.SetNowForTest(func() time.Time { return clock })
		return c
	}
	stress := func(at time.Time) rpc.StressResult {
		relevant := true
		health := make([]rpc.SourceHealth, 0, 3)
		for _, source := range []string{"account", "positions", "regime"} {
			health = append(health, rpc.SourceHealth{Source: source, Status: rpc.SourceStatusOK, AsOf: at,
				Fingerprint: &rpc.Fingerprint{Version: "test", Key: persistTestFingerprint(source)}})
		}
		return rpc.StressResult{
			AsOf: at, Severity: risk.SeverityAct, Action: "defend", InputHealth: "ok", PortfolioAlertRelevant: &relevant,
			SourceHealth:      health,
			Fingerprint:       rpc.Fingerprint{Version: rpc.StressFingerprintVersion, Key: persistTestFingerprint("stress")},
			PolicyFingerprint: rpc.Fingerprint{Version: risk.StressPolicyFingerprintVersion, Key: persistTestFingerprint("stress policy")},
		}
	}
	observe := func(c *Composer, inputAt time.Time) rpc.AlertCandidate {
		t.Helper()
		snapshot, err := c.ObserveStress(t.Context(), scope, stress(inputAt))
		if err != nil {
			t.Fatalf("observe input of %s at %s: %v", inputAt.Format(time.TimeOnly), clock.Format(time.TimeOnly), err)
		}
		return r.only(snapshot)
	}
	running := composer()
	opened := observe(running, clock)
	for range 4 {
		clock = clock.Add(time.Minute)
		observe(running, clock)
	}
	replayed := clock.Add(-2 * time.Minute)
	writes := r.writes()
	r.restart()
	clock = clock.Add(10 * time.Second)
	for range 2 {
		again := observe(composer(), replayed)
		if again.OccurrenceKey != opened.OccurrenceKey || !again.StateChangedAt.Equal(opened.StateChangedAt) {
			t.Fatalf("a replayed input announced the episode again: %+v, opened as %+v", again, opened)
		}
		clock = clock.Add(time.Second)
	}
	if writes != 1 {
		t.Fatalf("five identical observations wrote %d times, want once", writes)
	}
}

// A duplicate input is only counted: however long after the last evaluation it
// comes, it makes no save due. The stop stores the count.
func TestADuplicateInputWaitsForTheStop(t *testing.T) {
	r := newPersistRig(t)
	r.apply(persistEvaluation(persistTestStart, true, nil))
	r.apply(persistEvaluation(persistTestStart.Add(time.Second), true, nil))
	before := r.writes()
	for i := range 3 {
		at := persistTestStart.Add(time.Duration(i+1) * 2 * EpisodeIdlePersistInterval)
		if err := r.registry.RecordInputDisposition(t.Context(), persistTestAuthority(), at, []rpc.AlertSource{rpc.AlertSourceStress}, DispositionDuplicate); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.writes(); got != before {
		t.Fatalf("duplicate inputs wrote %d times", got-before)
	}
	if err := r.store.SaveHeldDocuments(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.restart()
	durable, _, err := r.registry.scopeState(persistTestAuthority())
	if err != nil {
		t.Fatal(err)
	}
	if got := alertShadowDurableSourceMetric(&durable.Metrics, rpc.AlertSourceStress).DuplicateInputs; got != 3 {
		t.Fatalf("after the stop %d duplicate inputs are counted, want 3", got)
	}
}
