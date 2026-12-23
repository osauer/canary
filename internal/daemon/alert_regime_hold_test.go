// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/alertshadow"
	"github.com/osauer/canary/v4/internal/regime"
	"github.com/osauer/canary/v4/internal/rpc"
)

// regimeHoldSnapshot is a regime snapshot the alert producer accepts: eight
// current rows on a flat tape, finished as the daemon finishes one (source
// health, lifecycle, fingerprint, fresh authority). change turns rows before
// the vote.
func regimeHoldSnapshot(t *testing.T, at time.Time, change func(*rpc.RegimeSnapshotResult)) rpc.RegimeSnapshotResult {
	t.Helper()
	meta := func() rpc.RegimeIndicatorMeta {
		return rpc.RegimeIndicatorMeta{
			Band:      "green",
			Freshness: &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessFresh},
			AsOf:      &rpc.RegimeAsOfSummary{Time: at},
		}
	}
	r := &rpc.RegimeSnapshotResult{AsOf: at, TapeSessionState: rpc.TapeSessionTradingDate}
	r.VIXTermStructure = rpc.RegimeVIXTerm{
		RegimeIndicatorMeta: meta(), Status: rpc.RegimeStatusOK,
		VIX: new(16.0), VIX3M: new(18.0), Ratio: new(16.0 / 18.0), VIXChangePct: new(0.0),
		VIXQuality: &rpc.Quality{AsOf: at, FreshnessClass: rpc.FreshnessLive},
	}
	r.VolOfVol = rpc.RegimeVolOfVol{RegimeIndicatorMeta: meta(), Status: rpc.RegimeStatusOK, Last: new(85.0)}
	r.HYGSPYDivergence = rpc.RegimeHYGSPYDivergence{
		RegimeIndicatorMeta: meta(), Status: rpc.RegimeStatusOK, SPYChangePct: new(0.0),
		SPYQuality: &rpc.Quality{AsOf: at, FreshnessClass: rpc.FreshnessLive},
	}
	r.CreditSpreads = rpc.RegimeCreditSpreads{
		RegimeIndicatorMeta: meta(), Status: rpc.RegimeStatusOK,
		HYOAS: new(3.0), HY20DChange: new(0.1), AsOfDate: at.Format(time.DateOnly),
	}
	r.FundingStress = rpc.RegimeFundingStress{RegimeIndicatorMeta: meta(), Status: rpc.RegimeStatusOK}
	r.USDJPY = rpc.RegimeUSDJPY{RegimeIndicatorMeta: meta(), Status: rpc.RegimeStatusOK, Last: new(150.0)}
	r.GammaZero = rpc.RegimeGammaZero{RegimeIndicatorMeta: meta(), Status: rpc.RegimeStatusOK}
	r.GammaZero.Envelope.Result = &rpc.GammaZeroComputed{Quality: &rpc.GammaSignalQuality{Rankability: rpc.GammaRankabilityRankable}}
	r.Breadth = rpc.RegimeBreadth{RegimeIndicatorMeta: meta(), Status: rpc.RegimeStatusOK}
	r.Breadth.Envelope = rpc.BreadthSPXResult{State: rpc.BreadthStateReady, SessionKey: at.Format(time.DateOnly)}
	if change != nil {
		change(r)
	}
	r.SourceHealth = regime.BuildSourceHealth(r, at)
	r.Lifecycle = regime.BuildLifecycle(r)
	r.Lifecycle.Fingerprint = regime.BuildLifecycleFingerprint(r.Lifecycle)
	r.Fingerprint = rpc.BuildRegimeFingerprint(r)
	r.AuthorityHealth = &rpc.RegimeAuthorityHealth{Status: rpc.RegimeAuthorityFresh, LastSuccessAt: &at, LastSuccessAgeSeconds: new(int64(0))}
	return *r
}

// regimeHoldStress turns two stress witnesses red and eligible: confirmed
// stress at act, the stage that pages after the two-snapshot hold.
func regimeHoldStress(r *rpc.RegimeSnapshotResult) {
	for _, m := range []*rpc.RegimeIndicatorMeta{&r.VIXTermStructure.RegimeIndicatorMeta, &r.FundingStress.RegimeIndicatorMeta} {
		m.Band = "red"
		m.Eligibility = &rpc.RegimeEligibility{Eligible: true}
	}
}

// regimeHoldBlind leaves too few rows readable for a verdict: the
// data_quality stage, which proves neither stress nor calm.
func regimeHoldBlind(r *rpc.RegimeSnapshotResult) {
	regimeHoldStress(r)
	for _, m := range []*rpc.RegimeIndicatorMeta{
		&r.VIXTermStructure.RegimeIndicatorMeta, &r.VolOfVol.RegimeIndicatorMeta, &r.HYGSPYDivergence.RegimeIndicatorMeta,
		&r.CreditSpreads.RegimeIndicatorMeta, &r.FundingStress.RegimeIndicatorMeta, &r.USDJPY.RegimeIndicatorMeta,
	} {
		m.Band = ""
		m.Freshness = &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessOverdue}
	}
	r.VIXTermStructure.Status, r.VolOfVol.Status, r.HYGSPYDivergence.Status = rpc.RegimeStatusStale, rpc.RegimeStatusStale, rpc.RegimeStatusStale
	r.CreditSpreads.Status, r.FundingStress.Status, r.USDJPY.Status = rpc.RegimeStatusStale, rpc.RegimeStatusStale, rpc.RegimeStatusStale
}

type regimeHoldRig struct {
	t        *testing.T
	path     string
	scope    alertshadow.BrokerScope
	clock    time.Time
	composer *alertshadow.Composer
	close    func()
}

// start opens the registry on the rig's store file with a new producer, as a
// daemon start does: nothing in memory survives from the one before.
func (r *regimeHoldRig) start() {
	r.t.Helper()
	if r.close != nil {
		r.close()
	}
	store := openAlertRegistryTestStore(r.t, r.path)
	registry, err := alertshadow.NewEpisodeRegistry(r.t.Context(), store)
	if err != nil {
		r.t.Fatal(err)
	}
	r.composer = alertshadow.NewComposer(registry)
	r.composer.SetNowForTest(func() time.Time { return r.clock })
	r.close = func() { _ = store.Close() }
}

// observe feeds one regime snapshot and returns the regime episode, nil when
// the producer shows none.
func (r *regimeHoldRig) observe(at time.Time, change func(*rpc.RegimeSnapshotResult)) *rpc.AlertCandidate {
	r.t.Helper()
	r.clock = at.Add(time.Second)
	snapshot, err := r.composer.ObserveRegime(r.t.Context(), r.scope, regimeHoldSnapshot(r.t, at, change))
	if err != nil {
		r.t.Fatalf("ObserveRegime at %s: %v", at.Format(time.TimeOnly), err)
	}
	for i := range snapshot.Candidates {
		if snapshot.Candidates[i].Source == rpc.AlertSourceRegime {
			return &snapshot.Candidates[i]
		}
	}
	return nil
}

func newRegimeHoldRig(t *testing.T) *regimeHoldRig {
	t.Helper()
	r := &regimeHoldRig{t: t, path: alertRegistryTestPath(t), scope: alertShadowTestBrokerScope(t)}
	r.start()
	t.Cleanup(func() { r.close() })
	return r
}

func regimeHoldActive(c *rpc.AlertCandidate) bool {
	return c != nil && c.State != rpc.AlertEpisodeRecovered
}

// The fixtures must read as the stages the cases are about, or the cases
// prove nothing.
func TestRegimeHoldFixturesReadAsTheirStages(t *testing.T) {
	at := time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name   string
		change func(*rpc.RegimeSnapshotResult)
		stage  string
		rank   int
	}{
		{"calm", nil, rpc.LifecycleQuiet, 0},
		{"stress", regimeHoldStress, rpc.LifecycleConfirmedStress, 1},
		{"blind", regimeHoldBlind, rpc.LifecycleDataQuality, 0},
	} {
		snap := regimeHoldSnapshot(t, at, tc.change)
		if snap.Lifecycle.Stage != tc.stage || alertshadow.RegimePageRank(snap.Lifecycle) != tc.rank {
			t.Fatalf("%s: stage %s severity %s rank %d, want %s rank %d", tc.name, snap.Lifecycle.Stage, snap.Lifecycle.Severity,
				alertshadow.RegimePageRank(snap.Lifecycle), tc.stage, tc.rank)
		}
	}
}

// A new confirmed stress still waits one snapshot before it pages, and a calm
// reading still ends the notice.
func TestRegimeStressPagesOnTheSecondSnapshotAndClearsOnCalm(t *testing.T) {
	rig := newRegimeHoldRig(t)
	base := time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC)
	if c := rig.observe(base, regimeHoldStress); regimeHoldActive(c) {
		t.Fatalf("the first stress snapshot paged: %+v", c)
	}
	if c := rig.observe(base.Add(time.Minute), regimeHoldStress); !regimeHoldActive(c) {
		t.Fatalf("the second stress snapshot did not page: %+v", c)
	}
	if c := rig.observe(base.Add(2*time.Minute), nil); regimeHoldActive(c) {
		t.Fatalf("a calm snapshot kept the notice open: %+v", c)
	}
}

// A daemon restart during confirmed stress keeps the one notice: the first
// snapshot after it must not close the episode and reopen it as a second
// push.
func TestRegimeStressNoticeSurvivesARestart(t *testing.T) {
	rig := newRegimeHoldRig(t)
	base := time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC)
	rig.observe(base, regimeHoldStress)
	open := rig.observe(base.Add(time.Minute), regimeHoldStress)
	if !regimeHoldActive(open) {
		t.Fatalf("no notice before the restart: %+v", open)
	}

	rig.start()
	for i, at := range []time.Time{base.Add(2 * time.Minute), base.Add(3 * time.Minute)} {
		after := rig.observe(at, regimeHoldStress)
		if !regimeHoldActive(after) {
			t.Fatalf("snapshot %d after the restart closed the notice: %+v", i+1, after)
		}
		if after.OccurrenceKey != open.OccurrenceKey {
			t.Fatalf("snapshot %d after the restart opened a second notice: occurrence %s, was %s", i+1, after.OccurrenceKey, open.OccurrenceKey)
		}
	}
}

// One snapshot the desk cannot read (data_quality) proves nothing either way:
// the notice stays, and the stress snapshot after it is the same occurrence.
func TestRegimeStressNoticeSurvivesOneUnreadableSnapshot(t *testing.T) {
	rig := newRegimeHoldRig(t)
	base := time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC)
	rig.observe(base, regimeHoldStress)
	open := rig.observe(base.Add(time.Minute), regimeHoldStress)
	if !regimeHoldActive(open) {
		t.Fatalf("no notice before the unreadable snapshot: %+v", open)
	}
	if blind := rig.observe(base.Add(2*time.Minute), regimeHoldBlind); !regimeHoldActive(blind) || blind.OccurrenceKey != open.OccurrenceKey {
		t.Fatalf("the unreadable snapshot closed or replaced the notice: %+v", blind)
	}
	for i, at := range []time.Time{base.Add(3 * time.Minute), base.Add(4 * time.Minute)} {
		after := rig.observe(at, regimeHoldStress)
		if !regimeHoldActive(after) || after.OccurrenceKey != open.OccurrenceKey {
			t.Fatalf("stress snapshot %d after the unreadable one: %+v, want the notice of occurrence %s", i+1, after, open.OccurrenceKey)
		}
	}
}

// The hold counts readings, not ticks: an unreadable snapshot between two
// stress snapshots does not send the count back to zero.
func TestRegimeHoldIsNotZeroedByAnUnreadableSnapshot(t *testing.T) {
	rig := newRegimeHoldRig(t)
	base := time.Date(2026, 9, 10, 16, 0, 0, 0, time.UTC)
	if c := rig.observe(base, regimeHoldStress); regimeHoldActive(c) {
		t.Fatalf("the first stress snapshot paged: %+v", c)
	}
	if c := rig.observe(base.Add(time.Minute), regimeHoldBlind); regimeHoldActive(c) {
		t.Fatalf("an unreadable snapshot paged: %+v", c)
	}
	if c := rig.observe(base.Add(2*time.Minute), regimeHoldStress); !regimeHoldActive(c) {
		t.Fatalf("the second stress snapshot did not page after an unreadable one: %+v", c)
	}
}
