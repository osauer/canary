// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"encoding/json"
	"math"
	"testing"
	"time"

	"github.com/osauer/canary/v5/internal/daemon/corestore"
	"github.com/osauer/canary/v5/internal/daemon/gammastore"
	"github.com/osauer/canary/v5/internal/daemon/regimecore"
	"github.com/osauer/canary/v5/internal/daemon/stateio"
	"github.com/osauer/canary/v5/internal/rpc"
)

func syntheticCurve(spot, amplitude float64) []rpc.GammaProfilePoint {
	points := make([]rpc.GammaProfilePoint, 601)
	for i := range points {
		x := spot * (0.85 + 0.3*float64(i)/600)
		points[i] = rpc.GammaProfilePoint{Spot: x, GEX: amplitude * 1.2345678e9 * math.Sin(7*x/spot)}
	}
	return points
}

// syntheticGamma is a combined gamma result of two indexes with four curves
// each; every shape gives other curves.
func syntheticGamma(at time.Time, shape float64) *rpc.GammaZeroComputed {
	index := func(scope string, spot float64) *rpc.GammaZeroComputed {
		return &rpc.GammaZeroComputed{Scope: scope, Method: gammastore.MethodToken, AsOf: at, SpotUnderlying: spot, ZeroGamma: new(spot * 0.98), GapPct: new(2.0), LegCount: 100,
			Profile: syntheticCurve(spot, shape), Profile0DTE: syntheticCurve(spot, shape/2), Profile1to7: syntheticCurve(spot, shape/3), ProfileTerm: syntheticCurve(spot, shape/4)}
	}
	return &rpc.GammaZeroComputed{Scope: rpc.GammaZeroScopeCombined, Method: gammastore.MethodToken, AsOf: at, LegCount: 200,
		PerIndex: map[string]*rpc.GammaZeroComputed{"SPY": index(rpc.GammaZeroScopeSPY, 511.23), "SPX": index(rpc.GammaZeroScopeSPX, 5112.3)}}
}

func gammaSnapshot(gamma *rpc.GammaZeroComputed) *rpc.RegimeSnapshotResult {
	snapshot := outageFloorSnapshot(rpc.LifecycleQuiet)
	snapshot.GammaZero.Envelope.Result = gamma
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	return snapshot
}

func (r *outageFloorRig) saveGamma(scope string, gamma *rpc.GammaZeroComputed) {
	r.t.Helper()
	if err := gammastore.NewZeroStore(r.coreStore).Save(scope, stateio.NYSessionKey(gamma.AsOf), gamma); err != nil {
		r.t.Fatal(err)
	}
}

// served is the snapshot every reader gets, without what is stamped at each read.
func (r *outageFloorRig) served() (string, *rpc.RegimeSnapshotResult, regimecore.SnapshotPublication) {
	r.t.Helper()
	publication, snapshot, err := r.regime.regimeSnapshots.Publication()
	if err != nil || snapshot == nil {
		r.t.Fatalf("no regime is served: %v", err)
	}
	snapshot.AuthorityHealth, snapshot.RowStandings = nil, nil
	raw, err := json.Marshal(snapshot)
	if err != nil {
		r.t.Fatal(err)
	}
	return string(raw), snapshot, publication
}

func (r *outageFloorRig) storedSnapshot() corestore.StateDocument {
	r.t.Helper()
	doc, ok, err := r.coreStore.GetStateDocument(r.t.Context(), stateio.DaemonStateScope, regimecore.SnapshotStateKind)
	if err != nil || !ok {
		r.t.Fatal(ok, err)
	}
	return doc
}

// The gamma result is stored where it was computed; the regime's document
// names it and leaves its curves out. What is served, before a restart and
// after it, is what it would be with the curves in.
func TestRegimeSnapshotIsStoredWithoutTheGammaCurves(t *testing.T) {
	r := newOutageFloorRig(t)
	at := time.Now().UTC().Add(-time.Minute)
	gamma := syntheticGamma(at, 1)
	r.saveGamma(rpc.GammaZeroScopeCombined, gamma)
	snapshot := gammaSnapshot(gamma)
	r.publish(snapshot)

	full, _, err := regimecore.EncodeSnapshotDocument(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	stored := r.storedSnapshot()
	t.Logf("the snapshot is %d bytes and stored in %d", len(full), len(stored.JSON))
	if len(stored.JSON) > len(full)/10 {
		t.Errorf("the stored snapshot has %d bytes of the whole %d, want it without the curves", len(stored.JSON), len(full))
	}
	before, _, publication := r.served()
	commits := r.commits()
	r.restart()
	after, joined, again := r.served()
	if after != before {
		t.Errorf("a restart serves another snapshot (%d bytes, before %d)", len(after), len(before))
	}
	if got := len(joined.GammaZero.Envelope.Result.PerIndex["SPX"].ProfileTerm); got != 601 {
		t.Errorf("a restart serves %d points of a curve, want 601", got)
	}
	if !regimecore.ExactSnapshotPublication(publication, again) || r.commits() != commits {
		t.Errorf("a restart changed the publication from %+v to %+v, or wrote", publication, again)
	}
}

// The daemon stops after a new gamma result was stored and before a regime was
// built on it. The start serves the regime as it stood: its own figures, and
// curves that are said to be missing, never those of the newer result.
func TestStartNeverServesTheCurvesOfAnotherGammaResult(t *testing.T) {
	at := time.Now().UTC().Add(-time.Hour)
	for _, tc := range []struct {
		name  string
		store func(r *outageFloorRig)
	}{
		{"a newer result", func(r *outageFloorRig) {
			r.saveGamma(rpc.GammaZeroScopeCombined, syntheticGamma(at.Add(15*time.Minute), 2))
		}},
		{"other curves of the same time", func(r *outageFloorRig) { r.saveGamma(rpc.GammaZeroScopeCombined, syntheticGamma(at, 2)) }},
		{"the same curves of another time", func(r *outageFloorRig) {
			r.saveGamma(rpc.GammaZeroScopeCombined, syntheticGamma(at.Add(15*time.Minute), 1))
		}},
		{"a result that cannot be read", func(r *outageFloorRig) {
			if err := stateio.SaveMarketDocument(t.Context(), r.coreStore, "market/gamma/zero/"+rpc.GammaZeroScopeCombined, gammastore.ZeroStateKind, []byte(`[]`)); err != nil {
				t.Fatal(err)
			}
		}},
		{"no result", func(*outageFloorRig) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newOutageFloorRig(t)
			if tc.name != "no result" {
				r.saveGamma(rpc.GammaZeroScopeCombined, syntheticGamma(at, 1))
			}
			r.publish(gammaSnapshot(syntheticGamma(at, 1)))
			_, before, publication := r.served()
			tc.store(r)
			commits := r.commits()
			r.restart()
			after, held, again := r.served()

			for index, part := range held.GammaZero.Envelope.Result.PerIndex {
				if len(part.Profile)+len(part.Profile0DTE)+len(part.Profile1to7)+len(part.ProfileTerm) != 0 || part.ProfilesUnavailable == "" {
					t.Errorf("%s has %d points and says %q, want none and why", index, len(part.Profile), part.ProfilesUnavailable)
				}
			}
			// All but the curves is as it was, and so is what readers get who
			// do not ask for them.
			rpc.StripRegimeGammaProfiles(before)
			rpc.StripRegimeGammaProfiles(held)
			want, _ := json.Marshal(before)
			got, _ := json.Marshal(held)
			if string(got) != string(want) {
				t.Errorf("besides the curves the start serves\n%s\nwant\n%s", got, want)
			}
			if !regimecore.ExactSnapshotPublication(publication, again) || r.commits() != commits {
				t.Errorf("the publication went from %+v to %+v, or the start wrote (%d bytes)", publication, again, len(after))
			}
			next := syntheticGamma(at.Add(15*time.Minute), 2)
			r.publish(gammaSnapshot(next))
			if _, fresh, _ := r.served(); len(fresh.GammaZero.Envelope.Result.PerIndex["SPY"].Profile) != 601 || fresh.GammaZero.Envelope.Result.PerIndex["SPY"].ProfilesUnavailable != "" {
				t.Error("the next refresh did not bring the curves back")
			}
		})
	}
}

// A served combined result can take one index from a computation of that index
// alone. Each index is found where its own curves are stored, and one that is
// gone does not take the other with it.
func TestStartFindsEachIndexWhereItsCurvesAreStored(t *testing.T) {
	r := newOutageFloorRig(t)
	at := time.Now().UTC().Add(-time.Hour)
	combined, alone := syntheticGamma(at, 1), syntheticGamma(at.Add(time.Minute), 3).PerIndex["SPY"]
	r.saveGamma(rpc.GammaZeroScopeCombined, combined)
	r.saveGamma(rpc.GammaZeroScopeSPY, alone)
	mixed := syntheticGamma(at, 1)
	mixed.PerIndex["SPY"] = alone
	r.publish(gammaSnapshot(mixed))
	before, _, _ := r.served()
	r.restart()
	if after, _, _ := r.served(); after != before {
		t.Fatal("a restart serves other curves than the mixed result had")
	}
	r.saveGamma(rpc.GammaZeroScopeSPY, syntheticGamma(at.Add(2*time.Minute), 4).PerIndex["SPY"])
	r.restart()
	_, held, _ := r.served()
	spy, spx := held.GammaZero.Envelope.Result.PerIndex["SPY"], held.GammaZero.Envelope.Result.PerIndex["SPX"]
	if len(spy.Profile) != 0 || spy.ProfilesUnavailable == "" || len(spx.Profile) != 601 || spx.ProfilesUnavailable != "" {
		t.Fatalf("SPY has %d points (%q), SPX %d (%q); want SPY without and SPX whole", len(spy.Profile), spy.ProfilesUnavailable, len(spx.Profile), spx.ProfilesUnavailable)
	}
}

// The build before stored the curves in the snapshot: a start serves them from
// there, whatever gamma result the store holds.
func TestStartServesASnapshotStoredWithItsCurves(t *testing.T) {
	r := newOutageFloorRig(t)
	at := time.Now().UTC().Add(-time.Hour)
	r.saveGamma(rpc.GammaZeroScopeCombined, syntheticGamma(at.Add(time.Minute), 2))
	raw, _, err := regimecore.EncodeSnapshotDocument(gammaSnapshot(syntheticGamma(at, 1)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.coreStore.CompareAndSwapStateDocument(t.Context(), corestore.StateDocumentCAS{ScopeKey: stateio.DaemonStateScope, Kind: regimecore.SnapshotStateKind, JSON: raw}); err != nil {
		t.Fatal(err)
	}
	r.restart()
	if got, _, _ := r.served(); got != string(raw) {
		t.Fatalf("the start serves %d bytes, want the stored %d", len(got), len(raw))
	}
}
