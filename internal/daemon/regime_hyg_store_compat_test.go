// Copyright (c) 2026 Oliver Sauer
// SPDX-License-Identifier: MIT

package daemon

import (
	"reflect"
	"testing"
	"time"

	"github.com/osauer/canary/v4/internal/daemon/regimecore"
	"github.com/osauer/canary/v4/internal/marketcal"
	"github.com/osauer/canary/v4/internal/rpc"
)

// A daemon of this build starts on a store the build before closes-only
// wrote. That build persisted a HYG/SPY snapshot with no hyg_close and
// derived the streak's last value and the decision journal's value and
// depth from hyg_price. Start-up reconcile re-derives both from the
// persisted snapshot and refuses the start on any difference, so this build
// must derive the same content from that snapshot. An install once failed
// exactly here. Synthetic prices only.
func TestRegimeStartsOnAStoreWrittenBeforeClosesOnly(t *testing.T) {
	ny := marketcal.NewYork()
	asOf := time.Date(2026, 3, 18, 11, 0, 0, 0, ny)
	price, average := 41.20, 41.75
	store := openRegimeSnapshotTestStore(t)
	snapshot := regimeSnapshotCacheFixture(asOf.UTC(), "before-closes-only")
	snapshot.HYGSPYDivergence = rpc.RegimeHYGSPYDivergence{
		Status: rpc.RegimeStatusOK, HYGPrice: new(price), HYG50DMA: new(average), HYGDataType: "live",
		SPYPrice: new(470.0), SPY52WHigh: new(520.0),
		Streak:      &rpc.StreakInfo{Band: "red", Sessions: 9, Since: "2026-03-06"},
		Band:        "red",
		Freshness:   &rpc.RegimeFreshness{Class: rpc.RegimeFreshnessFresh},
		Eligibility: &rpc.RegimeEligibility{Eligible: true, Latched: true},
	}
	snapshot.Fingerprint = rpc.BuildRegimeFingerprint(snapshot)
	publication := regimecore.SnapshotPublication{Revision: 7, PublishedAt: asOf.UTC(), Fingerprint: snapshot.Fingerprint}

	// What the previous build stored: the streak's last value is hyg_price.
	stored := regimecore.StreakEntry{
		LastBand: "red", SinceDate: "2026-03-06", LastSession: "2026-03-18",
		Sessions: 9, LastValue: price, EligibleLatched: true,
	}
	projectionRecoverySeedStreakStore(t, store, publication, map[string]regimecore.StreakEntry{regimecore.StreakKeyHYGSPY: stored})
	restarted := regimecore.NewStreakStore("")
	if err := restarted.UseCoreStore(store); err != nil {
		t.Fatal(err)
	}
	if err := restarted.ReconcileRegimeProjection(t.Context(), snapshot, (regimeProjectionPlan{publication: publication}).streakPlan()); err != nil {
		t.Fatalf("start-up reconcile on the previous build's streak: %v", err)
	}
	got, _ := restarted.EntryForTest(regimecore.StreakKeyHYGSPY)
	if !reflect.DeepEqual(got, stored) {
		t.Fatalf("streak after reconcile %+v, want the stored %+v (sessions and latch carried)", got, stored)
	}

	// The decision journal line is re-rendered byte for byte at start; the
	// previous build wrote hyg_price as the value and its depth below the
	// average.
	row := regimeDecisionIndicators(snapshot)[regimecore.StreakKeyHYGSPY]
	wantDepth := (average - price) / average * 100
	if row.Value == nil || *row.Value != price || row.Depth == nil || *row.Depth != wantDepth {
		t.Fatalf("decision row value %v depth %v, want %v and %v as the previous build wrote", row.Value, row.Depth, price, wantDepth)
	}
}
