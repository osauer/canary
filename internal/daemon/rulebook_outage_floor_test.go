// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/config"
	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/risk"
	"github.com/osauer/canary/v5/internal/rpc"
)

// outageFloorRig publishes regime snapshots the way the daemon does: the
// snapshot cache commits each one to the store together with its projections.
type outageFloorRig struct {
	*Server
	t         *testing.T
	published []regimecore.SnapshotPublication
}

func newOutageFloorRig(t *testing.T) *outageFloorRig {
	t.Helper()
	store := openRegimeSnapshotTestStore(t)
	if err := initializeFreshDaemonState(t.Context(), store); err != nil {
		t.Fatal(err)
	}
	r := &outageFloorRig{t: t, Server: &Server{coreStore: store}}
	r.restart()
	return r
}

func (r *outageFloorRig) start() error {
	r.Server = &Server{coreStore: r.coreStore, logger: NewLogger(&bytes.Buffer{}, "error")}
	if err := r.bindRulesRegimeStage(r.t.Context(), r.coreStore); err != nil {
		return err
	}
	return r.attachRegimeSnapshotAuthority(r.t.Context(), r.t.Context())
}

func (r *outageFloorRig) restart() {
	r.t.Helper()
	if err := r.start(); err != nil {
		r.t.Fatalf("start: %v", err)
	}
}

func (r *outageFloorRig) publish(snapshot *rpc.RegimeSnapshotResult) {
	r.t.Helper()
	cache := r.regime.regimeSnapshots
	previous, _ := cache.Held()
	cache.InvalidateForDependencyPublication()
	started := cache.StartRefreshAhead(func(context.Context) (*rpc.RegimeSnapshotResult, bool, regimecore.SnapshotPrepareFunc, error) {
		return snapshot, true, func(ctx context.Context) (regimecore.SnapshotProjections, error) {
			return r.prepareRegimeProjections(ctx, snapshot, nil)
		}, nil
	}, time.Second)
	cache.Wait()
	if publication, _, err := cache.Publication(); err == nil && publication.Revision > previous {
		r.published = append(r.published, publication)
	}
	view, err := cache.Current()
	if pending, _ := cache.ProjectionFailure(); !started || err != nil || pending || view.Revision != int64(len(r.published)) {
		r.t.Fatalf("publication %d: started=%v revision=%d projections pending=%v health=%+v err=%v",
			len(r.published), started, view.Revision, pending, view.Health, err)
	}
	r.earlierBuildAccepts(snapshot)
}

func (r *outageFloorRig) stored() (rulesRegimeStageState, corestore.StateDocument) {
	r.t.Helper()
	doc, ok, err := r.coreStore.GetStateDocument(r.t.Context(), stateio.DaemonStateScope, stateKindRulesRegimeStage)
	if err != nil || !ok {
		r.t.Fatalf("read the stored latch: ok=%v err=%v", ok, err)
	}
	state, err := decodeRulesRegimeStageState(doc.JSON)
	if err != nil {
		r.t.Fatal(err)
	}
	return state, doc
}

func (r *outageFloorRig) store(state rulesRegimeStageState) {
	r.t.Helper()
	_, doc := r.stored()
	raw, err := json.Marshal(state)
	if err != nil {
		r.t.Fatal(err)
	}
	if _, err := r.coreStore.CompareAndSwapStateDocument(r.t.Context(), corestore.StateDocumentCAS{
		ScopeKey: stateio.DaemonStateScope, Kind: stateKindRulesRegimeStage, ExpectedRevision: doc.Revision, JSON: raw,
	}); err != nil {
		r.t.Fatal(err)
	}
}

// projectionBeforeTheFloor is the projection v4.6.3 and the first builds of
// v5 store and, at every start, compare the stored latch with. Keep it as it
// is: it stands for builds already released.
func projectionBeforeTheFloor(base rulesRegimeStageState, snapshot *rpc.RegimeSnapshotResult, publication regimecore.SnapshotPublication) rulesRegimeStageState {
	base = base.withoutProjectionHistory()
	next := base
	next.Version = rulesRegimeStageStateVer
	if snapshot.TapeSessionState != rpc.TapeSessionClosedDate {
		if bucket := bucketRegimeStage(snapshot.Lifecycle.Stage); bucket != "" {
			next.Bucket = bucket
			next.Stage = snapshot.Lifecycle.Stage
			next.AsOf = publication.PublishedAt.UTC()
		}
	}
	next.publication = publication
	next.previousPresent = true
	next.previousBucket = base.Bucket
	next.previousStage = base.Stage
	next.previousAsOf = base.AsOf
	next.previous = base.publication
	return next
}

// earlierBuildAccepts runs the check with which an earlier build starts on
// the stored latch. Should it fail, going back to that build would leave a
// daemon that does not start.
func (r *outageFloorRig) earlierBuildAccepts(snapshot *rpc.RegimeSnapshotResult) {
	r.t.Helper()
	state, _ := r.stored()
	if want := projectionBeforeTheFloor(state.previousState(), snapshot, state.publication); !equalRulesRegimeStageState(state, want) {
		r.t.Fatalf("an earlier build refuses to start on the stored latch\n stored %+v\n expects %+v", state, want)
	}
}

// latch asserts what the rules read: the bucket, the stage it stands for and
// the publication that last proved a stage (0 for none).
func (r *outageFloorRig) latch(when, bucket, stage string, provenBy int) {
	r.t.Helper()
	var asOf time.Time
	if provenBy > 0 {
		asOf = r.published[provenBy-1].PublishedAt
	}
	got, carried := r.rulebookRegimeStage(risk.DefaultRulebookPolicy(), time.Now())
	if got.Bucket != bucket || got.Stage != stage || !got.AsOf.Equal(asOf) {
		r.t.Fatalf("%s: the rules read %q under %q as of %s, want %q under %q as of %s", when, got.Bucket, got.Stage, got.AsOf, bucket, stage, asOf)
	}
	if want := bucket != "" && provenBy == 0; carried != want {
		r.t.Fatalf("%s: carried=%v, want %v", when, carried, want)
	}
}

func outageFloorSnapshot(stage string) *rpc.RegimeSnapshotResult {
	snapshot := regimeSnapshotCacheFixture(time.Now(), "outage-floor")
	snapshot.TapeSessionState = rpc.TapeSessionTradingDate
	snapshot.Lifecycle.Stage = stage
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	return snapshot
}

// outageBlank is a snapshot whose stage an outage blanked because it hid a
// confirmed stress; from is the stage the blank replaced.
func outageBlank(from string) *rpc.RegimeSnapshotResult {
	snapshot := outageFloorSnapshot(rpc.LifecycleDataQuality)
	snapshot.Lifecycle.Governors = []rpc.GovernorAction{{
		Action: rpc.RegimeGovernorStageBlanked, From: from, To: rpc.LifecycleDataQuality,
		Reason: rpc.RegimeGovernorOutageHidesConfirmation, Clusters: []string{"credit"},
	}}
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	return snapshot
}

func onClosedDate(snapshot *rpc.RegimeSnapshotResult) *rpc.RegimeSnapshotResult {
	snapshot.TapeSessionState = rpc.TapeSessionClosedDate
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	return snapshot
}

// A stage blanked because an outage hid a confirmed stress holds the latch
// the rules read, but never below the bucket of the stage it replaced. The
// raise lasts until a stage is read again, over a restart, a plain
// data_quality and a closed date. No stage was read, so the raised latch has
// no time and every reader takes it as carried.
func TestOutageBlankRaisesTheRulebookLatch(t *testing.T) {
	r := newOutageFloorRig(t)
	r.publish(outageFloorSnapshot(rpc.LifecycleQuiet))
	r.latch("quiet market", risk.RegimeBucketCalm, rpc.LifecycleQuiet, 1)
	r.publish(outageBlank(rpc.LifecycleEarlyWarning))
	r.latch("outage hid a confirmation", risk.RegimeBucketEarlyWarning, rpc.LifecycleEarlyWarning, 0)
	r.restart()
	r.latch("restart during the outage", risk.RegimeBucketEarlyWarning, rpc.LifecycleEarlyWarning, 0)
	r.publish(outageBlank(rpc.LifecycleQuiet))
	r.latch("the outage goes on", risk.RegimeBucketEarlyWarning, rpc.LifecycleEarlyWarning, 0)
	r.publish(outageFloorSnapshot(rpc.LifecycleDataQuality))
	r.latch("plain data_quality", risk.RegimeBucketEarlyWarning, rpc.LifecycleEarlyWarning, 0)
	r.publish(onClosedDate(outageFloorSnapshot(rpc.LifecycleQuiet)))
	r.restart()
	r.latch("closed date", risk.RegimeBucketEarlyWarning, rpc.LifecycleEarlyWarning, 0)
	r.publish(outageFloorSnapshot(rpc.LifecycleQuiet))
	r.latch("inputs back, quiet", risk.RegimeBucketCalm, rpc.LifecycleQuiet, 6)
}

func TestOutageBlankOnAnEmptyRulebookLatch(t *testing.T) {
	r := newOutageFloorRig(t)
	// The rules read a stage never observed as calm, so calm raises nothing.
	r.publish(outageBlank(rpc.LifecycleQuiet))
	r.latch("the blank replaced quiet", "", "", 0)
	r.publish(outageBlank(rpc.LifecycleEarlyWarning))
	r.latch("the blank replaced an early warning", risk.RegimeBucketEarlyWarning, rpc.LifecycleEarlyWarning, 0)
	r.restart()
	r.latch("restart", risk.RegimeBucketEarlyWarning, rpc.LifecycleEarlyWarning, 0)

	first := newOutageFloorRig(t)
	first.publish(outageBlank(rpc.LifecycleEarlyWarning))
	first.restart()
	first.latch("first publication of a new store", risk.RegimeBucketEarlyWarning, rpc.LifecycleEarlyWarning, 0)
}

func TestSnapshotsThatHoldTheRulebookLatch(t *testing.T) {
	for _, tc := range []struct {
		name, held, bucket string
		next               *rpc.RegimeSnapshotResult
	}{
		{"confirmed stays under an early warning", rpc.LifecycleConfirmedStress, risk.RegimeBucketConfirmed, outageBlank(rpc.LifecycleEarlyWarning)},
		{"an equal stage keeps its age", rpc.LifecycleEarlyWarning, risk.RegimeBucketEarlyWarning, outageBlank(rpc.LifecycleStabilization)},
		{"calm keeps its age", rpc.LifecycleQuiet, risk.RegimeBucketCalm, outageBlank(rpc.LifecycleQuiet)},
		{"plain data_quality", rpc.LifecycleQuiet, risk.RegimeBucketCalm, outageFloorSnapshot(rpc.LifecycleDataQuality)},
		{"a closed date holds calm through an outage", rpc.LifecycleQuiet, risk.RegimeBucketCalm, onClosedDate(outageBlank(rpc.LifecycleEarlyWarning))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOutageFloorRig(t)
			r.publish(outageFloorSnapshot(tc.held))
			r.publish(tc.next)
			r.latch("after the publication", tc.bucket, tc.held, 1)
			r.restart()
			r.latch("after a restart", tc.bucket, tc.held, 1)
		})
	}
}

// An earlier build left the latch calm through such an outage. This build
// starts on its store and raises the latch then: waiting for the next
// publication would lose the raise if that one only holds.
func TestStartRaisesTheLatchAnEarlierBuildLeftCalm(t *testing.T) {
	r := newOutageFloorRig(t)
	r.publish(outageFloorSnapshot(rpc.LifecycleQuiet))
	held, _ := r.stored()
	blank := outageBlank(rpc.LifecycleEarlyWarning)
	r.publish(blank)
	r.store(projectionBeforeTheFloor(held, blank, r.published[1]))

	r.restart()
	r.latch("start on the earlier build's store", risk.RegimeBucketEarlyWarning, rpc.LifecycleEarlyWarning, 0)
	r.earlierBuildAccepts(blank)
	_, raised := r.stored()
	r.restart()
	if _, again := r.stored(); again.Revision != raised.Revision {
		t.Fatalf("a second start wrote the latch again: revision %d, then %d", raised.Revision, again.Revision)
	}
	r.publish(outageFloorSnapshot(rpc.LifecycleDataQuality))
	r.latch("the next publication holds", risk.RegimeBucketEarlyWarning, rpc.LifecycleEarlyWarning, 0)

	// A latch that neither build derives is still refused.
	damaged, _ := r.stored()
	damaged.Bucket, damaged.Stage = risk.RegimeBucketCalm, rpc.LifecycleQuiet
	r.store(damaged)
	if err := r.start(); err == nil || !strings.Contains(err.Error(), "content mismatch") {
		t.Fatalf("start on a damaged latch: err=%v, want a content mismatch", err)
	}
}

// What reads the regime must not take a raise for a current early warning:
// a rule applies the worse of the early-warning and the calm limits, and what
// waits for a current stage waits. A stage at least as strict that was read
// before the outage stays the current one it was.
func TestReadersTakeARaisedLatchAsCarried(t *testing.T) {
	for _, tc := range []struct {
		name, held, bucket string
		current            bool
		overHedge          string // rule 12 on protection at 80% of the longs
	}{
		{"calm raised to early warning", rpc.LifecycleQuiet, risk.RegimeBucketEarlyWarning, false, risk.RuleStatusAct},
		{"early warning held", rpc.LifecycleEarlyWarning, risk.RegimeBucketEarlyWarning, true, risk.RuleStatusWatch},
		{"confirmed stress held", rpc.LifecycleConfirmedStress, risk.RegimeBucketConfirmed, true, risk.RuleStatusWatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOutageFloorRig(t)
			r.publish(outageFloorSnapshot(tc.held))
			r.publish(outageBlank(rpc.LifecycleEarlyWarning))
			s := newOrderPreviewTestServer(t, config.Trading{Mode: config.TradingModePaper})
			s.now = time.Now
			s.policies.riskCapital = newTestRiskCapitalStore(t)
			s.rules.rulesRegimeStage = r.rulesRegimeStageSnapshot()

			pol := risk.DefaultRulebookPolicy()
			stage, carried := s.rulebookRegimeStage(pol, time.Now())
			if stage.Bucket != tc.bucket || carried == tc.current {
				t.Errorf("the latch reads %q, carried %v", stage.Bucket, carried)
			}
			book := risk.RuleInputs{
				AsOf: time.Now(), BaseCurrency: "USD", NLVBase: new(100000.0),
				Account: risk.SourceState{Healthy: true}, Positions: risk.SourceState{Healthy: true},
				RegimeStage: stage.Bucket, RegimeStageAsOf: stage.AsOf, RegimeStageCarried: carried,
				Names: []risk.NameInput{
					{Symbol: "SYNA", ExposureBase: 100000, ExposureBaseComplete: true, Legs: []risk.LegInput{{
						Desc: "SYNA", Quantity: 1000, Multiplier: 1, Mark: 100, MarketValueBase: 100000, FXToBase: new(1.0),
					}}},
					{Symbol: "SPY", ExposureBase: -80000, ExposureBaseComplete: true, Legs: []risk.LegInput{{
						Desc: "SPY synthetic P", Right: "P", DTE: 101, Quantity: 1, Multiplier: 100, Mark: 5,
						Underlying: new(1000.0), Delta: new(-0.8), MarketValueBase: 500, ExtrinsicBase: new(500.0),
						CostBasisBase: new(500.0), FXToBase: new(1.0), HedgeListed: true,
					}}},
				},
			}
			for _, row := range risk.EvaluateRulebook(book, pol).Rows {
				if row.ID == risk.RuleHedgeIntegrity && row.Status != tc.overHedge {
					t.Errorf("rule 12 reads %s on an 80%% hedge, want %s: %s", row.Status, tc.overHedge, row.Evidence)
				}
			}

			regime, _ := s.portfolioPlanRegime(pol, rpc.RulebookPolicyStatus{Status: "active"}, time.Now())
			plan := &risk.PortfolioPlanPolicy{Contract: risk.PortfolioPlanContract, ValidUntil: time.Now().Add(time.Hour), Targets: []risk.PortfolioPlanTarget{{
				Symbol: "SYNA", ConID: 101, Currency: "USD", Priority: 1, LowerPctNLV: new(4.0), TargetPctNLV: new(5.0), UpperPctNLV: new(6.0),
				LimitPrice: new(100.0), EntryRegimes: []string{risk.RegimeBucketEarlyWarning, risk.RegimeBucketConfirmed}, Reason: "Owner target",
			}}}
			intents, err := risk.EvaluatePortfolioTargets(plan, time.Now(), new(100000.0), regime, []risk.PortfolioTargetEvidence{{
				ConID: 101, Symbol: "SYNA", Currency: "USD", FX: 1, Complete: true, InUniverse: true,
			}})
			if err != nil || len(intents) != 1 || (intents[0].Decision == "add") != tc.current {
				t.Errorf("plan entry for a stress regime: %+v err=%v, want an entry only on a current stage", intents, err)
			}

			reads := &stockAddReads{p: stockAddTestParams(), rulebook: pol, riskPolicy: s.policies.riskPolicies.snapshot(), now: time.Now(), base: "USD", basePerUnit: 1,
				cash: &risk.StockAddCash{Spendable: 10000}, acct: &rpc.AccountResult{BaseCurrency: "USD", NetLiquidation: 100000, AsOf: time.Now()}, pos: &rpc.PositionsResult{}}
			_, err = s.stockAddReadRules(t.Context(), reads, reads.p.Contract)
			if refused := err != nil && strings.Contains(err.Error(), "current regime evidence is unavailable"); refused == tc.current {
				t.Errorf("stock addition refused for its regime evidence: %v (%v)", refused, err)
			}

			want := "stale"
			if tc.current {
				want = "ok"
			}
			health := s.evaluateRulesModeLocked(t.Context(), false, false).InputHealth
			if i := slices.IndexFunc(health, func(h rpc.SourceHealth) bool { return h.Source == "regime_stage" }); i < 0 || health[i].Status != want || health[i].AsOf.IsZero() == tc.current {
				t.Errorf("regime source: %+v, want %s", health, want)
			}
		})
	}
}

// A new stage reaches the Rulebook as one step: while an evaluation runs,
// neither the stage nor the end of its cached result shows; afterwards both
// do and the refresh loop has one wake. A publication the consumers have
// already seen leaves the cached result alone.
func TestRegimeStagePublicationWaitsForTheRulebookEvaluation(t *testing.T) {
	s := &Server{}
	cachedAt := time.Date(2030, 1, 2, 15, 0, 0, 0, time.UTC)
	s.rules.lastRulesAt = cachedAt
	wake := s.rulebookRefreshWakeChannel()
	state := rulesRegimeStageState{Version: rulesRegimeStageStateVer, Bucket: risk.RegimeBucketConfirmed, Stage: rpc.LifecyclePanic, AsOf: cachedAt.AddDate(-10, 0, 0)}
	read := func() (string, time.Time) {
		s.rules.rulesMu.Lock()
		defer s.rules.rulesMu.Unlock()
		return s.rulesRegimeStageSnapshot().Bucket, s.rules.lastRulesAt
	}

	s.rules.rulesEvaluationMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.publishRulesRegimeStageState(state, regimecore.SnapshotPublication{Revision: 1})
	}()
	select {
	case <-done:
		t.Error("the publication did not wait for the evaluation")
	case <-time.After(50 * time.Millisecond):
	}
	if bucket, at := read(); bucket != "" || !at.Equal(cachedAt) || len(wake) != 0 {
		t.Errorf("during the evaluation: bucket %q, cached at %s, %d wakes", bucket, at, len(wake))
	}
	s.rules.rulesEvaluationMu.Unlock()
	<-done
	if bucket, at := read(); bucket != risk.RegimeBucketConfirmed || !at.IsZero() || len(wake) != 1 {
		t.Fatalf("after the evaluation: bucket %q, cached at %s, %d wakes", bucket, at, len(wake))
	}

	<-wake
	s.rules.lastRulesAt = cachedAt
	s.publishRulesRegimeStageState(state, regimecore.SnapshotPublication{Revision: 1})
	if _, at := read(); !at.Equal(cachedAt) || len(wake) != 0 {
		t.Fatalf("a repeated publication ended the cached result: cached at %s, %d wakes", at, len(wake))
	}
}
